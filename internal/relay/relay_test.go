package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	dbpkg "github.com/bestruirui/octopus/internal/db"
	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/bestruirui/octopus/internal/relay/balancer"
	"github.com/bestruirui/octopus/internal/transformer/axon"
	"github.com/bestruirui/octopus/internal/transformer/inbound"
	transformerModel "github.com/bestruirui/octopus/internal/transformer/model"
	"github.com/bestruirui/octopus/internal/transformer/outbound"
	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

func TestParseRequestReturnsBadRequestForInvalidPayload(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":`))
	_, _, _, err := parseRequest(inbound.InboundTypeOpenAIResponse, c)
	if err == nil {
		t.Fatal("expected invalid payload error")
	}
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
}

func TestParseRequestAcceptsRerankPayload(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	body := `{"model":"Pro/BAAI/bge-reranker-v2-m3","query":"octopus","documents":["first","second"],"top_n":1}`
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/rerank?trace=1", strings.NewReader(body))

	rawBody, request, adapter, err := parseRequest(inbound.InboundTypeRerank, c)
	if err != nil {
		t.Fatalf("parseRequest returned error: %v", err)
	}
	if string(rawBody) != body {
		t.Fatalf("expected raw request body to be preserved, got %s", rawBody)
	}
	if request.Model != "Pro/BAAI/bge-reranker-v2-m3" || request.APIFormat != transformerModel.APIFormatRerank {
		t.Fatalf("unexpected rerank request: %+v", request)
	}
	if request.Query.Get("trace") != "1" {
		t.Fatalf("expected query parameters to be preserved, got %v", request.Query)
	}
	if adapter == nil {
		t.Fatal("expected rerank inbound adapter")
	}
}

func TestChannelTypeCompatibilitySeparatesChatEmbeddingAndRerank(t *testing.T) {
	chatRequest := &transformerModel.InternalLLMRequest{Request: transformerModel.Request{Model: "chat-model",
		Messages: []transformerModel.Message{{Role: "user"}}},
	}
	embeddingRequest := &transformerModel.InternalLLMRequest{Request: transformerModel.Request{Model: "embedding-model", Embedding: &llm.EmbeddingRequest{Input: llm.EmbeddingInput{StringArray: []string{"hello"}}}}}
	rerankRequest := &transformerModel.InternalLLMRequest{Request: transformerModel.Request{Model: "rerank-model", Rerank: &llm.RerankRequest{Query: "q", Documents: []string{"d"}}}}
	systemOneRequest := &transformerModel.InternalLLMRequest{Request: transformerModel.Request{Model: "jev-latest",

		RequestType: llm.RequestTypeSystemOne,
		APIFormat:   llm.APIFormatTypeSafeSystemOne,
		SystemOne:   &llm.SystemOneRequest{State: "s"}},
	}
	decisionsRequest := &transformerModel.InternalLLMRequest{Request: transformerModel.Request{Model: "gpt-6-luna", Decisions: &llm.DecisionsRequest{Body: []byte(`{"input":"i","questions":[{"type":"choice"}]}`)}}}

	tests := []struct {
		name        string
		request     *transformerModel.InternalLLMRequest
		channelType outbound.OutboundType
		compatible  bool
	}{
		{name: "chat to chat", request: chatRequest, channelType: outbound.OutboundTypeOpenAIChat, compatible: true},
		{name: "chat to embedding", request: chatRequest, channelType: outbound.OutboundTypeOpenAIEmbedding},
		{name: "chat to rerank", request: chatRequest, channelType: outbound.OutboundTypeRerank},
		{name: "embedding to embedding", request: embeddingRequest, channelType: outbound.OutboundTypeOpenAIEmbedding, compatible: true},
		{name: "embedding to chat", request: embeddingRequest, channelType: outbound.OutboundTypeOpenAIChat},
		{name: "embedding to rerank", request: embeddingRequest, channelType: outbound.OutboundTypeRerank},
		{name: "rerank to rerank", request: rerankRequest, channelType: outbound.OutboundTypeRerank, compatible: true},
		{name: "rerank to chat", request: rerankRequest, channelType: outbound.OutboundTypeOpenAIChat},
		{name: "rerank to embedding", request: rerankRequest, channelType: outbound.OutboundTypeOpenAIEmbedding},
		{name: "chat to system one", request: chatRequest, channelType: outbound.OutboundTypeSystemOne},
		{name: "embedding to system one", request: embeddingRequest, channelType: outbound.OutboundTypeSystemOne},
		{name: "rerank to system one", request: rerankRequest, channelType: outbound.OutboundTypeSystemOne},
		{name: "system one to system one", request: systemOneRequest, channelType: outbound.OutboundTypeSystemOne, compatible: true},
		{name: "system one to chat", request: systemOneRequest, channelType: outbound.OutboundTypeOpenAIChat},
		{name: "system one to response", request: systemOneRequest, channelType: outbound.OutboundTypeOpenAIResponse},
		{name: "system one to rerank", request: systemOneRequest, channelType: outbound.OutboundTypeRerank},
		{name: "decisions to decisions", request: decisionsRequest, channelType: outbound.OutboundTypeDecisions, compatible: true},
		{name: "decisions to chat", request: decisionsRequest, channelType: outbound.OutboundTypeOpenAIChat},
		{name: "decisions to response", request: decisionsRequest, channelType: outbound.OutboundTypeOpenAIResponse},
		{name: "decisions to system one", request: decisionsRequest, channelType: outbound.OutboundTypeSystemOne},
		{name: "chat to decisions", request: chatRequest, channelType: outbound.OutboundTypeDecisions},
		{name: "system one to decisions", request: systemOneRequest, channelType: outbound.OutboundTypeDecisions},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reason := channelTypeIncompatibilityReason(tt.request, tt.channelType)
			if tt.compatible && reason != "" {
				t.Fatalf("expected compatible channel, got %q", reason)
			}
			if !tt.compatible && reason == "" {
				t.Fatal("expected incompatible channel")
			}
		})
	}
}

func TestHandleStreamResponsePassthroughAnthropicPreservesRawSSE(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rawSSE := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-haiku-4-5-20251001","content":[]}}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}`,
		"",
		"event: content_block_stop",
		`data: {"type":"content_block_stop","index":0}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n") + "\n"

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	internalReq := &transformerModel.InternalLLMRequest{Request: transformerModel.Request{Messages: []transformerModel.Message{{Role: "user", Content: transformerModel.MessageContent{Content: stringPtr("hello")}}}, Model: "claude-haiku-4-5-20251001",
		Stream:    boolPtr(true),
		APIFormat: transformerModel.APIFormatAnthropicMessage},
	}
	req := &relayRequest{
		c:               c,
		inAdapter:       inbound.Get(inbound.InboundTypeAnthropic),
		internalRequest: internalReq,
		metrics:         NewRelayMetrics(1, internalReq.Model, nil, internalReq, ""),
		apiKeyID:        1,
		requestModel:    internalReq.Model,
	}
	ra := &relayAttempt{
		relayRequest: req,
		outAdapter:   outbound.Get(outbound.OutboundTypeAnthropic),
	}

	response := &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type": []string{"text/event-stream"},
		},
		Body: io.NopCloser(bytes.NewReader([]byte(rawSSE))),
	}

	if err := ra.handleStreamResponseV2(context.Background(), response); err != nil {
		t.Fatalf("handleStreamResponsePassthroughV2() error = %v", err)
	}

	if got := recorder.Body.String(); !strings.Contains(got, `"text":"hello"`) || !strings.Contains(got, `"type":"message_stop"`) {
		t.Fatalf("missing Anthropic content or terminal event: %s", got)
	}
}

func TestHandleStreamResponsePassthroughOpenAIResponsesPreservesRawSSE(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rawSSE := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_1","object":"response","model":"gpt-4o","created_at":1,"output":[],"status":"in_progress"}}`,
		"",
		`data: {"type":"response.output_text.delta","delta":"hello"}`,
		"",
		`data: {"type":"response.completed","response":{"id":"resp_1","object":"response","model":"gpt-4o","created_at":1,"output":[],"status":"completed"}}`,
		"",
	}, "\n") + "\n"

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	internalReq := &transformerModel.InternalLLMRequest{Request: transformerModel.Request{Messages: []transformerModel.Message{{Role: "user", Content: transformerModel.MessageContent{Content: stringPtr("hello")}}}, Model: "gpt-4o",
		Stream:    boolPtr(true),
		APIFormat: transformerModel.APIFormatOpenAIResponse},
	}
	req := &relayRequest{
		c:               c,
		inAdapter:       inbound.Get(inbound.InboundTypeOpenAIResponse),
		internalRequest: internalReq,
		metrics:         NewRelayMetrics(1, internalReq.Model, nil, internalReq, ""),
		apiKeyID:        1,
		requestModel:    internalReq.Model,
	}
	ra := &relayAttempt{
		relayRequest: req,
		outAdapter:   outbound.Get(outbound.OutboundTypeOpenAIResponse),
		channel:      &model.Channel{Type: outbound.OutboundTypeOpenAIResponse},
	}

	response := &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type": []string{"text/event-stream"},
		},
		Body: io.NopCloser(bytes.NewReader([]byte(rawSSE))),
	}

	if err := ra.handleStreamResponseV2(context.Background(), response); err != nil {
		t.Fatalf("handleStreamResponsePassthroughV2() error = %v", err)
	}
	if got := recorder.Body.String(); !strings.Contains(got, `"delta":"hello"`) || !strings.Contains(got, `"type":"response.completed"`) {
		t.Fatalf("missing Responses content or terminal event: %s", got)
	}
}

// stallUntilCancelBody 先返回完整 payload，随后阻塞直到 ctx 取消并返回 context.Canceled，
// 模拟客户端断连取消沿出站请求传播、打断上游 EOF 读取的场景。
type stallUntilCancelBody struct {
	ctx  context.Context
	data []byte
	off  int
}

func (b *stallUntilCancelBody) Read(p []byte) (int, error) {
	if b.off < len(b.data) {
		n := copy(p, b.data[b.off:])
		b.off += n
		return n, nil
	}
	<-b.ctx.Done()
	return 0, context.Canceled
}

func (b *stallUntilCancelBody) Close() error { return nil }

// notifyStreamWriter 在每次写入后回调，用于在终态事件写出后触发客户端取消。
type notifyStreamWriter struct {
	buf     bytes.Buffer
	header  http.Header
	written bool
	onWrite func([]byte)
}

func (w *notifyStreamWriter) Write(p []byte) (int, error) {
	w.written = true
	n, err := w.buf.Write(p)
	if w.onWrite != nil {
		w.onWrite(p)
	}
	return n, err
}

func (w *notifyStreamWriter) Flush()              {}
func (w *notifyStreamWriter) Written() bool       { return w.written }
func (w *notifyStreamWriter) Header() http.Header { return w.header }
func (w *notifyStreamWriter) WriteHeader(int)     {}

func newOpenAIResponsesPassthroughAttempt(writer StreamWriter) (*relayAttempt, *relayRequest) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	internalReq := &transformerModel.InternalLLMRequest{Request: transformerModel.Request{Messages: []transformerModel.Message{{Role: "user", Content: transformerModel.MessageContent{Content: stringPtr("hello")}}}, Model: "gpt-4o",
		Stream:    boolPtr(true),
		APIFormat: transformerModel.APIFormatOpenAIResponse},
	}
	req := &relayRequest{
		c:               c,
		inAdapter:       inbound.Get(inbound.InboundTypeOpenAIResponse),
		internalRequest: internalReq,
		metrics:         NewRelayMetrics(1, internalReq.Model, nil, internalReq, ""),
		apiKeyID:        1,
		requestModel:    internalReq.Model,
		streamWriter:    writer,
	}
	ra := &relayAttempt{
		relayRequest: req,
		outAdapter:   outbound.Get(outbound.OutboundTypeOpenAIResponse),
		channel:      &model.Channel{Type: outbound.OutboundTypeOpenAIResponse},
	}
	return ra, req
}

// 回归：客户端收到 response.completed 后立即断连，上游 EOF 尚未到达、读取被取消。
// 流已完整送达，应按正常结束处理（成功 + 收集 usage），而非 "failed to read stream event"。
func TestHandleStreamResponsePassthroughOpenAIResponsesClientCancelAfterTerminal(t *testing.T) {
	rawSSE := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_1","object":"response","model":"gpt-4o","created_at":1,"output":[],"status":"in_progress"}}`,
		"",
		`data: {"type":"response.output_text.delta","delta":"hello"}`,
		"",
		`data: {"type":"response.completed","response":{"id":"resp_1","object":"response","model":"gpt-4o","created_at":1,"output":[],"status":"completed","usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}`,
		"",
	}, "\n") + "\n"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writer := &notifyStreamWriter{header: http.Header{}}
	writer.onWrite = func(p []byte) {
		if bytes.Contains(p, []byte(`"type":"response.completed"`)) {
			cancel()
		}
	}
	ra, req := newOpenAIResponsesPassthroughAttempt(writer)

	response := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       &stallUntilCancelBody{ctx: ctx, data: []byte(rawSSE)},
	}

	if err := ra.handleStreamResponseV2(ctx, response); err != nil {
		t.Fatalf("expected stream with terminal event to finish successfully, got error: %v", err)
	}
	if got := writer.buf.String(); !strings.Contains(got, `"delta":"hello"`) || !strings.Contains(got, `"type":"response.completed"`) {
		t.Fatalf("missing Responses content or terminal event: %s", got)
	}
	internalResp, err := req.inAdapter.GetInternalResponse(context.Background())
	if err != nil || internalResp == nil {
		t.Fatalf("expected internal response for usage collection, got resp=%v err=%v", internalResp, err)
	}
	if internalResp.Usage == nil || internalResp.Usage.PromptTokens != 3 || internalResp.Usage.CompletionTokens != 5 {
		t.Fatalf("expected usage input=3 output=5, got %+v", internalResp.Usage)
	}
}

// 回归：客户端在终态事件前断连（真正的中途取消），仍应按断连处理返回取消错误，
// 而不是 "failed to read stream event"，也不应误判为成功。
func TestHandleStreamResponsePassthroughOpenAIResponsesClientCancelMidStream(t *testing.T) {
	rawSSE := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_1","object":"response","model":"gpt-4o","created_at":1,"output":[],"status":"in_progress"}}`,
		"",
		`data: {"type":"response.output_text.delta","delta":"hello"}`,
		"",
	}, "\n") + "\n"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writer := &notifyStreamWriter{header: http.Header{}}
	writer.onWrite = func([]byte) { cancel() }
	ra, _ := newOpenAIResponsesPassthroughAttempt(writer)

	response := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       &stallUntilCancelBody{ctx: ctx, data: []byte(rawSSE)},
	}

	err := ra.handleStreamResponseV2(ctx, response)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for mid-stream disconnect, got: %v", err)
	}
	if err != nil && strings.Contains(err.Error(), "failed to read stream event") {
		t.Fatalf("mid-stream disconnect must not be classified as stream read failure, got: %v", err)
	}
}

// 搜索工具不能触发整段流缓冲；首块必须在上游尚未发出流尾时到达客户端。
func TestHandleStreamResponseV2DoesNotBufferSearchTools(t *testing.T) {
	cases := []struct {
		name string
		tool transformerModel.Tool
	}{
		{"client_function", transformerModel.Tool{Type: "function", Function: transformerModel.Function{Name: "web_search"}}},
		{"responses_native", transformerModel.Tool{Type: "web_search"}},
		{"anthropic_native", transformerModel.Tool{Type: "web_search_20250305", Function: transformerModel.Function{Name: "web_search"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertSearchToolStreamIsImmediate(t, tc.tool)
		})
	}
}

func assertSearchToolStreamIsImmediate(t *testing.T, tool transformerModel.Tool) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	ctx := context.Background()
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	firstChunkSeen := make(chan struct{}, 1)
	writer := &notifyStreamWriter{header: make(http.Header)}
	writer.onWrite = func(p []byte) {
		if bytes.Contains(p, []byte(`"reasoning_content":"first"`)) {
			select {
			case firstChunkSeen <- struct{}{}:
			default:
			}
		}
	}

	internalReq := &transformerModel.InternalLLMRequest{Request: transformerModel.Request{Messages: []transformerModel.Message{{Role: "user", Content: transformerModel.MessageContent{Content: stringPtr("hello")}}}, Model: "stream-model",
		Stream:    boolPtr(true),
		APIFormat: transformerModel.APIFormatOpenAIChatCompletion,
		Tools:     []transformerModel.Tool{tool}},
	}
	req := &relayRequest{
		c:               c,
		inAdapter:       inbound.Get(inbound.InboundTypeOpenAIChat),
		internalRequest: internalReq,
		metrics:         NewRelayMetrics(1, internalReq.Model, nil, internalReq, ""),
		apiKeyID:        1,
		requestModel:    internalReq.Model,
		streamWriter:    writer,
	}
	ra := &relayAttempt{
		relayRequest: req,
		outAdapter:   outbound.Get(outbound.OutboundTypeOpenAIChat),
		channel:      &model.Channel{Type: outbound.OutboundTypeOpenAIChat},
	}

	reader, upstream := io.Pipe()
	response := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       reader,
	}

	first := []byte("data: {\"id\":\"stream-1\",\"object\":\"chat.completion.chunk\",\"model\":\"stream-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning_content\":\"first\"}}]}\n\n")
	second := []byte("data: {\"id\":\"stream-1\",\"object\":\"chat.completion.chunk\",\"model\":\"stream-model\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	release := make(chan struct{})
	upstreamDone := make(chan error, 1)
	go func() {
		if _, err := upstream.Write(first); err != nil {
			upstreamDone <- err
			return
		}
		<-release
		if _, err := upstream.Write(second); err != nil {
			upstreamDone <- err
			return
		}
		upstreamDone <- upstream.Close()
	}()

	handlerDone := make(chan error, 1)
	go func() {
		handlerDone <- ra.handleStreamResponseV2(ctx, response)
	}()

	select {
	case <-firstChunkSeen:
		// The first chunk arrived before the upstream was released to send its
		// delayed tail. This is the latency property the production incident
		// was missing.
	case <-time.After(1 * time.Second):
		close(release)
		<-handlerDone
		t.Fatalf("search tool request was buffered until stream completion; body=%q", writer.buf.String())
	}

	close(release)
	select {
	case err := <-handlerDone:
		if err != nil {
			t.Fatalf("handleStreamResponseV2() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stream handler did not finish after delayed tail was released")
	}
	if err := <-upstreamDone; err != nil {
		t.Fatalf("upstream test stream failed: %v", err)
	}
	if !strings.Contains(writer.buf.String(), `"reasoning_content":"first"`) || !strings.Contains(writer.buf.String(), `"content":"done"`) {
		t.Fatalf("expected complete transformed stream, got %q", writer.buf.String())
	}
}

// 回归：Anthropic 直通同场景——客户端收到 message_stop 后立即断连，应按正常结束处理。
func TestHandleStreamResponsePassthroughAnthropicClientCancelAfterTerminal(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rawSSE := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-haiku-4-5-20251001","content":[],"usage":{"input_tokens":3,"output_tokens":0}}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n") + "\n"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writer := &notifyStreamWriter{header: http.Header{}}
	writer.onWrite = func(p []byte) {
		if bytes.Contains(p, []byte(`"type":"message_stop"`)) {
			cancel()
		}
	}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	internalReq := &transformerModel.InternalLLMRequest{Request: transformerModel.Request{Messages: []transformerModel.Message{{Role: "user", Content: transformerModel.MessageContent{Content: stringPtr("hello")}}}, Model: "claude-haiku-4-5-20251001",
		Stream:    boolPtr(true),
		APIFormat: transformerModel.APIFormatAnthropicMessage},
	}
	req := &relayRequest{
		c:               c,
		inAdapter:       inbound.Get(inbound.InboundTypeAnthropic),
		internalRequest: internalReq,
		metrics:         NewRelayMetrics(1, internalReq.Model, nil, internalReq, ""),
		apiKeyID:        1,
		requestModel:    internalReq.Model,
		streamWriter:    writer,
	}
	ra := &relayAttempt{
		relayRequest: req,
		outAdapter:   outbound.Get(outbound.OutboundTypeAnthropic),
	}

	response := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       &stallUntilCancelBody{ctx: ctx, data: []byte(rawSSE)},
	}

	if err := ra.handleStreamResponseV2(ctx, response); err != nil {
		t.Fatalf("expected stream with terminal event to finish successfully, got error: %v", err)
	}
	if got := writer.buf.String(); !strings.Contains(got, `"text":"hello"`) || !strings.Contains(got, `"type":"message_stop"`) {
		t.Fatalf("missing Anthropic content or terminal event: %s", got)
	}
	ra.collectResponse()
	if req.metrics.Stats.InputToken != 3 || req.metrics.Stats.OutputToken != 5 {
		t.Fatalf("expected usage input=3 output=5 collected into metrics, got input=%d output=%d", req.metrics.Stats.InputToken, req.metrics.Stats.OutputToken)
	}
}

func TestHandlerPassthroughsOpenAIResponsesSameProtocolStream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := setupRelayTestDB(t)

	rawSSE := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_1","object":"response","model":"gpt-4o","created_at":1,"output":[],"status":"in_progress"}}`,
		"",
		`event: response.custom_debug`,
		`data: {"type":"response.custom_debug","custom":{"keep":true}}`,
		"",
		`data: {"type":"response.output_text.delta","delta":"hello"}`,
		"",
		`data: {"type":"response.completed","response":{"id":"resp_1","object":"response","model":"gpt-4o","created_at":1,"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}],"status":"completed","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
		"",
	}, "\n") + "\n"

	var capturedBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read upstream request body failed: %v", err)
		}
		capturedBody = append([]byte(nil), body...)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(rawSSE))
	}))
	defer server.Close()

	channel := &model.Channel{
		Name:     "relay-openai-responses-same-protocol-stream",
		Type:     outbound.OutboundTypeOpenAIResponse,
		Enabled:  true,
		BaseUrls: []model.BaseUrl{{URL: server.URL + "/v1"}},
		Model:    "gpt-4o",
		Keys:     []model.ChannelKey{{Enabled: true, ChannelKey: "test-key"}},
	}
	if err := op.ChannelCreate(channel, ctx); err != nil {
		t.Fatalf("ChannelCreate failed: %v", err)
	}

	group := &model.Group{Name: "relay-openai-responses-same-protocol-stream-group", Mode: model.GroupModeFailover}
	if err := op.GroupCreate(group, ctx); err != nil {
		t.Fatalf("GroupCreate failed: %v", err)
	}
	if err := op.GroupItemAdd(&model.GroupItem{GroupID: group.ID, ChannelID: channel.ID, ModelName: "gpt-4o", Priority: 1, Weight: 1}, ctx); err != nil {
		t.Fatalf("GroupItemAdd failed: %v", err)
	}

	requestBody := `{"model":"relay-openai-responses-same-protocol-stream-group","input":"hello","stream":true}`
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set("api_key_id", 7)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(requestBody))
	c.Request.Header.Set("Content-Type", "application/json")

	Handler(inbound.InboundTypeOpenAIResponse, c)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected request to succeed, got status %d body %s", recorder.Code, recorder.Body.String())
	}
	if got := recorder.Body.String(); !strings.Contains(got, `"delta":"hello"`) || !strings.Contains(got, `"type":"response.completed"`) {
		t.Fatalf("missing Responses content or terminal event: %s", got)
	}
	var payload map[string]any
	if err := json.Unmarshal(capturedBody, &payload); err != nil {
		t.Fatalf("unmarshal upstream request failed: %v", err)
	}
	if payload["model"] != "gpt-4o" {
		t.Fatalf("expected model to be rewritten to upstream model, got %#v", payload["model"])
	}
	if _, ok := payload["tools"]; ok {
		t.Fatalf("ordinary same-protocol request should not require native tools to passthrough, got %#v", payload["tools"])
	}
}

func TestHandlerRecordsAnthropicStreamErrorAsFailure(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := setupRelayTestDB(t)

	rawSSE := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_error","type":"message","role":"assistant","model":"claude-opus-4-7","content":[],"usage":{"input_tokens":27848,"output_tokens":0}}}`,
		"",
		"event: error",
		`data: {"type":"error","error":{"type":"overloaded_error","message":"upstream overloaded"}}`,
		"",
	}, "\n") + "\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(rawSSE))
	}))
	defer server.Close()

	channel := &model.Channel{
		Name:     "relay-anthropic-stream-error",
		Type:     outbound.OutboundTypeAnthropic,
		Enabled:  true,
		BaseUrls: []model.BaseUrl{{URL: server.URL + "/v1"}},
		Model:    "claude-opus-4-7",
		Keys:     []model.ChannelKey{{Enabled: true, ChannelKey: "test-key"}},
	}
	if err := op.ChannelCreate(channel, ctx); err != nil {
		t.Fatalf("ChannelCreate failed: %v", err)
	}
	group := &model.Group{Name: "relay-anthropic-stream-error-group", Mode: model.GroupModeFailover}
	if err := op.GroupCreate(group, ctx); err != nil {
		t.Fatalf("GroupCreate failed: %v", err)
	}
	if err := op.GroupItemAdd(&model.GroupItem{GroupID: group.ID, ChannelID: channel.ID, ModelName: channel.Model, Priority: 1, Weight: 1}, ctx); err != nil {
		t.Fatalf("GroupItemAdd failed: %v", err)
	}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"relay-anthropic-stream-error-group","input":"hello","stream":true}`))
	c.Request.Header.Set("Content-Type", "application/json")
	Handler(inbound.InboundTypeOpenAIResponse, c)

	if recorder.Code != http.StatusOK {
		t.Fatalf("stream response status = %d, want 200", recorder.Code)
	}
	if !strings.Contains(recorder.Body.String(), `"type":"error"`) || !strings.Contains(recorder.Body.String(), "upstream overloaded") {
		t.Fatalf("expected AxonHub error event, got %s", recorder.Body.String())
	}

	logs, err := op.RelayLogList(ctx, nil, nil, nil, 1, 10)
	if err != nil {
		t.Fatalf("RelayLogList failed: %v", err)
	}
	if len(logs) == 0 {
		t.Fatal("expected relay log")
	}
	if logs[0].Success {
		t.Fatalf("stream error was recorded as success: %+v", logs[0])
	}
	if !strings.Contains(logs[0].Error, "upstream overloaded") {
		t.Fatalf("relay log lost upstream error: %q", logs[0].Error)
	}
}

func TestHandlerFailsOverAfterAnthropicStreamErrorBeforeContent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := setupRelayTestDB(t)

	failedSSE := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_failed","type":"message","role":"assistant","model":"claude-test","content":[],"usage":{"input_tokens":12,"output_tokens":0}}}`,
		"",
		"event: error",
		`data: {"type":"error","error":{"type":"permission_error","message":"Upstream access forbidden"}}`,
		"",
	}, "\n")
	successSSE := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_success","type":"message","role":"assistant","model":"claude-test","content":[],"usage":{"input_tokens":12,"output_tokens":0}}}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"fallback ok"}}`,
		"",
		"event: content_block_stop",
		`data: {"type":"content_block_stop","index":0}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n")

	var firstHits atomic.Int32
	firstServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstHits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(failedSSE))
	}))
	defer firstServer.Close()

	var secondHits atomic.Int32
	secondServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondHits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(successSSE))
	}))
	defer secondServer.Close()

	firstChannel := &model.Channel{
		Name:     "relay-stream-error-first",
		Type:     outbound.OutboundTypeAnthropic,
		Enabled:  true,
		BaseUrls: []model.BaseUrl{{URL: firstServer.URL + "/v1"}},
		Model:    "claude-test",
		Keys:     []model.ChannelKey{{Enabled: true, ChannelKey: "first-key"}},
	}
	if err := op.ChannelCreate(firstChannel, ctx); err != nil {
		t.Fatalf("ChannelCreate first channel failed: %v", err)
	}
	secondChannel := &model.Channel{
		Name:     "relay-stream-error-fallback",
		Type:     outbound.OutboundTypeAnthropic,
		Enabled:  true,
		BaseUrls: []model.BaseUrl{{URL: secondServer.URL + "/v1"}},
		Model:    "claude-test",
		Keys:     []model.ChannelKey{{Enabled: true, ChannelKey: "second-key"}},
	}
	if err := op.ChannelCreate(secondChannel, ctx); err != nil {
		t.Fatalf("ChannelCreate second channel failed: %v", err)
	}

	group := &model.Group{Name: "relay-stream-error-failover-group", Mode: model.GroupModeFailover}
	if err := op.GroupCreate(group, ctx); err != nil {
		t.Fatalf("GroupCreate failed: %v", err)
	}
	if err := op.GroupItemAdd(&model.GroupItem{GroupID: group.ID, ChannelID: firstChannel.ID, ModelName: "claude-test", Priority: 1, Weight: 1}, ctx); err != nil {
		t.Fatalf("GroupItemAdd first item failed: %v", err)
	}
	if err := op.GroupItemAdd(&model.GroupItem{GroupID: group.ID, ChannelID: secondChannel.ID, ModelName: "claude-test", Priority: 2, Weight: 1}, ctx); err != nil {
		t.Fatalf("GroupItemAdd second item failed: %v", err)
	}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"relay-stream-error-failover-group","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hello"}]}`))
	c.Request.Header.Set("Content-Type", "application/json")
	Handler(inbound.InboundTypeAnthropic, c)

	if firstHits.Load() != 1 || secondHits.Load() != 1 {
		t.Fatalf("expected one failed and one successful upstream call, got first=%d second=%d", firstHits.Load(), secondHits.Load())
	}
	if got := recorder.Body.String(); !strings.Contains(got, `"type":"message_stop"`) || !strings.Contains(got, `"text":"fallback ok"`) {
		t.Fatalf("expected complete fallback stream, got %s", got)
	}
	if strings.Contains(recorder.Body.String(), "msg_failed") || strings.Contains(recorder.Body.String(), "Upstream access forbidden") {
		t.Fatalf("failed channel stream leaked to client: %s", recorder.Body.String())
	}

	logs, err := op.RelayLogList(ctx, nil, nil, nil, 1, 10)
	if err != nil {
		t.Fatalf("RelayLogList failed: %v", err)
	}
	if len(logs) == 0 || len(logs[0].Attempts) != 2 {
		t.Fatalf("expected exactly two attempts, got %#v", logs)
	}
	if logs[0].Attempts[0].Status != model.AttemptFailed || logs[0].Attempts[1].Status != model.AttemptSuccess {
		t.Fatalf("expected failed then successful attempts, got %#v", logs[0].Attempts)
	}
}

func TestHandlerDoesNotFailOverAfterAnthropicContentWasWritten(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := setupRelayTestDB(t)

	partialSSE := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_partial","type":"message","role":"assistant","model":"claude-test","content":[],"usage":{"input_tokens":12,"output_tokens":0}}}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial answer"}}`,
		"",
		"event: error",
		`data: {"type":"error","error":{"type":"overloaded_error","message":"failed after content"}}`,
		"",
	}, "\n")

	var firstHits atomic.Int32
	firstServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstHits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(partialSSE))
	}))
	defer firstServer.Close()

	var secondHits atomic.Int32
	secondServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondHits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`event: message_stop\ndata: {"type":"message_stop"}\n\n`))
	}))
	defer secondServer.Close()

	firstChannel := &model.Channel{
		Name:     "relay-partial-stream-first",
		Type:     outbound.OutboundTypeAnthropic,
		Enabled:  true,
		BaseUrls: []model.BaseUrl{{URL: firstServer.URL + "/v1"}},
		Model:    "claude-test",
		Keys:     []model.ChannelKey{{Enabled: true, ChannelKey: "first-key"}},
	}
	if err := op.ChannelCreate(firstChannel, ctx); err != nil {
		t.Fatalf("ChannelCreate first channel failed: %v", err)
	}
	secondChannel := &model.Channel{
		Name:     "relay-partial-stream-fallback",
		Type:     outbound.OutboundTypeAnthropic,
		Enabled:  true,
		BaseUrls: []model.BaseUrl{{URL: secondServer.URL + "/v1"}},
		Model:    "claude-test",
		Keys:     []model.ChannelKey{{Enabled: true, ChannelKey: "second-key"}},
	}
	if err := op.ChannelCreate(secondChannel, ctx); err != nil {
		t.Fatalf("ChannelCreate second channel failed: %v", err)
	}

	group := &model.Group{Name: "relay-partial-stream-group", Mode: model.GroupModeFailover}
	if err := op.GroupCreate(group, ctx); err != nil {
		t.Fatalf("GroupCreate failed: %v", err)
	}
	if err := op.GroupItemAdd(&model.GroupItem{GroupID: group.ID, ChannelID: firstChannel.ID, ModelName: "claude-test", Priority: 1, Weight: 1}, ctx); err != nil {
		t.Fatalf("GroupItemAdd first item failed: %v", err)
	}
	if err := op.GroupItemAdd(&model.GroupItem{GroupID: group.ID, ChannelID: secondChannel.ID, ModelName: "claude-test", Priority: 2, Weight: 1}, ctx); err != nil {
		t.Fatalf("GroupItemAdd second item failed: %v", err)
	}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"relay-partial-stream-group","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hello"}]}`))
	c.Request.Header.Set("Content-Type", "application/json")
	Handler(inbound.InboundTypeAnthropic, c)

	if firstHits.Load() != 1 {
		t.Fatalf("expected first channel once, got %d", firstHits.Load())
	}
	if secondHits.Load() != 0 {
		t.Fatalf("fallback must not run after content was written, got %d calls", secondHits.Load())
	}
	if got := recorder.Body.String(); !strings.Contains(got, `"text":"partial answer"`) || strings.Contains(got, `"type":"message_stop"`) {
		t.Fatalf("expected partial content without a successful terminal event, got %s", got)
	}

	logs, err := op.RelayLogList(ctx, nil, nil, nil, 1, 10)
	if err != nil {
		t.Fatalf("RelayLogList failed: %v", err)
	}
	if len(logs) == 0 || len(logs[0].Attempts) != 1 || logs[0].Attempts[0].Status != model.AttemptFailed {
		t.Fatalf("expected one failed attempt after partial stream, got %#v", logs)
	}
}

func TestHandlerPassthroughsOpenAIResponsesSameProtocolNonStream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := setupRelayTestDB(t)

	rawResponse := `{"id":"resp_1","object":"response","created_at":1,"model":"gpt-4o","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok","annotations":[{"type":"custom_annotation","keep":true}]}]}],"status":"completed","custom_top_level":{"keep":true}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(rawResponse))
	}))
	defer server.Close()

	channel := &model.Channel{
		Name:     "relay-openai-responses-same-protocol-non-stream",
		Type:     outbound.OutboundTypeOpenAIResponse,
		Enabled:  true,
		BaseUrls: []model.BaseUrl{{URL: server.URL + "/v1"}},
		Model:    "gpt-4o",
		Keys:     []model.ChannelKey{{Enabled: true, ChannelKey: "test-key"}},
	}
	if err := op.ChannelCreate(channel, ctx); err != nil {
		t.Fatalf("ChannelCreate failed: %v", err)
	}

	group := &model.Group{Name: "relay-openai-responses-same-protocol-non-stream-group", Mode: model.GroupModeFailover}
	if err := op.GroupCreate(group, ctx); err != nil {
		t.Fatalf("GroupCreate failed: %v", err)
	}
	if err := op.GroupItemAdd(&model.GroupItem{GroupID: group.ID, ChannelID: channel.ID, ModelName: "gpt-4o", Priority: 1, Weight: 1}, ctx); err != nil {
		t.Fatalf("GroupItemAdd failed: %v", err)
	}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set("api_key_id", 7)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"relay-openai-responses-same-protocol-non-stream-group","input":"hello"}`))
	c.Request.Header.Set("Content-Type", "application/json")

	Handler(inbound.InboundTypeOpenAIResponse, c)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected request to succeed, got status %d body %s", recorder.Code, recorder.Body.String())
	}
	if got := recorder.Body.String(); !strings.Contains(got, `"text":"ok"`) || !strings.Contains(got, `"status":"completed"`) {
		t.Fatalf("expected completed response content, got %s", got)
	}
}

func TestHandlerPassthroughsOpenAIResponsesRawTools(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := setupRelayTestDB(t)

	var capturedBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read upstream request body failed: %v", err)
		}
		capturedBody = append([]byte(nil), body...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","created_at":1,"model":"gpt-4o","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"status":"completed"}`))
	}))
	defer server.Close()

	channel := &model.Channel{
		Name:     "relay-openai-responses-passthrough",
		Type:     outbound.OutboundTypeOpenAIResponse,
		Enabled:  true,
		BaseUrls: []model.BaseUrl{{URL: server.URL + "/v1"}},
		Model:    "gpt-4o",
		Keys:     []model.ChannelKey{{Enabled: true, ChannelKey: "test-key"}},
	}
	if err := op.ChannelCreate(channel, ctx); err != nil {
		t.Fatalf("ChannelCreate failed: %v", err)
	}

	group := &model.Group{Name: "relay-openai-responses-passthrough-group", Mode: model.GroupModeFailover}
	if err := op.GroupCreate(group, ctx); err != nil {
		t.Fatalf("GroupCreate failed: %v", err)
	}
	if err := op.GroupItemAdd(&model.GroupItem{GroupID: group.ID, ChannelID: channel.ID, ModelName: "gpt-4o", Priority: 1, Weight: 1}, ctx); err != nil {
		t.Fatalf("GroupItemAdd failed: %v", err)
	}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set("api_key_id", 7)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"relay-openai-responses-passthrough-group","input":"hello","tools":[{"type":"apply_patch"}]}`))
	c.Request.Header.Set("Content-Type", "application/json")

	Handler(inbound.InboundTypeOpenAIResponse, c)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected request to succeed, got status %d body %s", recorder.Code, recorder.Body.String())
	}
	if len(capturedBody) == 0 {
		t.Fatalf("expected upstream request body to be captured")
	}

	var payload map[string]any
	if err := json.Unmarshal(capturedBody, &payload); err != nil {
		t.Fatalf("unmarshal upstream request failed: %v", err)
	}
	if payload["model"] != "gpt-4o" {
		t.Fatalf("expected model to be rewritten to upstream model, got %#v", payload["model"])
	}
	tools, ok := payload["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("expected raw tool definition to survive passthrough, got %#v", payload["tools"])
	}
	tool, ok := tools[0].(map[string]any)
	if !ok || tool["type"] != "apply_patch" {
		t.Fatalf("expected apply_patch tool to be preserved, got %#v", tools[0])
	}
}

func TestHandlerDelegatesResponsesNativeToolsToAxonHub(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := setupRelayTestDB(t)
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chat-1","object":"chat.completion","model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer server.Close()

	channel := &model.Channel{
		Name:     "relay-openai-chat-only",
		Type:     outbound.OutboundTypeOpenAIChat,
		Enabled:  true,
		BaseUrls: []model.BaseUrl{{URL: server.URL + "/v1"}},
		Model:    "gpt-4o",
		Keys:     []model.ChannelKey{{Enabled: true, ChannelKey: "test-key"}},
	}
	if err := op.ChannelCreate(channel, ctx); err != nil {
		t.Fatalf("ChannelCreate failed: %v", err)
	}

	group := &model.Group{Name: "relay-openai-chat-only-group", Mode: model.GroupModeFailover}
	if err := op.GroupCreate(group, ctx); err != nil {
		t.Fatalf("GroupCreate failed: %v", err)
	}
	if err := op.GroupItemAdd(&model.GroupItem{GroupID: group.ID, ChannelID: channel.ID, ModelName: "gpt-4o", Priority: 1, Weight: 1}, ctx); err != nil {
		t.Fatalf("GroupItemAdd failed: %v", err)
	}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set("api_key_id", 8)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"relay-openai-chat-only-group","input":"hello","tools":[{"type":"apply_patch"}]}`))
	c.Request.Header.Set("Content-Type", "application/json")

	Handler(inbound.InboundTypeOpenAIResponse, c)

	if recorder.Code != http.StatusOK || hits.Load() != 1 {
		t.Fatalf("AxonHub conversion did not reach upstream: hits=%d status=%d body=%s", hits.Load(), recorder.Code, recorder.Body.String())
	}
}

func TestHandlerFallsBackToNextChannelAfterFirstFailure(t *testing.T) {
	t.Run("non-streaming", func(t *testing.T) { testHandlerFailover(t, false) })
	t.Run("streaming", func(t *testing.T) { testHandlerFailover(t, true) })
}

func testHandlerFailover(t *testing.T, stream bool) {
	gin.SetMode(gin.TestMode)
	ctx := setupRelayTestDB(t)
	message := strings.Repeat("hello ", 6000)

	var firstHits atomic.Int32
	firstServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstHits.Add(1)
		if r.Header.Get("Content-Encoding") != "zstd" {
			t.Error("first channel should receive compressed JSON")
		}
		http.Error(w, `{"error":"upstream unavailable"}`, http.StatusServiceUnavailable)
	}))
	defer firstServer.Close()

	var secondHits atomic.Int32
	secondServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondHits.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Header.Get("Content-Encoding") != "" || !json.Valid(body) || !bytes.Contains(body, []byte(message)) {
			t.Errorf("fallback channel should receive uncompressed JSON: %v", err)
		}
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, `data: {"id":"resp_1","object":"chat.completion.chunk","created":1,"model":"fallback-model","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"}}]}`+"\n\ndata: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_1","object":"chat.completion","created":1,"model":"fallback-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer secondServer.Close()

	firstChannel := &model.Channel{
		Name:        "relay-failover-first",
		Type:        outbound.OutboundTypeOpenAIChat,
		Enabled:     true,
		RequestZstd: true,
		BaseUrls:    []model.BaseUrl{{URL: firstServer.URL + "/v1"}},
		Model:       "fallback-model",
		Keys:        []model.ChannelKey{{Enabled: true, ChannelKey: "first-key"}},
	}
	if err := op.ChannelCreate(firstChannel, ctx); err != nil {
		t.Fatalf("ChannelCreate first channel failed: %v", err)
	}

	secondChannel := &model.Channel{
		Name:     "relay-failover-second",
		Type:     outbound.OutboundTypeOpenAIChat,
		Enabled:  true,
		BaseUrls: []model.BaseUrl{{URL: secondServer.URL + "/v1"}},
		Model:    "fallback-model",
		Keys:     []model.ChannelKey{{Enabled: true, ChannelKey: "second-key"}},
	}
	if err := op.ChannelCreate(secondChannel, ctx); err != nil {
		t.Fatalf("ChannelCreate second channel failed: %v", err)
	}

	group := &model.Group{
		Name:         "relay-failover-group",
		Mode:         model.GroupModeFailover,
		RetryEnabled: false,
	}
	if err := op.GroupCreate(group, ctx); err != nil {
		t.Fatalf("GroupCreate failed: %v", err)
	}
	if err := op.GroupItemAdd(&model.GroupItem{
		GroupID:   group.ID,
		ChannelID: firstChannel.ID,
		ModelName: "fallback-model",
		Priority:  1,
		Weight:    1,
	}, ctx); err != nil {
		t.Fatalf("GroupItemAdd first item failed: %v", err)
	}
	if err := op.GroupItemAdd(&model.GroupItem{
		GroupID:   group.ID,
		ChannelID: secondChannel.ID,
		ModelName: "fallback-model",
		Priority:  2,
		Weight:    1,
	}, ctx); err != nil {
		t.Fatalf("GroupItemAdd second item failed: %v", err)
	}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	body := fmt.Sprintf(`{"model":"relay-failover-group","messages":[{"role":"user","content":%q}],"stream":%t}`, message, stream)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set("User-Agent", "hindsight/0.1.0")

	Handler(inbound.InboundTypeOpenAIChat, c)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected relay handler to succeed via fallback channel, got status %d body %s", recorder.Code, recorder.Body.String())
	}
	if firstHits.Load() != 1 {
		t.Fatalf("expected first channel to be attempted once, got %d", firstHits.Load())
	}
	if secondHits.Load() != 1 {
		t.Fatalf("expected second channel to be attempted once after fallback, got %d", secondHits.Load())
	}
	logs, err := op.RelayLogList(ctx, nil, nil, nil, 1, 1)
	if err != nil || len(logs) != 1 || len(logs[0].Attempts) != 2 {
		t.Fatalf("expected both HTTP attempts: %v", err)
	}
	if !strings.Contains(recorder.Body.String(), `"content":"ok"`) {
		t.Fatalf("expected fallback response body to be returned, got %s", recorder.Body.String())
	}
	first, second := logs[0].Attempts[0].HTTP, logs[0].Attempts[1].HTTP
	if !stream {
		if logs[0].Network != nil || first != nil || second != nil {
			t.Fatal("non-streaming retries should have no network diagnostics")
		}
		return
	}
	if logs[0].Network == nil || logs[0].Network.HTTPAttempts != 2 {
		t.Fatal("streaming retries should include the attempt that failed before any output")
	}
	if first == nil || second == nil || first.ZstdOriginalBytes == 0 || second.ZstdOriginalBytes != 0 || second.RequestBytes <= first.RequestBytes {
		t.Fatalf("incorrect failover trace: first=%+v second=%+v", first, second)
	}
	if second.RelayToWriteMs == nil || *second.RelayToWriteMs < int64(logs[0].Attempts[0].Duration) {
		t.Fatal("relay-to-write time must include the earlier failed attempt")
	}
}

func TestHandlerFirstTokenTimeoutCoversUpstreamHeaderWaitAndFailsOver(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := setupRelayTestDB(t)

	var firstHits atomic.Int32
	firstServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstHits.Add(1)
		select {
		case <-r.Context().Done():
			return
		case <-time.After(2 * time.Second):
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"id":"slow","object":"chat.completion.chunk","created":1,"model":"slow-model","choices":[{"index":0,"delta":{"role":"assistant","content":"slow"}}]}

`))
	}))
	defer firstServer.Close()

	var secondHits atomic.Int32
	secondServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondHits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"id":"fast","object":"chat.completion.chunk","created":1,"model":"fast-model","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"}}]}

data: [DONE]

`))
	}))
	defer secondServer.Close()

	firstChannel := &model.Channel{
		Name:     "relay-first-token-timeout-slow-header",
		Type:     outbound.OutboundTypeOpenAIChat,
		Enabled:  true,
		BaseUrls: []model.BaseUrl{{URL: firstServer.URL + "/v1"}},
		Model:    "timeout-model",
		Keys:     []model.ChannelKey{{Enabled: true, ChannelKey: "slow-key"}},
	}
	if err := op.ChannelCreate(firstChannel, ctx); err != nil {
		t.Fatalf("ChannelCreate first channel failed: %v", err)
	}
	secondChannel := &model.Channel{
		Name:     "relay-first-token-timeout-fast-fallback",
		Type:     outbound.OutboundTypeOpenAIChat,
		Enabled:  true,
		BaseUrls: []model.BaseUrl{{URL: secondServer.URL + "/v1"}},
		Model:    "timeout-model",
		Keys:     []model.ChannelKey{{Enabled: true, ChannelKey: "fast-key"}},
	}
	if err := op.ChannelCreate(secondChannel, ctx); err != nil {
		t.Fatalf("ChannelCreate second channel failed: %v", err)
	}

	group := &model.Group{
		Name:              "relay-first-token-timeout-group",
		Mode:              model.GroupModeFailover,
		FirstTokenTimeOut: 1,
		RetryEnabled:      true,
		MaxRetries:        3,
	}
	if err := op.GroupCreate(group, ctx); err != nil {
		t.Fatalf("GroupCreate failed: %v", err)
	}
	if err := op.GroupItemAdd(&model.GroupItem{GroupID: group.ID, ChannelID: firstChannel.ID, ModelName: "timeout-model", Priority: 1, Weight: 1}, ctx); err != nil {
		t.Fatalf("GroupItemAdd first item failed: %v", err)
	}
	if err := op.GroupItemAdd(&model.GroupItem{GroupID: group.ID, ChannelID: secondChannel.ID, ModelName: "timeout-model", Priority: 2, Weight: 1}, ctx); err != nil {
		t.Fatalf("GroupItemAdd second item failed: %v", err)
	}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"relay-first-token-timeout-group","messages":[{"role":"user","content":"hello"}],"stream":true}`))
	c.Request.Header.Set("Content-Type", "application/json")

	Handler(inbound.InboundTypeOpenAIChat, c)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected relay handler to succeed via fallback channel, got status %d body %s", recorder.Code, recorder.Body.String())
	}
	if firstHits.Load() != 1 {
		t.Fatalf("expected slow channel to be attempted once even with same-channel retries enabled, got %d", firstHits.Load())
	}
	if secondHits.Load() != 1 {
		t.Fatalf("expected fallback channel to be attempted once, got %d", secondHits.Load())
	}
	if !strings.Contains(recorder.Body.String(), `"content":"ok"`) {
		t.Fatalf("expected fallback stream response to be returned, got %s", recorder.Body.String())
	}

	logs, err := op.RelayLogList(ctx, nil, nil, nil, 1, 10)
	if err != nil {
		t.Fatalf("RelayLogList failed: %v", err)
	}
	if len(logs) == 0 || len(logs[0].Attempts) != 2 {
		t.Fatalf("expected exactly two attempts in relay log, got %#v", logs)
	}
	if logs[0].Attempts[0].Status != model.AttemptFailed || !strings.Contains(logs[0].Attempts[0].Msg, "first token timeout") {
		t.Fatalf("expected first attempt to fail with first token timeout, got %#v", logs[0].Attempts[0])
	}
	if logs[0].Attempts[1].Status != model.AttemptSuccess {
		t.Fatalf("expected second attempt to succeed, got %#v", logs[0].Attempts[1])
	}
}

func TestHandlerFirstTokenTimeoutStopsAfterFirstStreamChunk(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := setupRelayTestDB(t)

	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		var request struct {
			StreamOptions struct {
				IncludeUsage bool `json:"include_usage"`
			} `json:"stream_options"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode upstream request: %v", err)
		}
		if !request.StreamOptions.IncludeUsage {
			t.Error("upstream stream did not request usage")
		}
		time.Sleep(20 * time.Millisecond)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte(`data: {"id":"stream","object":"chat.completion.chunk","created":1,"model":"stream-model","choices":[{"index":0,"delta":{"role":"assistant","content":"first"}}]}

`))
		if flusher != nil {
			flusher.Flush()
		}
		time.Sleep(1200 * time.Millisecond)
		_, _ = w.Write([]byte(`data: {"id":"stream","object":"chat.completion.chunk","created":1,"model":"stream-model","choices":[{"index":0,"delta":{"content":" second"}}]}

data: {"id":"stream","object":"chat.completion.chunk","created":1,"model":"stream-model","choices":[],"usage":{"prompt_tokens":1200,"completion_tokens":30,"total_tokens":1230,"prompt_tokens_details":{"cached_tokens":900}}}

data: [DONE]

`))
	}))
	defer server.Close()

	channel := &model.Channel{
		Name:     "relay-first-token-timeout-long-stream",
		Type:     outbound.OutboundTypeOpenAIChat,
		Enabled:  true,
		BaseUrls: []model.BaseUrl{{URL: server.URL + "/v1"}},
		Model:    "timeout-long-stream-model",
		Keys:     []model.ChannelKey{{Enabled: true, ChannelKey: "stream-key"}},
	}
	if err := op.ChannelCreate(channel, ctx); err != nil {
		t.Fatalf("ChannelCreate failed: %v", err)
	}
	group := &model.Group{Name: "relay-first-token-timeout-long-stream-group", Mode: model.GroupModeFailover, FirstTokenTimeOut: 1}
	if err := op.GroupCreate(group, ctx); err != nil {
		t.Fatalf("GroupCreate failed: %v", err)
	}
	if err := op.GroupItemAdd(&model.GroupItem{GroupID: group.ID, ChannelID: channel.ID, ModelName: "timeout-long-stream-model", Priority: 1, Weight: 1}, ctx); err != nil {
		t.Fatalf("GroupItemAdd failed: %v", err)
	}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"relay-first-token-timeout-long-stream-group","messages":[{"role":"user","content":"hello"}],"stream":true}`))
	c.Request.Header.Set("Content-Type", "application/json")

	Handler(inbound.InboundTypeOpenAIChat, c)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected relay handler to succeed, got status %d body %s", recorder.Code, recorder.Body.String())
	}
	if hits.Load() != 1 {
		t.Fatalf("expected exactly one upstream request, got %d", hits.Load())
	}
	body := recorder.Body.String()
	if !strings.Contains(body, `"content":"first"`) || !strings.Contains(body, `"content":" second"`) {
		t.Fatalf("expected stream to continue after first chunk, got %s", body)
	}
	logs, err := op.RelayLogList(ctx, nil, nil, nil, 1, 1)
	if err != nil || len(logs) != 1 {
		t.Fatalf("expected one completed log, got %v, err=%v", logs, err)
	}
	entry := logs[0]
	if entry.RequestModelName != group.Name {
		t.Fatalf("expected current request log, got %q", entry.RequestModelName)
	}
	if entry.InputTokens != 1200 || entry.OutputTokens != 30 || entry.CacheReadTokens == nil || *entry.CacheReadTokens != 900 || entry.BillInputTokens == nil || *entry.BillInputTokens != 300 {
		t.Fatalf("upstream usage and cache breakdown not preserved: %+v", entry)
	}
	if entry.TransportInputTokens != nil || entry.FirstResponseTime != 0 {
		t.Fatalf("unexpected local estimate or first-response timing: %+v", entry)
	}
	if entry.Ftut <= 0 || entry.UseTime < entry.Ftut+1000 {
		t.Fatalf("first token and total duration not preserved: %+v", entry)
	}
}

func TestRelayWithoutParamOverridesDoesNotReadRequestBody(t *testing.T) {
	ctx := setupRelayTestDB(t)
	body := []byte(`{"messages":[]}`)
	request := &httpclient.Request{Body: body}
	attempt := &relayAttempt{
		relayRequest: &relayRequest{
			ctx:             ctx,
			internalRequest: &transformerModel.InternalLLMRequest{Request: transformerModel.Request{Model: "no-override-model"}},
		},
		channel: &model.Channel{},
	}
	if err := attempt.applyParamOverrideToWire(request); err != nil {
		t.Fatal(err)
	}
	if &request.Body[0] != &body[0] {
		t.Fatal("request body changed without overrides")
	}
}

func TestHandlerAppliesChannelParamOverride(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := setupRelayTestDB(t)

	var capturedBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read upstream request body failed: %v", err)
		}
		capturedBody = append([]byte(nil), body...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_1","object":"chat.completion","created":1,"model":"override-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer server.Close()

	override := `{"temperature":0.2,"max_tokens":7}`
	channel := &model.Channel{
		Name:          "relay-param-override",
		Type:          outbound.OutboundTypeOpenAIChat,
		Enabled:       true,
		BaseUrls:      []model.BaseUrl{{URL: server.URL + "/v1"}},
		Model:         "override-model",
		Keys:          []model.ChannelKey{{Enabled: true, ChannelKey: "override-key"}},
		ParamOverride: &override,
	}
	if err := op.ChannelCreate(channel, ctx); err != nil {
		t.Fatalf("ChannelCreate failed: %v", err)
	}

	group := &model.Group{Name: "relay-param-override-group", Mode: model.GroupModeFailover}
	if err := op.GroupCreate(group, ctx); err != nil {
		t.Fatalf("GroupCreate failed: %v", err)
	}
	if err := op.GroupItemAdd(&model.GroupItem{GroupID: group.ID, ChannelID: channel.ID, ModelName: "override-model", Priority: 1, Weight: 1}, ctx); err != nil {
		t.Fatalf("GroupItemAdd failed: %v", err)
	}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"relay-param-override-group","messages":[{"role":"user","content":"hello"}],"temperature":1}`))
	c.Request.Header.Set("Content-Type", "application/json")

	Handler(inbound.InboundTypeOpenAIChat, c)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected relay handler to succeed, got status %d body %s", recorder.Code, recorder.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(capturedBody, &payload); err != nil {
		t.Fatalf("unmarshal upstream request failed: %v", err)
	}
	if payload["temperature"] != 0.2 {
		t.Fatalf("expected temperature override, got %#v", payload["temperature"])
	}
	if payload["max_tokens"] != float64(7) {
		t.Fatalf("expected max_tokens override, got %#v", payload["max_tokens"])
	}
	if payload["model"] != "override-model" {
		t.Fatalf("expected model to remain upstream model, got %#v", payload["model"])
	}
}

func TestRelayMetricsKeepsResponseModelAndTokenUsage(t *testing.T) {
	metrics := NewRelayMetrics(0, "alias-model", nil, &transformerModel.InternalLLMRequest{Request: transformerModel.Request{Model: "alias-model"}}, "")
	metrics.StartTime = time.Now()

	metrics.SetInternalResponse(&transformerModel.InternalLLMResponse{Response: transformerModel.Response{Model: "gpt-4o-mini",
		Usage: &transformerModel.Usage{
			PromptTokens:     1000,
			CompletionTokens: 2000,
		}},
	}, "gpt-4o-mini")

	if metrics.ActualModel != "gpt-4o-mini" {
		t.Fatalf("expected actual model to use response model, got %q", metrics.ActualModel)
	}
	if metrics.Stats.InputToken != 1000 || metrics.Stats.OutputToken != 2000 {
		t.Fatalf("unexpected token usage: %+v", metrics.Stats)
	}
}

func TestRelayMetricsCapturesOpenAICompatibleInputBreakdown(t *testing.T) {
	metrics := NewRelayMetrics(0, "alias-model", nil, &transformerModel.InternalLLMRequest{Request: transformerModel.Request{Model: "alias-model"}}, "")
	metrics.SetInternalResponse(&transformerModel.InternalLLMResponse{Response: transformerModel.Response{Model: "gpt-4o-mini",
		Usage: &transformerModel.Usage{
			PromptTokens:     1200,
			CompletionTokens: 300,
			PromptTokensDetails: &transformerModel.PromptTokensDetails{
				CachedTokens: 900,
			},
		}},
	}, "gpt-4o-mini")

	if metrics.BillInputTokens == nil || *metrics.BillInputTokens != 300 {
		t.Fatalf("expected billed input tokens to exclude cache read tokens, got %#v", metrics.BillInputTokens)
	}
	if metrics.CacheReadTokens == nil || *metrics.CacheReadTokens != 900 {
		t.Fatalf("expected cache read tokens to be captured, got %#v", metrics.CacheReadTokens)
	}
	if metrics.Stats.CacheReadToken != 900 {
		t.Fatalf("expected stats cache read tokens to be captured, got %d", metrics.Stats.CacheReadToken)
	}
	if metrics.CacheWriteTokens == nil || *metrics.CacheWriteTokens != 0 {
		t.Fatalf("expected cache write tokens to default to zero, got %#v", metrics.CacheWriteTokens)
	}
}

func TestRelayMetricsCapturesAnthropicInputBreakdown(t *testing.T) {
	metrics := NewRelayMetrics(0, "alias-model", nil, &transformerModel.InternalLLMRequest{Request: transformerModel.Request{Model: "alias-model"}}, "")
	metrics.SetInternalResponse(&transformerModel.InternalLLMResponse{Response: transformerModel.Response{Model: "claude-sonnet-4-5",
		Usage: &transformerModel.Usage{
			PromptTokens:     1850,
			CompletionTokens: 180,
			PromptTokensDetails: &transformerModel.PromptTokensDetails{
				CachedTokens: 1200, WriteCachedTokens: 250,
			},
		}},
	}, "claude-sonnet-4-5")

	if metrics.BillInputTokens == nil || *metrics.BillInputTokens != 400 {
		t.Fatalf("expected anthropic billed input tokens to keep prompt tokens as-is, got %#v", metrics.BillInputTokens)
	}
	if metrics.CacheReadTokens == nil || *metrics.CacheReadTokens != 1200 {
		t.Fatalf("expected anthropic cache read tokens to be captured, got %#v", metrics.CacheReadTokens)
	}
	if metrics.CacheWriteTokens == nil || *metrics.CacheWriteTokens != 250 {
		t.Fatalf("expected anthropic cache write tokens to be captured, got %#v", metrics.CacheWriteTokens)
	}
}

func TestDefaultWSModeForRequest(t *testing.T) {
	previousResponseID := "resp_123"
	if got := defaultWSModeForRequest(&transformerModel.InternalLLMRequest{Request: transformerModel.Request{PreviousResponseID: &previousResponseID}}); got != model.RelayLogWSModeContinuation {
		t.Fatalf("expected previous_response_id request to be marked as continuation, got %q", got)
	}
	if got := defaultWSModeForRequest(&transformerModel.InternalLLMRequest{Request: transformerModel.Request{Messages: []transformerModel.Message{{Role: "user"}}}}); got != model.RelayLogWSModeFresh {
		t.Fatalf("expected ordinary request to be marked as fresh, got %q", got)
	}
}

func TestHandlerStopsFailoverWhenContinuationTransportIsUnavailable(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := setupRelayTestDB(t)

	var secondHits atomic.Int32
	firstChannel := &model.Channel{
		Name:     "relay-ws-continuation-first",
		Type:     outbound.OutboundTypeOpenAIResponse,
		Enabled:  true,
		BaseUrls: []model.BaseUrl{{URL: "https://first.example/v1"}},
		Model:    "gpt-4o",
		Keys:     []model.ChannelKey{{Enabled: true, ChannelKey: "first-key"}},
	}
	if err := op.ChannelCreate(firstChannel, ctx); err != nil {
		t.Fatalf("ChannelCreate first channel failed: %v", err)
	}

	secondServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondHits.Add(1)
		http.Error(w, `{"error":"should not be reached"}`, http.StatusServiceUnavailable)
	}))
	defer secondServer.Close()

	secondChannel := &model.Channel{
		Name:     "relay-ws-continuation-second",
		Type:     outbound.OutboundTypeOpenAIResponse,
		Enabled:  true,
		BaseUrls: []model.BaseUrl{{URL: secondServer.URL + "/v1"}},
		Model:    "gpt-4o",
		Keys:     []model.ChannelKey{{Enabled: true, ChannelKey: "second-key"}},
	}
	if err := op.ChannelCreate(secondChannel, ctx); err != nil {
		t.Fatalf("ChannelCreate second channel failed: %v", err)
	}

	group := &model.Group{Name: "relay-ws-continuation-group", Mode: model.GroupModeFailover, SessionKeepTime: 60}
	if err := op.GroupCreate(group, ctx); err != nil {
		t.Fatalf("GroupCreate failed: %v", err)
	}
	if err := op.GroupItemAdd(&model.GroupItem{GroupID: group.ID, ChannelID: firstChannel.ID, ModelName: "gpt-4o", Priority: 1, Weight: 1}, ctx); err != nil {
		t.Fatalf("GroupItemAdd first item failed: %v", err)
	}
	if err := op.GroupItemAdd(&model.GroupItem{GroupID: group.ID, ChannelID: secondChannel.ID, ModelName: "gpt-4o", Priority: 2, Weight: 1}, ctx); err != nil {
		t.Fatalf("GroupItemAdd second item failed: %v", err)
	}

	balancer.SetSticky(77, "relay-ws-continuation-group", firstChannel.ID, firstChannel.Keys[0].ID)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set("api_key_id", 77)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"relay-ws-continuation-group","previous_response_id":"resp_prev","input":"hello","stream":true}`))
	c.Request.Header.Set("Content-Type", "application/json")

	// 创建并立即关闭一个连接，模拟池里残留的失效上游 WS。
	wsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		conn.Close(websocket.StatusNormalClosure, "")
	}))
	defer wsServer.Close()

	firstChannel.BaseUrls = []model.BaseUrl{{URL: wsServer.URL + "/v1"}}
	if _, err := op.ChannelUpdate(&model.ChannelUpdateRequest{ID: firstChannel.ID, BaseUrls: &firstChannel.BaseUrls}, ctx); err != nil {
		t.Fatalf("ChannelUpdate first channel failed: %v", err)
	}

	Handler(inbound.InboundTypeOpenAIResponse, c)

	if recorder.Code != http.StatusConflict {
		t.Fatalf("expected continuation transport failure to return 409, got %d body %s", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "上游连续会话已中断") {
		t.Fatalf("expected conversation reset error response body, got %s", recorder.Body.String())
	}
	if secondHits.Load() != 0 {
		t.Fatalf("expected failover to stop before hitting second channel, got %d hits", secondHits.Load())
	}
	if sticky := balancer.GetSticky(77, "relay-ws-continuation-group", time.Minute); sticky != nil {
		t.Fatalf("expected sticky to be cleared after continuation failure, got %#v", sticky)
	}
}

func TestForwardDoesNotUseWSForFreshHTTPIngress(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := setupRelayTestDB(t)

	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			w.WriteHeader(http.StatusUpgradeRequired)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_http","object":"response","created":1,"model":"gpt-4o","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"input_tokens_details":{"cached_tokens":0},"output_tokens":1,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":2}}`))
	}))
	defer httpServer.Close()

	channel := &model.Channel{
		Name:     "relay-ws-downgrade",
		Type:     outbound.OutboundTypeOpenAIResponse,
		Enabled:  true,
		BaseUrls: []model.BaseUrl{{URL: httpServer.URL + "/v1"}},
		Model:    "gpt-4o",
		Keys:     []model.ChannelKey{{Enabled: true, ChannelKey: "downgrade-key"}},
	}
	if err := op.ChannelCreate(channel, ctx); err != nil {
		t.Fatalf("ChannelCreate failed: %v", err)
	}

	writer := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(writer)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-4o","input":"hello"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	internalReq := &transformerModel.InternalLLMRequest{Request: transformerModel.Request{Messages: []transformerModel.Message{{Role: "user", Content: transformerModel.MessageContent{Content: stringPtr("hello")}}}, Model: "gpt-4o", Stream: boolPtr(false), APIFormat: transformerModel.APIFormatOpenAIResponse}}
	req := &relayRequest{
		c:               c,
		inAdapter:       inbound.Get(inbound.InboundTypeOpenAIResponse),
		internalRequest: internalReq,
		metrics:         NewRelayMetrics(1, "gpt-4o", nil, internalReq, ""),
		apiKeyID:        1,
		requestModel:    "gpt-4o",
	}
	ra := &relayAttempt{
		relayRequest: req,
		outAdapter:   outbound.Get(channel.Type),
		channel:      channel,
		usedKey:      channel.Keys[0],
	}

	statusCode, err := ra.forward()
	if err != nil {
		t.Fatalf("expected http downgrade path to succeed, got err %v", err)
	}
	if statusCode != http.StatusOK {
		t.Fatalf("expected downgrade request to succeed via http, got %d", statusCode)
	}
	if req.metrics.UsedWS {
		t.Fatalf("expected fresh HTTP ingress to avoid upstream websocket")
	}
}

func TestForwardViaHTTPClearsDefaultGoUserAgent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := setupRelayTestDB(t)

	var seenUserAgent atomic.Pointer[string]
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ua := r.Header.Get("User-Agent")
		seenUserAgent.Store(&ua)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_ua","object":"response","created":1,"model":"gpt-4o","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
	}))
	defer server.Close()

	channel := &model.Channel{
		Name:     "relay-http-ua",
		Type:     outbound.OutboundTypeOpenAIResponse,
		Enabled:  true,
		BaseUrls: []model.BaseUrl{{URL: server.URL + "/v1"}},
		Model:    "gpt-4o",
		Keys:     []model.ChannelKey{{Enabled: true, ChannelKey: "ua-key"}},
	}
	if err := op.ChannelCreate(channel, ctx); err != nil {
		t.Fatalf("ChannelCreate failed: %v", err)
	}

	writer := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(writer)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	internalReq := &transformerModel.InternalLLMRequest{Request: transformerModel.Request{Messages: []transformerModel.Message{{Role: "user", Content: transformerModel.MessageContent{Content: stringPtr("hello")}}}, Model: "gpt-4o", Stream: boolPtr(false), APIFormat: transformerModel.APIFormatOpenAIResponse}}
	req := &relayRequest{c: c, inAdapter: inbound.Get(inbound.InboundTypeOpenAIResponse), internalRequest: internalReq, metrics: NewRelayMetrics(1, "gpt-4o", nil, internalReq, ""), apiKeyID: 1, requestModel: "gpt-4o"}
	ra := &relayAttempt{relayRequest: req, outAdapter: outbound.Get(channel.Type), channel: channel, usedKey: channel.Keys[0]}

	statusCode, err := ra.forwardViaHTTP(context.Background())
	if err != nil || statusCode != http.StatusOK {
		t.Fatalf("expected http request to succeed status=%d err=%v", statusCode, err)
	}
	if got := seenUserAgent.Load(); got == nil || *got != "" {
		t.Fatalf("expected empty user-agent to suppress Go default, got %#v", got)
	}
}

func TestForwardViaWSPreservesClientUserAgentHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := setupRelayTestDB(t)

	var seenUserAgent atomic.Pointer[string]
	var seenAcceptLanguage atomic.Pointer[string]
	wsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ua := r.Header.Get("User-Agent")
		al := r.Header.Get("Accept-Language")
		seenUserAgent.Store(&ua)
		seenAcceptLanguage.Store(&al)

		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")

		_, _, err = conn.Read(r.Context())
		if err != nil {
			return
		}

		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"response.created","response":{"id":"resp_header","model":"gpt-4o"}}`))
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"response.output_text.delta","delta":"ok"}`))
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"response.completed","response":{"id":"resp_header","model":"gpt-4o","status":"completed","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`))
	}))
	defer wsServer.Close()

	channel := &model.Channel{
		Name:     "relay-ws-header-forward",
		Type:     outbound.OutboundTypeOpenAIResponse,
		Enabled:  true,
		BaseUrls: []model.BaseUrl{{URL: wsServer.URL + "/v1"}},
		Model:    "gpt-4o",
		Keys:     []model.ChannelKey{{Enabled: true, ChannelKey: "header-key"}},
	}
	if err := op.ChannelCreate(channel, ctx); err != nil {
		t.Fatalf("ChannelCreate failed: %v", err)
	}

	writer := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(writer)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Request.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	internalReq := &transformerModel.InternalLLMRequest{Request: transformerModel.Request{Messages: []transformerModel.Message{{Role: "user", Content: transformerModel.MessageContent{Content: stringPtr("hello")}}}, Model: "gpt-4o", Stream: boolPtr(true)}}
	req := &relayRequest{
		c:               c,
		inAdapter:       inbound.Get(inbound.InboundTypeOpenAIResponse),
		internalRequest: internalReq,
		metrics:         NewRelayMetrics(1, "gpt-4o", nil, internalReq, ""),
		apiKeyID:        1,
		requestModel:    "gpt-4o",
	}
	ra := &relayAttempt{
		relayRequest: req,
		outAdapter:   outbound.Get(channel.Type),
		channel:      channel,
		usedKey:      channel.Keys[0],
	}

	statusCode, err := ra.forwardViaWS(context.Background())
	if err != nil {
		t.Fatalf("expected ws request to succeed, got err %v", err)
	}
	if statusCode != http.StatusOK {
		t.Fatalf("expected ws request to succeed, got %d", statusCode)
	}

	// AxonHub's WebSocket dialer sets its own User-Agent; what matters is that
	// Octopus does not leak the client's or Go's default value through.
	if got := seenUserAgent.Load(); got != nil && strings.Contains(*got, "Go-http-client") {
		t.Fatalf("expected upstream ws handshake to avoid Go's default user-agent, got %#v", got)
	}
	if got := seenAcceptLanguage.Load(); got == nil || *got != "zh-CN,zh;q=0.9" {
		t.Fatalf("expected accept-language to be forwarded, got %#v", got)
	}

}

func TestHandlerRetryEnabledDoesNotTurnRecent429IntoNoAvailableKey(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := setupRelayTestDB(t)

	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "1")
		http.Error(w, `{"error":"rate limited"}`, http.StatusTooManyRequests)
	}))
	defer server.Close()

	channel := &model.Channel{
		Name:     "relay-retry-429",
		Type:     outbound.OutboundTypeOpenAIChat,
		Enabled:  true,
		BaseUrls: []model.BaseUrl{{URL: server.URL + "/v1"}},
		Model:    "retry-model",
		Keys: []model.ChannelKey{{
			Enabled:          true,
			ChannelKey:       "retry-key",
			StatusCode:       429,
			LastUseTimeStamp: time.Now().Unix(),
		}},
	}
	if err := op.ChannelCreate(channel, ctx); err != nil {
		t.Fatalf("ChannelCreate failed: %v", err)
	}

	group := &model.Group{
		Name:         "relay-retry-429-group",
		Mode:         model.GroupModeFailover,
		RetryEnabled: true,
		MaxRetries:   2,
	}
	if err := op.GroupCreate(group, ctx); err != nil {
		t.Fatalf("GroupCreate failed: %v", err)
	}
	if err := op.GroupItemAdd(&model.GroupItem{GroupID: group.ID, ChannelID: channel.ID, ModelName: "retry-model", Priority: 1, Weight: 1}, ctx); err != nil {
		t.Fatalf("GroupItemAdd failed: %v", err)
	}

	recorder1 := httptest.NewRecorder()
	c1, _ := gin.CreateTestContext(recorder1)
	c1.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"relay-retry-429-group","messages":[{"role":"user","content":"hello"}]}`))
	c1.Request.Header.Set("Content-Type", "application/json")
	Handler(inbound.InboundTypeOpenAIChat, c1)

	if recorder1.Code != http.StatusTooManyRequests {
		t.Fatalf("expected first request to pass through 429, got status %d body %s", recorder1.Code, recorder1.Body.String())
	}
	if hits.Load() != 2 {
		t.Fatalf("expected same-channel retries to attempt upstream twice, got %d", hits.Load())
	}
	if got := recorder1.Header().Get("Retry-After"); got != "1" {
		t.Fatalf("expected Retry-After header to be forwarded, got %q", got)
	}

	recorder2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(recorder2)
	c2.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"relay-retry-429-group","messages":[{"role":"user","content":"again"}]}`))
	c2.Request.Header.Set("Content-Type", "application/json")
	Handler(inbound.InboundTypeOpenAIChat, c2)

	if recorder2.Code != http.StatusTooManyRequests {
		t.Fatalf("expected second request to still reach upstream and return 429, got status %d body %s", recorder2.Code, recorder2.Body.String())
	}
	if hits.Load() != 4 {
		t.Fatalf("expected second request to retry upstream twice instead of no available key, got %d total hits", hits.Load())
	}
	if strings.Contains(recorder2.Body.String(), "no available key") {
		t.Fatalf("expected second response body not to mention no available key, got %s", recorder2.Body.String())
	}
}

func TestHandlerUsesNextKeyWhenFirstKeyCircuitIsOpen(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := setupRelayTestDB(t)
	if err := op.SettingSetString(model.SettingKeyCircuitBreakerEnabled, "true"); err != nil {
		t.Fatal(err)
	}

	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if got := r.Header.Get("Authorization"); got != "Bearer second-key" {
			http.Error(w, fmt.Sprintf(`{"error":"unexpected auth %q"}`, got), http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_1","object":"chat.completion","created":1,"model":"multi-key-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer server.Close()

	channel := &model.Channel{
		Name:     "relay-multi-key-circuit",
		Type:     outbound.OutboundTypeOpenAIChat,
		Enabled:  true,
		BaseUrls: []model.BaseUrl{{URL: server.URL + "/v1"}},
		Model:    "multi-key-model",
		Keys: []model.ChannelKey{
			{Enabled: true, ChannelKey: "first-key"},
			{Enabled: true, ChannelKey: "second-key"},
		},
	}
	if err := op.ChannelCreate(channel, ctx); err != nil {
		t.Fatalf("ChannelCreate failed: %v", err)
	}

	group := &model.Group{Name: "relay-multi-key-group", Mode: model.GroupModeFailover}
	if err := op.GroupCreate(group, ctx); err != nil {
		t.Fatalf("GroupCreate failed: %v", err)
	}
	if err := op.GroupItemAdd(&model.GroupItem{GroupID: group.ID, ChannelID: channel.ID, ModelName: "multi-key-model", Priority: 1, Weight: 1}, ctx); err != nil {
		t.Fatalf("GroupItemAdd failed: %v", err)
	}

	for i := 0; i < 5; i++ {
		balancer.RecordFailure(channel.ID, channel.Keys[0].ID, "multi-key-model", balancer.FailureHard)
	}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"relay-multi-key-group","messages":[{"role":"user","content":"hello"}]}`))
	c.Request.Header.Set("Content-Type", "application/json")
	Handler(inbound.InboundTypeOpenAIChat, c)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected request to succeed via second key, got status %d body %s", recorder.Code, recorder.Body.String())
	}
	if hits.Load() != 1 {
		t.Fatalf("expected exactly one upstream call through second key, got %d", hits.Load())
	}
	if !strings.Contains(recorder.Body.String(), `"content":"ok"`) {
		t.Fatalf("expected success response body, got %s", recorder.Body.String())
	}
}

func TestSoftRateLimitFailureDoesNotTripOrAmplifyCircuitBreaker(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := setupRelayTestDB(t)
	if err := op.SettingSetString(model.SettingKeyCircuitBreakerEnabled, "true"); err != nil {
		t.Fatal(err)
	}

	if err := op.SettingSetInt(model.SettingKeyCircuitBreakerThreshold, 2); err != nil {
		t.Fatalf("SettingSetInt threshold failed: %v", err)
	}
	if err := op.SettingSetInt(model.SettingKeyCircuitBreakerCooldown, 1); err != nil {
		t.Fatalf("SettingSetInt cooldown failed: %v", err)
	}
	if err := op.SettingSetInt(model.SettingKeyCircuitBreakerMaxCooldown, 8); err != nil {
		t.Fatalf("SettingSetInt max cooldown failed: %v", err)
	}

	var hits atomic.Int32
	var phase atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch phase.Load() {
		case 0:
			http.Error(w, `{"error":"server unavailable"}`, http.StatusInternalServerError)
		case 1:
			w.Header().Set("Retry-After", "1")
			http.Error(w, `{"error":"rate limited"}`, http.StatusTooManyRequests)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"resp_1","object":"chat.completion","created":1,"model":"breaker-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"}}]}`))
		}
	}))
	defer server.Close()

	channel := &model.Channel{
		Name:     "relay-soft-rate-limit",
		Type:     outbound.OutboundTypeOpenAIChat,
		Enabled:  true,
		BaseUrls: []model.BaseUrl{{URL: server.URL + "/v1"}},
		Model:    "breaker-model",
		Keys:     []model.ChannelKey{{Enabled: true, ChannelKey: "breaker-key"}},
	}
	if err := op.ChannelCreate(channel, ctx); err != nil {
		t.Fatalf("ChannelCreate failed: %v", err)
	}

	group := &model.Group{
		Name:         "relay-soft-rate-limit-group",
		Mode:         model.GroupModeFailover,
		RetryEnabled: true,
		MaxRetries:   1,
	}
	if err := op.GroupCreate(group, ctx); err != nil {
		t.Fatalf("GroupCreate failed: %v", err)
	}
	if err := op.GroupItemAdd(&model.GroupItem{GroupID: group.ID, ChannelID: channel.ID, ModelName: "breaker-model", Priority: 1, Weight: 1}, ctx); err != nil {
		t.Fatalf("GroupItemAdd failed: %v", err)
	}

	makeRequest := func(body string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		Handler(inbound.InboundTypeOpenAIChat, c)
		return recorder
	}

	resp1 := makeRequest(`{"model":"relay-soft-rate-limit-group","messages":[{"role":"user","content":"first"}]}`)
	if resp1.Code != http.StatusInternalServerError {
		t.Fatalf("expected first hard failure to return 500, got status %d body %s", resp1.Code, resp1.Body.String())
	}

	resp2 := makeRequest(`{"model":"relay-soft-rate-limit-group","messages":[{"role":"user","content":"second"}]}`)
	if resp2.Code != http.StatusInternalServerError {
		t.Fatalf("expected second hard failure to return 500 and trip breaker, got status %d body %s", resp2.Code, resp2.Body.String())
	}

	resp3 := makeRequest(`{"model":"relay-soft-rate-limit-group","messages":[{"role":"user","content":"third"}]}`)
	if resp3.Code != http.StatusBadGateway {
		t.Fatalf("expected open circuit to reject request before upstream call, got status %d body %s", resp3.Code, resp3.Body.String())
	}

	time.Sleep(1100 * time.Millisecond)
	phase.Store(1)
	resp4 := makeRequest(`{"model":"relay-soft-rate-limit-group","messages":[{"role":"user","content":"fourth"}]}`)
	if resp4.Code != http.StatusTooManyRequests {
		t.Fatalf("expected half-open probe to return passthrough 429, got status %d body %s", resp4.Code, resp4.Body.String())
	}
	if hits.Load() != 3 {
		t.Fatalf("expected exactly three upstream calls after soft-rate-limit probe, got %d", hits.Load())
	}

	resp5 := makeRequest(`{"model":"relay-soft-rate-limit-group","messages":[{"role":"user","content":"fifth"}]}`)
	if resp5.Code != http.StatusBadGateway {
		t.Fatalf("expected circuit to reopen after soft probe without passing, got status %d body %s", resp5.Code, resp5.Body.String())
	}

	time.Sleep(1100 * time.Millisecond)
	phase.Store(2)
	resp6 := makeRequest(`{"model":"relay-soft-rate-limit-group","messages":[{"role":"user","content":"sixth"}]}`)
	if resp6.Code != http.StatusOK {
		t.Fatalf("expected breaker to recover after second equal-length cooldown, got status %d body %s", resp6.Code, resp6.Body.String())
	}
	if hits.Load() != 4 {
		t.Fatalf("expected success probe to make one additional upstream call, got %d", hits.Load())
	}
}

func TestHandleResponsesCompactProxiesSuccessfulResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := setupRelayTestDB(t)

	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/v1/responses/compact" {
			http.Error(w, `{"error":"unexpected path"}`, http.StatusNotFound)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer compact-key" {
			http.Error(w, fmt.Sprintf(`{"error":"unexpected auth %q"}`, got), http.StatusUnauthorized)
			return
		}
		if got := r.Header.Values("Content-Type"); len(got) != 1 || got[0] != "application/json" {
			http.Error(w, fmt.Sprintf(`{"error":"unexpected content-type values %#v"}`, got), http.StatusBadRequest)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"previous_response_id":"resp_123"`) {
			http.Error(w, `{"error":"missing previous_response_id"}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_cmp_1","object":"response.compaction","created_at":1764967971,"output":[{"id":"cmp_001","type":"compaction","encrypted_content":"secret"}],"usage":{"input_tokens":12,"input_tokens_details":{"cached_tokens":3},"output_tokens":4,"output_tokens_details":{"reasoning_tokens":1},"total_tokens":16}}`))
	}))
	defer server.Close()

	channel := &model.Channel{
		Name:         "relay-compact-openai",
		Type:         outbound.OutboundTypeOpenAIResponse,
		Enabled:      true,
		BaseUrls:     []model.BaseUrl{{URL: server.URL + "/v1"}},
		Model:        "compact-model",
		CustomHeader: []model.CustomHeader{{HeaderKey: "Content-Type", HeaderValue: "text/plain"}},
		Keys:         []model.ChannelKey{{Enabled: true, ChannelKey: "compact-key"}},
	}
	if err := op.ChannelCreate(channel, ctx); err != nil {
		t.Fatalf("ChannelCreate failed: %v", err)
	}

	group := &model.Group{Name: "relay-compact-group", Mode: model.GroupModeFailover}
	if err := op.GroupCreate(group, ctx); err != nil {
		t.Fatalf("GroupCreate failed: %v", err)
	}
	if err := op.GroupItemAdd(&model.GroupItem{GroupID: group.ID, ChannelID: channel.ID, ModelName: "compact-model", Priority: 1, Weight: 1}, ctx); err != nil {
		t.Fatalf("GroupItemAdd failed: %v", err)
	}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set("api_key_id", 42)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/compact", strings.NewReader(`{"model":"relay-compact-group","previous_response_id":"resp_123"}`))
	c.Request.Header.Set("Content-Type", "application/json; charset=utf-8")

	HandleResponsesCompact(c)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected compact proxy to succeed, got status %d body %s", recorder.Code, recorder.Body.String())
	}
	if hits.Load() != 1 {
		t.Fatalf("expected exactly one upstream compact request, got %d", hits.Load())
	}
	if !strings.Contains(recorder.Body.String(), `"object":"response.compaction"`) {
		t.Fatalf("expected compact response to be proxied, got %s", recorder.Body.String())
	}
	if sticky := balancer.GetSticky(42, "relay-compact-group", time.Minute); sticky == nil || sticky.ChannelID != channel.ID {
		t.Fatalf("expected compact success to refresh sticky channel, got %#v", sticky)
	}
	logItems, err := op.RelayLogList(ctx, nil, nil, nil, 1, 10)
	if err != nil {
		t.Fatalf("RelayLogList failed: %v", err)
	}
	if len(logItems) == 0 {
		t.Fatalf("expected compact request to be logged")
	}
	if logItems[0].InputTokens != 12 || logItems[0].OutputTokens != 4 {
		t.Fatalf("expected compact usage to be logged, got input=%d output=%d", logItems[0].InputTokens, logItems[0].OutputTokens)
	}
}

func TestHandleResponsesCompactSkipsIncompatibleChannels(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := setupRelayTestDB(t)

	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_cmp_2","object":"response.compaction","created_at":1,"output":[{"id":"cmp_2","type":"compaction","encrypted_content":"test"}],"usage":{"input_tokens":1,"input_tokens_details":{"cached_tokens":0},"output_tokens":1,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":2}}`))
	}))
	defer server.Close()

	chatChannel := &model.Channel{
		Name:     "relay-compact-chat-only",
		Type:     outbound.OutboundTypeOpenAIChat,
		Enabled:  true,
		BaseUrls: []model.BaseUrl{{URL: server.URL + "/v1"}},
		Model:    "compact-model",
		Keys:     []model.ChannelKey{{Enabled: true, ChannelKey: "chat-key"}},
	}
	if err := op.ChannelCreate(chatChannel, ctx); err != nil {
		t.Fatalf("ChannelCreate chat channel failed: %v", err)
	}

	responseChannel := &model.Channel{
		Name:     "relay-compact-response",
		Type:     outbound.OutboundTypeOpenAIResponse,
		Enabled:  true,
		BaseUrls: []model.BaseUrl{{URL: server.URL + "/v1"}},
		Model:    "compact-model",
		Keys:     []model.ChannelKey{{Enabled: true, ChannelKey: "response-key"}},
	}
	if err := op.ChannelCreate(responseChannel, ctx); err != nil {
		t.Fatalf("ChannelCreate response channel failed: %v", err)
	}

	group := &model.Group{Name: "relay-compact-mixed-group", Mode: model.GroupModeFailover}
	if err := op.GroupCreate(group, ctx); err != nil {
		t.Fatalf("GroupCreate failed: %v", err)
	}
	if err := op.GroupItemAdd(&model.GroupItem{GroupID: group.ID, ChannelID: chatChannel.ID, ModelName: "compact-model", Priority: 1, Weight: 1}, ctx); err != nil {
		t.Fatalf("GroupItemAdd chat item failed: %v", err)
	}
	if err := op.GroupItemAdd(&model.GroupItem{GroupID: group.ID, ChannelID: responseChannel.ID, ModelName: "compact-model", Priority: 2, Weight: 1}, ctx); err != nil {
		t.Fatalf("GroupItemAdd response item failed: %v", err)
	}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/compact", strings.NewReader(`{"model":"relay-compact-mixed-group","input":[{"role":"user","content":"hello"}]}`))
	c.Request.Header.Set("Content-Type", "application/json")

	HandleResponsesCompact(c)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected compact proxy to skip chat-only channel and succeed, got status %d body %s", recorder.Code, recorder.Body.String())
	}
	if hits.Load() != 1 {
		t.Fatalf("expected only the compatible response channel to be called, got %d hits", hits.Load())
	}
	logs, err := op.RelayLogList(ctx, nil, nil, nil, 1, 10)
	if err != nil {
		t.Fatalf("RelayLogList failed: %v", err)
	}
	if len(logs) == 0 || len(logs[0].Attempts) < 2 {
		t.Fatalf("expected relay attempts to include skipped incompatible channel, got %#v", logs)
	}
	if logs[0].Attempts[0].Status != model.AttemptSkipped {
		t.Fatalf("expected first attempt to skip incompatible channel, got %#v", logs[0].Attempts[0])
	}
}

func TestHandlerDisabledCircuitKeepsCallingUpstream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := setupRelayTestDB(t)
	op.StatsChannelRecentClear()
	t.Cleanup(op.StatsChannelRecentClear)
	var hits atomic.Int32
	var status atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, `{"error":"upstream unavailable"}`, int(status.Load()))
	}))
	defer server.Close()
	channel := &model.Channel{
		Name: "single-upstream", Type: outbound.OutboundTypeOpenAIChat, Enabled: true,
		BaseUrls: []model.BaseUrl{{URL: server.URL + "/v1"}}, Model: "model",
		Keys: []model.ChannelKey{{Enabled: true, ChannelKey: "test-key"}},
	}
	if err := op.ChannelCreate(channel, ctx); err != nil {
		t.Fatal(err)
	}
	group := &model.Group{Name: "single-upstream-group", Mode: model.GroupModeFailover}
	if err := op.GroupCreate(group, ctx); err != nil {
		t.Fatal(err)
	}
	if err := op.GroupItemAdd(&model.GroupItem{GroupID: group.ID, ChannelID: channel.ID, ModelName: "model", Priority: 1, Weight: 1}, ctx); err != nil {
		t.Fatal(err)
	}
	for _, code := range []int{429, 503, 500} {
		status.Store(int32(code))
		for i := 0; i < 7; i++ {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"single-upstream-group","messages":[{"role":"user","content":"hello"}]}`))
			c.Request.Header.Set("Content-Type", "application/json")
			Handler(inbound.InboundTypeOpenAIChat, c)
			if recorder.Code != code {
				t.Fatalf("expected upstream status %d after repeated failures, got %d: %s", code, recorder.Code, recorder.Body.String())
			}
		}
	}
	if hits.Load() != 21 {
		t.Fatalf("expected one upstream attempt per request, got %d", hits.Load())
	}
	if len(balancer.ListCircuitSnapshots()) != 0 {
		t.Fatal("disabled breaker accumulated state")
	}
	for _, health := range op.StatsChannelRecentSnapshot(time.Hour) {
		if health.ChannelID == channel.ID && health.RequestFailed == 21 {
			return
		}
	}
	t.Fatal("channel failure statistics were not preserved")
}

func setupRelayTestDB(t *testing.T) context.Context {
	t.Helper()

	if dbpkg.GetDB() != nil {
		_ = dbpkg.Close()
	}
	balancer.Reset()
	resetWSConversationStateStore()
	axon.ResetWebSocketTransportsForTest()
	resetWSAffinityStoreForTest()

	dbPath := filepath.Join(t.TempDir(), "octopus-relay-test.db")
	if err := dbpkg.InitDB("sqlite", dbPath, false); err != nil {
		t.Fatalf("InitDB failed: %v", err)
	}
	if err := op.InitCache(); err != nil {
		t.Fatalf("InitCache failed: %v", err)
	}
	t.Cleanup(func() {
		balancer.Reset()
		resetWSConversationStateStore()
		axon.ResetWebSocketTransportsForTest()
		resetWSAffinityStoreForTest()
		_ = dbpkg.Close()
	})

	return context.Background()
}
