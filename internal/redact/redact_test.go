package redact

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/tidwall/gjson"
)

func TestStreamRestorerBoundedFlush(t *testing.T) {
	v := NewVault(nil)
	placeholder := v.Placeholder("TERM", "", "example-value", false)
	for _, bySize := range []bool{false, true} {
		r := NewStreamRestorer(v)
		partial := &httpclient.StreamEvent{Data: []byte(`{"type":"response.output_text.delta","item_id":"a","delta":"` + placeholder[:7] + `"}`)}
		if len(r.ProcessEvent(partial)) != 0 {
			t.Fatal("partial placeholder was emitted early")
		}
		count, text := 32, "unrelated"
		if bySize {
			count, text = 2, strings.Repeat("x", 256<<10)
		}
		var output []*httpclient.StreamEvent
		for i := 1; i < count; i++ {
			if len(output) != 0 {
				t.Fatal("events moved ahead of the partial placeholder")
			}
			output = r.ProcessEvent(&httpclient.StreamEvent{Data: []byte(`{"type":"response.output_text.delta","item_id":"b","delta":"` + text + `"}`)})
		}
		if len(output) != count || string(output[0].Data) != string(partial.Data) || len(r.Finish()) != 0 || len(r.tails) != 0 || r.queuedBytes != 0 {
			t.Fatalf("bounded flush lost data or state: size=%t frames=%d", bySize, len(output))
		}
	}
}

func TestMaskTextSecretsAndDeterministicPlaceholder(t *testing.T) {
	v := NewVault([]byte("test-hmac-key-0123456789abcdef"))
	opts := Options{Secrets: true}

	secret := "sk-" + "proj-abcdef0123456789abcdef0123"
	in := "Use key " + secret + " and again " + secret

	out, hits, err := MaskText(v, in, opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(out, secret) {
		t.Fatalf("secret leaked in output: %s", out)
	}
	if len(hits) != 2 {
		t.Fatalf("expected 2 hits, got %d", len(hits))
	}
	if hits[0].Placeholder != hits[1].Placeholder {
		t.Fatalf("expected deterministic placeholder, got %s vs %s", hits[0].Placeholder, hits[1].Placeholder)
	}
	if !strings.HasPrefix(hits[0].Placeholder, "{{API_KEY_") {
		t.Fatalf("unexpected placeholder format: %s", hits[0].Placeholder)
	}

	// Restore back
	restored, put, miss := RestoreText(v, out, false)
	if restored != in {
		t.Fatalf("restore mismatch:\ngot:  %q\nwant: %q", restored, in)
	}
	if miss != 0 || put[hits[0].Placeholder] != 2 {
		t.Fatalf("unexpected restore stats: put=%v miss=%d", put, miss)
	}
}

func TestKnownCrossTurnConsistency(t *testing.T) {
	v := NewVault([]byte("test-hmac-key-known"))
	opts := Options{Secrets: true}

	pwd := "MyUltra" + "SecretPwd99"
	// Turn 1: secret appears in assignment context
	turn1, hits1, err := MaskText(v, "DB_PASSWORD="+pwd, opts)
	if err != nil || len(hits1) != 1 {
		t.Fatalf("turn1 mask failed: hits=%v err=%v", hits1, err)
	}
	p := hits1[0].Placeholder
	if !strings.Contains(turn1, p) {
		t.Fatalf("expected placeholder %s in %s", p, turn1)
	}

	// Turn 2: same secret appears without DB_PASSWORD= label (e.g. echoed by model)
	turn2, hits2, err := MaskText(v, "The credential is "+pwd+".", opts)
	if err != nil || len(hits2) != 1 {
		t.Fatalf("turn2 known mask failed: out=%q hits=%v err=%v", turn2, hits2, err)
	}
	if hits2[0].Placeholder != p {
		t.Fatalf("expected same placeholder %s, got %s", p, hits2[0].Placeholder)
	}
}

func TestPersonalDataRulesAndFalsePositiveGuards(t *testing.T) {
	v := NewVault([]byte("test-hmac-key-pii"))
	opts := Options{Personal: true}

	realEmail := "alice" + "@" + "acme-corp.org"
	out, _, err := MaskText(v, "contact "+realEmail+" or demo@example.com", opts)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if strings.Contains(out, realEmail) {
		t.Fatalf("real email not masked: %s", out)
	}
	if !strings.Contains(out, "demo@example.com") {
		t.Fatalf("example email should not be masked: %s", out)
	}

	// Valid CN phone masked; order_id & bytes count ignored
	phone := "138" + "1234" + "5678"
	out, _, err = MaskText(v, "手机 "+phone+", order_id=139"+"1234"+"5678, size 137"+"1234"+"5678 bytes", opts)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if strings.Contains(out, phone) {
		t.Fatalf("phone not masked: %s", out)
	}
	if !strings.Contains(out, "order_id=139"+"1234"+"5678") || !strings.Contains(out, "137"+"1234"+"5678 bytes") {
		t.Fatalf("false positive on order_id/bytes: %s", out)
	}

	// Valid CN ID card checksum
	cnID := "110105" + "19491231" + "002X"
	out, _, err = MaskText(v, "ID: "+cnID, opts)
	if err != nil || strings.Contains(out, cnID) {
		t.Fatalf("valid CN ID not masked: %s err=%v", out, err)
	}

	// Off-by-default IP category stays unmasked until turned on
	out, _, err = MaskText(v, "connect 8.8.8.8 and 192.168.1.10", opts)
	if err != nil || !strings.Contains(out, "8.8.8.8") {
		t.Fatalf("ip should be off by default: %s", out)
	}
	optsWithIP := Options{Personal: true, Kinds: map[string]bool{"ip": true}}
	out, _, err = MaskText(v, "connect 8.8.8.8 and 192.168.1.10 version 1.2.3.4", optsWithIP)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if strings.Contains(out, "8.8.8.8") {
		t.Fatalf("public IP should be masked: %s", out)
	}
	if !strings.Contains(out, "192.168.1.10") || !strings.Contains(out, "version 1.2.3.4") {
		t.Fatalf("private IP or version number should not be masked: %s", out)
	}
}

func TestActionsWarnBlockAndAllowlist(t *testing.T) {
	v := NewVault([]byte("test-hmac-key-actions"))

	key := "ghp_" + "1234567890abcdefghij123456"
	out, hits, err := MaskText(v, "key="+key, Options{
		Secrets: true,
		Actions: map[string]string{"API_KEY": ActionWarn},
	})
	if err != nil {
		t.Fatalf("warn should not error: %v", err)
	}
	if !strings.Contains(out, key) {
		t.Fatalf("warn should keep original text: %s", out)
	}
	if len(hits) == 0 || hits[0].Action != ActionWarn {
		t.Fatalf("expected warn hit, got %+v", hits)
	}

	_, _, err = MaskText(v, "key="+key, Options{
		Secrets: true,
		Actions: map[string]string{"API_KEY": ActionBlock},
	})
	be, ok := IsBlocked(err)
	if !ok {
		t.Fatalf("expected BlockedError, got %v", err)
	}
	if strings.Contains(be.Error(), key) {
		t.Fatalf("BlockedError leaked secret: %s", be.Error())
	}

	out, hits, err = MaskText(v, "key="+key, Options{
		Secrets: true,
		Allow:   []string{key},
	})
	if err != nil || !strings.Contains(out, key) || len(hits) != 0 {
		t.Fatalf("allowlisted key should stay unmasked: out=%q hits=%v err=%v", out, hits, err)
	}
}

func TestCustomWordsAndRegexRules(t *testing.T) {
	v := NewVault([]byte("test-hmac-key-custom"))
	opts := Options{
		Words:        []string{"ProjectNightjar"},
		WordsAnyCase: true,
		WordsWhole:   true,
		Rules: []CustomRule{
			{Name: "internal id", Kind: "INTERNAL_ID", Pattern: `INT-\d{6}`},
		},
	}

	out, hits, err := MaskText(v, "working on projectnightjar and xProjectNightjary with INT-987654", opts)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if strings.Contains(strings.ToLower(out), " projectnightjar ") {
		t.Fatalf("custom word should be masked: %s", out)
	}
	if !strings.Contains(out, "xProjectNightjary") {
		t.Fatalf("whole-word option should not match substring: %s", out)
	}
	if strings.Contains(out, "INT-987654") {
		t.Fatalf("custom regex should be masked: %s", out)
	}
	if len(hits) != 2 {
		t.Fatalf("expected 2 hits, got %+v", hits)
	}
}

func TestMaskJSONCredentialFields(t *testing.T) {
	value := "demo-" + strings.Repeat("a7", 6)
	opts := Options{Secrets: true}
	if _, hits, err := MaskText(NewVault(nil), "client_secret="+value, opts); err != nil || len(hits) != 1 || hits[0].Kind != "SECRET" {
		t.Fatal("plain assignment must match the credential rule")
	}
	encoded, err := json.Marshal(`{"CLIENT_SECRET":"` + value + `"}`)
	if err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string]string{
		"structured": `{"type":"tool_use","input":{"client_secret":"` + value + `","secret_label":"unchanged"}}`,
		"encoded":    `{"function":{"arguments":` + string(encoded) + `}}`,
	} {
		t.Run(name, func(t *testing.T) {
			v := NewVault(nil)
			masked, hits, err := MaskJSON(v, []byte(raw), opts)
			if err != nil || len(hits) != 1 || hits[0].Kind != "SECRET" || strings.Contains(string(masked), value) {
				t.Fatal("credential field was not masked correctly")
			}
			if restored, _, miss := RestoreJSON(v, masked); string(restored) != raw || miss != 0 {
				t.Fatal("tool arguments did not round trip")
			}
			policy := Options{Secrets: true, Actions: map[string]string{"SECRET": ActionBlock}}
			_, _, err = MaskJSON(NewVault(nil), []byte(raw), policy)
			if be, ok := IsBlocked(err); !ok || be.Hit.Kind != "SECRET" {
				t.Fatal("credential field did not block")
			}
			policy.Actions["SECRET"] = ActionWarn
			if got, hits, err := MaskJSON(NewVault(nil), []byte(raw), policy); err != nil || string(got) != raw || len(hits) != 1 || hits[0].Action != ActionWarn {
				t.Fatal("warning should preserve the outbound value")
			}
			if got, _, err := MaskJSON(NewVault(nil), []byte(raw), policy.ForLog()); err != nil || strings.Contains(string(got), value) {
				t.Fatal("credential field was visible in logs")
			}
			policy.Actions["SECRET"] = ActionBlock
			policy.Allow = []string{value}
			if got, hits, err := MaskJSON(NewVault(nil), []byte(raw), policy); err != nil || string(got) != raw || len(hits) != 0 {
				t.Fatal("allowlisted value changed")
			}
			if got, hits, err := MaskJSON(NewVault(nil), []byte(raw), Options{Personal: true}); err != nil || string(got) != raw || len(hits) != 0 {
				t.Fatal("credential rule ran while disabled")
			}
		})
	}
}

func TestMaskJSONProtectsProtocolFieldsAndToolDefs(t *testing.T) {
	v := NewVault([]byte("test-hmac-key-json"))
	opts := Options{Secrets: true, Words: []string{"secretword"}}

	key := "sk-" + "ant-api03-secretvalue1234567890"
	payload := `{
		"model": "gpt-5-secretword",
		"previous_response_id": "resp_secretword_123",
		"tools": [{
			"type": "function",
			"function": {
				"name": "secretword_tool",
				"description": "handles secretword safely",
				"parameters": {"type": "object", "properties": {"secretword": {"type": "string"}}}
			}
		}],
		"messages": [
			{"role": "user", "content": "my key is ` + key + ` and secretword"},
			{"role": "assistant", "content": [{"type": "thinking", "thinking": "contains secretword", "signature": "sig_secretword_abc"}]},
			{"role": "assistant", "tool_calls": [{"id": "call_secretword", "type": "function", "function": {"name": "secretword_tool", "arguments": "{\"token\":\"` + key + `\"}"}}]}
		]
	}`

	masked, hits, err := MaskJSON(v, []byte(payload), opts)
	if err != nil {
		t.Fatalf("MaskJSON failed: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(masked, &obj); err != nil {
		t.Fatalf("masked output is invalid JSON: %v\n%s", err, masked)
	}
	s := string(masked)
	if !strings.Contains(s, `"model": "gpt-5-secretword"`) {
		t.Fatalf("model field must not be masked: %s", s)
	}
	if !strings.Contains(s, `"previous_response_id": "resp_secretword_123"`) {
		t.Fatalf("previous_response_id must not be masked: %s", s)
	}
	if !strings.Contains(s, `"name": "secretword_tool"`) {
		t.Fatalf("tool name must not be masked: %s", s)
	}
	if !strings.Contains(s, `"signature": "sig_secretword_abc"`) {
		t.Fatalf("thinking signature must not be masked: %s", s)
	}
	if !strings.Contains(s, `"thinking": "contains secretword"`) {
		t.Fatalf("signed thinking block must not be arbitrarily mutated: %s", s)
	}
	if strings.Contains(s, key) {
		t.Fatalf("API key leaked in masked JSON: %s", s)
	}
	if len(hits) == 0 {
		t.Fatalf("expected hits")
	}

	// RestoreJSON should bring back tool arguments cleanly as valid JSON
	restored, put, miss := RestoreJSON(v, masked)
	if miss != 0 || len(put) == 0 {
		t.Fatalf("unexpected RestoreJSON stats: put=%v miss=%d", put, miss)
	}
	if !strings.Contains(string(restored), key) {
		t.Fatalf("API key not restored: %s", restored)
	}
	if err := json.Unmarshal(restored, &obj); err != nil {
		t.Fatalf("restored JSON invalid: %v\n%s", err, restored)
	}
}

func TestStreamRestorerAcrossSplitDeltasAndTrailingBrace(t *testing.T) {
	v := NewVault([]byte("test-hmac-key-stream"))
	secret := "sk-" + `proj-streamsecret"withquote9999`
	p := v.Placeholder("API_KEY", "", secret, false)

	part1 := p[:5]
	part2 := p[5:12]
	part3 := p[12:]

	sr := NewStreamRestorer(v)
	chunks := []string{
		`{"choices":[{"delta":{"content":"Key: ` + part1 + `"}}]}`,
		`{"choices":[{"delta":{"content":"` + part2 + `"}}]}`,
		`{"choices":[{"delta":{"content":"` + part3 + ` done {"}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
	}

	var assembled strings.Builder
	for _, raw := range chunks {
		evs := sr.ProcessEvent(&httpclient.StreamEvent{Data: []byte(raw)})
		for _, ev := range evs {
			var frame struct {
				Choices []struct {
					Delta struct {
						Content string `json:"content"`
					} `json:"delta"`
				} `json:"choices"`
			}
			if err := json.Unmarshal(ev.Data, &frame); err != nil {
				t.Fatalf("invalid restored stream JSON: %v (%s)", err, ev.Data)
			}
			if len(frame.Choices) > 0 {
				assembled.WriteString(frame.Choices[0].Delta.Content)
			}
		}
	}
	for _, ev := range sr.Finish() {
		var frame struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		_ = json.Unmarshal(ev.Data, &frame)
		if len(frame.Choices) > 0 {
			assembled.WriteString(frame.Choices[0].Delta.Content)
		}
	}

	want := "Key: " + secret + " done {"
	if assembled.String() != want {
		t.Fatalf("stream reassembly mismatch:\ngot:  %q\nwant: %q", assembled.String(), want)
	}
	restoredCount, unresolved := sr.Stats()
	if restoredCount != 1 || unresolved != 0 {
		t.Fatalf("unexpected stream stats: restored=%d unresolved=%d", restoredCount, unresolved)
	}
}

func TestOverlappingRulesAndExistingPlaceholders(t *testing.T) {
	v := NewVault(nil)
	opts := Options{Rules: []CustomRule{{Kind: "NOTICE", Pattern: `项目ABC`}, {Kind: "FIRST", Pattern: `ABCD`}, {Kind: "LAST", Pattern: `CDEF`}}, Actions: map[string]string{"NOTICE": ActionWarn}}
	masked, _, err := MaskText(v, "项目ABCDEF", opts)
	if err != nil || masked != "项目"+v.Placeholder("FIRST", "", "ABCDEF", true) {
		t.Fatalf("overlapping masks: %q %v", masked, err)
	}
	opts.Actions["LAST"] = ActionBlock
	_, _, err = MaskText(v, "项目ABCDEF", opts)
	if be, ok := IsBlocked(err); !ok || be.Hit.Kind != "LAST" {
		t.Fatalf("block suppressed: %v", err)
	}
	p := v.Placeholder("PROJECT", "", "星河", false)
	input := "İ / Key 项目 PROJECT {" + p
	opts = Options{Words: []string{"key", "项目", "project", p[len(p)-10 : len(p)-2]}, WordsAnyCase: true}
	got, hits, err := MaskText(v, input, opts)
	if err != nil || len(hits) != 3 || !strings.HasSuffix(got, "{"+p) || strings.Contains(got, "Key") {
		t.Fatalf("unexpected Unicode or placeholder handling: %s %v", got, err)
	}
	if restored, _, _ := RestoreText(v, got, false); restored != strings.TrimSuffix(input, p)+"星河" {
		t.Fatalf("incorrect restoration: %s", restored)
	}
}

func TestSignedThinkingIsolatedFromOrdinaryContent(t *testing.T) {
	v := NewVault(nil)
	opts := Options{Words: []string{"星河"}}
	input := []byte(`{"signature":"sig","messages":[{"content":"星河"},{"type":"thinking","signature":"abc","thinking":"星河"},{"thought":true,"thoughtSignature":"abc","text":"星河"}]}`)
	got, hits, err := MaskJSON(v, input, opts)
	if err != nil || len(hits) != 1 || !HasPlaceholder(gjson.GetBytes(got, "messages.0.content").String()) || strings.Count(string(got), "星河") != 2 {
		t.Fatalf("unexpected signed block handling: %s %v", got, err)
	}
	if logged, _, err := MaskJSON(v, input, opts.ForLog()); err != nil || strings.Contains(string(logged), "星河") {
		t.Fatalf("signed content in logs: %s %v", logged, err)
	}
}

func TestHitSummaryOmitsPlaintextPrefixes(t *testing.T) {
	const value = "星河样例-12345678"
	for _, action := range []string{ActionMask, ActionWarn, ActionBlock} {
		_, hits, err := MaskText(NewVault(nil), value, Options{Words: []string{value}, Actions: map[string]string{"TERM": action}})
		if len(hits) != 1 || hits[0].Len != 13 || (err != nil) != (action == ActionBlock) {
			t.Fatalf("unexpected %s summary: %+v, %v", action, hits, err)
		}
		raw, marshalErr := json.Marshal(hits)
		if marshalErr != nil || strings.Contains(string(raw), "星河") || (err != nil && strings.Contains(err.Error(), "星河")) {
			t.Fatalf("plaintext prefix in %s summary or error", action)
		}
	}
}

func TestRestoreNestedResponseAndEscapedBraces(t *testing.T) {
	v := NewVault(nil)
	p := v.Placeholder("TERM", "", "masked-word", false)
	escaped := strings.ReplaceAll(p, "{", `\u007b`)
	plain, put, miss := RestoreJSON(v, []byte(`{"content":"`+escaped+`"}`))
	if string(plain) != `{"content":"masked-word"}` || put[p] != 1 || miss != 0 {
		t.Fatalf("escaped-only response: %s, %v, %d", plain, put, miss)
	}
	body := []byte(`{"type":"response.completed","response":{"output":[{"type":"reasoning","encrypted_content":"` + p + `"},{"type":"thinking","signature":"` + p + `","thinking":"` + p + `"},{"type":"message","content":[{"type":"output_text","text":"` + escaped + `"}]}]}}`)
	check := func(got []byte) {
		t.Helper()
		if strings.Count(string(got), p) != 3 || gjson.GetBytes(got, "response.output.2.content.0.text").String() != "masked-word" {
			t.Errorf("incorrect handling of sealed fields or escaped braces: %s", got)
		}
	}
	got, _, _ := RestoreJSON(v, body)
	check(got)
	frames := NewStreamRestorer(v).ProcessEvent(&httpclient.StreamEvent{Data: body})
	if len(frames) != 1 {
		t.Fatalf("frames: %d", len(frames))
	}
	check(frames[0].Data)
	masked, _, err := MaskJSON(v, []byte(`{"parts":[{"functionResponse":{"response":{"id":"masked-word","signature":"masked-word"}}}]}`), Options{Words: []string{"masked-word"}})
	if err != nil || strings.Count(string(masked), p) != 2 {
		t.Fatalf("tool data not masked: %s, %v", masked, err)
	}
}

func TestStreamRestorerInterleavedToolsAndChoices(t *testing.T) {
	v := NewVault(nil)
	p := v.Placeholder("PROJECT", "", `a"b`, false)
	q := v.Placeholder("PROJECT", "", "星河", false)
	sr := NewStreamRestorer(v)
	var out []*httpclient.StreamEvent
	for _, raw := range []string{
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"` + p[:6] + `"}},{"index":2,"function":{"arguments":"` + q[:8] + `"}}],"content":"literal {"}}]}`,
		`{"choices":[{"index":1,"delta":{"content":"separate"}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":2,"function":{"arguments":"` + q[8:] + `"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"` + p[6:] + `"}}]}}]}`,
		`[DONE]`,
	} {
		out = append(out, sr.ProcessEvent(&httpclient.StreamEvent{Data: []byte(raw)})...)
	}
	if len(out) != 5 || len(sr.Finish()) != 0 {
		t.Fatalf("unexpected frame count %d", len(out))
	}
	for i, want := range []string{"literal {", "separate", "星河", `a\"b`} {
		path := "choices.0.delta.content"
		if i >= 2 {
			path = "choices.0.delta.tool_calls.0.function.arguments"
		}
		if got := gjson.GetBytes(out[i].Data, path).String(); got != want {
			t.Fatalf("frame %d got %q want %q", i, got, want)
		}
	}
	long := "{{" + strings.Repeat("A", 24) + "_23456789}}"
	for i := 1; i < len(long); i++ {
		if !isPlaceholderPrefix(long[:i]) {
			t.Fatalf("bad prefix %s", long[:i])
		}
	}
}

func TestInjectPlaceholderNote(t *testing.T) {
	v := NewVault([]byte("test-hmac-key-note"))
	p := v.Placeholder("API_KEY", "", "sk-"+"proj-noteinjectiontest123456", false)

	// Chat: injects into system message
	chatBody := []byte(`{"model":"gpt-5","messages":[{"role":"user","content":"use ` + p + `"}]}`)
	withNote := InjectPlaceholderNote(ProtocolChat, chatBody)
	if !strings.Contains(string(withNote), PlaceholderNote) {
		t.Fatalf("expected PlaceholderNote in chat body: %s", withNote)
	}
	var obj map[string]any
	if err := json.Unmarshal(withNote, &obj); err != nil {
		t.Fatalf("invalid JSON after chat note injection: %v\n%s", err, withNote)
	}

	// Responses with previous_response_id: must NOT inject
	respCont := []byte(`{"model":"gpt-5","previous_response_id":"resp_1","input":[{"role":"user","content":"` + p + `"}]}`)
	if got := InjectPlaceholderNote(ProtocolResponses, respCont); string(got) != string(respCont) {
		t.Fatalf("should not inject note on Responses continuation")
	}

	// Responses fresh: injects developer message before user message without touching instructions
	respFresh := []byte(`{"model":"gpt-5","instructions":"base","input":[{"role":"user","content":"` + p + `"}]}`)
	withRespNote := InjectPlaceholderNote(ProtocolResponses, respFresh)
	if !strings.Contains(string(withRespNote), PlaceholderNote) || !strings.Contains(string(withRespNote), `"instructions":"base"`) {
		t.Fatalf("unexpected Responses note injection: %s", withRespNote)
	}
	if err := json.Unmarshal(withRespNote, &obj); err != nil {
		t.Fatalf("invalid JSON after responses note injection: %v\n%s", err, withRespNote)
	}
}
