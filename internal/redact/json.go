package redact

import (
	"bytes"
	"encoding/json"
	"strings"
)

// keptKeys are protocol metadata and sealed/encoded keys whose values must not
// be masked on outbound requests.
var keptKeys = map[string]bool{
	"signature":            true,
	"encrypted_content":    true,
	"data":                 true,
	"thoughtSignature":     true,
	"thought_signature":    true,
	"reasoning_opaque":     true,
	"model":                true,
	"id":                   true,
	"tool_use_id":          true,
	"call_id":              true,
	"item_id":              true,
	"type":                 true,
	"role":                 true,
	"name":                 true,
	"namespace":            true,
	"server_label":         true,
	"server_name":          true,
	"previous_response_id": true,
	"prompt_cache_key":     true,
	"media_type":           true,
	"mime_type":            true,
	"mimeType":             true,
	"url":                  true,
	"image_url":            true,
	"file_id":              true,
	"reasoning_effort":     true,
	"effort":               true,
	"stop_reason":          true,
	"finish_reason":        true,
	"status":               true,
	"object":               true,
	"event":                true,
}

var defSectionKeys = map[string]bool{
	"tools":             true,
	"tool_choice":       true,
	"functions":         true,
	"toolConfig":        true,
	"tool_config":       true,
	"response_format":   true,
	"text":              true,
	"reasoning":         true,
	"include":           true,
	"output_format":     true,
	"output_config":     true,
	"generationConfig":  true,
	"generation_config": true,
	"stream_options":    true,
	"client_metadata":   true,
}

var sealedKeys = map[string]bool{
	"signature":         true,
	"encrypted_content": true,
	"thoughtSignature":  true,
	"thought_signature": true,
	"reasoning_opaque":  true,
}

func isIDKey(key string) bool {
	return key == "id" || key == "ids" ||
		strings.HasSuffix(key, "_id") || strings.HasSuffix(key, "_ids") ||
		strings.HasSuffix(key, "Id") || strings.HasSuffix(key, "Ids")
}

func isBase64DataURL(s string) bool {
	if !strings.HasPrefix(s, "data:") {
		return false
	}
	comma := strings.IndexByte(s, ',')
	if comma < 0 {
		return false
	}
	if !strings.HasSuffix(s[5:comma], ";base64") {
		return false
	}
	for i := comma + 1; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '+' || c == '/' || c == '=' || c == '-' || c == '_') {
			return false
		}
	}
	return comma+1 < len(s)
}

func isJSONStringField(key string) bool {
	return key == "arguments" || key == "partial_json"
}

type jsonStringEdit struct {
	start       int // index of opening '"'
	end         int // exclusive index after closing '"'
	replacement []byte
}

// MaskJSON masks sensitive string values inside a JSON request payload while
// preserving protocol metadata, sealed thinking signatures, tool definitions
// (except description), and base64 data URLs.
func MaskJSON(vault *Vault, body []byte, opts Options) ([]byte, []Hit, error) {
	if len(body) == 0 || !opts.Active() {
		return body, nil, nil
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') || !json.Valid(trimmed) {
		return nil, nil, ErrRedactionFailed
	}

	var (
		edits    []jsonStringEdit
		allHits  []Hit
		blockErr *BlockedError
	)

	ok := walkJSONStrings(body, func(start, end int, key string, ctx jsonWalkCtx) {
		rawLit := body[start:end]
		// Fast check for short strings that can't match anything.
		if len(rawLit) <= 2 {
			return
		}
		var val string
		if err := json.Unmarshal(rawLit, &val); err != nil {
			return
		}
		if val == "" || isBase64DataURL(val) {
			return
		}

		if !opts.forLog && (ctx.inSigned || shouldSkipKey(key, ctx)) {
			return
		}

		// Tool call arguments encoded as a JSON string (e.g. OpenAI Chat/Responses):
		// mask inner JSON string values first so inner structure/escaping stays valid.
		if isJSONStringField(key) {
			innerTrim := bytes.TrimSpace([]byte(val))
			if len(innerTrim) > 0 && (innerTrim[0] == '{' || innerTrim[0] == '[') {
				innerMasked, hits, err := maskInnerArgsJSON(vault, []byte(val), opts)
				if len(hits) > 0 {
					allHits = append(allHits, hits...)
				}
				if be, ok := IsBlocked(err); ok && blockErr == nil {
					blockErr = be
				}
				if !bytes.Equal(innerMasked, []byte(val)) {
					if encoded, err := encodeJSONString(string(innerMasked)); err == nil {
						edits = append(edits, jsonStringEdit{start: start, end: end, replacement: encoded})
					}
				}
				return
			}
		}

		masked, hits, err := maskString(vault, key, val, opts)
		if len(hits) > 0 {
			allHits = append(allHits, hits...)
		}
		if be, ok := IsBlocked(err); ok && blockErr == nil {
			blockErr = be
		}
		if masked != val {
			if encoded, err := encodeJSONString(masked); err == nil {
				edits = append(edits, jsonStringEdit{start: start, end: end, replacement: encoded})
			}
		}
	})
	if !ok {
		return nil, nil, ErrRedactionFailed
	}

	out := body
	if len(edits) > 0 {
		out = applyJSONEdits(body, edits)
	}
	aggregated := AggregateHits(allHits)
	if blockErr != nil {
		return out, aggregated, blockErr
	}
	return out, aggregated, nil
}

func maskInnerArgsJSON(vault *Vault, inner []byte, opts Options) ([]byte, []Hit, error) {
	var (
		edits    []jsonStringEdit
		allHits  []Hit
		blockErr *BlockedError
	)
	ok := walkJSONStrings(inner, func(start, end int, key string, _ jsonWalkCtx) {
		var val string
		if err := json.Unmarshal(inner[start:end], &val); err != nil || val == "" || isBase64DataURL(val) {
			return
		}
		masked, hits, err := maskString(vault, key, val, opts)
		if len(hits) > 0 {
			allHits = append(allHits, hits...)
		}
		if be, ok := IsBlocked(err); ok && blockErr == nil {
			blockErr = be
		}
		if masked != val {
			if encoded, err := encodeJSONString(masked); err == nil {
				edits = append(edits, jsonStringEdit{start: start, end: end, replacement: encoded})
			}
		}
	})
	if !ok {
		// Fallback to plain text masking when inner arguments are not valid JSON.
		masked, hits, err := MaskText(vault, string(inner), opts)
		return []byte(masked), hits, err
	}
	out := inner
	if len(edits) > 0 {
		out = applyJSONEdits(inner, edits)
	}
	if blockErr != nil {
		return out, allHits, blockErr
	}
	return out, allHits, nil
}

// A JSON encoder can escape either opening brace as \u007b or \u007B.
func mayContainPlaceholder(raw []byte) bool {
	return bytes.Contains(raw, []byte("{{")) || bytes.Contains(raw, []byte(`\u007`))
}

// RestoreJSON replaces placeholders inside JSON string values with their real
// values from vault, preserving valid JSON escaping and skipping sealed fields.
func RestoreJSON(vault *Vault, body []byte) ([]byte, map[string]int, int) {
	if !vault.HasEntries() || !mayContainPlaceholder(body) {
		return body, nil, 0
	}
	var (
		edits      []jsonStringEdit
		totalPut   map[string]int
		unresolved int
	)
	ok := walkJSONStrings(body, func(start, end int, key string, ctx jsonWalkCtx) {
		if ctx.inSigned || (!ctx.inArgs && sealedKeys[key]) {
			return
		}
		rawLit := body[start:end]
		if !mayContainPlaceholder(rawLit) {
			return
		}
		var val string
		if err := json.Unmarshal(rawLit, &val); err != nil || !strings.Contains(val, "{{") {
			return
		}
		if isBase64DataURL(val) {
			return
		}
		innerJSON := isJSONStringField(key)
		restored, put, miss := RestoreText(vault, val, innerJSON)
		unresolved += miss
		if len(put) > 0 {
			if totalPut == nil {
				totalPut = make(map[string]int, len(put))
			}
			for k, c := range put {
				totalPut[k] += c
			}
		}
		if restored != val {
			if encoded, err := encodeJSONString(restored); err == nil {
				edits = append(edits, jsonStringEdit{start: start, end: end, replacement: encoded})
			}
		}
	})
	if !ok {
		return body, nil, 0
	}
	if len(edits) == 0 {
		return body, totalPut, unresolved
	}
	return applyJSONEdits(body, edits), totalPut, unresolved
}

func shouldSkipKey(key string, ctx jsonWalkCtx) bool {
	if ctx.inArgs {
		// Tool arguments belong to the user/tool schema, not the vendor envelope.
		return false
	}
	if ctx.inDefs {
		return key != "description"
	}
	return keptKeys[key] || isIDKey(key)
}

func encodeJSONString(s string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func applyJSONEdits(body []byte, edits []jsonStringEdit) []byte {
	out := make([]byte, 0, len(body)+len(edits)*16)
	pos := 0
	for _, e := range edits {
		out = append(out, body[pos:e.start]...)
		out = append(out, e.replacement...)
		pos = e.end
	}
	out = append(out, body[pos:]...)
	return out
}

// AggregateHits merges hits sharing the same (Kind, Action, Placeholder, Len).
func AggregateHits(hits []Hit) []Hit {
	if len(hits) <= 1 {
		return hits
	}
	type key struct {
		kind, action, placeholder string
		length                    int
	}
	idx := make(map[key]int, len(hits))
	out := make([]Hit, 0, len(hits))
	for _, h := range hits {
		k := key{h.Kind, h.Action, h.Placeholder, h.Len}
		if pos, ok := idx[k]; ok {
			out[pos].Count += max(1, h.Count)
			continue
		}
		if h.Count <= 0 {
			h.Count = 1
		}
		idx[k] = len(out)
		out = append(out, h)
	}
	return out
}

type jsonWalkCtx struct {
	inSigned           bool
	inArgs             bool
	inDefs             bool
	arrayKey           string
	choice, tool, part int
}

type jsonWalker struct {
	in []byte
	fn func(start, end int, key string, ctx jsonWalkCtx)
}

func walkJSONStrings(body []byte, fn func(start, end int, key string, ctx jsonWalkCtx)) bool {
	w := &jsonWalker{in: body, fn: fn}
	pos := w.ws(0)
	end, ok := w.walkValue(pos, "", jsonWalkCtx{}, 0)
	if !ok {
		return false
	}
	return w.ws(end) == len(body)
}

func (w *jsonWalker) ws(i int) int {
	for i < len(w.in) {
		switch w.in[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

func (w *jsonWalker) scanString(i int) (int, bool) {
	if i >= len(w.in) || w.in[i] != '"' {
		return 0, false
	}
	i++
	for i < len(w.in) {
		c := w.in[i]
		if c == '"' {
			return i + 1, true
		}
		if c == '\\' {
			i += 2
			continue
		}
		if c < 0x20 {
			return 0, false
		}
		i++
	}
	return 0, false
}

func (w *jsonWalker) walkValue(i int, key string, ctx jsonWalkCtx, depth int) (int, bool) {
	if i >= len(w.in) || depth > 256 {
		return 0, false
	}
	switch w.in[i] {
	case '"':
		end, ok := w.scanString(i)
		if !ok {
			return 0, false
		}
		w.fn(i, end, key, ctx)
		return end, true
	case '{':
		return w.walkObject(i, key, ctx, depth)
	case '[':
		return w.walkArray(i, key, ctx, depth)
	case 't':
		if bytes.HasPrefix(w.in[i:], []byte("true")) {
			return i + 4, true
		}
		return 0, false
	case 'f':
		if bytes.HasPrefix(w.in[i:], []byte("false")) {
			return i + 5, true
		}
		return 0, false
	case 'n':
		if bytes.HasPrefix(w.in[i:], []byte("null")) {
			return i + 4, true
		}
		return 0, false
	default:
		return w.scanNumber(i)
	}
}

func (w *jsonWalker) scanNumber(i int) (int, bool) {
	start := i
	if i < len(w.in) && w.in[i] == '-' {
		i++
	}
	if i >= len(w.in) || w.in[i] < '0' || w.in[i] > '9' {
		return 0, false
	}
	for i < len(w.in) {
		c := w.in[i]
		if (c >= '0' && c <= '9') || c == '.' || c == 'e' || c == 'E' || c == '+' || c == '-' {
			i++
		} else {
			break
		}
	}
	return i, i > start
}

type objField struct {
	key  string
	vPos int
}

func (w *jsonWalker) walkObject(i int, parentKey string, ctx jsonWalkCtx, depth int) (int, bool) {
	i = w.ws(i + 1)
	if i >= len(w.in) {
		return 0, false
	}
	if w.in[i] == '}' {
		return i + 1, true
	}

	// Pre-scan immediate keys of this object so we know whether this object is
	// signed (contains signature/thoughtSignature/encrypted_content) or a tool_use
	// block (type ends with "tool_use" / "_call" so its "input" is args).
	hasSignature, thinking := false, false
	isToolUse := false
	var fields []objField

	cur := i
	for {
		kEnd, ok := w.scanString(cur)
		if !ok {
			return 0, false
		}
		var k string
		if err := json.Unmarshal(w.in[cur:kEnd], &k); err != nil {
			return 0, false
		}
		colon := w.ws(kEnd)
		if colon >= len(w.in) || w.in[colon] != ':' {
			return 0, false
		}
		vStart := w.ws(colon + 1)
		if k == "index" && ctx.arrayKey != "" {
			if end, ok := w.scanNumber(vStart); ok {
				var index int
				if json.Unmarshal(w.in[vStart:end], &index) == nil {
					ctx.setArrayIndex(ctx.arrayKey, index)
				}
			}
		}
		if !ctx.inArgs && sealedKeys[k] && vStart < len(w.in) && w.in[vStart] == '"' {
			if sEnd, ok := w.scanString(vStart); ok && sEnd-vStart > 2 {
				hasSignature = true
			}
		}
		if k == "thought" && bytes.HasPrefix(w.in[vStart:], []byte("true")) {
			thinking = true
		}
		if k == "type" && vStart < len(w.in) && w.in[vStart] == '"' {
			if sEnd, ok := w.scanString(vStart); ok {
				var t string
				if json.Unmarshal(w.in[vStart:sEnd], &t) == nil {
					if t == "thinking" || t == "redacted_thinking" {
						thinking = true
					}
					if strings.HasSuffix(t, "tool_use") || strings.HasSuffix(t, "_call") {
						isToolUse = true
					}
				}
			}
		}
		fields = append(fields, objField{key: k, vPos: vStart})

		vEnd, ok := w.skipValue(vStart, depth+1)
		if !ok {
			return 0, false
		}
		next := w.ws(vEnd)
		if next >= len(w.in) {
			return 0, false
		}
		if w.in[next] == '}' {
			i = next + 1
			break
		}
		if w.in[next] != ',' {
			return 0, false
		}
		cur = w.ws(next + 1)
	}

	// Now walk each field value in original source order with resolved context.
	objCtx := ctx
	objCtx.arrayKey = ""
	// Only signed thinking is immutable. A sibling signature must never exempt ordinary messages.
	objCtx.inSigned = ctx.inSigned || (hasSignature && thinking)
	for _, f := range fields {
		childCtx := objCtx
		if !childCtx.inArgs {
			if depth == 0 && defSectionKeys[f.key] {
				childCtx.inDefs = true
			}
			// Only Gemini tool payloads use user-defined fields under response/args.
			// A Responses event's response still contains protocol and signed fields.
			if !childCtx.inDefs && !childCtx.inSigned {
				childCtx.inArgs = f.key == "arguments" || (isToolUse && f.key == "input") ||
					(f.key == "args" && (parentKey == "functionCall" || parentKey == "function_call")) ||
					(f.key == "response" && (parentKey == "functionResponse" || parentKey == "function_response"))
			}
		}
		if _, ok := w.walkValue(f.vPos, f.key, childCtx, depth+1); !ok {
			return 0, false
		}
	}
	return i, true
}

// Streaming arrays may arrive sparsely or out of order. Use an explicit
// index when present, otherwise fall back to the item's position.
func (ctx *jsonWalkCtx) setArrayIndex(key string, index int) {
	switch key {
	case "choices", "candidates":
		ctx.choice = index
	case "tool_calls":
		ctx.tool = index
	case "parts", "content":
		ctx.part = index
	default:
		return
	}
	ctx.arrayKey = key
}

func (w *jsonWalker) walkArray(i int, key string, ctx jsonWalkCtx, depth int) (int, bool) {
	i = w.ws(i + 1)
	if i >= len(w.in) {
		return 0, false
	}
	if w.in[i] == ']' {
		return i + 1, true
	}
	for pos := 0; ; pos++ {
		ctx.setArrayIndex(key, pos)
		end, ok := w.walkValue(i, key, ctx, depth+1)
		if !ok {
			return 0, false
		}
		i = w.ws(end)
		if i >= len(w.in) {
			return 0, false
		}
		if w.in[i] == ']' {
			return i + 1, true
		}
		if w.in[i] != ',' {
			return 0, false
		}
		i = w.ws(i + 1)
	}
}

func (w *jsonWalker) skipValue(i int, depth int) (int, bool) {
	if i >= len(w.in) || depth > 256 {
		return 0, false
	}
	switch w.in[i] {
	case '"':
		return w.scanString(i)
	case '{':
		i = w.ws(i + 1)
		if i < len(w.in) && w.in[i] == '}' {
			return i + 1, true
		}
		for {
			kEnd, ok := w.scanString(i)
			if !ok {
				return 0, false
			}
			i = w.ws(kEnd)
			if i >= len(w.in) || w.in[i] != ':' {
				return 0, false
			}
			vEnd, ok := w.skipValue(w.ws(i+1), depth+1)
			if !ok {
				return 0, false
			}
			i = w.ws(vEnd)
			if i >= len(w.in) {
				return 0, false
			}
			if w.in[i] == '}' {
				return i + 1, true
			}
			if w.in[i] != ',' {
				return 0, false
			}
			i = w.ws(i + 1)
		}
	case '[':
		i = w.ws(i + 1)
		if i < len(w.in) && w.in[i] == ']' {
			return i + 1, true
		}
		for {
			vEnd, ok := w.skipValue(i, depth+1)
			if !ok {
				return 0, false
			}
			i = w.ws(vEnd)
			if i >= len(w.in) {
				return 0, false
			}
			if w.in[i] == ']' {
				return i + 1, true
			}
			if w.in[i] != ',' {
				return 0, false
			}
			i = w.ws(i + 1)
		}
	case 't':
		if bytes.HasPrefix(w.in[i:], []byte("true")) {
			return i + 4, true
		}
		return 0, false
	case 'f':
		if bytes.HasPrefix(w.in[i:], []byte("false")) {
			return i + 5, true
		}
		return 0, false
	case 'n':
		if bytes.HasPrefix(w.in[i:], []byte("null")) {
			return i + 4, true
		}
		return 0, false
	default:
		return w.scanNumber(i)
	}
}
