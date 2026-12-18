package axon

import (
	"reflect"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestResponsesReasoningOrderAndSignatures(t *testing.T) {
	const body = `{"model":"alias","previous_response_id":"resp_old","text":{"format":{"type":"json_object"}},"input":[
		{"role":"system","content":"system"},
		{"role":"user","content":"start"},
		{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"first"}]},
		{"type":"function_call","name":"lookup","arguments":"{}","call_id":"a"},
		{"type":"reasoning","id":"rs_2","encrypted_content":"gAAAAA_test","summary":[]},
		{"type":"reasoning","id":"rs_3","encrypted_content":"foreign","content":[{"type":"reasoning_text","text":"second"}]},
		{"type":"custom_tool_call","name":"tool","input":"hi","call_id":"b"},
		{"type":"custom_tool_call_output","call_id":"b","output":"result b"},
		{"type":"function_call_output","call_id":"a","output":"result a"},
		{"type":"reasoning","encrypted_content":"foreign-only"},
		{"type":"item_reference","id":"ref"},
		{"type":"reasoning","encrypted_content":"","summary":[{"type":"summary_text","text":"last"}]},
		{"role":"assistant","content":"answer"}
	]}`
	view, err := NewInbound(1).TransformRequest(t.Context(), []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	wire, err := NewOutbound(1).WireRequest(t.Context(), view, "https://example.com/v1", "key")
	if err != nil {
		t.Fatal(err)
	}
	r := gjson.ParseBytes(wire.Body)
	for path, want := range map[string]string{
		"previous_response_id":      "resp_old",
		"instructions":              "system",
		"input.0.role":              "developer",
		"input.#.type":              `["message","message","reasoning","function_call","reasoning","reasoning","custom_tool_call","custom_tool_call_output","function_call_output","item_reference","reasoning","message"]`,
		"input.#.call_id":           `["a","b","b","a"]`,
		"input.7.output":            "result b",
		"input.8.output":            "result a",
		"input.#.id":                `["rs_1","rs_2","rs_3","ref"]`,
		"input.#.encrypted_content": `["gAAAAA_test"]`,
		"input.2.summary.0.text":    "first",
		"input.5.content.0.text":    "second",
		"input.10.summary.0.text":   "last",
	} {
		if got := r.Get(path).String(); got != want {
			t.Errorf("%s = %s, want %s", path, got, want)
		}
	}
	if strings.Contains(r.Raw, "foreign") {
		t.Errorf("forwarded unrecognized signature: %s", r.Raw)
	}
}

func TestResponsesReasoningWithReusedCallID(t *testing.T) {
	view, err := NewInbound(1).TransformRequest(t.Context(), []byte(`{"model":"alias","input":[
		{"type":"function_call","call_id":"a","name":"lookup","arguments":"{}"},
		{"type":"function_call_output","call_id":"a","output":"first"},
		{"type":"reasoning","summary":[{"type":"summary_text","text":"second turn"}]},
		{"type":"function_call","call_id":"a","name":"lookup","arguments":"{}"},
		{"role":"user","content":"interleaved"},
		{"type":"function_call_output","call_id":"a","output":"second"}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	wire, err := NewOutbound(1).WireRequest(t.Context(), view, "https://example.com/v1", "key")
	if err != nil {
		t.Fatal(err)
	}
	input := gjson.GetBytes(wire.Body, "input")
	if input.Get("#.type").Raw != `["function_call","function_call_output","reasoning","function_call","message","function_call_output"]` ||
		input.Get("#.output").Raw != `["first","second"]` {
		t.Fatalf("reused call ID lost or reordered a result: %s", input.Raw)
	}
}

func TestResponsesReasoningIsolatedFromChat(t *testing.T) {
	view, err := NewInbound(1).TransformRequest(t.Context(), []byte(`{"model":"alias","input":[
		{"role":"user","content":"hello"},
		{"type":"reasoning","id":"rs_1","content":[{"type":"reasoning_text","text":"responses only"}]},
		{"type":"function_call","call_id":"a","name":"lookup","arguments":"{}"},
		{"type":"function_call_output","call_id":"a","output":"ok"}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	original := view.ProviderExtensions.OpenAIResponses.Request
	for _, kind := range []int{1, 0, 1} {
		wire, err := NewOutbound(kind).WireRequest(t.Context(), view, "https://example.com/v1", "key")
		if err != nil {
			t.Fatal(err)
		}
		if kind == 0 {
			if gjson.GetBytes(wire.Body, "messages.1.tool_calls.0.id").String() != "a" ||
				gjson.GetBytes(wire.Body, "messages.2.tool_call_id").String() != "a" || strings.Contains(string(wire.Body), "responses only") {
				t.Fatalf("unexpected Chat conversion: %s", wire.Body)
			}
		} else if gjson.GetBytes(wire.Body, "input.1.content.0.text").String() != "responses only" {
			t.Errorf("missing plaintext: %s", wire.Body)
		}
		if !reflect.DeepEqual(original.OmittedInputItemIndices, []int{1}) || len(original.RawInputItems) != 0 {
			t.Fatal("attempt modified shared extensions")
		}
	}
}
