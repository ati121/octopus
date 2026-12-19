package relay

import (
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/bestruirui/octopus/internal/transformer/inbound"
	"github.com/bestruirui/octopus/internal/transformer/outbound"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func setupResponsesReasoningRoute(t *testing.T, baseURL string) *model.Channel {
	t.Helper()
	gin.SetMode(gin.TestMode)
	ctx := setupRelayTestDB(t)
	channel := &model.Channel{
		Name:       "mixed",
		Type:       outbound.OutboundTypeOpenAIChat,
		Enabled:    true,
		BaseUrls:   []model.BaseUrl{{URL: baseURL + "/v1"}},
		Model:      "upstream",
		ModelTypes: model.ChannelModelTypes{"upstream": outbound.OutboundTypeOpenAIResponse},
		Keys:       []model.ChannelKey{{Enabled: true, ChannelKey: "test"}},
	}
	if err := op.ChannelCreate(channel, ctx); err != nil {
		t.Fatal(err)
	}
	group := &model.Group{Name: "alias", Mode: model.GroupModeFailover}
	if err := op.GroupCreate(group, ctx); err != nil {
		t.Fatal(err)
	}
	if err := op.GroupItemAdd(&model.GroupItem{GroupID: group.ID, ChannelID: channel.ID, ModelName: channel.Model, Weight: 1}, ctx); err != nil {
		t.Fatal(err)
	}
	return channel
}

func TestHandlerResponsesReasoningHistory(t *testing.T) {
	wires := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" {
			t.Errorf("unexpected upstream route %s %s", r.Method, r.URL.Path)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		select {
		case wires <- body:
		default:
			t.Error("unexpected extra upstream request")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.created","response":{"id":"resp_1","object":"response","status":"in_progress","output":[]}}

data: {"type":"response.output_text.delta","delta":"ok"}

data: {"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}}

`)
	}))
	defer server.Close()

	channel := setupResponsesReasoningRoute(t, server.URL)
	t.Cleanup(func() {
		if err := op.SettingSetString(model.SettingKeyUpstreamGlobalParamOverride, `{}`); err != nil {
			t.Error(err)
		}
	})

	const summary = `{"type":"reasoning","id":"rs_1","encrypted_content":null,"summary":[{"type":"summary_text","text":"one"},{"type":"summary_text","text":" two"}]}`
	const content = `{"type":"reasoning","summary":[],"content":[{"type":"reasoning_text","text":"probe"}]}`
	for _, tc := range []struct{ name, reasoning, override string }{
		{"summary", summary, `{}`},
		{"content without id", content, `{"max_output_tokens":23}`},
		{"missing", "", `{}`},
		{"explicit input override", summary, `{"input":"replacement"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := op.SettingSetString(model.SettingKeyUpstreamGlobalParamOverride, tc.override); err != nil {
				t.Fatal(err)
			}
			history := tc.reasoning
			if history != "" {
				history += ","
			}
			body := `{"model":"alias","stream":true,"input":[{"type":"message","role":"user","content":"hello"},` + history +
				`{"type":"function_call","name":"lookup","call_id":"call_1","arguments":"{}"},{"type":"function_call_output","call_id":"call_1","output":"ok"}]}`
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Set("api_key_id", 7)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			Handler(inbound.InboundTypeOpenAIResponse, c)
			if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "response.completed") || len(wires) != 1 {
				t.Fatalf("HTTP %d, %d upstream requests, body %s", recorder.Code, len(wires), recorder.Body)
			}
			wire := gjson.ParseBytes(<-wires)
			if wire.Get("model").String() != channel.Model || !wire.Get("stream").Bool() {
				t.Fatalf("lost model routing or streaming: %s", wire.Raw)
			}
			if replacement := gjson.Get(tc.override, "input"); replacement.Exists() {
				if wire.Get("input").Raw != replacement.Raw {
					t.Fatalf("input override lost: %s", wire.Raw)
				}
				return
			}
			if wire.Get("max_output_tokens").Raw != gjson.Get(tc.override, "max_output_tokens").Raw {
				t.Fatalf("unexpected token limit: %s", wire.Raw)
			}
			if wire.Get("input.#.type").Raw != gjson.Get(body, "input.#.type").Raw ||
				!reflect.DeepEqual(wire.Get(`input.#(type=="reasoning")`).Value(), gjson.Parse(tc.reasoning).Value()) ||
				wire.Get("input.#.call_id").Raw != `["call_1","call_1"]` {
				t.Fatalf("unexpected Responses history: %s", wire.Get("input").Raw)
			}
		})
	}
}

func TestHandlerResponsesThirdPartyEncryptedReasoning(t *testing.T) {
	wires := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		wires <- body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.created","response":{"id":"resp_1","object":"response","status":"in_progress","output":[]}}

data: {"type":"response.output_text.delta","delta":"ok"}

data: {"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}}

`)
	}))
	defer server.Close()

	setupResponsesReasoningRoute(t, server.URL)

	museSeal := "Q-PaDgETxCvUYGtVjm_" + strings.Repeat("AbCdEf0123456789-_", 16)
	openaiSeal := "gAAAAAB" + strings.Repeat("AbCdEf0123456789-_", 6)
	anthropicSig := base64.StdEncoding.EncodeToString([]byte("\x12\xad\x02\x0a\x89\x01claude-sonnet-5 thinking"))
	geminiSig := base64.StdEncoding.EncodeToString([]byte{0x0a, 0x04, 't', 'e', 's', 't'})

	const asstMsg = `{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"checking now"}]}`
	const call = `{"type":"function_call","name":"lookup","call_id":"call_1","arguments":"{}"}`
	const out = `{"type":"function_call_output","call_id":"call_1","output":"ok"}`
	museEmpty := `{"type":"reasoning","summary":[],"encrypted_content":"` + museSeal + `"}`
	museWithSummary := `{"type":"reasoning","id":"rs_muse","summary":[{"type":"summary_text","text":"plan"},{"type":"summary_text","text":" check"}],"encrypted_content":"` + museSeal + `"}`
	plainSummary := `{"type":"reasoning","id":"rs_plain","summary":[{"type":"summary_text","text":"plain"}]}`
	openaiSealed := `{"type":"reasoning","id":"rs_oa","summary":[],"encrypted_content":"` + openaiSeal + `"}`

	t.Run("muse sealed empty summary before assistant message and tool", func(t *testing.T) {
		body := `{"model":"alias","stream":true,"input":[{"type":"message","role":"user","content":"hello"},` + museEmpty + `,` + asstMsg + `,` + call + `,` + out + `]}`
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Set("api_key_id", 7)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		Handler(inbound.InboundTypeOpenAIResponse, c)
		if recorder.Code != http.StatusOK || len(wires) != 1 {
			t.Fatalf("HTTP %d, wires=%d, body=%s", recorder.Code, len(wires), recorder.Body)
		}
		input := gjson.GetBytes(<-wires, "input")
		if input.Get("#.type").Raw != `["message","reasoning","message","function_call","function_call_output"]` ||
			!reflect.DeepEqual(input.Get("1").Value(), gjson.Parse(museEmpty).Value()) {
			t.Fatalf("lost or altered sealed reasoning before assistant message: %s", input.Raw)
		}
	})

	t.Run("muse sealed empty summary before function_call", func(t *testing.T) {
		body := `{"model":"alias","stream":true,"input":[{"type":"message","role":"user","content":"hello"},` + museEmpty + `,` + call + `,` + out + `]}`
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Set("api_key_id", 7)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		Handler(inbound.InboundTypeOpenAIResponse, c)
		if recorder.Code != http.StatusOK || len(wires) != 1 {
			t.Fatalf("HTTP %d, wires=%d, body=%s", recorder.Code, len(wires), recorder.Body)
		}
		input := gjson.GetBytes(<-wires, "input")
		if input.Get("#.type").Raw != `["message","reasoning","function_call","function_call_output"]` ||
			!reflect.DeepEqual(input.Get("1").Value(), gjson.Parse(museEmpty).Value()) {
			t.Fatalf("lost or altered sealed reasoning before function_call: %s", input.Raw)
		}
	})

	t.Run("muse sealed with summary keeps both summary and encrypted_content", func(t *testing.T) {
		body := `{"model":"alias","stream":true,"input":[{"type":"message","role":"user","content":"hello"},` + museWithSummary + `,` + asstMsg + `,` + call + `,` + out + `]}`
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Set("api_key_id", 7)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		Handler(inbound.InboundTypeOpenAIResponse, c)
		if recorder.Code != http.StatusOK || len(wires) != 1 {
			t.Fatalf("HTTP %d, wires=%d, body=%s", recorder.Code, len(wires), recorder.Body)
		}
		input := gjson.GetBytes(<-wires, "input")
		if input.Get("#.type").Raw != `["message","reasoning","message","function_call","function_call_output"]` ||
			!reflect.DeepEqual(input.Get("1").Value(), gjson.Parse(museWithSummary).Value()) {
			t.Fatalf("stripped encrypted_content or altered summary: %s", input.Raw)
		}
	})

	t.Run("mixed openai muse plaintext cross-provider and empty signatures", func(t *testing.T) {
		body := `{"model":"alias","stream":true,"input":[
			{"type":"message","role":"user","content":"hello"},
			` + openaiSealed + `,
			` + museEmpty + `,
			{"type":"reasoning","id":"rs_anth_drop","summary":[],"encrypted_content":"` + anthropicSig + `"},
			{"type":"reasoning","id":"rs_anth_text","summary":[{"type":"summary_text","text":"anth plain"}],"encrypted_content":"` + anthropicSig + `"},
			{"type":"reasoning","id":"rs_gem_drop","summary":[],"encrypted_content":"` + geminiSig + `"},
			{"type":"reasoning","id":"rs_empty_drop","summary":[],"encrypted_content":""},
			{"type":"reasoning","id":"rs_blank_text","summary":[{"type":"summary_text","text":"blank plain"}],"encrypted_content":"   "},
			` + plainSummary + `,
			` + museWithSummary + `,
			` + call + `,
			` + out + `
		]}`
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Set("api_key_id", 7)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		Handler(inbound.InboundTypeOpenAIResponse, c)
		if recorder.Code != http.StatusOK || len(wires) != 1 {
			t.Fatalf("HTTP %d, wires=%d, body=%s", recorder.Code, len(wires), recorder.Body)
		}
		input := gjson.GetBytes(<-wires, "input")
		for path, want := range map[string]string{
			"#.type":              `["message","reasoning","reasoning","reasoning","reasoning","reasoning","reasoning","function_call","function_call_output"]`,
			"1.id":                "rs_oa",
			"1.encrypted_content": openaiSeal,
			"2.encrypted_content": museSeal,
			"2.summary":           `[]`,
			"3.id":                "rs_anth_text",
			"3.summary.0.text":    "anth plain",
			"4.id":                "rs_blank_text",
			"4.summary.0.text":    "blank plain",
			"5.id":                "rs_plain",
			"5.summary.0.text":    "plain",
			"6.id":                "rs_muse",
			"6.encrypted_content": museSeal,
			"6.summary.#.text":    `["plan"," check"]`,
		} {
			if got := input.Get(path).String(); got != want {
				t.Errorf("%s = %s, want %s (full: %s)", path, got, want, input.Raw)
			}
		}
		if input.Get("3.encrypted_content").Exists() || input.Get("4.encrypted_content").Exists() ||
			strings.Contains(input.Raw, anthropicSig) || strings.Contains(input.Raw, geminiSig) {
			t.Fatalf("leaked cross-provider or blank signature: %s", input.Raw)
		}
	})
}

func TestHandlerResponsesSealedReasoningReplay(t *testing.T) {
	resetResponsesReplayStore()
	t.Cleanup(resetResponsesReplayStore)

	museSeal := "Q-PaDgETxCvUYGtVjm_" + strings.Repeat("AbCdEf0123456789-_", 16)
	var turns atomic.Int32
	turn2Wire := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		turn := turns.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if turn == 1 {
			_, _ = io.WriteString(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_muse_1\",\"object\":\"response\",\"status\":\"in_progress\",\"output\":[]}}\n\n"+
				"data: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"reasoning\",\"id\":\"rs_muse_1\",\"summary\":[]}}\n\n"+
				"data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"reasoning\",\"id\":\"rs_muse_1\",\"summary\":[],\"encrypted_content\":\""+museSeal+"\"}}\n\n"+
				"data: {\"type\":\"response.output_item.added\",\"output_index\":1,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"lookup\",\"arguments\":\"\"}}\n\n"+
				"data: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc_1\",\"output_index\":1,\"delta\":\"{}\"}\n\n"+
				"data: {\"type\":\"response.output_item.done\",\"output_index\":1,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"lookup\",\"arguments\":\"{}\"}}\n\n"+
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_muse_1\",\"object\":\"response\",\"status\":\"completed\",\"output\":[{\"type\":\"reasoning\",\"id\":\"rs_muse_1\",\"summary\":[],\"encrypted_content\":\""+museSeal+"\"},{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"lookup\",\"arguments\":\"{}\"}]}}\n\n")
			return
		}
		turn2Wire <- body
		_, _ = io.WriteString(w, `data: {"type":"response.created","response":{"id":"resp_muse_2","object":"response","status":"in_progress","output":[]}}

data: {"type":"response.output_text.delta","delta":"done"}

data: {"type":"response.completed","response":{"id":"resp_muse_2","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}}

`)
	}))
	defer server.Close()

	setupResponsesReasoningRoute(t, server.URL)

	for i, reqBody := range []string{
		`{"model":"alias","stream":true,"input":[{"type":"message","role":"user","content":"hello"}]}`,
		`{"model":"alias","stream":true,"previous_response_id":"resp_muse_1","input":[{"type":"function_call_output","call_id":"call_1","output":"ok"}]}`,
	} {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Set("api_key_id", 7)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(reqBody))
		c.Request.Header.Set("Content-Type", "application/json")
		Handler(inbound.InboundTypeOpenAIResponse, c)
		if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "response.completed") {
			t.Fatalf("turn %d: HTTP %d body=%s", i+1, recorder.Code, recorder.Body)
		}
		if i == 0 && !strings.Contains(recorder.Body.String(), museSeal) {
			t.Fatalf("turn 1 SSE lost third-party sealed reasoning: %s", recorder.Body)
		}
	}

	wire := gjson.ParseBytes(<-turn2Wire)
	if wire.Get("previous_response_id").Exists() ||
		wire.Get("input.#.type").Raw != `["message","reasoning","function_call","function_call_output"]` ||
		wire.Get("input.1.id").String() != "rs_muse_1" ||
		wire.Get("input.1.encrypted_content").String() != museSeal ||
		wire.Get("input.1.summary").Raw != `[]` ||
		wire.Get("input.#.call_id").Raw != `["call_1","call_1"]` {
		t.Fatalf("turn 2 replay lost third-party sealed reasoning: %s", wire.Raw)
	}
}
