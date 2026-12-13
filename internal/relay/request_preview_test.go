package relay

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/bestruirui/octopus/internal/transformer/inbound"
	"github.com/bestruirui/octopus/internal/transformer/outbound"
	"github.com/gin-gonic/gin"
)

func TestRequestPreviewWithLongContext(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := setupRelayTestDB(t)
	calls := make(chan systemOneUpstreamCall, 2)
	server := newSystemOneTestUpstream(t, calls)
	defer server.Close()
	channel := &model.Channel{
		Name: "preview", Type: outbound.OutboundTypeOpenAIChat, Enabled: true, Model: "gpt-4o",
		BaseUrls: []model.BaseUrl{{URL: server.URL + "/v1"}},
		Keys:     []model.ChannelKey{{Enabled: true, ChannelKey: "test-key"}},
	}
	if err := op.ChannelCreate(channel, ctx); err != nil {
		t.Fatal(err)
	}
	createSystemOneTestGroup(t, "preview", channel.ID, channel.Model)
	const question = "这是本轮最后的问题，请保留完整。"
	t.Run("HTTP", func(t *testing.T) {
		contextText := "# 上下文\n\n" + strings.Repeat("长文本", 6000)
		body, err := json.Marshal(map[string]any{
			"model": "preview",
			"messages": []map[string]string{
				{"role": "user", "content": "上一轮"},
				{"role": "assistant", "content": "答复"},
				{"role": "user", "content": contextText},
				{"role": "user", "content": question},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		events := op.RelayLogSubscribeWithContent(false)
		defer op.RelayLogUnsubscribe(events)
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Set("api_key_id", 7)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		Handler(inbound.InboundTypeOpenAIChat, c)
		if recorder.Code != http.StatusOK || len(calls) != 1 {
			t.Fatalf("unexpected relay response: status=%d calls=%d", recorder.Code, len(calls))
		}
		var messages []struct{ Content string }
		if err := json.Unmarshal((<-calls).body["messages"], &messages); err != nil {
			t.Fatal(err)
		}
		if len(messages) != 4 || messages[2].Content != contextText || messages[3].Content != question {
			t.Fatal("upstream lost part of the original request")
		}
		if len(events) == 0 {
			t.Fatal("no log events")
		}
		event := <-events
		if event.RequestPreview != "" || event.RequestPreviewGap != 0 {
			t.Fatal("lightweight stream included preview data")
		}
		detail, err := op.RelayLogGet(ctx, event.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !detail.Success || !strings.Contains(detail.RequestContent, `"_truncated":true`) || strings.Contains(detail.RequestContent, question) {
			t.Fatal("expected a completed log with only the JSON prefix saved")
		}
		preview := detail.RequestPreview
		if detail.RequestPreviewGap <= 0 || detail.RequestPreviewGap != strings.Index(preview, "\n\n...[truncated]\n\n") {
			t.Fatalf("wrong preview gap at byte %d", detail.RequestPreviewGap)
		}
		if !strings.HasPrefix(preview, "# 上下文\n\n") || !strings.HasSuffix(preview, "\n\n"+question) || len(preview) > op.RelayLogRequestPreviewMaxBytes {
			t.Fatalf("wrong current turn in %d-byte preview", len(preview))
		}
	})
	t.Run("WebSocket replay", func(t *testing.T) {
		body := []byte(`{"model":"preview","input":[{"role":"user","content":[{"type":"input_text","text":"` + question + `"}]}]}`)
		adapter := inbound.Get(inbound.InboundTypeOpenAIResponse)
		original, err := adapter.TransformRequest(ctx, body)
		if err != nil {
			t.Fatal(err)
		}
		state := &wsConversationState{ReplayWindowItems: json.RawMessage(`[{"role":"user","content":"history"}]`)}
		replay := state.BuildReplayRequest(original)
		if replay == nil {
			t.Fatal("failed to build replay")
		}
		req, _, err := newWSRelayRequest(ctx, nil, adapter, 7, "preview", replay, original, nil, body)
		if err != nil {
			t.Fatal(err)
		}
		if req.metrics.RequestPreview != question {
			t.Fatalf("WS preview = %q, want original turn", req.metrics.RequestPreview)
		}
	})
}
