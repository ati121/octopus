package axon

import (
	"encoding/base64"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/looplj/axonhub/llm/transformer/shared"
	"github.com/tidwall/gjson"
)

var (
	testMuseSealedContent  = "Q-PaDgETxCvUYGtVjm_" + strings.Repeat("AbCdEf0123456789-_", 4)
	testAnthropicSignature = base64.StdEncoding.EncodeToString([]byte("\x12\xad\x02\x0a\x89\x01claude-sonnet-5 thinking"))
	testGeminiSignature    = base64.StdEncoding.EncodeToString([]byte{0x0a, 0x04, 't', 'e', 's', 't'})
)

func TestResponsesReasoningOrderAndSignatures(t *testing.T) {
	if shared.GuessSignatureProvider(testMuseSealedContent).Provider != shared.ProviderUnknown ||
		shared.GuessSignatureProvider(testAnthropicSignature).Provider != shared.ProviderAnthropic ||
		shared.GuessSignatureProvider(testGeminiSignature).Provider != shared.ProviderGemini {
		t.Fatal("test signature fixtures no longer match AxonHub provider heuristics")
	}

	body := `{"model":"alias","previous_response_id":"resp_old","text":{"format":{"type":"json_object"}},"input":[
		{"role":"system","content":"system"},
		{"role":"user","content":"start"},
		{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"first"}]},
		{"type":"function_call","name":"lookup","arguments":"{}","call_id":"a"},
		{"type":"reasoning","id":"rs_2","encrypted_content":"gAAAAA_test","summary":[]},
		{"type":"reasoning","id":"rs_muse_1","encrypted_content":"` + testMuseSealedContent + `","summary":[]},
		{"type":"reasoning","id":"rs_3","encrypted_content":"` + testAnthropicSignature + `","content":[{"type":"reasoning_text","text":"second"}]},
		{"type":"custom_tool_call","name":"tool","input":"hi","call_id":"b"},
		{"type":"custom_tool_call_output","call_id":"b","output":"result b"},
		{"type":"function_call_output","call_id":"a","output":"result a"},
		{"type":"reasoning","encrypted_content":"` + testGeminiSignature + `","summary":[]},
		{"type":"item_reference","id":"ref"},
		{"type":"reasoning","encrypted_content":"","summary":[{"type":"summary_text","text":"last"}]},
		{"type":"reasoning","encrypted_content":"   ","summary":[]},
		{"type":"reasoning","id":"rs_muse_2","encrypted_content":"` + testMuseSealedContent + `","summary":[{"type":"summary_text","text":"plan"},{"type":"summary_text","text":" step"}]},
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
		"input.#.type":              `["message","message","reasoning","function_call","reasoning","reasoning","reasoning","custom_tool_call","custom_tool_call_output","function_call_output","item_reference","reasoning","reasoning","message"]`,
		"input.#.call_id":           `["a","b","b","a"]`,
		"input.8.output":            "result b",
		"input.9.output":            "result a",
		"input.#.id":                `["rs_1","rs_2","rs_muse_1","rs_3","ref","rs_muse_2"]`,
		"input.#.encrypted_content": `["gAAAAA_test","` + testMuseSealedContent + `","` + testMuseSealedContent + `"]`,
		"input.2.summary.0.text":    "first",
		"input.5.summary":           `[]`,
		"input.6.content.0.text":    "second",
		"input.11.summary.0.text":   "last",
		"input.12.summary.#.text":   `["plan"," step"]`,
	} {
		if got := r.Get(path).String(); got != want {
			t.Errorf("%s = %s, want %s", path, got, want)
		}
	}
	if strings.Contains(r.Raw, testAnthropicSignature) || strings.Contains(r.Raw, testGeminiSignature) {
		t.Errorf("forwarded cross-provider signature: %s", r.Raw)
	}
	if r.Get("input.6.encrypted_content").Exists() || r.Get("input.11.encrypted_content").Exists() {
		t.Errorf("expected stripped encrypted_content on plaintext fallbacks: %s", r.Raw)
	}
}

func TestResponsesReasoningPreservesThirdPartyEncryptedOnly(t *testing.T) {
	// No plaintext reasoning exists anywhere in this request; hasUnsignedReasoning
	// must still trigger and preserve the opaque non-OpenAI item verbatim.
	const asst = `{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"checking now"}]}`
	reasoning := `{"type":"reasoning","summary":[],"encrypted_content":"` + testMuseSealedContent + `"}`
	body := `{"model":"alias","input":[
		{"type":"message","role":"user","content":"hello"},
		` + reasoning + `,
		` + asst + `,
		{"type":"function_call","name":"lookup","arguments":"{}","call_id":"call_1"},
		{"type":"function_call_output","call_id":"call_1","output":"ok"}
	]}`
	view, err := NewInbound(1).TransformRequest(t.Context(), []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	wire, err := NewOutbound(1).WireRequest(t.Context(), view, "https://example.com/v1", "key")
	if err != nil {
		t.Fatal(err)
	}
	input := gjson.GetBytes(wire.Body, "input")
	if input.Get("#.type").Raw != `["message","reasoning","message","function_call","function_call_output"]` {
		t.Fatalf("unexpected item types: %s", input.Raw)
	}
	if !reflect.DeepEqual(input.Get("1").Value(), gjson.Parse(reasoning).Value()) {
		t.Fatalf("reasoning item changed: got %s, want %s", input.Get("1").Raw, reasoning)
	}
	if input.Get("1.id").Exists() {
		t.Fatalf("unexpected synthesized id on sealed reasoning: %s", input.Get("1").Raw)
	}
}

func TestResponsesReasoningConsecutiveMixedSequenceOrder(t *testing.T) {
	body := `{"model":"alias","input":[
		{"type":"message","role":"user","content":"start"},
		{"type":"reasoning","id":"rs_oa","encrypted_content":"gAAAAAB_seq","summary":[]},
		{"type":"reasoning","summary":[],"encrypted_content":"` + testMuseSealedContent + `"},
		{"type":"reasoning","id":"rs_plain","summary":[{"type":"summary_text","text":"plain"}]},
		{"type":"reasoning","id":"rs_anth_drop","encrypted_content":"` + testAnthropicSignature + `","summary":[]},
		{"type":"reasoning","id":"rs_muse_sum","encrypted_content":"` + testMuseSealedContent + `","summary":[{"type":"summary_text","text":"with sum"}]},
		{"type":"reasoning","id":"rs_blank_drop","encrypted_content":"","summary":[]},
		{"type":"reasoning","id":"rs_gem_strip","encrypted_content":"` + testGeminiSignature + `","summary":[{"type":"summary_text","text":"gem text"}]},
		{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"calling"}]},
		{"type":"function_call","name":"lookup","arguments":"{}","call_id":"call_1"},
		{"type":"function_call_output","call_id":"call_1","output":"ok"}
	]}`
	view, err := NewInbound(1).TransformRequest(t.Context(), []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	wire, err := NewOutbound(1).WireRequest(t.Context(), view, "https://example.com/v1", "key")
	if err != nil {
		t.Fatal(err)
	}
	input := gjson.GetBytes(wire.Body, "input")
	for path, want := range map[string]string{
		"#.type":              `["message","reasoning","reasoning","reasoning","reasoning","reasoning","message","function_call","function_call_output"]`,
		"1.id":                "rs_oa",
		"1.encrypted_content": "gAAAAAB_seq",
		"2.encrypted_content": testMuseSealedContent,
		"2.summary":           `[]`,
		"3.id":                "rs_plain",
		"3.summary.0.text":    "plain",
		"4.id":                "rs_muse_sum",
		"4.encrypted_content": testMuseSealedContent,
		"4.summary.0.text":    "with sum",
		"5.id":                "rs_gem_strip",
		"5.summary.0.text":    "gem text",
		"6.role":              "assistant",
		"7.call_id":           "call_1",
		"8.call_id":           "call_1",
	} {
		if got := input.Get(path).String(); got != want {
			t.Errorf("%s = %s, want %s (full: %s)", path, got, want, input.Raw)
		}
	}
	if input.Get("2.id").Exists() {
		t.Errorf("unexpected id on anonymous third-party seal: %s", input.Get("2").Raw)
	}
	if input.Get("5.encrypted_content").Exists() || strings.Contains(input.Raw, testAnthropicSignature) || strings.Contains(input.Raw, testGeminiSignature) {
		t.Errorf("leaked cross-provider signature: %s", input.Raw)
	}
}

func TestResponsesReasoningBlocksCrossProviderAndBlankSignatures(t *testing.T) {
	cases := []struct {
		name      string
		reasoning string
		wantTypes string
		wantKeep  bool
	}{
		{
			name:      "anthropic without plaintext dropped without shifting item_reference",
			reasoning: `{"type":"reasoning","encrypted_content":"` + testAnthropicSignature + `","summary":[]}`,
			wantTypes: `["message","item_reference","message"]`,
		},
		{
			name:      "gemini without plaintext dropped without shifting item_reference",
			reasoning: `{"type":"reasoning","encrypted_content":"` + testGeminiSignature + `","summary":[]}`,
			wantTypes: `["message","item_reference","message"]`,
		},
		{
			name:      "empty signature without plaintext dropped",
			reasoning: `{"type":"reasoning","encrypted_content":"","summary":[]}`,
			wantTypes: `["message","item_reference","message"]`,
		},
		{
			name:      "whitespace signature without plaintext dropped",
			reasoning: `{"type":"reasoning","encrypted_content":" \t\n ","summary":[]}`,
			wantTypes: `["message","item_reference","message"]`,
		},
		{
			name:      "anthropic with summary strips signature and keeps summary",
			reasoning: `{"type":"reasoning","encrypted_content":"` + testAnthropicSignature + `","summary":[{"type":"summary_text","text":"kept"}]}`,
			wantTypes: `["message","reasoning","item_reference","message"]`,
			wantKeep:  true,
		},
		{
			name:      "gemini with summary strips signature and keeps summary",
			reasoning: `{"type":"reasoning","encrypted_content":"` + testGeminiSignature + `","summary":[{"type":"summary_text","text":"kept"}]}`,
			wantTypes: `["message","reasoning","item_reference","message"]`,
			wantKeep:  true,
		},
		{
			name:      "whitespace signature with summary strips signature and keeps summary",
			reasoning: `{"type":"reasoning","encrypted_content":"   ","summary":[{"type":"summary_text","text":"kept"}]}`,
			wantTypes: `["message","reasoning","item_reference","message"]`,
			wantKeep:  true,
		},
		{
			name:      "mixed-case anthropic signature without plaintext dropped",
			reasoning: `{"type":"reasoning","Encrypted_Content":"` + testAnthropicSignature + `","summary":[]}`,
			wantTypes: `["message","item_reference","message"]`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"model":"alias","input":[
				{"role":"system","content":"sys"},
				{"role":"user","content":"before"},
				` + tc.reasoning + `,
				{"type":"item_reference","id":"ref_1"},
				{"role":"user","content":"after"}
			]}`
			view, err := NewInbound(1).TransformRequest(t.Context(), []byte(body))
			if err != nil {
				t.Fatal(err)
			}
			wire, err := NewOutbound(1).WireRequest(t.Context(), view, "https://example.com/v1", "key")
			if err != nil {
				t.Fatal(err)
			}
			input := gjson.GetBytes(wire.Body, "input")
			if input.Get("#.type").Raw != tc.wantTypes {
				t.Fatalf("input types = %s, want %s (full: %s)", input.Get("#.type").Raw, tc.wantTypes, input.Raw)
			}
			if input.Get(`#(type=="item_reference").id`).String() != "ref_1" {
				t.Fatalf("missing item_reference: %s", input.Raw)
			}
			if input.Get(`#(type=="reasoning").encrypted_content`).Exists() {
				t.Fatalf("leaked blocked signature: %s", input.Raw)
			}
			if tc.wantKeep {
				if input.Get("1.summary.0.text").String() != "kept" || input.Get("2.type").String() != "item_reference" {
					t.Fatalf("unexpected kept reasoning placement: %s", input.Raw)
				}
			} else if input.Get("0.content.0.text").String() != "before" || input.Get("1.type").String() != "item_reference" || input.Get("2.content.0.text").String() != "after" {
				t.Fatalf("dropped reasoning shifted item_reference: %s", input.Raw)
			}
		})
	}
}

func TestResponsesReasoningThirdPartySealIsolatedAcrossProtocols(t *testing.T) {
	body := `{"model":"alias","input":[
		{"role":"user","content":"hello"},
		{"type":"reasoning","summary":[],"encrypted_content":"` + testMuseSealedContent + `"},
		{"type":"function_call","call_id":"a","name":"lookup","arguments":"{}"},
		{"type":"function_call_output","call_id":"a","output":"ok"}
	]}`
	view, err := NewInbound(1).TransformRequest(t.Context(), []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []int{0, 2, 3} {
		wire, err := NewOutbound(kind).WireRequest(t.Context(), view, "https://example.com/v1", "key")
		if err != nil {
			t.Fatalf("outbound kind %d failed: %v", kind, err)
		}
		if strings.Contains(string(wire.Body), testMuseSealedContent) {
			t.Errorf("outbound kind %d leaked third-party Responses seal: %s", kind, wire.Body)
		}
	}
	wire, err := NewOutbound(1).WireRequest(t.Context(), view, "https://example.com/v1", "key")
	if err != nil {
		t.Fatal(err)
	}
	if gjson.GetBytes(wire.Body, "input.1.encrypted_content").String() != testMuseSealedContent {
		t.Fatalf("same-protocol Responses lost third-party seal: %s", wire.Body)
	}

	// Cross-protocol Anthropic -> Responses must not enter preserveResponsesReasoning.
	anthBody, err := json.Marshal(map[string]any{
		"model":      "alias",
		"max_tokens": 128,
		"messages": []map[string]any{
			{"role": "user", "content": "hi"},
			{
				"role": "assistant",
				"content": []map[string]any{
					{"type": "thinking", "thinking": "secret", "signature": testMuseSealedContent},
					{"type": "text", "text": "done"},
				},
			},
			{"role": "user", "content": "next"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	anthView, err := NewInbound(2).TransformRequest(t.Context(), anthBody)
	if err != nil {
		t.Fatal(err)
	}
	anthWire, err := NewOutbound(1).WireRequest(t.Context(), anthView, "https://example.com/v1", "key")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(anthWire.Body), testMuseSealedContent) {
		t.Fatalf("cross-protocol Anthropic -> Responses leaked unknown signature: %s", anthWire.Body)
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
