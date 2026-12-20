package redact

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/tidwall/gjson"
)

type streamSlot struct {
	event, item, index, output, content, key string
	choice, tool, part                       int
}

type heldStreamEvent struct {
	event *httpclient.StreamEvent
	edits []jsonStringEdit
	open  int
}

type streamTail struct {
	frame *heldStreamEvent
	edit  int
	text  string
	cut   []byte
}

// StreamRestorer belongs to one ordered SSE or WebSocket stream. A partial
// placeholder stays in its original event until the same slot continues.
// Buffering a bounded queue preserves event order across interleaved slots.
type StreamRestorer struct {
	vault                *Vault
	pending              []*heldStreamEvent
	queuedBytes          int
	tails                map[streamSlot]streamTail
	restored, unresolved int
}

func NewStreamRestorer(vault *Vault) *StreamRestorer {
	return &StreamRestorer{vault: vault, tails: make(map[streamSlot]streamTail)}
}

func (r *StreamRestorer) Stats() (int, int) { return r.restored, r.unresolved }

// Finish leaves literal braces and incomplete placeholders intact.
func (r *StreamRestorer) Finish() []*httpclient.StreamEvent {
	clear(r.tails)
	return r.flush(true)
}

func (r *StreamRestorer) flush(all bool) []*httpclient.StreamEvent {
	var out []*httpclient.StreamEvent
	for len(r.pending) > 0 {
		f := r.pending[0]
		if !all && f.open > 0 {
			break
		}
		r.pending[0] = nil
		r.pending = r.pending[1:]
		r.queuedBytes -= len(f.event.Data)
		ev := f.event
		if len(f.edits) > 0 {
			cp := *ev
			cp.Data = applyJSONEdits(ev.Data, f.edits)
			ev = &cp
		}
		out = append(out, ev)
	}
	return out
}

var deltaTextKeys = map[string]bool{
	"content": true, "delta": true, "text": true, "thinking": true,
	"reasoning_content": true, "reasoning": true, "refusal": true,
	"arguments": true, "partial_json": true,
}

func (r *StreamRestorer) ProcessEvent(ev *httpclient.StreamEvent) []*httpclient.StreamEvent {
	if ev == nil {
		return nil
	}
	data := ev.Data
	trimmed := bytes.TrimSpace(data)
	if !r.vault.HasEntries() || len(trimmed) == 0 || trimmed[0] != '{' {
		return append(r.Finish(), ev)
	}
	if len(r.tails) == 0 && !bytes.Contains(trimmed[1:], []byte("{")) && !bytes.Contains(data, []byte(`\u007`)) {
		return []*httpclient.StreamEvent{ev}
	}
	root := gjson.ParseBytes(data)
	kind := root.Get("type").String()
	isDelta := strings.HasSuffix(kind, ".delta") || kind == "content_block_delta" || root.Get("choices.0.delta").Exists() || root.Get("candidates").Exists()
	slot := streamSlot{event: kind, item: root.Get("item_id").String(), index: root.Get("index").Raw,
		output: root.Get("output_index").Raw, content: root.Get("content_index").Raw}
	f := &heldStreamEvent{event: ev}
	ok := walkJSONStrings(data, func(start, end int, key string, ctx jsonWalkCtx) {
		if ctx.inSigned || (!ctx.inArgs && sealedKeys[key]) || (key == "thinking" && kind == "content_block_delta") {
			return
		}
		var val string
		if json.Unmarshal(data[start:end], &val) != nil || isBase64DataURL(val) {
			return
		}
		combined := val
		delta := isDelta && deltaTextKeys[key]
		if delta {
			slot.key, slot.choice, slot.tool, slot.part = key, ctx.choice, ctx.tool, ctx.part
			if prev, ok := r.tails[slot]; ok {
				prev.frame.edits[prev.edit].replacement = prev.cut
				prev.frame.open--
				combined = prev.text + val
				delete(r.tails, slot)
			}
		}
		inner := isJSONStringField(key) || (key == "delta" && strings.HasSuffix(kind, "arguments.delta"))
		restored, put, miss := RestoreText(r.vault, combined, inner)
		r.unresolved += miss
		for _, n := range put {
			r.restored += n
		}
		hold := false
		if delta {
			if at := partialPlaceholderTail(combined); at < len(combined) {
				tail := combined[at:]
				cut, _ := encodeJSONString(strings.TrimSuffix(restored, tail))
				r.tails[slot] = streamTail{frame: f, edit: len(f.edits), text: tail, cut: cut}
				f.open++
				hold = true
			}
		}
		if hold || restored != val {
			enc, _ := encodeJSONString(restored)
			f.edits = append(f.edits, jsonStringEdit{start: start, end: end, replacement: enc})
		}
	})
	r.pending = append(r.pending, f)
	r.queuedBytes += len(data)
	if !ok || len(r.pending) >= 32 || r.queuedBytes > 256<<10 || kind == "response.completed" || kind == "message_stop" || kind == "response.failed" {
		return r.Finish()
	}
	return r.flush(false)
}
