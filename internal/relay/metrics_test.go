package relay

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/bestruirui/octopus/internal/op"
	transformerModel "github.com/bestruirui/octopus/internal/transformer/model"
)

func TestLatestUserInputForLog(t *testing.T) {
	oldText := "earlier question"
	text := "latest question"
	otherText := "second text part"
	request := &transformerModel.InternalLLMRequest{Request: transformerModel.Request{Messages: []transformerModel.Message{
		{Role: "user", Content: transformerModel.MessageContent{Content: &oldText}},
		{Role: "assistant", Content: transformerModel.MessageContent{Content: &oldText}},
		{Role: "USER", Content: transformerModel.MessageContent{MultipleContent: []transformerModel.MessageContentPart{
			{Type: "input_text", Text: &text},
			{Type: "image_url", Text: &oldText},
			{Type: "text", Text: &otherText},
		}}},
	}}}

	if got, gap := latestUserInputForLog(request); got != text+"\n\n"+otherText || gap != 0 {
		t.Fatalf("latest user input = %q, want latest text parts only", got)
	}
}

func TestLatestUserInputForLogUsesLastUserMessage(t *testing.T) {
	textMessage := func(role, text string) transformerModel.Message {
		return transformerModel.Message{
			Role:    role,
			Content: transformerModel.MessageContent{Content: &text},
		}
	}
	imageMessage := transformerModel.Message{
		Role: "user",
		Content: transformerModel.MessageContent{MultipleContent: []transformerModel.MessageContentPart{
			{Type: "image_url", Text: stringPtr("hidden image payload")},
		}},
	}

	tests := []struct {
		name     string
		messages []transformerModel.Message
		want     string
	}{
		{
			name: "ignores adjacent context before the latest user message",
			messages: []transformerModel.Message{
				textMessage("user", "old question"),
				textMessage("assistant", "old answer"),
				textMessage("user", "[Context from the interrupted assistant response]"),
				textMessage("user", "gateway metadata"),
				textMessage(" USER ", "current question"),
			},
			want: "current question",
		},
		{
			name: "merges visible text blocks and skips image data",
			messages: []transformerModel.Message{
				textMessage("user", "memory context"),
				{
					Role: "user",
					Content: transformerModel.MessageContent{MultipleContent: []transformerModel.MessageContentPart{
						{Type: "input_text", Text: stringPtr("question")},
						{Type: "image_url", Text: stringPtr("hidden image payload")},
						{Type: "text", Text: stringPtr("details")},
					}},
				},
			},
			want: "question\n\ndetails",
		},
		{
			name: "image-only user after an assistant turn does not show older input",
			messages: []transformerModel.Message{
				textMessage("user", "old question"),
				textMessage("assistant", "answer"),
				imageMessage,
			},
			want: "",
		},
		{
			name: "an image-only message does not borrow adjacent text",
			messages: []transformerModel.Message{
				textMessage("user", "current question"),
				imageMessage,
			},
			want: "",
		},
		{
			name: "trailing assistant and tool messages do not hide the last user turn",
			messages: []transformerModel.Message{
				textMessage("user", "current question"),
				textMessage("assistant", "tool call"),
				textMessage("tool", "tool result"),
			},
			want: "current question",
		},
		{
			name: "empty user message does not borrow adjacent text",
			messages: []transformerModel.Message{
				textMessage("user", "memory context"),
				textMessage("user", ""),
			},
			want: "",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := &transformerModel.InternalLLMRequest{Request: transformerModel.Request{Messages: test.messages}}
			if got, gap := latestUserInputForLog(request); got != test.want || gap != 0 {
				t.Fatalf("latest user input = %q, want %q", got, test.want)
			}
		})
	}
}

func TestLatestUserInputForLogKeepsTextLargerThanFormerLimit(t *testing.T) {
	text := strings.Repeat("a", 20*1024)
	request := &transformerModel.InternalLLMRequest{Request: transformerModel.Request{Messages: []transformerModel.Message{
		{Role: "user", Content: transformerModel.MessageContent{MultipleContent: []transformerModel.MessageContentPart{
			{Type: "text", Text: &text},
			{Type: "text", Text: stringPtr("latest part")},
		}}},
	}}}

	got, gap := latestUserInputForLog(request)
	want := text + "\n\nlatest part"
	if got != want || gap != 0 {
		t.Fatalf("preview length = %d bytes, want complete %d-byte input", len(got), len(want))
	}
}

func TestLatestUserInputForLogBoundsLargeText(t *testing.T) {
	const prefix = "开头\n\n...[truncated]\n\n"
	text := prefix + strings.Repeat("🙂", op.RelayLogRequestPreviewMaxBytes) + "末尾的问题？"
	request := &transformerModel.InternalLLMRequest{Request: transformerModel.Request{Messages: []transformerModel.Message{
		{Role: "user", Content: transformerModel.MessageContent{Content: &text}},
	}}}

	got, gap := latestUserInputForLog(request)
	if len(got) > op.RelayLogRequestPreviewMaxBytes || !utf8.ValidString(got) || gap < len(prefix) || gap >= len(got) ||
		!strings.HasPrefix(got[gap:], "\n\n...[truncated]\n\n") || !strings.HasPrefix(got, prefix) || !strings.HasSuffix(got, "末尾的问题？") {
		t.Fatalf("expected bounded UTF-8 preview with both ends, got %d bytes", len(got))
	}
}

func TestLatestUserInputForLogByteBoundary(t *testing.T) {
	const tail = "本轮最后的问题🙂"
	for _, extra := range []int{-1, 0, 1, 2, 37, 40960} {
		first := strings.Repeat("a", op.RelayLogRequestPreviewMaxBytes-len(tail)-2+extra)
		request := &transformerModel.InternalLLMRequest{Request: transformerModel.Request{Messages: []transformerModel.Message{
			{Role: "user", Content: transformerModel.MessageContent{MultipleContent: []transformerModel.MessageContentPart{
				{Type: "input_text", Text: &first},
				{Type: "input_text", Text: stringPtr(tail)},
			}}},
		}}}
		full := first + "\n\n" + tail
		got, gap := latestUserInputForLog(request)
		if extra <= 0 && (got != full || gap != 0) {
			t.Errorf("shortened input of %d bytes within the limit", len(full))
		}
		if extra > 0 && (len(got) > op.RelayLogRequestPreviewMaxBytes || gap <= 0 || !strings.HasSuffix(got, "\n\n"+tail)) {
			t.Errorf("expected marked preview retaining last part for %d bytes", len(full))
		}
	}
}

func TestNewRelayMetricsInitializesRequestPreview(t *testing.T) {
	text := "current question"
	context := "memory context"
	request := &transformerModel.InternalLLMRequest{Request: transformerModel.Request{Messages: []transformerModel.Message{
		{Role: "user", Content: transformerModel.MessageContent{Content: &context}},
		{Role: "user", Content: transformerModel.MessageContent{Content: &text}},
	}}}

	metrics := NewRelayMetrics(0, "test-model", nil, request, "")
	if metrics.RequestPreview != text {
		t.Fatalf("request preview = %q, want %q", metrics.RequestPreview, text)
	}
}

func TestRelayMetricsResponseLogBoundsLargeText(t *testing.T) {
	responseText := strings.Repeat("response text ", 16*1024)
	response := &transformerModel.InternalLLMResponse{Response: transformerModel.Response{
		Model: "test-model",
		Choices: []transformerModel.Choice{{Message: &transformerModel.Message{
			Role:    "assistant",
			Content: transformerModel.MessageContent{Content: &responseText},
		}}},
	}}

	metrics := &RelayMetrics{}
	content := metrics.responseContentForLog(response)
	if len(content) > 32*1024 {
		t.Fatalf("response log is %d bytes, want at most %d", len(content), 32*1024)
	}
	var logged struct {
		Truncated bool `json:"_log_truncated"`
		Choices   []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal([]byte(content), &logged); err != nil {
		t.Fatalf("response log is not valid JSON: %v", err)
	}
	if !logged.Truncated || len(logged.Choices) != 1 || len(logged.Choices[0].Message.Content) >= len(responseText) {
		t.Fatalf("response log was not shortened as expected: %+v", logged)
	}
	if len(*response.Choices[0].Message.Content.Content) != len(responseText) {
		t.Fatal("building the log snapshot modified the response used by the relay")
	}
}

// 缺失 usage 时保留未知用量，不把媒体编码或 JSON 当作模型输入估算。
func TestSetInternalResponseLeavesMissingUsageUnknown(t *testing.T) {
	m := NewRelayMetrics(0, "test-model", []byte(`{"messages":[{"role":"user","content":"hello"}]}`), nil, "")
	m.SetInternalResponse(&transformerModel.InternalLLMResponse{}, "test-model")

	if m.Stats.InputToken != 0 {
		t.Fatalf("input token: got %d want 0", m.Stats.InputToken)
	}
	if m.BillInputTokens != nil || m.CacheReadTokens != nil || m.CacheWriteTokens != nil {
		t.Fatal("missing usage must not produce a token breakdown")
	}
	if m.Stats.OutputToken != 0 {
		t.Fatalf("output token: got %d want 0", m.Stats.OutputToken)
	}
}

// 上游只上报 output 时，输入保持 0，输出照常记录。
func TestSetInternalResponsePreservesOutputOnlyUsage(t *testing.T) {
	m := &RelayMetrics{}
	m.SetInternalResponse(&transformerModel.InternalLLMResponse{Response: transformerModel.Response{Usage: &transformerModel.Usage{PromptTokens: 0, CompletionTokens: 30}}}, "test-model")

	if m.Stats.InputToken != 0 {
		t.Fatalf("input token: got %d want 0", m.Stats.InputToken)
	}
	if m.BillInputTokens == nil || *m.BillInputTokens != 0 {
		t.Fatalf("bill input tokens: got %v want reported zero", m.BillInputTokens)
	}
	if m.Stats.OutputToken != 30 {
		t.Fatalf("output token: got %d want 30 (preserved)", m.Stats.OutputToken)
	}
}

// 上游正常上报 input 时不触发兜底（保留真实值，而非估算值）。
func TestSetInternalResponseNoFallbackWhenInputReported(t *testing.T) {
	m := &RelayMetrics{}
	m.SetInternalResponse(&transformerModel.InternalLLMResponse{Response: transformerModel.Response{Usage: &transformerModel.Usage{PromptTokens: 12, CompletionTokens: 7}}}, "test-model")

	if m.Stats.InputToken != 12 {
		t.Fatalf("input token: got %d want 12 (reported, not fallback)", m.Stats.InputToken)
	}
	if m.Stats.OutputToken != 7 {
		t.Fatalf("output token: got %d want 7", m.Stats.OutputToken)
	}
}

// 仅缓存命中（input_tokens=0 但 cache_read>0）属于已上报输入，不应被估算覆盖。
func TestSetInternalResponseNoFallbackWhenCacheOnly(t *testing.T) {
	m := &RelayMetrics{}
	m.SetInternalResponse(&transformerModel.InternalLLMResponse{Response: transformerModel.Response{Usage: &transformerModel.Usage{PromptTokens: 40, PromptTokensDetails: &transformerModel.PromptTokensDetails{CachedTokens: 40}, CompletionTokens: 5}}}, "test-model")

	if m.Stats.InputToken != 40 {
		t.Fatalf("input token: got %d want 40 (normalized cache-only input)", m.Stats.InputToken)
	}
}

func TestSetInternalResponseNormalizesAnthropicInput(t *testing.T) {
	m := &RelayMetrics{}
	m.SetInternalResponse(&transformerModel.InternalLLMResponse{Response: transformerModel.Response{Usage: &transformerModel.Usage{
		PromptTokens:        650,
		PromptTokensDetails: &transformerModel.PromptTokensDetails{CachedTokens: 500, WriteCachedTokens: 30},
		CompletionTokens:    80,
	}},
	}, "test-model")

	if m.Stats.InputToken != 650 {
		t.Fatalf("input token: got %d want 650", m.Stats.InputToken)
	}
	if m.Stats.CacheReadToken != 500 {
		t.Fatalf("cache read token: got %d want 500", m.Stats.CacheReadToken)
	}
}
