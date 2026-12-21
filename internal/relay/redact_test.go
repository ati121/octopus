package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/bestruirui/octopus/internal/redact"
	"github.com/bestruirui/octopus/internal/relay/balancer"
	"github.com/bestruirui/octopus/internal/transformer/inbound"
	transformerModel "github.com/bestruirui/octopus/internal/transformer/model"
	"github.com/bestruirui/octopus/internal/transformer/outbound"
	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/tidwall/gjson"
)

func assertRedactedRelayLog(t *testing.T, ctx context.Context, group, value string) {
	t.Helper()
	result, err := op.RelayLogListWithFilter(ctx, op.RelayLogListFilter{Limit: 1, IncludeContent: true})
	if err != nil || len(result.Logs) != 1 {
		t.Fatalf("missing log for %s: %v", group, err)
	}
	entry := result.Logs[0]
	if entry.RequestModelName != group || !entry.Success || entry.Redaction == nil || entry.Redaction.MaskedCount != 1 || entry.Redaction.RestoredCount < 1 {
		t.Fatalf("unexpected %s log: %+v", group, entry.Redaction)
	}
	if !redact.HasPlaceholder(entry.RequestContent) || strings.Contains(entry.RequestContent+entry.RequestPreview+entry.ResponseContent, value) {
		t.Fatalf("unprotected %s log", group)
	}
}

func TestRelayRedactInterleavedResponsesAndSignedContent(t *testing.T) {
	ra, rec := newEmptyStreamTestAttempt(t, inbound.InboundTypeOpenAIResponse, transformerModel.APIFormatOpenAIResponse, outbound.OutboundTypeOpenAIResponse)
	v := redact.NewVault(nil)
	a := v.Placeholder("TERM", "", "first-value", false)
	b := v.Placeholder("TERM", "", "second-value", false)
	delta := func(id, text string) *httpclient.StreamEvent {
		return &httpclient.StreamEvent{Data: []byte(`{"type":"response.output_text.delta","item_id":"` + id + `","delta":"` + text + `"}`)}
	}
	final := `{"type":"response.completed","response":{"output":[{"type":"reasoning","encrypted_content":"` + a + `"},{"type":"thinking","signature":"` + b + `","thinking":"` + a + `"},{"type":"message","content":[{"type":"output_text","text":"` + b + `"}]}]}}`
	events := []*httpclient.StreamEvent{delta("a", a[:9]), delta("b", b[:9]), delta("b", b[9:]), delta("a", a[9:]), {Data: []byte(final)}}
	if err := ra.writePipelineStream(t.Context(), streams.SliceStream(events), v); err != nil {
		t.Fatal(err)
	}
	var frames []string
	for line := range strings.SplitSeq(rec.Body.String(), "\n") {
		if data, ok := strings.CutPrefix(line, "data:"); ok {
			frames = append(frames, strings.TrimSpace(data))
		}
	}
	if len(frames) != len(events) {
		t.Fatalf("lost or duplicated frames: %q", frames)
	}
	for i, want := range []string{"a:", "b:", "b:second-value", "a:first-value"} {
		if got := gjson.Get(frames[i], "item_id").String() + ":" + gjson.Get(frames[i], "delta").String(); got != want {
			t.Fatalf("frame %d: %q, want %q", i, got, want)
		}
	}
	if frames[4] != strings.Replace(final, `"text":"`+b+`"`, `"text":"second-value"`, 1) || string(events[4].Data) != final {
		t.Fatalf("changed signed or source data: %s", frames[4])
	}
	if r := ra.metrics.Redaction; r == nil || r.RestoredCount != 3 || r.UnresolvedCount != 0 {
		t.Fatalf("restore stats: %+v", r)
	}
}

func TestRelayRedactWebSocket(t *testing.T) {
	ctx, cancel := context.WithTimeout(setupRelayTestDB(t), 8*time.Second)
	defer cancel()
	if err := op.SettingSetString(model.SettingKeyResponsesWSEnabled, "true"); err != nil {
		t.Fatal(err)
	}
	if err := op.SettingSetString(model.SettingKeyRedactWords, `["ws-private"]`); err != nil {
		t.Fatal(err)
	}
	ph := op.NewRedactVault().Placeholder("TERM", "", "ws-private", true)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		conn.SetReadLimit(128 << 10)
		_, data, err := conn.Read(ctx)
		if err != nil || !strings.Contains(gjson.GetBytes(data, "input").Raw, ph) || bytes.Contains(data, []byte("ws-private")) {
			t.Errorf("unexpected upstream frame: %s, %v", data, err)
			return
		}
		for _, frame := range []string{
			`{"type":"response.created","response":{"id":"resp_redact","model":"gpt-4o"}}`,
			`{"type":"response.output_text.delta","item_id":"msg_test","output_index":0,"content_index":0,"delta":"` + ph[:6] + `"}`,
			`{"type":"response.output_text.delta","item_id":"msg_test","output_index":0,"content_index":0,"delta":"` + ph[6:] + `"}`,
			`{"type":"response.completed","response":{"id":"resp_redact","model":"gpt-4o","status":"completed","output":[{"type":"message","id":"msg_test","role":"assistant","content":[{"type":"output_text","text":"` + ph + `"}]}],"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}}`,
		} {
			if err := conn.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
				t.Error(err)
				return
			}
		}
	}))
	defer server.Close()
	ch := &model.Channel{Name: "privacy-ws", Enabled: true, Type: outbound.OutboundTypeOpenAIResponse, WSMode: model.ChannelWSModeTransform, Model: "gpt-4o", BaseUrls: []model.BaseUrl{{URL: server.URL + "/v1"}}, Keys: []model.ChannelKey{{Enabled: true, ChannelKey: "fixture"}}}
	ch.RequestZstd = true // Even large frames must remain JSON over WebSocket.
	if err := op.ChannelCreate(ch, ctx); err != nil {
		t.Fatal(err)
	}
	createSystemOneTestGroup(t, ch.Name, ch.ID, ch.Model)
	client, downstream := newTestWSConnPair(t)
	defer client.CloseNow()
	defer downstream.CloseNow()
	body := []byte(`{"type":"response.create","model":"privacy-ws","input":"ws-private ` + strings.Repeat("ws ", 12000) + `"}`)
	send := func() { processWSResponseCreate(ctx, downstream, body, 1, "on", "", "", "", "privacy-session", nil) }
	send()
	var text string
	for {
		_, data, err := client.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		kind := gjson.GetBytes(data, "type").String()
		if kind == "error" || bytes.Contains(data, []byte(ph)) {
			t.Fatalf("downstream WS frame: %s", data)
		}
		if kind == "response.output_text.delta" {
			text += gjson.GetBytes(data, "delta").String()
		}
		if kind == "response.completed" {
			break
		}
	}
	if text != "ws-private" || requests.Load() != 1 {
		t.Fatalf("restored WS delta: %q, calls: %d", text, requests.Load())
	}
	assertRedactedRelayLog(t, ctx, ch.Name, text)
	if err := op.SettingSetString(model.SettingKeyRedactActions, `{"TERM":"block"}`); err != nil {
		t.Fatal(err)
	}
	send()
	_, data, err := client.Read(ctx)
	if err != nil || !bytes.Contains(data, []byte("redaction_blocked")) || requests.Load() != 1 {
		t.Fatalf("WS block: %s err=%v calls=%d", data, err, requests.Load())
	}
}

func TestRelayRedactionEndToEndStreamAndPerChannelSwitch(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := setupRelayTestDB(t)

	secretKey := "sk-" + "proj-relaytestsecret0123456789abcd"
	var upstreamSeen atomic.Value

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		upstreamSeen.Store(string(bodyBytes))

		var req struct {
			Stream   bool `json:"stream"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(bodyBytes, &req)
		userMsg := ""
		for _, m := range req.Messages {
			if m.Role == "user" {
				userMsg = m.Content
			}
		}

		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			// Echo userMsg split across 3 chunks so any placeholder is split across SSE frames.
			n := len(userMsg)
			p1 := userMsg[:n/3]
			p2 := userMsg[n/3 : 2*n/3]
			p3 := userMsg[2*n/3:]
			for _, part := range []string{p1, p2, p3} {
				chunk, _ := json.Marshal(map[string]any{
					"id":      "chatcmpl-1",
					"object":  "chat.completion.chunk",
					"model":   "gpt-4o",
					"choices": []map[string]any{{"index": 0, "delta": map[string]any{"content": part}}},
				})
				_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
			}
			doneChunk, _ := json.Marshal(map[string]any{
				"id":      "chatcmpl-1",
				"object":  "chat.completion.chunk",
				"model":   "gpt-4o",
				"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
			})
			_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", doneChunk)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		respPayload, _ := json.Marshal(map[string]any{
			"id":      "chatcmpl-2",
			"object":  "chat.completion",
			"model":   "gpt-4o",
			"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": "echo: " + userMsg}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
		})
		_, _ = w.Write(respPayload)
	}))
	defer upstream.Close()

	apiKey := model.APIKey{ID: 41, Name: "redact-key", APIKey: "sk-octopus-redacttest", Enabled: true}
	if err := op.APIKeyCreate(&apiKey, ctx); err != nil {
		t.Fatal(err)
	}

	// Channel 1: inherit global
	chInherit := &model.Channel{
		Name: "ch-inherit", Type: outbound.OutboundTypeOpenAIChat, Enabled: true, Model: "gpt-4o",
		RedactMode: model.ChannelRedactModeInherit,
		BaseUrls:   []model.BaseUrl{{URL: upstream.URL + "/v1"}},
		Keys:       []model.ChannelKey{{Enabled: true, ChannelKey: "up-key"}},
	}
	if err := op.ChannelCreate(chInherit, ctx); err != nil {
		t.Fatal(err)
	}
	createSystemOneTestGroup(t, "model-inherit", chInherit.ID, "gpt-4o")

	// Channel 2: explicitly OFF (skip redaction even when global is ON)
	chOff := &model.Channel{
		Name: "ch-off", Type: outbound.OutboundTypeOpenAIChat, Enabled: true, Model: "gpt-4o",
		RedactMode: model.ChannelRedactModeOff,
		BaseUrls:   []model.BaseUrl{{URL: upstream.URL + "/v1"}},
		Keys:       []model.ChannelKey{{Enabled: true, ChannelKey: "up-key"}},
	}
	if err := op.ChannelCreate(chOff, ctx); err != nil {
		t.Fatal(err)
	}
	createSystemOneTestGroup(t, "model-off", chOff.ID, "gpt-4o")

	// Channel 3: explicitly ON (force redaction even when global is OFF)
	chOn := &model.Channel{
		Name: "ch-on", Type: outbound.OutboundTypeOpenAIChat, Enabled: true, Model: "gpt-4o",
		RedactMode: model.ChannelRedactModeOn,
		BaseUrls:   []model.BaseUrl{{URL: upstream.URL + "/v1"}},
		Keys:       []model.ChannelKey{{Enabled: true, ChannelKey: "up-key"}},
	}
	if err := op.ChannelCreate(chOn, ctx); err != nil {
		t.Fatal(err)
	}
	createSystemOneTestGroup(t, "model-on", chOn.ID, "gpt-4o")

	send := func(modelName string, stream bool, apiKeyMode string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{
			"model":    modelName,
			"stream":   stream,
			"messages": []map[string]string{{"role": "user", "content": "my token is " + secretKey}},
		})
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Set("api_key_id", apiKey.ID)
		c.Set("redact_mode", apiKeyMode)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		Handler(inbound.InboundTypeOpenAIChat, c)
		return rec
	}

	// 1. Global OFF + channel ON -> must mask upstream and restore client (stream)
	if err := op.SettingSetString(model.SettingKeyRedactEnabled, "false"); err != nil {
		t.Fatal(err)
	}
	rec := send("model-on", true, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("channel-on status=%d body=%s", rec.Code, rec.Body.String())
	}
	seen := upstreamSeen.Load().(string)
	if strings.Contains(seen, secretKey) {
		t.Fatalf("channel redact_mode=on leaked secret to upstream: %s", seen)
	}
	if !strings.Contains(seen, redact.PlaceholderNote) {
		t.Fatalf("expected placeholder note in upstream request: %s", seen)
	}
	if !strings.Contains(rec.Body.String(), secretKey) {
		t.Fatalf("streaming response did not restore secret: %s", rec.Body.String())
	}

	// Verify latest log stores redacted request content + Redaction summary
	logs, err := op.RelayLogListWithFilter(ctx, op.RelayLogListFilter{Limit: 1, IncludeContent: true})
	if err != nil || len(logs.Logs) == 0 {
		t.Fatalf("failed to load log: err=%v len=%d", err, len(logs.Logs))
	}
	latest := logs.Logs[0]
	if strings.Contains(latest.RequestContent, secretKey) || strings.Contains(latest.RequestPreview, secretKey) {
		t.Fatalf("relay log leaked plaintext secret: content=%s preview=%s", latest.RequestContent, latest.RequestPreview)
	}
	if latest.Redaction == nil || latest.Redaction.MaskedCount != 1 || latest.Redaction.RestoredCount != 1 {
		t.Fatalf("unexpected log redaction summary: %+v", latest.Redaction)
	}

	// 2. Global ON + channel OFF -> must send unmasked verbatim
	if err := op.SettingSetString(model.SettingKeyRedactEnabled, "true"); err != nil {
		t.Fatal(err)
	}
	rec = send("model-off", false, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("channel-off status=%d body=%s", rec.Code, rec.Body.String())
	}
	seen = upstreamSeen.Load().(string)
	if !strings.Contains(seen, secretKey) {
		t.Fatalf("channel redact_mode=off should send plaintext upstream: %s", seen)
	}
	if strings.Contains(seen, redact.PlaceholderNote) {
		t.Fatalf("channel redact_mode=off should not inject note: %s", seen)
	}

	// 3. Global ON + channel inherit + API key OFF -> skips redaction
	rec = send("model-inherit", false, "off")
	if rec.Code != http.StatusOK {
		t.Fatalf("apikey-off status=%d", rec.Code)
	}
	if !strings.Contains(upstreamSeen.Load().(string), secretKey) {
		t.Fatalf("apikey redact_mode=off should skip redaction on inherit channel")
	}

	// 4. Global ON + channel inherit -> non-stream masks & restores cleanly
	rec = send("model-inherit", false, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("inherit status=%d", rec.Code)
	}
	if strings.Contains(upstreamSeen.Load().(string), secretKey) {
		t.Fatalf("global-on + inherit channel leaked secret upstream")
	}
	if !strings.Contains(rec.Body.String(), secretKey) {
		t.Fatalf("non-stream response did not restore secret: %s", rec.Body.String())
	}
}

func TestRelayRedactionBlockFailsClosedWithoutFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := setupRelayTestDB(t)
	if err := op.SettingSetString(model.SettingKeyCircuitBreakerEnabled, "true"); err != nil {
		t.Fatal(err)
	}
	balancer.ClearCircuitBreakers()
	t.Cleanup(balancer.ClearCircuitBreakers)

	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	apiKey := model.APIKey{ID: 42, Name: "block-key", APIKey: "sk-octopus-blocktest", Enabled: true}
	if err := op.APIKeyCreate(&apiKey, ctx); err != nil {
		t.Fatal(err)
	}

	// Primary channel: redact ON. Secondary fallback channel: redact OFF.
	// When primary blocks, Octopus MUST NOT fail over to secondary!
	ch1 := &model.Channel{
		Name: "ch-primary-block", Type: outbound.OutboundTypeOpenAIChat, Enabled: true, Model: "gpt-4o",
		RedactMode: model.ChannelRedactModeOn,
		BaseUrls:   []model.BaseUrl{{URL: upstream.URL + "/v1"}},
		Keys:       []model.ChannelKey{{Enabled: true, ChannelKey: "k1"}},
	}
	ch2 := &model.Channel{
		Name: "ch-fallback-off", Type: outbound.OutboundTypeOpenAIChat, Enabled: true, Model: "gpt-4o",
		RedactMode: model.ChannelRedactModeOff,
		BaseUrls:   []model.BaseUrl{{URL: upstream.URL + "/v1"}},
		Keys:       []model.ChannelKey{{Enabled: true, ChannelKey: "k2"}},
	}
	if err := op.ChannelCreate(ch1, ctx); err != nil {
		t.Fatal(err)
	}
	if err := op.ChannelCreate(ch2, ctx); err != nil {
		t.Fatal(err)
	}
	group := &model.Group{
		Name: "block-model",
		Mode: model.GroupModeFailover,
		Items: []model.GroupItem{
			{ChannelID: ch1.ID, ModelName: "gpt-4o", Priority: 1, Weight: 1},
			{ChannelID: ch2.ID, ModelName: "gpt-4o", Priority: 2, Weight: 1},
		},
	}
	if err := op.GroupCreate(group, ctx); err != nil {
		t.Fatal(err)
	}

	if err := op.SettingSetString(model.SettingKeyRedactActions, `{"API_KEY":"block"}`); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = op.SettingSetString(model.SettingKeyRedactActions, `{}`) }()

	secretKey := "ghp_" + "blockfailclosedtest1234567890"
	body, _ := json.Marshal(map[string]any{
		"model":    "block-model",
		"messages": []map[string]string{{"role": "user", "content": "leak " + secretKey}},
	})
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Set("api_key_id", apiKey.ID)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	Handler(inbound.InboundTypeOpenAIChat, c)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on redaction block, got %d body=%s", rec.Code, rec.Body.String())
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("blocked request must never reach upstream (or failover), hits=%d", upstreamHits.Load())
	}
	if strings.Contains(rec.Body.String(), secretKey) {
		t.Fatalf("block error leaked secret: %s", rec.Body.String())
	}
	logs, err := op.RelayLogListWithFilter(ctx, op.RelayLogListFilter{Limit: 1, IncludeContent: true})
	if err != nil || len(logs.Logs) == 0 {
		t.Fatalf("expected blocked log entry")
	}
	if logs.Logs[0].Redaction == nil || !logs.Logs[0].Redaction.Blocked {
		t.Fatalf("expected Redaction.Blocked=true in log, got %+v", logs.Logs[0].Redaction)
	}
	if strings.Contains(logs.Logs[0].RequestContent, secretKey) {
		t.Fatalf("blocked log leaked plaintext secret: %s", logs.Logs[0].RequestContent)
	}

	// A valid JSON override deeper than the masker's limit fails after routing.
	deep := `{"nested":` + strings.Repeat("[", 260) + `0` + strings.Repeat("]", 260) + `}`
	if _, err := op.ChannelUpdate(&model.ChannelUpdateRequest{ID: ch1.ID, ParamOverride: &deep}, ctx); err != nil {
		t.Fatal(err)
	}
	if err := op.SettingSetString(model.SettingKeyRedactActions, `{}`); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(rec)
	c.Set("api_key_id", apiKey.ID)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	Handler(inbound.InboundTypeOpenAIChat, c)
	if rec.Code != http.StatusServiceUnavailable || upstreamHits.Load() != 0 || strings.Contains(rec.Body.String(), secretKey) {
		t.Fatalf("expected local 503 without retry, got %d, hits %d", rec.Code, upstreamHits.Load())
	}
	logs, err = op.RelayLogListWithFilter(ctx, op.RelayLogListFilter{Limit: 1, IncludeContent: true})
	if err != nil || len(logs.Logs) != 1 || logs.Logs[0].StatusCode != 503 || logs.Logs[0].TotalAttempts != 1 {
		t.Fatal("missing single local failure log")
	}
	if snapshots := balancer.ListCircuitSnapshots(); len(snapshots) != 0 {
		t.Fatalf("local redaction errors penalized a channel: %+v", snapshots)
	}
}

func TestRelayRedactLogLifecycle(t *testing.T) {
	ctx := setupRelayTestDB(t)
	const value = "private-marker-abcdef"
	if err := op.SettingSetString(model.SettingKeyRedactWords, `["`+value+`"]`); err != nil {
		t.Fatal(err)
	}
	ch := &model.Channel{Name: "redact-logs", Type: outbound.OutboundTypeOpenAIChat, Enabled: true, RedactMode: model.ChannelRedactModeOn, Model: "native"}
	if err := op.ChannelCreate(ch, ctx); err != nil {
		t.Fatal(err)
	}
	group := model.Group{Items: []model.GroupItem{{ChannelID: ch.ID, ModelName: ch.Model}}}
	for _, canceled := range []bool{false, true} {
		text := "say " + value
		req := &transformerModel.InternalLLMRequest{Request: transformerModel.Request{Messages: []transformerModel.Message{{Role: "user", Content: transformerModel.MessageContent{Content: &text}}}}}
		raw := []byte(`{"messages":[{"role":"user","content":"` + text + `"},{"type":"thinking","thinking":"` + value + `","signature":"signed"}]}`)
		m := NewRelayMetrics(0, "privacy", raw, req, "")
		m.protectLog(group, "off")
		m.StartLog(ctx)
		check := func(processing bool) *model.RelayLog {
			t.Helper()
			entry, err := op.RelayLogGet(ctx, m.LogID)
			if err != nil || entry == nil || entry.Processing != processing || !redact.HasPlaceholder(entry.RequestPreview) {
				t.Fatalf("unexpected log state: %+v err=%v", entry, err)
			}
			data, err := json.Marshal(entry)
			if err != nil || bytes.Contains(data, []byte("private-")) {
				t.Fatalf("unmasked log or truncated prefix: processing=%v err=%v", processing, err)
			}
			return entry
		}
		check(true)
		m.SetFirstTokenTime(m.StartTime.Add(10 * time.Millisecond))
		check(true)
		m.ResetAttemptResponse()
		longText := strings.Repeat("x", 8192-10) + " " + value
		m.InternalResponse = &transformerModel.InternalLLMResponse{Response: transformerModel.Response{Choices: []transformerModel.Choice{{Message: &transformerModel.Message{Role: "assistant", Content: transformerModel.MessageContent{Content: &longText}, Reasoning: &text}}}}}
		err := fmt.Errorf("upstream: %s", value)
		if canceled {
			err = context.Canceled
		}
		m.Save(ctx, false, err, []model.ChannelAttempt{{Status: model.AttemptFailed, Msg: "retry " + value}, {Status: model.AttemptFailed, Msg: value}})
		entry := check(false)
		if !redact.HasPlaceholder(entry.RequestContent) || !redact.HasPlaceholder(entry.ResponseContent) || len(entry.Attempts) != 2 || !redact.HasPlaceholder(entry.Attempts[0].Msg) {
			t.Fatal("missing protected log details after retry")
		}
		if canceled && entry.StatusCode != statusClientClosedRequest || !canceled && !redact.HasPlaceholder(entry.Error) {
			t.Fatalf("incorrect final outcome: %d %s", entry.StatusCode, entry.Error)
		}
	}
}

func TestRelayRedactOverrideIsolationAndWarn(t *testing.T) {
	ctx := setupRelayTestDB(t)
	if err := op.SaveRedactSettings(ctx, []model.Setting{
		{Key: model.SettingKeyRedactWords, Value: `["first-value","second-value","override-value"]`},
		{Key: model.SettingKeyRedactRules, Value: `[{"kind":"NOTICE","pattern":"warn-only"}]`},
		{Key: model.SettingKeyRedactActions, Value: `{"NOTICE":"warn"}`},
	}); err != nil {
		t.Fatal(err)
	}
	first := op.NewRedactVault().Placeholder("TERM", "", "first-value", true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		msg := gjson.GetBytes(body, `messages.#(role=="user").content`).String()
		override := gjson.GetBytes(body, "metadata.memo").String()
		if !redact.HasPlaceholder(override) || !redact.HasPlaceholder(msg) || !strings.Contains(msg, "warn-only") || bytes.Contains(body, []byte("-value")) {
			t.Errorf("incorrect wire masking: %s", body)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"reply","object":"chat.completion","model":"native","choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}]}`, msg+" "+override+" "+first)
	}))
	defer server.Close()
	ch := &model.Channel{Name: "privacy", Enabled: true, Type: outbound.OutboundTypeOpenAIChat, Model: "native", RedactMode: model.ChannelRedactModeOn, ParamOverride: stringPtr(`{"metadata":{"memo":"override-value"}}`), BaseUrls: []model.BaseUrl{{URL: server.URL + "/v1"}}, Keys: []model.ChannelKey{{Enabled: true, ChannelKey: "fixture"}}}
	if err := op.ChannelCreate(ch, ctx); err != nil {
		t.Fatal(err)
	}
	createSystemOneTestGroup(t, "privacy", ch.ID, "native")
	for i, value := range []string{"first-value", "second-value"} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Set("redact_mode", "off")
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"privacy","messages":[{"role":"user","content":"`+value+` warn-only"}]}`))
		c.Request.Header.Set("Content-Type", "application/json")
		Handler(inbound.InboundTypeOpenAIChat, c)
		last := "first-value"
		if i == 1 {
			last = first
		}
		if rec.Code != 200 || gjson.GetBytes(rec.Body.Bytes(), "choices.0.message.content").String() != value+" warn-only override-value "+last {
			t.Fatalf("request %d: %s", i, rec.Body.String())
		}
		logs, err := op.RelayLogListWithFilter(ctx, op.RelayLogListFilter{Limit: 1, IncludeContent: true})
		if err != nil || len(logs.Logs) != 1 {
			t.Fatal("missing request log")
		}
		entry := logs.Logs[0]
		if entry.Redaction == nil || entry.Redaction.WarnedCount != 1 || entry.Redaction.UnresolvedCount != i || strings.Contains(entry.RequestPreview+entry.RequestContent+entry.ResponseContent, "warn-only") {
			t.Fatalf("warning log: %+v", entry.Redaction)
		}
	}
}
