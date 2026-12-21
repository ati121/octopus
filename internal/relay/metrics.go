package relay

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/bestruirui/octopus/internal/conf"
	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/bestruirui/octopus/internal/redact"
	transformerModel "github.com/bestruirui/octopus/internal/transformer/model"
	"github.com/bestruirui/octopus/internal/utils/log"
)

// RelayMetrics 负责最终的统计收集与进程内日志更新。
type RelayMetrics struct {
	APIKeyID          int
	RequestModel      string
	RequestAPIKeyName string
	RequestClientIcon string
	StartTime         time.Time
	LogID             int64

	// 请求已结算（已写入终态或由异步视频任务接管），避免兜底重复结算。
	logSaved bool

	// 首字记录首个有效输出实际写出客户端的时间。
	FirstTokenTime time.Time

	// 请求和响应内容
	RawRequest        []byte
	InternalRequest   *transformerModel.InternalLLMRequest
	InternalResponse  *transformerModel.InternalLLMResponse
	RequestPreview    string
	RequestPreviewGap int

	// 隐私脱敏日志覆盖（仅驻留内存，防止日志与导出泄露原文）
	Redaction *model.RelayLogRedaction
	logRedactor

	// 统计指标
	ActualModel string
	Stats       model.StatsMetrics
	UsedWS      bool
	WSMode      *model.RelayLogWSMode
	WSExecMode  *model.RelayLogWSExecMode
	WSRecovery  *model.RelayLogWSRecovery

	BillInputTokens  *int
	CacheReadTokens  *int
	CacheWriteTokens *int
}

func (m *RelayMetrics) StartLog(ctx context.Context) {
	if m.LogID != 0 {
		return
	}
	if m.APIKeyID != 0 {
		if apiKey, err := op.APIKeyGet(m.APIKeyID, ctx); err == nil {
			m.RequestAPIKeyName = apiKey.Name
		}
	}
	m.LogID = op.RelayLogStart(model.RelayLog{
		Time:              m.StartTime.Unix(),
		StartTimeMs:       m.StartTime.UnixMilli(),
		RequestModelName:  m.RequestModel,
		RequestAPIKeyName: m.RequestAPIKeyName,
		RequestClientIcon: m.RequestClientIcon,
		ActualModelName:   m.RequestModel,
		RequestPreview:    m.RequestPreview,
		RequestPreviewGap: m.RequestPreviewGap,
	})
}

func NewRelayMetrics(apiKeyID int, requestModel string, rawBody []byte, req *transformerModel.InternalLLMRequest, userAgent string) *RelayMetrics {
	m := &RelayMetrics{
		APIKeyID:          apiKeyID,
		RequestModel:      requestModel,
		RequestClientIcon: clientIconForUserAgent(userAgent),
		StartTime:         time.Now(),
		RawRequest:        rawBody,
		InternalRequest:   req,
	}
	m.RequestPreview, m.RequestPreviewGap = latestUserInputForLog(req)
	return m
}

func latestUserInputForLog(req *transformerModel.InternalLLMRequest) (string, int) {
	if req == nil {
		return "", 0
	}
	messages := req.Messages
	if req.Compact != nil {
		messages = req.Compact.Input
	}
	// 客户端可能把上下文作为相邻的 user 消息发送。只取最后一条，即使它只有附件。
	i := len(messages) - 1
	for i >= 0 && !strings.EqualFold(strings.TrimSpace(messages[i].Role), "user") {
		i--
	}
	if i < 0 {
		return "", 0
	}

	content := &messages[i].Content
	return op.RelayLogRequestPreviewFromParts(func(yield func(string) bool) {
		if content.Content != nil {
			yield(*content.Content)
			return
		}
		hasText := false
		for _, part := range content.MultipleContent {
			if part.Text == nil || *part.Text == "" || (part.Type != "text" && part.Type != "input_text" && part.Type != "output_text") {
				continue
			}
			if hasText && !yield("\n\n") {
				return
			}
			if !yield(*part.Text) {
				return
			}
			hasText = true
		}
	})
}

func (m *RelayMetrics) SetFirstTokenTime(t time.Time) {
	m.FirstTokenTime = t
	m.publishProgress()
}

// publishProgress 在首字写出后向实时日志推送中间进度。
func (m *RelayMetrics) publishProgress() {
	if m.LogID == 0 || m.FirstTokenTime.IsZero() {
		return
	}
	actualModel := m.ActualModel
	if actualModel == "" {
		actualModel = m.RequestModel
	}
	progress := model.RelayLog{
		ID:                m.LogID,
		Time:              m.StartTime.Unix(),
		StartTimeMs:       m.StartTime.UnixMilli(),
		RequestModelName:  m.RequestModel,
		RequestAPIKeyName: m.RequestAPIKeyName,
		RequestClientIcon: m.RequestClientIcon,
		ActualModelName:   actualModel,
		RequestPreview:    m.RequestPreview,
		RequestPreviewGap: m.RequestPreviewGap,
	}
	progress.Ftut = int(m.FirstTokenTime.Sub(m.StartTime).Milliseconds())
	op.RelayLogProgress(progress)
}

func (m *RelayMetrics) ResetAttemptResponse() {
	m.FirstTokenTime = time.Time{}
	m.InternalResponse = nil
	m.ActualModel = ""
	m.Stats.InputToken = 0
	m.Stats.OutputToken = 0
	m.Stats.CacheReadToken = 0
	m.Stats.CacheWriteToken = 0
	m.BillInputTokens = nil
	m.CacheReadTokens = nil
	m.CacheWriteTokens = nil
	m.Redaction = nil
}

func (m *RelayMetrics) RecordRedactionRestore(restored, unresolved int) {
	if m == nil || (restored == 0 && unresolved == 0) {
		return
	}
	if m.Redaction == nil {
		m.Redaction = &model.RelayLogRedaction{}
	}
	m.Redaction.RestoredCount += restored
	m.Redaction.UnresolvedCount += unresolved
}

func (m *RelayMetrics) protectLog(group model.Group, apiKeyMode string) {
	if opts, enabled := op.RedactLogOptions(group, apiKeyMode); enabled {
		m.scrubLog(opts)
	}
}

// These copies are used by start, progress, cancellation and final logs only.
// An incomplete preview could contain part of a value that no longer matches.
func (m *RelayMetrics) scrubLog(opts redact.Options) {
	m.logVault, m.logOpts = op.NewRedactVault(), opts.ForLog()
	m.RawRequest, _, _ = redact.MaskJSON(m.logVault, m.RawRequest, m.logOpts)
	if m.RequestPreviewGap != 0 {
		m.RequestPreview, m.RequestPreviewGap = "", 0
	} else {
		m.RequestPreview = m.maskLogText(m.RequestPreview)
	}
}

func (m *RelayMetrics) SetWSMode(mode model.RelayLogWSMode) {
	if mode == "" {
		return
	}
	m.WSMode = wsModePtr(mode)
}

func (m *RelayMetrics) SetWSExecMode(mode model.RelayLogWSExecMode) {
	if mode == "" {
		return
	}
	m.WSExecMode = wsExecModePtr(mode)
}

func (m *RelayMetrics) SetWSRecovery(recovery model.RelayLogWSRecovery) {
	if recovery == "" {
		return
	}
	m.WSRecovery = wsRecoveryPtr(recovery)
}

func (m *RelayMetrics) SetInternalResponse(resp *transformerModel.InternalLLMResponse, actualModel string) {
	m.InternalResponse = resp
	m.ActualModel = actualModel

	if resp == nil {
		return
	}

	if usage := resp.Usage; usage != nil {
		var cacheReadTokens, cacheWriteTokens int64
		if usage.PromptTokensDetails != nil {
			cacheReadTokens = usage.PromptTokensDetails.CachedTokens
			cacheWriteTokens = usage.PromptTokensDetails.WriteCachedTokens
		}
		nonCachedInput := max(int64(0), usage.PromptTokens-cacheReadTokens-cacheWriteTokens)

		m.BillInputTokens = intPtr(int(nonCachedInput))
		m.CacheReadTokens = intPtr(int(cacheReadTokens))
		m.CacheWriteTokens = intPtr(int(cacheWriteTokens))
		// AxonHub normalizes input totals, including cache read/write tokens.
		m.Stats.InputToken = usage.PromptTokens
		m.Stats.OutputToken = usage.CompletionTokens
		m.Stats.CacheReadToken = cacheReadTokens
		m.Stats.CacheWriteToken = cacheWriteTokens
	}
}

func (m *RelayMetrics) Save(ctx context.Context, success bool, err error, attempts []model.ChannelAttempt) {
	m.SaveWithChannelStats(ctx, success, err, attempts, true)
}

// FinalizeIfUnsaved 兜底写入一条终态日志，用 defer 挂在 StartLog 之后。
//
// StartLog 把记录挂进 op 的在途表后，只有终态更新会把它摘掉；任何没走到 Save 的
// 提前返回，或被 gin.CustomRecovery 吞掉的 panic，都会让这条记录永久滞留——既是
// 内存泄漏，也会让日志页一直挂着一条「处理中」的幽灵记录。已完成时是空操作。
func (m *RelayMetrics) FinalizeIfUnsaved(ctx context.Context, err error) {
	if m == nil || m.logSaved || m.LogID == 0 {
		return
	}
	m.SaveWithChannelStats(ctx, false, err, nil, false)
}

func (m *RelayMetrics) SaveWithChannelStats(ctx context.Context, success bool, err error, attempts []model.ChannelAttempt, updateChannelStats bool) {
	entry := m.recordRequest(ctx, success, err, attempts, updateChannelStats)
	if logErr := op.RelayLogUpdate(ctx, entry); logErr != nil {
		log.Warnf("failed to finalize relay log: %v", logErr)
	}
}

// 请求统计只结算一次。异步视频受理后继续更新同一条日志，不重复计入调用量。
func (m *RelayMetrics) recordRequest(ctx context.Context, success bool, err error, attempts []model.ChannelAttempt, updateChannelStats bool) model.RelayLog {
	m.logSaved = true
	duration := time.Since(m.StartTime)

	globalStats := model.StatsMetrics{
		WaitTime:        duration.Milliseconds(),
		InputToken:      m.Stats.InputToken,
		OutputToken:     m.Stats.OutputToken,
		CacheReadToken:  m.Stats.CacheReadToken,
		CacheWriteToken: m.Stats.CacheWriteToken,
	}
	if success {
		globalStats.RequestSuccess = 1
	} else {
		globalStats.RequestFailed = 1
	}

	attempts = enrichChannelAttemptProtocols(ctx, attempts)
	channelID, _ := finalChannel(attempts)
	logChannelID, logChannelName := finalLogChannel(attempts)
	protocol := finalChannelProtocol(attempts)
	op.StatsTotalUpdate(globalStats)
	op.StatsHourlyUpdate(globalStats)
	op.StatsDailyUpdate(context.Background(), globalStats)
	op.StatsAPIKeyUpdate(m.APIKeyID, globalStats)
	if updateChannelStats {
		op.StatsChannelUpdate(channelID, globalStats)
	} else {
		updateFinalChannelUsageStats(channelID, globalStats)
	}
	modelName := strings.TrimSpace(m.ActualModel)
	if modelName == "" {
		modelName = strings.TrimSpace(m.RequestModel)
	}
	if modelName != "" {
		_ = op.StatsModelNameUpdate(modelName, channelID, globalStats)
	}
	op.StatsSiteModelHourlyRecordAttempts(attempts, m.ActualModel)

	// 缺少输入用量时只记录诊断信息，不对请求正文做本地分词估算。
	if success && (m.InternalResponse == nil || m.InternalResponse.Usage == nil ||
		m.InternalResponse.Usage.PromptTokens == 0) {
		log.Debugw("relay.usage_missing",
			"actual_model", m.ActualModel,
			"channel_id", logChannelID,
			"channel", logChannelName,
			"protocol", protocol,
			"had_usage", m.InternalResponse != nil && m.InternalResponse.Usage != nil,
		)
	}

	if conf.AppConfig.Log.Relay.Summary || !success {
		fields := []interface{}{
			"model", m.RequestModel,
			"actual_model", m.ActualModel,
			"channel_id", logChannelID,
			"channel", logChannelName,
			"protocol", protocol,
			"success", success,
			"duration_ms", duration.Milliseconds(),
			"input_token", m.Stats.InputToken,
			"output_token", m.Stats.OutputToken,
			"attempts", len(attempts),
			"ws", m.UsedWS,
		}
		fields = appendHTTPLogFields(fields, attempts)
		if success {
			log.Infow("relay.complete", fields...)
		} else {
			log.Warnw("relay.complete", fields...)
		}
	}

	return m.buildLog(ctx, success, err, duration, attempts, logChannelID, logChannelName)
}

// Keep the console summary tied to the final real attempt. Other attempts
// remain individually available in the log detail.
func appendHTTPLogFields(fields []any, attempts []model.ChannelAttempt) []any {
	for i := len(attempts) - 1; i >= 0; i-- {
		a := attempts[i]
		if a.Status == model.AttemptSkipped || a.Status == model.AttemptCircuitBreak {
			continue
		}
		if a.HTTP != nil {
			return append(fields, "upstream_http", a.HTTP)
		}
		break
	}
	return fields
}

// enrichChannelAttemptProtocols fills the protocol from the outbound type the
// attempt's model actually used (a per-model type overrides the channel type).
// Channel names are not reliable for this: ordinary channels do not carry a
// protocol suffix, while site-projected names may contain account/group path
// segments.
func enrichChannelAttemptProtocols(ctx context.Context, attempts []model.ChannelAttempt) []model.ChannelAttempt {
	if len(attempts) == 0 {
		return attempts
	}
	enriched := make([]model.ChannelAttempt, len(attempts))
	copy(enriched, attempts)
	for i := range enriched {
		if strings.TrimSpace(enriched[i].Protocol) != "" || enriched[i].ChannelID == 0 {
			continue
		}
		channel, err := op.ChannelGet(enriched[i].ChannelID, ctx)
		if err != nil || channel == nil {
			continue
		}
		enriched[i].Protocol = model.CompactOutboundProtocolName(channel.TypeForModel(enriched[i].ModelName))
	}
	return enriched
}

func finalChannelProtocol(attempts []model.ChannelAttempt) string {
	var fallbackProtocol string
	for i := len(attempts) - 1; i >= 0; i-- {
		attempt := attempts[i]
		protocol := strings.TrimSpace(attempt.Protocol)
		if protocol == "" {
			continue
		}
		if fallbackProtocol == "" {
			fallbackProtocol = protocol
		}
		if attempt.Status == model.AttemptSuccess {
			return attempt.Protocol
		}
	}
	return fallbackProtocol
}

func finalChannel(attempts []model.ChannelAttempt) (int, string) {
	var lastID int
	var lastName string
	for i := len(attempts) - 1; i >= 0; i-- {
		a := attempts[i]
		if a.Status == model.AttemptSuccess {
			return a.ChannelID, a.ChannelName
		}
		if a.Status == model.AttemptFailed && lastID == 0 {
			lastID = a.ChannelID
			lastName = a.ChannelName
		}
	}
	return lastID, lastName
}

// finalLogChannel supplies a display target for all-skipped requests without
// changing channel statistics semantics (which intentionally use finalChannel
// and ignore circuit-break/skipped decisions).
func finalLogChannel(attempts []model.ChannelAttempt) (int, string) {
	if channelID, channelName := finalChannel(attempts); channelID != 0 || strings.TrimSpace(channelName) != "" {
		return channelID, channelName
	}
	for i := len(attempts) - 1; i >= 0; i-- {
		attempt := attempts[i]
		if attempt.ChannelID != 0 || strings.TrimSpace(attempt.ChannelName) != "" {
			return attempt.ChannelID, attempt.ChannelName
		}
	}
	return 0, ""
}

func (m *RelayMetrics) buildLog(ctx context.Context, success bool, err error, duration time.Duration, attempts []model.ChannelAttempt, channelID int, channelName string) model.RelayLog {
	actualModel := m.ActualModel
	if actualModel == "" {
		actualModel = m.RequestModel
	}

	relayLog := model.RelayLog{
		ID:                m.LogID,
		Time:              m.StartTime.Unix(),
		StartTimeMs:       m.StartTime.UnixMilli(),
		RequestModelName:  m.RequestModel,
		RequestAPIKeyName: m.RequestAPIKeyName,
		RequestClientIcon: m.RequestClientIcon,
		ChannelName:       channelName,
		Protocol:          finalChannelProtocol(attempts),
		ChannelId:         channelID,
		ActualModelName:   actualModel,
		UseTime:           int(duration.Milliseconds()),
		Attempts:          attempts,
		TotalAttempts:     len(attempts),
		UsedWS:            m.UsedWS,
	}

	if m.RequestAPIKeyName == "" {
		if apiKey, getErr := op.APIKeyGet(m.APIKeyID, ctx); getErr == nil {
			relayLog.RequestAPIKeyName = apiKey.Name
		}
	}

	// 首字时间
	if !m.FirstTokenTime.IsZero() {
		relayLog.Ftut = int(m.FirstTokenTime.Sub(m.StartTime).Milliseconds())
	}

	// Relay logs store the normalized total input, which includes cache read
	// and cache write tokens for every upstream protocol. The cache breakdown
	// below lets readers subtract cache hits to derive the new-input figure.
	relayLog.InputTokens = int(m.Stats.InputToken)
	relayLog.OutputTokens = int(m.Stats.OutputToken)
	relayLog.BillInputTokens = m.BillInputTokens
	relayLog.CacheReadTokens = m.CacheReadTokens
	relayLog.CacheWriteTokens = m.CacheWriteTokens
	relayLog.WSMode = m.WSMode
	relayLog.WSExecMode = m.WSExecMode
	relayLog.WSRecovery = m.WSRecovery
	relayLog.Redaction = m.Redaction

	// 请求日志保留有界的原始正文前缀；命中脱敏时保存脱敏后的正文与预览，防止日志或导出泄露原文。
	relayLog.RequestPreview = m.RequestPreview
	relayLog.RequestPreviewGap = m.RequestPreviewGap
	if len(m.RawRequest) > 0 {
		relayLog.RequestContent = op.RelayLogContentFromBytes(m.RawRequest)
	} else if m.InternalRequest != nil {
		requestSummary := struct {
			Model string `json:"model,omitempty"`
			Note  string `json:"note"`
		}{
			Model: truncateRelayLogText(m.InternalRequest.Model, 256, nil),
			Note:  "request body unavailable",
		}
		if reqJSON, jsonErr := json.Marshal(requestSummary); jsonErr == nil {
			relayLog.RequestContent = op.RelayLogContentBounded(string(reqJSON))
		}
	}

	// 响应内容
	if m.InternalResponse != nil {
		relayLog.ResponseContent = m.responseContentForLog(m.InternalResponse)
	}

	setRelayLogOutcome(ctx, &relayLog, success, err)
	m.maskLogErrors(&relayLog)
	return relayLog
}

func updateFinalChannelUsageStats(channelID int, metrics model.StatsMetrics) {
	if channelID == 0 {
		return
	}
	usageStats := model.StatsMetrics{
		InputToken:      metrics.InputToken,
		OutputToken:     metrics.OutputToken,
		CacheReadToken:  metrics.CacheReadToken,
		CacheWriteToken: metrics.CacheWriteToken,
	}
	if usageStats.InputToken == 0 && usageStats.OutputToken == 0 && usageStats.CacheReadToken == 0 && usageStats.CacheWriteToken == 0 {
		return
	}
	op.StatsChannelUpdate(channelID, usageStats)
}

func intPtr(value int) *int {
	return &value
}

func wsModePtr(value model.RelayLogWSMode) *model.RelayLogWSMode {
	return &value
}

func wsExecModePtr(value model.RelayLogWSExecMode) *model.RelayLogWSExecMode {
	return &value
}

func wsRecoveryPtr(value model.RelayLogWSRecovery) *model.RelayLogWSRecovery {
	return &value
}

type relayResponseLog struct {
	ID          string                   `json:"id,omitempty"`
	Object      string                   `json:"object,omitempty"`
	Created     int64                    `json:"created,omitempty"`
	Model       string                   `json:"model,omitempty"`
	RequestType string                   `json:"request_type,omitempty"`
	APIFormat   string                   `json:"api_format,omitempty"`
	Usage       *transformerModel.Usage  `json:"usage,omitempty"`
	Choices     []relayResponseChoiceLog `json:"choices,omitempty"`
	Truncated   bool                     `json:"_log_truncated,omitempty"`
	Note        string                   `json:"_log_note,omitempty"`
}

type relayResponseChoiceLog struct {
	Index        int                      `json:"index"`
	Message      *relayResponseMessageLog `json:"message,omitempty"`
	Delta        *relayResponseMessageLog `json:"delta,omitempty"`
	FinishReason *string                  `json:"finish_reason,omitempty"`
}

type relayResponseMessageLog struct {
	Role             string                     `json:"role,omitempty"`
	Content          any                        `json:"content,omitempty"`
	Refusal          string                     `json:"refusal,omitempty"`
	Reasoning        string                     `json:"reasoning,omitempty"`
	ReasoningContent string                     `json:"reasoning_content,omitempty"`
	ToolCalls        []relayResponseToolCallLog `json:"tool_calls,omitempty"`
}

type relayResponseToolCallLog struct {
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name,omitempty"`
		Arguments string `json:"arguments,omitempty"`
	} `json:"function,omitempty"`
	Custom *relayResponseCustomToolCallLog `json:"response_custom_tool_call,omitempty"`
}

type relayResponseCustomToolCallLog struct {
	CallID string `json:"call_id,omitempty"`
	Name   string `json:"name,omitempty"`
	Input  string `json:"input,omitempty"`
}

type relayResponseContentPartLog struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// responseContentForLog creates a bounded log copy before JSON encoding. The
// original response remains untouched for forwarding and usage accounting.
func (m *RelayMetrics) responseContentForLog(resp *transformerModel.InternalLLMResponse) string {
	if resp == nil {
		return ""
	}

	response := &resp.Response
	truncated := false
	logResponse := relayResponseLog{
		ID:          truncateRelayLogText(response.ID, 256, &truncated),
		Object:      truncateRelayLogText(response.Object, 128, &truncated),
		Created:     response.Created,
		Model:       truncateRelayLogText(response.Model, 256, &truncated),
		RequestType: string(response.RequestType),
		APIFormat:   string(response.APIFormat),
		Usage:       response.Usage,
	}
	choices := response.Choices
	if len(choices) > 1 {
		choices = choices[len(choices)-1:]
		truncated = true
	}
	if len(choices) > 0 {
		logResponse.Choices = make([]relayResponseChoiceLog, len(choices))
		for i, choice := range choices {
			logResponse.Choices[i] = relayResponseChoiceLog{
				Index:        choice.Index,
				Message:      m.responseMessageForLog(choice.Message, &truncated),
				Delta:        m.responseMessageForLog(choice.Delta, &truncated),
				FinishReason: truncateRelayLogStringPointer(choice.FinishReason, 128, &truncated),
			}
		}
	}
	if hasNonChatResponsePayload(response) {
		truncated = true
	}
	logResponse.Truncated = truncated
	if truncated {
		logResponse.Note = "long text, media, or non-text response data was shortened or omitted for log storage"
	}
	content, err := json.Marshal(logResponse)
	if err != nil {
		return ""
	}
	if m.logVault != nil {
		content, _, _ = redact.MaskJSON(m.logVault, content, m.logOpts)
	}
	return op.RelayLogContentBounded(string(content))
}

func (m *RelayMetrics) responseMessageForLog(message *transformerModel.Message, truncated *bool) *relayResponseMessageLog {
	if message == nil {
		return nil
	}
	return &relayResponseMessageLog{
		Role:             truncateRelayLogText(message.Role, 128, truncated),
		Content:          m.responseContentValueForLog(message.Content, truncated),
		Refusal:          m.responseLogText(message.Refusal, 2048, truncated),
		Reasoning:        m.responseLogStringPointerValue(message.Reasoning, 4096, truncated),
		ReasoningContent: m.responseLogStringPointerValue(message.ReasoningContent, 4096, truncated),
		ToolCalls:        m.responseToolCallsForLog(message.ToolCalls, truncated),
	}
}

func (m *RelayMetrics) responseContentValueForLog(content transformerModel.MessageContent, truncated *bool) any {
	if content.Content != nil {
		return m.responseLogText(*content.Content, 8192, truncated)
	}
	parts := content.MultipleContent
	if len(parts) > 8 {
		parts = parts[:8]
		*truncated = true
	}
	if len(parts) == 0 {
		return nil
	}
	result := make([]relayResponseContentPartLog, len(parts))
	for i, part := range parts {
		result[i].Type = truncateRelayLogText(part.Type, 64, truncated)
		if part.Type == "text" || part.Type == "input_text" || part.Type == "output_text" {
			result[i].Text = m.responseLogStringPointerValue(part.Text, 1024, truncated)
		} else {
			*truncated = true
		}
	}
	return result
}

func (m *RelayMetrics) responseToolCallsForLog(calls []transformerModel.ToolCall, truncated *bool) []relayResponseToolCallLog {
	if len(calls) > 4 {
		calls = calls[:4]
		*truncated = true
	}
	if len(calls) == 0 {
		return nil
	}
	result := make([]relayResponseToolCallLog, len(calls))
	for i, call := range calls {
		result[i].ID = truncateRelayLogText(call.ID, 256, truncated)
		result[i].Type = truncateRelayLogText(call.Type, 64, truncated)
		result[i].Function.Name = truncateRelayLogText(call.Function.Name, 256, truncated)
		args := call.Function.Arguments
		if m.logVault != nil && len(args) > 2048 && json.Valid([]byte(args)) {
			masked, _, _ := redact.MaskJSON(m.logVault, []byte(args), m.logOpts)
			args = string(masked)
		}
		result[i].Function.Arguments = m.responseLogText(args, 2048, truncated)
		if call.ResponseCustomToolCall != nil {
			result[i].Custom = &relayResponseCustomToolCallLog{
				CallID: truncateRelayLogText(call.ResponseCustomToolCall.CallID, 256, truncated),
				Name:   truncateRelayLogText(call.ResponseCustomToolCall.Name, 256, truncated),
				Input:  m.responseLogText(call.ResponseCustomToolCall.Input, 2048, truncated),
			}
			*truncated = true
		}
		if call.TransformerMetadata != nil {
			*truncated = true
		}
	}
	return result
}

func hasNonChatResponsePayload(response *transformerModel.Response) bool {
	return response.Embedding != nil || response.Rerank != nil || response.SystemOne != nil || response.Image != nil ||
		response.Video != nil || response.Compact != nil || response.Completion != nil || response.Speech != nil ||
		response.Transcription != nil || response.SpeechStreamEvent != nil || response.TranscriptionStreamEvent != nil ||
		response.Moderation != nil || response.AlphaSearch != nil || response.Decisions != nil
}

func truncateRelayLogStringPointer(value *string, limit int, truncated *bool) *string {
	if value == nil {
		return nil
	}
	filtered := truncateRelayLogText(*value, limit, truncated)
	return &filtered
}

// Short fields are masked together in the final JSON. Long fields must also
// be masked before clipping, while a match across the boundary is still whole.
func (m *RelayMetrics) responseLogText(value string, limit int, truncated *bool) string {
	if len(value) > limit {
		value = m.maskLogText(value)
	}
	return truncateRelayLogText(value, limit, truncated)
}

func (m *RelayMetrics) responseLogStringPointerValue(value *string, limit int, truncated *bool) string {
	if value == nil {
		return ""
	}
	return m.responseLogText(*value, limit, truncated)
}

func truncateRelayLogText(value string, limit int, truncated *bool) string {
	if len(value) <= limit {
		return value
	}
	if truncated != nil {
		*truncated = true
	}
	const suffix = "...[truncated]"
	maxContentBytes := limit - len(suffix)
	if maxContentBytes < 0 {
		maxContentBytes = 0
	}
	for maxContentBytes > 0 && maxContentBytes < len(value) && value[maxContentBytes]&0xC0 == 0x80 {
		maxContentBytes--
	}
	return value[:maxContentBytes] + suffix
}
