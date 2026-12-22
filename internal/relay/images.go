package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bestruirui/octopus/internal/conf"
	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/bestruirui/octopus/internal/redact"
	"github.com/bestruirui/octopus/internal/relay/balancer"
	"github.com/bestruirui/octopus/internal/relay/bodycache"
	"github.com/bestruirui/octopus/internal/server/resp"
	"github.com/bestruirui/octopus/internal/transformer/axon"
	transformerModel "github.com/bestruirui/octopus/internal/transformer/model"
	"github.com/bestruirui/octopus/internal/transformer/outbound"
	"github.com/bestruirui/octopus/internal/utils/log"
	"github.com/gin-gonic/gin"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer"
)

// ImagesHandler 是 OpenAI Images API 的统一 relay 入口。
// endpoint 形如：/images/generations、/images/edits、/images/variations（不含 /v1 前缀）。
func ImagesHandler(endpoint string, c *gin.Context) {
	ctx := c.Request.Context()

	apiKeyID := c.GetInt("api_key_id")
	apiKeyRedactMode := c.GetString("redact_mode")

	// 缓存请求体，支持多次重试重放
	bc, err := bodycache.New(c.Request.Body)
	if err != nil {
		var tooLarge *bodycache.BodyTooLargeError
		if errors.As(err, &tooLarge) {
			resp.Error(c, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		resp.Error(c, http.StatusInternalServerError, err.Error())
		return
	}
	defer func() {
		if cerr := bc.Close(); cerr != nil {
			log.Warnf("failed to close images body cache: %v", cerr)
		}
	}()

	contentType := c.GetHeader("Content-Type")
	isMultipart := strings.Contains(strings.ToLower(contentType), "multipart/form-data")

	// The library owns image validation, including its non-streaming contract.
	imageIn, err := axon.ImageInbound(endpoint)
	if err != nil {
		resp.Error(c, http.StatusBadRequest, err.Error())
		return
	}
	imageReader, err := bc.NewReader()
	if err != nil {
		resp.Error(c, http.StatusBadRequest, err.Error())
		return
	}
	imageBody, err := io.ReadAll(imageReader)
	_ = imageReader.Close()
	if err != nil {
		resp.Error(c, http.StatusBadRequest, err.Error())
		return
	}
	native, err := imageIn.TransformRequest(ctx, &httpclient.Request{Method: "POST", Body: imageBody, ContentType: contentType, Headers: c.Request.Header.Clone()})
	if err != nil {
		resp.Error(c, http.StatusBadRequest, err.Error())
		return
	}
	requestModel := native.Model
	imagePrompt := ""
	if native.Image != nil {
		imagePrompt = native.Image.Prompt
	}

	// supported_models 校验（复用 APIKeyAuth 注入，支持白名单和黑名单）。
	if !apiKeyAllowsModel(c.GetString("supported_models"), c.GetString("model_list_mode"), requestModel) {
		resp.ErrorWithCode(c, http.StatusBadRequest, CodeRelayModelNotSupported, "model not supported")
		return
	}

	// 获取通道分组
	group, err := op.GroupGetEnabledMap(requestModel, ctx)
	if err != nil {
		resp.ErrorWithCode(c, http.StatusNotFound, CodeRelayModelNotFound, "model not found")
		return
	}

	// 创建迭代器（策略排序 + 粘性优先）
	iter := balancer.NewIterator(group, apiKeyID, requestModel)
	if iter.Len() == 0 {
		resp.ErrorWithCode(c, http.StatusServiceUnavailable, CodeRelayNoAvailableChannel, "no available channel")
		return
	}

	// 初始化 Metrics（Images 独立，避免 b64_json 内存膨胀）
	metrics := newImagesRelayMetrics(apiKeyID, requestModel, c.Request.UserAgent())
	if opts, enabled := op.RedactLogOptions(group, apiKeyRedactMode); enabled {
		metrics.logVault, metrics.logOpts = op.NewRedactVault(), opts
		imagePrompt = metrics.maskLogText(imagePrompt)
	}
	metrics.RequestContent = buildImagesRequestContentForLog(isMultipart, requestModel, imagePrompt, contentType, bc)
	metrics.StartLog(ctx)

	var lastErr error

	for iter.Next() {
		select {
		case <-ctx.Done():
			log.Debugf("request context canceled, stopping retry")
			metrics.SaveWithChannelStats(ctx, false, context.Canceled, iter.Attempts(), false)
			return
		default:
		}

		item := iter.Item()

		// 获取通道（Type 已按候选模型解析）
		channel, err := op.ChannelGetForModel(item.ChannelID, item.ModelName, ctx)
		if err != nil {
			log.Warnf("failed to get channel %d: %v", item.ChannelID, err)
			iter.Skip(item.ChannelID, 0, fmt.Sprintf("channel_%d", item.ChannelID), fmt.Sprintf("channel not found: %v", err))
			if lastErr == nil {
				lastErr = err
			}
			continue
		}
		if !channel.Enabled {
			iter.Skip(channel.ID, 0, channel.Name, "channel disabled")
			continue
		}

		// channel.Type 限制：仅 OpenAI Chat/Responses
		if channel.Type != outbound.OutboundTypeOpenAIChat && channel.Type != outbound.OutboundTypeOpenAIResponse {
			iter.Skip(channel.ID, 0, channel.Name, fmt.Sprintf("unsupported channel type: %d", channel.Type))
			continue
		}

		usedKey := channel.GetChannelKey()
		if usedKey.ChannelKey == "" {
			iter.Skip(channel.ID, 0, channel.Name, "no available key")
			continue
		}

		// 熔断检查（熔断 key 使用 actualModel=item.ModelName）
		if iter.SkipCircuitBreak(channel.ID, usedKey.ID, channel.Name) {
			continue
		}

		log.Debugf("images request model %s, mode: %d, forwarding to channel: %s model: %s (attempt %d/%d, sticky=%t)",
			requestModel, group.Mode, channel.Name, item.ModelName,
			iter.Index()+1, iter.Len(), iter.IsSticky())

		span := iter.StartAttempt(channel.ID, usedKey.ID, channel.Name, metrics.StartTime)

		// 尝试一次转发
		statusCode, written, usage, upstreamCT, redaction, fwdErr := imagesAttempt(ctx, c, imageIn, native, channel, usedKey.ChannelKey, item.ModelName, apiKeyRedactMode, span)
		metrics.Redaction = redaction

		// 脱敏策略拦截或引擎 fail-closed：不重试、不切换其他渠道、不计入渠道故障。
		if redact.IsFailClosed(fwdErr) {
			status := redactionHTTPStatus(fwdErr)
			if status == 0 {
				status = http.StatusServiceUnavailable
			}
			span.End(model.AttemptFailed, status, fwdErr.Error())
			metrics.SaveWithChannelStats(ctx, false, fwdErr, iter.Attempts(), false)
			resp.Error(c, status, fwdErr.Error())
			return
		}

		// 更新 channel key 状态
		usedKey.StatusCode = statusCode
		usedKey.LastUseTimeStamp = time.Now().Unix()

		if fwdErr == nil {
			// ====== 成功 ======
			metrics.ActualModel = item.ModelName
			if usage != nil {
				metrics.SetUsageFromImages(item.ModelName, *usage)
			}
			metrics.ResponseContent = buildImagesResponseContentForLog(false, upstreamCT, usage)

			op.ChannelKeyUpdate(usedKey)

			span.End(model.AttemptSuccess, statusCode, "")

			// Channel 维度统计
			op.StatsChannelUpdate(channel.ID, model.StatsMetrics{
				WaitTime:       span.Duration().Milliseconds(),
				RequestSuccess: 1,
			}, channel.Name)

			// 熔断器：记录成功
			balancer.RecordSuccess(channel.ID, usedKey.ID, item.ModelName)
			// 会话保持：更新粘性记录
			balancer.SetSticky(apiKeyID, requestModel, channel.ID, usedKey.ID)

			metrics.SaveWithChannelStats(ctx, true, nil, iter.Attempts(), false)
			return
		}

		// ====== 失败 ======
		op.ChannelKeyUpdate(usedKey)
		if isClientCancellation(ctx, fwdErr) {
			span.End(model.AttemptCanceled, statusClientClosedRequest, clientCanceledMessage)
			metrics.SaveWithChannelStats(ctx, false, fwdErr, iter.Attempts(), false)
			return
		}
		span.End(model.AttemptFailed, statusCode, fwdErr.Error())

		// Channel 维度统计
		op.StatsChannelUpdate(channel.ID, model.StatsMetrics{
			WaitTime:      span.Duration().Milliseconds(),
			RequestFailed: 1,
		}, channel.Name)

		// 熔断器：记录失败
		balancer.RecordFailure(channel.ID, usedKey.ID, item.ModelName, circuitFailureKind(group.RetryEnabled, statusCode))

		if written {
			metrics.SaveWithChannelStats(ctx, false, fwdErr, iter.Attempts(), false)
			return
		}

		lastErr = fmt.Errorf("channel %s failed: %w", channel.Name, fwdErr)
		if errors.Is(fwdErr, errSubmitted) {
			break
		}
	}

	// 所有通道都失败
	metrics.SaveWithChannelStats(ctx, false, lastErr, iter.Attempts(), false)
	writeImagesError(c, lastErr)
}

func writeImagesError(c *gin.Context, err error) {
	upstream, _ := errors.AsType[*llm.ResponseError](err)
	if upstream == nil || upstream.StatusCode < 400 || upstream.StatusCode > 599 {
		resp.Error(c, http.StatusBadGateway, "all channels failed")
		return
	}
	status := upstream.StatusCode
	if raw, _ := errors.AsType[*httpclient.Error](upstream); raw != nil && isPassthroughStatus(status) {
		if delay := parseRetryAfter(raw.Headers.Get("Retry-After")); delay > 0 {
			c.Header("Retry-After", fmt.Sprintf("%d", int(delay.Seconds())))
		}
	}
	// 只返回上游错误字段。保留旧客户端的顶层 message，并兼容 OpenAI SDK。
	c.AbortWithStatusJSON(status, gin.H{"code": status, "message": upstream.Detail.Message, "error": upstream.Detail})
}

// AxonHub 未识别错误格式时，Chat 只给出状态短语，Responses 可能给出整段正文。
// 此时仅提取已知的错误字段或纯文本，不能直接把调试对象或 HTML 页面交给客户端。
func imagesErrorMessage(upstream *llm.ResponseError) string {
	raw, _ := errors.AsType[*httpclient.Error](upstream)
	message := strings.TrimSpace(upstream.Detail.Message)
	if raw == nil || (message != "" && message != http.StatusText(raw.StatusCode) && message != string(bytes.TrimSpace(raw.Body))) {
		return publicRelayErrorMessage(upstream)
	}
	body := bytes.TrimSpace(raw.Body)
	if msg := extractUpstreamErrorMessage(body); msg != "" {
		return msg
	}
	mediaType, _, _ := mime.ParseMediaType(raw.Headers.Get("Content-Type"))
	if mediaType == "text/plain" && len(body) > 0 && !strings.ContainsRune("<[{", rune(body[0])) && utf8.Valid(body) {
		return string(body)
	}
	if text := http.StatusText(raw.StatusCode); text != "" {
		return text
	}
	return "channel failed"
}

// 在记录本次尝试前处理上游回显，避免将渠道密钥写入错误日志或发给调用方。
func prepareImagesError(err error, channelKey string) {
	upstream, _ := errors.AsType[*llm.ResponseError](err)
	if upstream == nil {
		return
	}
	detail := &upstream.Detail
	detail.Message = imagesErrorMessage(upstream)
	if channelKey == "" {
		return
	}
	for _, field := range []*string{&detail.Message, &detail.Type, &detail.Code, &detail.Param, &detail.RequestID} {
		*field = strings.ReplaceAll(*field, channelKey, "[REDACTED]")
	}
}

type imagesUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	TotalTokens  int `json:"total_tokens"`
}

type imagesRelayMetrics struct {
	logRedactor
	APIKeyID          int
	RequestModel      string
	RequestAPIKeyName string
	RequestClientIcon string
	ActualModel       string
	StartTime         time.Time
	LogID             int64
	FirstToken        time.Time

	Stats model.StatsMetrics

	RequestContent  string
	ResponseContent string
	Redaction       *model.RelayLogRedaction
}

func newImagesRelayMetrics(apiKeyID int, requestModel string, userAgent string) *imagesRelayMetrics {
	return &imagesRelayMetrics{
		APIKeyID:          apiKeyID,
		RequestModel:      requestModel,
		RequestClientIcon: clientIconForUserAgent(userAgent),
		StartTime:         time.Now(),
	}
}

func (m *imagesRelayMetrics) StartLog(ctx context.Context) {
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
	})
}

func (m *imagesRelayMetrics) SetFirstTokenTime(t time.Time) {
	if m.FirstToken.IsZero() {
		m.FirstToken = t
		if m.LogID != 0 {
			actualModel := m.ActualModel
			if actualModel == "" {
				actualModel = m.RequestModel
			}
			op.RelayLogProgress(model.RelayLog{
				ID:                m.LogID,
				Time:              m.StartTime.Unix(),
				StartTimeMs:       m.StartTime.UnixMilli(),
				RequestModelName:  m.RequestModel,
				RequestAPIKeyName: m.RequestAPIKeyName,
				RequestClientIcon: m.RequestClientIcon,
				ActualModelName:   actualModel,
				Ftut:              int(m.FirstToken.Sub(m.StartTime).Milliseconds()),
			})
		}
	}
}

func (m *imagesRelayMetrics) SetUsageFromImages(actualModel string, u imagesUsage) {
	m.ActualModel = actualModel
	m.Stats.InputToken = int64(u.InputTokens)
	m.Stats.OutputToken = int64(u.OutputTokens)

}

func (m *imagesRelayMetrics) Save(ctx context.Context, success bool, err error, attempts []model.ChannelAttempt) {
	m.SaveWithChannelStats(ctx, success, err, attempts, true)
}

func (m *imagesRelayMetrics) SaveWithChannelStats(ctx context.Context, success bool, err error, attempts []model.ChannelAttempt, updateChannelStats bool) {
	duration := time.Since(m.StartTime)

	globalStats := model.StatsMetrics{
		WaitTime:    duration.Milliseconds(),
		InputToken:  m.Stats.InputToken,
		OutputToken: m.Stats.OutputToken,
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
	op.StatsSiteModelHourlyRecordAttempts(attempts, m.ActualModel)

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
		}
		fields = appendHTTPLogFields(fields, attempts)
		if success {
			log.Infow("relay.images.complete", fields...)
		} else {
			log.Warnw("relay.images.complete", fields...)
		}
	}

	m.saveLog(ctx, success, err, duration, attempts, logChannelID, logChannelName)
}

func (m *imagesRelayMetrics) saveLog(ctx context.Context, success bool, err error, duration time.Duration, attempts []model.ChannelAttempt, channelID int, channelName string) {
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
		RequestContent:    m.RequestContent,
		ResponseContent:   m.ResponseContent,
		Redaction:         m.Redaction,
	}

	if m.RequestAPIKeyName == "" {
		if apiKey, getErr := op.APIKeyGet(m.APIKeyID, ctx); getErr == nil {
			relayLog.RequestAPIKeyName = apiKey.Name
		}
	}

	// 首字时间
	if !m.FirstToken.IsZero() {
		relayLog.Ftut = int(m.FirstToken.Sub(m.StartTime).Milliseconds())
	}

	// Usage
	if m.Stats.InputToken > 0 || m.Stats.OutputToken > 0 {
		relayLog.InputTokens = int(m.Stats.InputToken)
		relayLog.OutputTokens = int(m.Stats.OutputToken)
	}

	setRelayLogOutcome(ctx, &relayLog, success, err)
	m.maskLogErrors(&relayLog)

	var logErr error
	if m.LogID != 0 {
		logErr = op.RelayLogUpdate(ctx, relayLog)
	} else {
		logErr = op.RelayLogAdd(ctx, relayLog)
	}
	if logErr != nil {
		log.Warnf("failed to finalize relay log: %v", logErr)
	}
}

func buildImagesRequestContentForLog(isMultipart bool, modelName, prompt, contentType string, bc *bodycache.BodyCache) string {
	if isMultipart {
		contentType = "multipart/form-data"
	} else if strings.TrimSpace(contentType) == "" {
		contentType = "application/json"
	}
	type requestForLog struct {
		Model       string `json:"model,omitempty"`
		Prompt      string `json:"prompt,omitempty"`
		ContentType string `json:"content_type"`
		SizeBytes   int64  `json:"size_bytes"`
		Note        string `json:"note"`
	}
	b, err := json.Marshal(requestForLog{
		Model:       truncateRelayLogText(modelName, 256, nil),
		Prompt:      truncateRelayLogText(prompt, 4096, nil),
		ContentType: truncateRelayLogText(contentType, 256, nil),
		SizeBytes:   bc.Size(),
		Note:        "image request content omitted for storage",
	})
	if err != nil {
		return ""
	}
	return string(b)
}

func buildImagesResponseContentForLog(stream bool, upstreamCT string, usage *imagesUsage) string {
	if usage == nil {
		return ""
	}
	// 不记录 b64_json，仅记录 usage
	type respForLog struct {
		Stream      bool         `json:"stream"`
		ContentType string       `json:"content_type,omitempty"`
		Usage       *imagesUsage `json:"usage,omitempty"`
		Note        string       `json:"note,omitempty"`
	}
	obj := respForLog{
		Stream:      stream,
		ContentType: upstreamCT,
		Usage:       usage,
		Note:        "image data omitted for storage",
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return ""
	}
	return string(b)
}

func imagesAttempt(
	ctx context.Context,
	c *gin.Context,
	in transformer.Inbound,
	native *llm.Request,
	channel *model.Channel,
	channelKey string,
	actualModel string,
	apiKeyRedactMode string,
	span *balancer.AttemptSpan,
) (statusCode int, written bool, usage *imagesUsage, upstreamCT string, redaction *model.RelayLogRedaction, err error) {
	request := *native
	request.Model = actualModel

	metrics := &RelayMetrics{}
	attempt := &relayAttempt{relayRequest: &relayRequest{
		c: c, inAdapter: &axon.Inbound{Transformer: in}, internalRequest: &transformerModel.InternalLLMRequest{Request: request}, metrics: metrics, apiKeyRedactMode: apiKeyRedactMode,
	}, channel: channel, usedKey: model.ChannelKey{ChannelKey: channelKey}, outAdapter: axon.NewOutboundWithEndpointPath(int(channel.Type), channel.EndpointPath)}
	attempt.span = span
	statusCode, err = attempt.pipelineHTTP(ctx)
	if err != nil {
		prepareImagesError(err, channelKey)
	}
	upstreamCT = c.Writer.Header().Get("Content-Type")
	if metrics.InternalResponse != nil && metrics.InternalResponse.Usage != nil {
		u := metrics.InternalResponse.Usage
		usage = &imagesUsage{InputTokens: int(u.PromptTokens), OutputTokens: int(u.CompletionTokens), TotalTokens: int(u.TotalTokens)}
	}
	return statusCode, c.Writer.Written(), usage, upstreamCT, metrics.Redaction, err
}
