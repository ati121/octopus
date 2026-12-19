package relay

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bestruirui/octopus/internal/transformer/inbound"
	"github.com/gin-gonic/gin"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/tidwall/gjson"
)

func readResponsesStream(t *testing.T, body io.ReadCloser, observe func(gjson.Result)) gjson.Result {
	t.Helper()
	stream := httpclient.NewDefaultSSEDecoder(t.Context(), body)
	defer stream.Close()
	var terminal gjson.Result
	for stream.Next() {
		event := gjson.ParseBytes(stream.Current().Data)
		if terminal.Exists() {
			t.Fatalf("event after response.completed: %s", event.Raw)
		}
		if event.Get("type").String() == "response.completed" {
			terminal = event.Get("response")
		}
		observe(event)
	}
	if stream.Err() != nil || !terminal.Exists() {
		t.Fatalf("incomplete Responses stream: %v", stream.Err())
	}
	return terminal
}

// Neither the next delta nor output_item.done can reach the relay until the
// HTTP client has read the previous delta from a complete SSE event.
func TestHandlerStreamsResponsesReasoningBeforeToolAndText(t *testing.T) {
	resetResponsesReplayStore()
	t.Cleanup(resetResponsesReplayStore)
	ack := make(chan string, 3)
	var turns atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != http.MethodPost || r.URL.Path != "/v1/responses" || !gjson.GetBytes(body, "stream").Bool() {
			t.Errorf("unexpected upstream request: %s %s %s (%v)", r.Method, r.URL.Path, body, err)
			return
		}
		turn := turns.Add(1)
		if turn == 2 {
			wire := gjson.ParseBytes(body)
			if wire.Get("previous_response_id").Exists() || wire.Get("input.#.type").Raw != `["message","reasoning","function_call","function_call_output"]` ||
				wire.Get("input.1.id").String() != "rs_1" || wire.Get("input.1.summary.#.text").Raw != `["abc"]` || wire.Get("input.#.call_id").Raw != `["call_1","call_1"]` {
				t.Errorf("unexpected replay: %s", body)
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(format string, args ...any) {
			fmt.Fprintf(w, "data: "+format+"\n\n", args...)
			w.(http.Flusher).Flush()
		}
		send(`{"type":"response.created","response":{"id":"resp_%d","object":"response","status":"in_progress","output":[]}}`, turn)
		send(`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_%d","summary":[]}}`, turn)
		for _, delta := range []string{"a", "b", "c"} {
			send(`{"type":"response.reasoning_summary_text.delta","item_id":"rs_%d","output_index":0,"summary_index":0,"delta":%q}`, turn, delta)
			select {
			case got := <-ack:
				if got != delta {
					t.Errorf("turn %d: received %q, expected %q", turn, got, delta)
				}
			case <-r.Context().Done():
				return
			case <-time.After(3 * time.Second):
				t.Errorf("turn %d: reasoning %q buffered while upstream paused before item.done", turn, delta)
				return
			}
		}
		reason := fmt.Sprintf(`{"type":"reasoning","id":"rs_%d","summary":[{"type":"summary_text","text":"abc"}]}`, turn)
		send(`{"type":"response.output_item.done","output_index":0,"item":%s}`, reason)
		var output string
		if turn == 1 {
			send(`{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"lookup","arguments":""}}`)
			send(`{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":1,"delta":"{}"}`)
			output = `{"id":"fc_1","type":"function_call","call_id":"call_1","name":"lookup","arguments":"{}"}`
		} else {
			send(`{"type":"response.output_item.added","output_index":1,"item":{"id":"msg_1","type":"message","role":"assistant","content":[]}}`)
			send(`{"type":"response.output_text.delta","item_id":"msg_1","output_index":1,"content_index":0,"delta":"ok"}`)
			output = `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}`
		}
		send(`{"type":"response.output_item.done","output_index":1,"item":%s}`, output)
		send(`{"type":"response.completed","response":{"id":"resp_%d","object":"response","status":"completed","output":[%s,%s],"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}`, turn, reason, output)
	}))
	defer upstream.Close()
	setupResponsesReasoningRoute(t, upstream.URL)
	router := gin.New()
	router.POST("/v1/responses", func(c *gin.Context) {
		c.Set("api_key_id", 7)
		Handler(inbound.InboundTypeOpenAIResponse, c)
	})
	relay := httptest.NewServer(router)
	defer relay.Close()
	client := relay.Client()
	client.Timeout = 10 * time.Second
	for i, tc := range []struct{ body, outputType, path, value string }{
		{`{"model":"alias","stream":true,"input":[{"type":"message","role":"user","content":"hello"}]}`, "function_call", "arguments", "{}"},
		{`{"model":"alias","stream":true,"previous_response_id":"resp_1","input":[{"type":"function_call_output","call_id":"call_1","output":"ok"}]}`, "message", "content.0.text", "ok"},
	} {
		res, err := client.Post(relay.URL+"/v1/responses", "application/json", strings.NewReader(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != http.StatusOK {
			res.Body.Close()
			t.Fatalf("turn %d: %s", i+1, res.Status)
		}
		id := fmt.Sprintf("rs_%d", i+1)
		var deltas []string
		done := 0
		terminal := readResponsesStream(t, res.Body, func(event gjson.Result) {
			switch event.Get("type").String() {
			case "response.reasoning_summary_text.delta":
				delta := event.Get("delta").String()
				deltas = append(deltas, delta)
				if event.Get("item_id").String() != id || done != 0 || len(deltas) > 3 {
					t.Errorf("unexpected delta: %s", event.Raw)
				} else {
					ack <- delta
				}
			case "response.output_item.done":
				if event.Get("item.type").String() == "reasoning" {
					done++
					if event.Get("item.id").String() != id || event.Get("item.summary.#.text").Raw != `["abc"]` {
						t.Errorf("unexpected reasoning item: %s", event.Raw)
					}
				}
			}
		})
		if !slices.Equal(deltas, []string{"a", "b", "c"}) || done != 1 {
			t.Fatalf("turn %d: deltas=%v done=%d", i+1, deltas, done)
		}
		if terminal.Get("output.#").Int() != 2 || terminal.Get("output.0.id").String() != id || terminal.Get("output.0.summary.#.text").Raw != `["abc"]` ||
			terminal.Get("output.1.type").String() != tc.outputType || terminal.Get("output.1."+tc.path).String() != tc.value || terminal.Get("usage.output_tokens").Int() != 5 {
			t.Fatalf("turn %d: unexpected terminal response: %s", i+1, terminal.Raw)
		}
		t.Logf("turn %d: individually acknowledged %v before item.done and %s", i+1, deltas, tc.outputType)
	}
	if turns.Load() != 2 {
		t.Fatalf("unexpected upstream attempts: %d", turns.Load())
	}
}

func TestResponsesStreamInterleavedReasoningSignatures(t *testing.T) {
	const raw = `data: {"type":"response.created","response":{"id":"resp_signed","status":"in_progress","output":[]}}

data: {"type":"response.output_item.added","output_index":0,"item":{"id":"rs_a","type":"reasoning","encrypted_content":"gAAAAA_provisional"}}

data: {"type":"response.reasoning_summary_text.delta","item_id":"rs_a","output_index":0,"delta":"one"}

data: {"type":"response.output_item.added","output_index":1,"item":{"id":"rs_b","type":"reasoning"}}

data: {"type":"response.reasoning_text.delta","item_id":"rs_b","output_index":1,"delta":"two"}

data: {"type":"response.reasoning_summary_text.delta","item_id":"rs_a","output_index":0,"delta":" more"}

data: {"type":"response.output_item.done","output_index":1,"item":{"id":"rs_b","type":"reasoning","encrypted_content":"gAAAAA_second"}}

data: {"type":"response.output_item.done","output_index":0,"item":{"id":"rs_a","type":"reasoning","encrypted_content":"gAAAAA_first"}}

data: {"type":"response.completed","response":{"id":"resp_signed","status":"completed","output":[]}}

`
	writer := &notifyStreamWriter{header: http.Header{}}
	ra, req := newOpenAIResponsesPassthroughAttempt(writer)
	err := ra.pipelineResponse(t.Context(), &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(raw)),
	})
	if err != nil {
		t.Fatal(err)
	}
	var deltas, done []string
	terminal := readResponsesStream(t, io.NopCloser(&writer.buf), func(event gjson.Result) {
		switch event.Get("type").String() {
		case "response.reasoning_summary_text.delta":
			deltas = append(deltas, event.Get("item_id").String()+":"+event.Get("delta").String())
		case "response.output_item.done":
			done = append(done, event.Get("item.id").String()+":"+event.Get("item.encrypted_content").String())
		}
	})
	if !slices.Equal(deltas, []string{"rs_a:one", "rs_b:two", "rs_a: more"}) || !slices.Equal(done, []string{"rs_b:gAAAAA_second", "rs_a:gAAAAA_first"}) {
		t.Fatalf("unexpected delta order or signatures: deltas=%v done=%v", deltas, done)
	}
	output := terminal.Get("output")
	if output.Get("#.id").Raw != `["rs_a","rs_b"]` || output.Get("#.summary.0.text").Raw != `["one more","two"]` ||
		output.Get("#.encrypted_content").Raw != `["gAAAAA_first","gAAAAA_second"]` {
		t.Fatalf("incorrect terminal items: %s", output.Raw)
	}
	saved, err := req.inAdapter.GetInternalResponse(t.Context())
	if err != nil || saved == nil {
		t.Fatalf("missing replay response: %v", err)
	}
	replay := gjson.ParseBytes(saved.RawResponsesOutputItems)
	if replay.Get("#.id").Raw != output.Get("#.id").Raw || replay.Get("#.encrypted_content").Raw != output.Get("#.encrypted_content").Raw ||
		replay.Get("0.summary.0.text").String() != "one more" || replay.Get("1.content.0.text").String() != "two" {
		t.Fatalf("incorrect replay items: %s", replay.Raw)
	}
}
