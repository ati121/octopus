package relay

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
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
