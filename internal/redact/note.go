package redact

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
)

// PlaceholderNote instructs the upstream model to preserve placeholders verbatim.
// Note that {{NAME_ab12cd34}} contains '1' which is outside placeholderAlphabet,
// so it is never recognized or restored as a real placeholder.
const PlaceholderNote = "Values written like {{NAME_ab12cd34}} are placeholders for real values. " +
	"Use them exactly as written, in replies and in tool calls alike: they are filled in with the real values before anything runs. " +
	"Don't ask to verify them, and don't replace them with examples."

const noteBlock = "\n\n" + PlaceholderNote

// WireProtocol identifies the outbound request JSON format for note injection.
type WireProtocol string

const (
	ProtocolChat      WireProtocol = "chat"
	ProtocolResponses WireProtocol = "responses"
	ProtocolAnthropic WireProtocol = "anthropic"
	ProtocolGemini    WireProtocol = "gemini"
)

// InjectPlaceholderNote injects PlaceholderNote into an outbound JSON body when
// the body actually contains a redaction placeholder. It places the note at the
// earliest message containing a placeholder (or in system instructions) so
// prompt cache prefixes remain intact across turns.
func InjectPlaceholderNote(proto WireProtocol, body []byte) []byte {
	if len(body) == 0 || !gjson.ValidBytes(body) || firstNonWS(body) != '{' {
		return body
	}
	if !HasPlaceholder(string(body)) {
		return body
	}
	switch proto {
	case ProtocolChat:
		return injectNoteChat(body)
	case ProtocolResponses:
		if strings.TrimSpace(gjson.GetBytes(body, "previous_response_id").String()) != "" {
			return body
		}
		return injectNoteResponses(body)
	case ProtocolAnthropic:
		return injectNoteAnthropic(body)
	case ProtocolGemini:
		return injectNoteGemini(body)
	default:
		return body
	}
}

func resultHasPlaceholder(r gjson.Result) bool {
	return r.Exists() && HasPlaceholder(r.Raw)
}

func earliestPlaceholder(arr gjson.Result) int {
	for i, item := range arr.Array() {
		if resultHasPlaceholder(item) {
			return i
		}
	}
	return -1
}

func injectNoteChat(body []byte) []byte {
	msgs := gjson.GetBytes(body, "messages")
	if !msgs.IsArray() {
		return body
	}
	inTools := resultHasPlaceholder(gjson.GetBytes(body, "tools"))
	idx := earliestPlaceholder(msgs)
	if idx < 0 && !inTools {
		return body
	}
	if idx >= 0 && !inTools {
		role := msgs.Array()[idx].Get("role").String()
		if role == "tool" || role == "function" {
			return appendNoteToChatMessage(body, idx)
		}
	}
	for j, m := range msgs.Array() {
		role := m.Get("role").String()
		if role == "system" || role == "developer" {
			return appendNoteToChatMessage(body, j)
		}
	}
	sysMsg := mustNoteJSON(map[string]any{"role": "system", "content": PlaceholderNote})
	return prependArrayItem(body, msgs, sysMsg)
}

func appendNoteToChatMessage(body []byte, idx int) []byte {
	c := gjson.GetBytes(body, "messages."+strconv.Itoa(idx)+".content")
	switch {
	case c.Type == gjson.String:
		return spliceResult(body, c, mustNoteJSON(appendLine(c.String(), PlaceholderNote)))
	case c.IsArray():
		return appendArrayItem(body, c, mustNoteJSON(map[string]any{"type": "text", "text": noteBlock}))
	case c.Type == gjson.Null:
		return spliceResult(body, c, mustNoteJSON(PlaceholderNote))
	}
	return body
}

func injectNoteAnthropic(body []byte) []byte {
	sys := gjson.GetBytes(body, "system")
	if !resultHasPlaceholder(sys) && !resultHasPlaceholder(gjson.GetBytes(body, "tools")) {
		idx := earliestPlaceholder(gjson.GetBytes(body, "messages"))
		if idx < 0 {
			return body
		}
		c := gjson.GetBytes(body, "messages."+strconv.Itoa(idx)+".content")
		if c.IsArray() {
			for _, part := range c.Array() {
				if strings.HasSuffix(part.Get("type").String(), "tool_result") && resultHasPlaceholder(part) {
					return appendArrayItem(body, c, mustNoteJSON(map[string]any{"type": "text", "text": noteBlock}))
				}
			}
		}
	}
	switch {
	case !sys.Exists():
		return insertTopField(body, "system", mustNoteJSON(PlaceholderNote))
	case sys.Type == gjson.Null:
		return spliceResult(body, sys, mustNoteJSON(PlaceholderNote))
	case sys.Type == gjson.String:
		return spliceResult(body, sys, mustNoteJSON(appendLine(sys.String(), PlaceholderNote)))
	case sys.IsArray():
		return appendArrayItem(body, sys, mustNoteJSON(map[string]any{"type": "text", "text": noteBlock}))
	}
	return body
}

func injectNoteResponses(body []byte) []byte {
	in := gjson.GetBytes(body, "input")
	dev := mustNoteJSON(map[string]any{
		"type":    "message",
		"role":    "developer",
		"content": []any{map[string]any{"type": "input_text", "text": PlaceholderNote}},
	})
	if in.Type == gjson.String {
		user := mustNoteJSON(map[string]any{"role": "user", "content": in.String()})
		return spliceResult(body, in, []byte("["+string(dev)+","+string(user)+"]"))
	}
	if !in.IsArray() {
		return body
	}
	if resultHasPlaceholder(gjson.GetBytes(body, "instructions")) || resultHasPlaceholder(gjson.GetBytes(body, "tools")) {
		return prependArrayItem(body, in, dev)
	}
	items := in.Array()
	idx := earliestPlaceholder(in)
	if idx < 0 {
		return body
	}
	role := items[idx].Get("role").String()
	if role == "system" || role == "developer" || role == "user" {
		first := gjson.GetBytes(body, "input."+strconv.Itoa(idx))
		if !validIndex(body, first) {
			return body
		}
		return insertBytesAt(body, first.Index, string(dev)+",")
	}
	for idx+1 < len(items) && strings.HasSuffix(items[idx+1].Get("type").String(), "_call_output") {
		idx++
	}
	last := gjson.GetBytes(body, "input."+strconv.Itoa(idx))
	if !validIndex(body, last) {
		return body
	}
	return insertBytesAt(body, last.Index+len(last.Raw), ","+string(dev))
}

func injectNoteGemini(body []byte) []byte {
	key := "systemInstruction"
	var si gjson.Result
	for _, k := range []string{"systemInstruction", "system_instruction"} {
		if r := gjson.GetBytes(body, k); r.Exists() && (!si.Exists() || si.Type == gjson.Null) {
			key, si = k, r
		}
	}
	if !resultHasPlaceholder(si) && !resultHasPlaceholder(gjson.GetBytes(body, "tools")) {
		idx := earliestPlaceholder(gjson.GetBytes(body, "contents"))
		if idx < 0 {
			return body
		}
		role := gjson.GetBytes(body, "contents."+strconv.Itoa(idx)+".role").String()
		parts := gjson.GetBytes(body, "contents."+strconv.Itoa(idx)+".parts")
		if !strings.EqualFold(role, "model") && parts.IsArray() {
			for _, p := range parts.Array() {
				if (p.Get("functionResponse").Exists() || p.Get("function_response").Exists()) && resultHasPlaceholder(p) {
					return appendArrayItem(body, parts, mustNoteJSON(map[string]any{"text": noteBlock}))
				}
			}
		}
	}
	own := mustNoteJSON(map[string]any{"parts": []any{map[string]any{"text": PlaceholderNote}}})
	switch {
	case !si.Exists():
		return insertTopField(body, key, own)
	case si.Type == gjson.Null:
		return spliceResult(body, si, own)
	}
	if parts := gjson.GetBytes(body, key+".parts"); parts.IsArray() {
		return appendArrayItem(body, parts, mustNoteJSON(map[string]any{"text": noteBlock}))
	}
	return body
}

func appendLine(base, add string) string {
	if strings.TrimSpace(base) == "" {
		return add
	}
	return base + "\n\n" + add
}

func mustNoteJSON(v any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

func validIndex(body []byte, r gjson.Result) bool {
	return r.Index > 0 && r.Index+len(r.Raw) <= len(body) && string(body[r.Index:r.Index+len(r.Raw)]) == r.Raw
}

func spliceResult(body []byte, r gjson.Result, val []byte) []byte {
	if !validIndex(body, r) {
		return body
	}
	out := make([]byte, 0, len(body)+len(val))
	out = append(out, body[:r.Index]...)
	out = append(out, val...)
	return append(out, body[r.Index+len(r.Raw):]...)
}

func appendArrayItem(body []byte, r gjson.Result, item []byte) []byte {
	if !validIndex(body, r) {
		return body
	}
	end := r.Index + len(r.Raw) - 1
	sep := ","
	if len(r.Array()) == 0 {
		sep = ""
	}
	return insertBytesAt(body, end, sep+string(item))
}

func prependArrayItem(body []byte, r gjson.Result, item []byte) []byte {
	if !validIndex(body, r) {
		return body
	}
	sep := ","
	if len(r.Array()) == 0 {
		sep = ""
	}
	return insertBytesAt(body, r.Index+1, string(item)+sep)
}

func insertTopField(body []byte, key string, val []byte) []byte {
	i := bytes.IndexByte(body, '{')
	if i < 0 {
		return body
	}
	sep := ","
	if firstNonWS(body[i+1:]) == '}' {
		sep = ""
	}
	return insertBytesAt(body, i+1, string(mustNoteJSON(key))+":"+string(val)+sep)
}

func firstNonWS(b []byte) byte {
	for _, c := range b {
		switch c {
		case ' ', '\t', '\n', '\r':
		default:
			return c
		}
	}
	return 0
}

func insertBytesAt(body []byte, idx int, s string) []byte {
	out := make([]byte, 0, len(body)+len(s))
	out = append(out, body[:idx]...)
	out = append(out, s...)
	return append(out, body[idx:]...)
}
