package relay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/bestruirui/octopus/internal/failover"
	"github.com/bestruirui/octopus/internal/helper"
	dbmodel "github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/bestruirui/octopus/internal/outlierwindow"
	"github.com/bestruirui/octopus/internal/redact"
	"github.com/bestruirui/octopus/internal/relay/balancer"
	"github.com/bestruirui/octopus/internal/server/resp"
	"github.com/bestruirui/octopus/internal/transformer/axon"
	"github.com/bestruirui/octopus/internal/transformer/inbound"
	"github.com/bestruirui/octopus/internal/transformer/model"
	"github.com/bestruirui/octopus/internal/transformer/outbound"
	"github.com/bestruirui/octopus/internal/utils/iolimit"
	"github.com/bestruirui/octopus/internal/utils/log"
	"github.com/gin-gonic/gin"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

type streamHeartbeatWriter interface {
	Write([]byte) (int, error)
	Flush()
}

func streamHeartbeatInterval() time.Duration {
	interval, err := op.SettingGetInt(dbmodel.SettingKeySSEHeartbeatInterval)
	if err != nil || interval <= 0 {
		return 0
	}
	return time.Duration(interval) * time.Second
}

func newStreamHeartbeatTicker() (*time.Ticker, <-chan time.Time) {
	interval := streamHeartbeatInterval()
	if interval <= 0 {
		return nil, nil
	}
	ticker := time.NewTicker(interval)
	return ticker, ticker.C
}

func writeSSEHeartbeat(writer streamHeartbeatWriter) error {
	if _, err := writer.Write([]byte(":\n\n")); err != nil {
		return err
	}
	writer.Flush()
	return nil
}

func Handler(inboundType inbound.InboundType, c *gin.Context) {
	// 解析请求
	rawBody, internalRequest, inAdapter, err := parseRequest(inboundType, c)
	if err != nil {
		return
	}
	if !apiKeyAllowsModel(c.GetString("supported_models"), c.GetString("model_list_mode"), internalRequest.Model) {
		resp.ErrorWithCode(c, http.StatusBadRequest, CodeRelayModelNotSupported, "model not supported")
		return
	}

	requestModel := internalRequest.Model
	apiKeyID := c.GetInt("api_key_id")
	apiKeyRedactMode := c.GetString("redact_mode")

	// 获取通道分组
	group, err := op.GroupGetEnabledMap(requestModel, c.Request.Context())
	if err != nil {
		resp.ErrorWithCode(c, http.StatusNotFound, CodeRelayModelNotFound, "model not found")
		return
	}

	// 日志取客户端本轮输入，回放合并的历史仅用于转发。
	originalRequest := internalRequest
	// === HTTP Replay 机制 ===
	// 当 HTTP 请求携带 previous_response_id 时，尝试从本地加载上一次成功的 replay 状态，
	// 优先路由到同一渠道/key，并将请求转为自包含形式（合并历史，移除 previous_response_id）。
	var responsesReplayState *wsConversationState
	if inboundType == inbound.InboundTypeOpenAIResponse && internalRequest.APIFormat == model.APIFormatOpenAIResponse {
		if prevID := internalRequest.OpenAIPreviousResponseID(); prevID != "" {
			responsesReplayState = resolveResponsesReplayState(apiKeyID, group.ID, requestModel, internalRequest)
			if responsesReplayState != nil {
				log.Debugf("loaded HTTP replay state (apikey=%d, group=%d, model=%s, previous_response_id=%s, channel=%d, key=%d)",
					apiKeyID, group.ID, requestModel, prevID, responsesReplayState.ChannelID, responsesReplayState.ChannelKeyID)
				// 转换请求为自包含形式（移除 previous_response_id，合并历史）
				// BuildReplayRequest 返回 nil 表示合并失败，应保留原始请求
				if replayed := responsesReplayState.BuildReplayRequest(internalRequest); replayed != nil {
					internalRequest = replayed
					log.Debugf("HTTP replay request transformed (apikey=%d, removed previous_response_id, merged history)", apiKeyID)
				} else {
					log.Warnf("HTTP replay history merge failed (apikey=%d, group=%d, model=%s, previous_response_id=%s), keeping original request",
						apiKeyID, group.ID, requestModel, prevID)
					responsesReplayState = nil // 放弃 replay，使用原始请求
				}
			} else {
				log.Debugf("no HTTP replay state found (apikey=%d, group=%d, model=%s, previous_response_id=%s)",
					apiKeyID, group.ID, requestModel, prevID)
			}
		}
	}

	// 创建迭代器（策略排序 + 粘性优先）
	// 如果有 replay state，注入为 sticky 偏好
	var preferredSticky *balancer.SessionEntry
	if responsesReplayState != nil {
		preferredSticky = responsesReplayStateToSticky(responsesReplayState)
		if preferredSticky != nil {
			log.Debugf("HTTP replay sticky routing preference (channel=%d, key=%d)", preferredSticky.ChannelID, preferredSticky.ChannelKeyID)
		}
	}
	metrics := NewRelayMetrics(apiKeyID, requestModel, rawBody, originalRequest, c.Request.UserAgent())
	metrics.protectLog(group, apiKeyRedactMode)
	metrics.StartLog(c.Request.Context())
	// StartLog 之后这条记录就挂在 op 的在途表里了，只有终态更新会摘掉它。兜底覆盖
	// 未显式 Save 的提前返回和被 gin.CustomRecovery 吞掉的 panic；已完成时是空操作。
	defer metrics.FinalizeIfUnsaved(c.Request.Context(), errRelayAborted)

	// === 早期心跳 ===
	// 在所有 forward / 重试 / 退避之前启动早期心跳协程，覆盖前置阶段（连接慢、failover、退避叠加）
	// 期间向客户端发 SSE 注释字节，避免被 Cloudflare 在 120s 零字节阈值上判 524。
	// 仅对流式请求生效；非流式无法发送 SSE 注释（破坏 application/json 协议）。
	// 非流式默认不限制总时长，可通过 relay_request_timeout 显式配置。
	isStream := internalRequest.Stream != nil && *internalRequest.Stream
	hb := startEarlyHeartbeat(c, isStream)
	defer hb.Stop()

	// 如果触发了 HTTP replay，记录 ws_mode=replay 和 ws_recovery=replay
	if responsesReplayState != nil {
		metrics.SetWSMode(dbmodel.RelayLogWSModeReplay)
		metrics.SetWSRecovery(dbmodel.RelayLogWSRecoveryReplay)
	}

	// 请求级上下文
	req := &relayRequest{
		c:                c,
		inAdapter:        inAdapter,
		internalRequest:  internalRequest,
		metrics:          metrics,
		apiKeyID:         apiKeyID,
		apiKeyRedactMode: apiKeyRedactMode,
		requestModel:     requestModel,
		groupID:          group.ID,
		groupSessionTTL:  group.SessionKeepTime,
		rawBody:          rawBody,
		heartbeat:        hb,
	}

	iter := balancer.NewIteratorWithPreference(group, apiKeyID, requestModel, preferredSticky)
	if iter.Len() == 0 {
		resp.ErrorWithCode(c, http.StatusServiceUnavailable, CodeRelayNoAvailableChannel, "no available channel")
		metrics.SaveWithChannelStats(c.Request.Context(), false, errRelayNoAvailableChannel, iter.Attempts(), false)
		return
	}
	req.iter = iter

	var lastErr error
	var lastResult attemptResult

	// 同通道重试次数：启用时使用配置值，否则 1 次（不重试）
	maxSameChannelRetries := 1
	if group.RetryEnabled {
		maxSameChannelRetries = group.MaxRetries
		if maxSameChannelRetries <= 0 {
			maxSameChannelRetries = 3
		}
	}

	for iter.Next() {
		select {
		case <-c.Request.Context().Done():
			log.Debugf("request context canceled, stopping retry")
			metrics.SaveWithChannelStats(c.Request.Context(), false, context.Canceled, iter.Attempts(), false)
			return
		default:
		}

		item := iter.Item()

		// 获取通道（Type 已按候选模型解析）
		channel, err := op.ChannelGetForModel(item.ChannelID, item.ModelName, c.Request.Context())
		if err != nil {
			log.Warnf("failed to get channel %d: %v", item.ChannelID, err)
			iter.Skip(item.ChannelID, 0, fmt.Sprintf("channel_%d", item.ChannelID), fmt.Sprintf("channel not found: %v", err))
			lastErr = err
			continue
		}
		if !channel.Enabled {
			iter.Skip(channel.ID, 0, channel.Name, "channel disabled")
			continue
		}

		// 出站适配器
		outAdapter := outbound.GetWithEndpointPath(channel.Type, channel.EndpointPath)
		if outAdapter == nil {
			iter.Skip(channel.ID, 0, channel.Name, fmt.Sprintf("unsupported channel type: %d", channel.Type))
			continue
		}

		// 类型兼容性检查
		if reason := channelTypeIncompatibilityReason(internalRequest, channel.Type); reason != "" {
			iter.Skip(channel.ID, 0, channel.Name, reason)
			continue
		}

		// 设置实际模型
		internalRequest.Model = item.ModelName

		log.Debugf("request model %s, mode: %d, forwarding to channel: %s model: %s (attempt %d/%d, sticky=%t)",
			requestModel, group.Mode, channel.Name, item.ModelName,
			iter.Index()+1, iter.Len(), iter.IsSticky())

		selectOpts := dbmodel.ChannelKeySelectOptions{
			ExcludeKeyIDs:  make(map[int]struct{}),
			PreferredKeyID: iter.StickyKeyID(),
		}
		var usedKey dbmodel.ChannelKey
		for {
			usedKey = channel.GetChannelKey(selectOpts)
			if usedKey.ChannelKey == "" {
				break
			}
			if !iter.SkipCircuitBreak(channel.ID, usedKey.ID, channel.Name) {
				break
			}
			selectOpts.ExcludeKeyIDs[usedKey.ID] = struct{}{}
			usedKey = dbmodel.ChannelKey{}
		}
		if usedKey.ChannelKey == "" {
			if len(selectOpts.ExcludeKeyIDs) == 0 {
				iter.Skip(channel.ID, 0, channel.Name, "no available key")
			}
			continue
		}

		// 同通道重试循环
		var result attemptResult
		for retryNum := 0; retryNum < maxSameChannelRetries; retryNum++ {
			// 重试前等待退避
			if retryNum > 0 {
				delay := computeBackoff(retryNum, result.RetryAfter)
				log.Infof("same-channel retry %d/%d for %s, waiting %v",
					retryNum, maxSameChannelRetries, channel.Name, delay)
				select {
				case <-c.Request.Context().Done():
					log.Debugf("request context canceled during retry backoff")
					metrics.SaveWithChannelStats(c.Request.Context(), false, context.Canceled, iter.Attempts(), false)
					return
				case <-time.After(delay):
				}

				// 重建 outAdapter 以重置流式状态（toolIndex, toolCalls 等）
				outAdapter = outbound.GetWithEndpointPath(channel.Type, channel.EndpointPath)
			}

			attemptInAdapter := inbound.Get(inboundType)
			if attemptInAdapter == nil {
				result = attemptResult{Err: fmt.Errorf("unsupported inbound type: %d", inboundType)}
				break
			}
			// A fresh adapter isolates response collection; the request is already parsed.
			req.inAdapter = attemptInAdapter
			req.streamPayloadWritten.Store(false)
			req.responseCollected.Store(false)
			metrics.ResetAttemptResponse()

			// 构造尝试级上下文
			ra := &relayAttempt{
				relayRequest:         req,
				outAdapter:           outAdapter,
				channel:              channel,
				usedKey:              usedKey,
				firstTokenTimeOutSec: group.FirstTokenTimeOut,
			}

			result = ra.attempt()
			if result.Success || result.Written || result.Canceled || result.ResetConversation || result.FirstTokenTimeout || errors.Is(result.Err, errSubmitted) || redact.IsFailClosed(result.Err) || !isRetryableStatus(result.StatusCode) {
				break
			}
		}

		// 脱敏策略拦截（400）或引擎 fail-closed 错误（503）：严禁重试或切换其他渠道，不计入渠道故障与熔断。
		if redact.IsFailClosed(result.Err) {
			status := redactionHTTPStatus(result.Err)
			if status == 0 {
				status = http.StatusServiceUnavailable
			}
			metrics.SaveWithChannelStats(c.Request.Context(), false, result.Err, iter.Attempts(), false)
			hb.FlushOrError(c, status, result.Err.Error())
			return
		}

		// 同通道重试耗尽后记录熔断器失败
		if !result.Success && !result.Written && !result.Canceled && !result.ResetConversation {
			failureKind := circuitFailureKind(group.RetryEnabled, result.StatusCode)
			balancer.RecordFailure(channel.ID, usedKey.ID, internalRequest.Model, failureKind)
			outlierwindow.Report(channel.ID, false, result.StatusCode, time.Now())
			if failureKind == balancer.FailureHard {
				maybeLearnManagedRoute(c.Request.Context(), channel.ID, internalRequest.Model, inboundType, result.Err)
			}
		}

		if result.Success {
			outlierwindow.Report(channel.ID, true, result.StatusCode, time.Now())

			// === HTTP Replay 状态保存 ===
			// 成功后，如果是 OpenAI Responses HTTP 请求，保存 replay 状态供后续续接
			// 注意：exact replay 请求成功后也需要保存新状态，否则只能续接一轮
			// 优先使用 metrics.InternalResponse（streaming 安全），避免二次 GetInternalResponse 消耗聚合器
			if inboundType == inbound.InboundTypeOpenAIResponse &&
				req.internalRequest.APIFormat == model.APIFormatOpenAIResponse {
				internalResponse := metrics.InternalResponse
				if internalResponse == nil {
					var err error
					internalResponse, err = req.inAdapter.GetInternalResponse(c.Request.Context())
					if err != nil {
						log.Debugf("failed to get internal response for replay state save: %v", err)
					}
				}
				if internalResponse != nil {
					// 如果是 exact replay 请求，基于已有状态继续累积
					var newState *wsConversationState
					if req.internalRequest.IsOpenAIExactReplayRequest() && responsesReplayState != nil {
						newState = cloneWSConversationState(responsesReplayState)
						if newState != nil {
							newState.ChannelID = channel.ID
							newState.ChannelKeyID = usedKey.ID
						}
					}
					if newState == nil {
						newState = &wsConversationState{
							RequestModel: requestModel,
							ChannelID:    channel.ID,
							ChannelKeyID: usedKey.ID,
						}
					}
					newState.ApplySuccessfulTurn(req.internalRequest, internalResponse)
					if newState.LastResponseID != "" {
						ttl := wsConversationStateTTL(group.SessionKeepTime)
						storeResponsesReplayState(apiKeyID, group.ID, requestModel, newState, ttl)
						log.Debugf("saved HTTP replay state (apikey=%d, group=%d, model=%s, response_id=%s, channel=%d, key=%d, ttl=%v, is_replay=%t)",
							apiKeyID, group.ID, requestModel, newState.LastResponseID, channel.ID, usedKey.ID, ttl, req.internalRequest.IsOpenAIExactReplayRequest())
					}
				}
			}

			metrics.SaveWithChannelStats(c.Request.Context(), true, nil, iter.Attempts(), false)
			return
		}
		if result.Canceled {
			if metricsSuggestCompletedStream(metrics) {
				log.Debugf("client cancel after completed stream metrics, treating as success")
				metrics.SaveWithChannelStats(c.Request.Context(), true, nil, iter.Attempts(), false)
			} else {
				metrics.SaveWithChannelStats(c.Request.Context(), false, result.Err, iter.Attempts(), false)
			}
			return
		}
		if result.ResetConversation {
			metrics.SaveWithChannelStats(c.Request.Context(), false, result.Err, iter.Attempts(), false)
			if publicErr, ok := classifyWSPublicError(result.Err, result.StatusCode); ok {
				hb.FlushOrError(c, publicErr.Status, publicErr.Message)
			} else {
				hb.FlushOrError(c, result.StatusCode, result.Err.Error())
			}
			return
		}
		if result.Written {
			// 聚合器可能为部分正文补全结束原因；明确的上游错误不能被完成兜底改成成功。
			var upstreamErr *llm.ResponseError
			if !errors.As(result.Err, &upstreamErr) && metricsSuggestCompletedStream(metrics) {
				log.Debugf("stream written then error but metrics complete, treating as success")
				metrics.SaveWithChannelStats(c.Request.Context(), true, nil, iter.Attempts(), false)
			} else {
				metrics.SaveWithChannelStats(c.Request.Context(), false, result.Err, iter.Attempts(), false)
			}
			return
		}
		lastErr = result.Err
		lastResult = result
		if errors.Is(result.Err, errSubmitted) {
			break
		}
	}

	// 所有候选通道均失败
	metrics.SaveWithChannelStats(c.Request.Context(), false, lastErr, iter.Attempts(), false)
	hb.Hand()
	if isStream && len(lastResult.DeferredPayload) > 0 {
		c.Header("Content-Type", "text/event-stream")
		_, _ = c.Writer.Write(lastResult.DeferredPayload)
		c.Writer.Flush()
		return
	}

	// 透传 429/503 状态码和 Retry-After 头，让客户端 SDK 的重试机制接管
	if isPassthroughStatus(lastResult.StatusCode) {
		if lastResult.RetryAfter > 0 {
			c.Header("Retry-After", fmt.Sprintf("%d", int(lastResult.RetryAfter.Seconds())))
		}
		hb.FlushOrError(c, lastResult.StatusCode, publicRelayErrorMessage(lastResult.Err))
		return
	}
	if lastResult.StatusCode > 0 {
		hb.FlushOrError(c, lastResult.StatusCode, publicRelayErrorMessage(lastResult.Err))
		return
	}
	hb.FlushOrError(c, http.StatusBadGateway, "channel failed")
	return
}

func circuitFailureKind(retryEnabled bool, statusCode int) balancer.FailureKind {
	if retryEnabled && isPassthroughStatus(statusCode) {
		return balancer.FailureSoftRateLimit
	}
	return balancer.FailureHard
}

// attempt 统一管理一次通道尝试的完整生命周期
func (ra *relayAttempt) attempt() attemptResult {
	span := ra.iter.StartAttempt(ra.channel.ID, ra.usedKey.ID, ra.channel.Name, ra.metrics.StartTime)
	ra.span = span

	// 转发请求
	statusCode, fwdErr := ra.forward()
	if fwdErr != nil {
		var responseErr *model.ResponseError
		if errors.As(fwdErr, &responseErr) && responseErr.StatusCode > 0 {
			statusCode = responseErr.StatusCode
		}
		var nativeErr *llm.ResponseError
		if errors.As(fwdErr, &nativeErr) && nativeErr.StatusCode > 0 {
			statusCode = nativeErr.StatusCode
		}
	}

	// 更新 channel key 状态
	ra.usedKey.StatusCode = statusCode
	ra.usedKey.LastUseTimeStamp = time.Now().Unix()

	if fwdErr == nil {
		// A streaming provider error arrives inside an HTTP 200 SSE response, so inspect
		// the aggregated response before classifying the attempt as successful.
		ra.collectResponse()
		if ra.metrics != nil && ra.metrics.InternalResponse != nil && ra.metrics.InternalResponse.Error != nil {
			responseErr := ra.metrics.InternalResponse.Error
			fwdErr = responseErr
			if responseErr.StatusCode > 0 {
				statusCode = responseErr.StatusCode
				ra.usedKey.StatusCode = statusCode
			}
			log.Warnf("upstream stream error from channel %s: %v", ra.channel.Name, responseErr)
		} else {
			// ====== 成功 ======
			op.ChannelKeyUpdate(ra.usedKey)

			span.End(dbmodel.AttemptSuccess, statusCode, "")

			// Channel 维度统计
			op.StatsChannelUpdate(ra.channel.ID, dbmodel.StatsMetrics{
				WaitTime:       span.Duration().Milliseconds(),
				RequestSuccess: 1,
			}, ra.channel.Name)

			// 熔断器：记录成功
			balancer.RecordSuccess(ra.channel.ID, ra.usedKey.ID, ra.internalRequest.Model)
			// 会话保持：更新粘性记录
			balancer.SetSticky(ra.apiKeyID, ra.requestModel, ra.channel.ID, ra.usedKey.ID)

			return attemptResult{Success: true}
		}
	}

	// ====== 失败 ======
	if redact.IsFailClosed(fwdErr) {
		status := redactionHTTPStatus(fwdErr)
		if status == 0 {
			status = statusCode
		}
		span.End(dbmodel.AttemptFailed, status, fwdErr.Error())
		return attemptResult{
			Success:    false,
			Written:    false,
			Err:        fwdErr,
			StatusCode: status,
		}
	}
	if isFirstTokenTimeout(ra.requestContext(), fwdErr) {
		op.ChannelKeyUpdate(ra.usedKey)
		span.End(dbmodel.AttemptFailed, statusCode, "timeout=first_token: "+fwdErr.Error())
		op.StatsChannelUpdate(ra.channel.ID, dbmodel.StatsMetrics{
			WaitTime:      span.Duration().Milliseconds(),
			RequestFailed: 1,
		}, ra.channel.Name)
		return attemptResult{
			Success:           false,
			Written:           ra.streamPayloadWritten.Load(),
			FirstTokenTimeout: true,
			Err:               fmt.Errorf("channel %s failed: %w", ra.channel.Name, fwdErr),
			StatusCode:        statusCode,
			RetryAfter:        ra.retryAfter,
			DeferredPayload:   ra.deferredStreamPayload,
		}
	}

	if isClientCancellation(ra.requestContext(), fwdErr) {
		written := ra.streamPayloadWritten.Load()
		if written {
			ra.collectResponse()
		}
		if written && streamResponseCompleted(ra.metrics.InternalResponse) {
			if statusCode == 0 {
				statusCode = http.StatusOK
			}
			ra.usedKey.StatusCode = statusCode
			op.ChannelKeyUpdate(ra.usedKey)
			span.End(dbmodel.AttemptSuccess, statusCode, "")
			op.StatsChannelUpdate(ra.channel.ID, dbmodel.StatsMetrics{
				WaitTime:       span.Duration().Milliseconds(),
				RequestSuccess: 1,
			}, ra.channel.Name)
			balancer.RecordSuccess(ra.channel.ID, ra.usedKey.ID, ra.internalRequest.Model)
			balancer.SetSticky(ra.apiKeyID, ra.requestModel, ra.channel.ID, ra.usedKey.ID)
			log.Debugf("client canceled after completed stream, treating as success")
			return attemptResult{Success: true, StatusCode: statusCode}
		}
		op.ChannelKeyUpdate(ra.usedKey)
		msg := "client canceled request"
		if written {
			msg = "client canceled after partial stream"
		}
		span.End(dbmodel.AttemptCanceled, statusClientClosedRequest, clientCanceledMessage)
		return attemptResult{
			Success:         false,
			Written:         written,
			Canceled:        true,
			Err:             fmt.Errorf("%s: %w", msg, fwdErr),
			StatusCode:      statusClientClosedRequest,
			DeferredPayload: ra.deferredStreamPayload,
		}
	}

	failMsg := fwdErr.Error()
	requestTimeout := isRequestTimeout(ra.requestContext(), fwdErr)
	if requestTimeout {
		failMsg = "timeout=request: " + failMsg
	}
	op.ChannelKeyUpdate(ra.usedKey)
	span.End(dbmodel.AttemptFailed, statusCode, failMsg)

	// Channel 维度统计
	op.StatsChannelUpdate(ra.channel.ID, dbmodel.StatsMetrics{
		WaitTime:      span.Duration().Milliseconds(),
		RequestFailed: 1,
	}, ra.channel.Name)

	// 注意：熔断器记录已移至 Handler() 的同通道重试循环外，
	// 避免重试期间过早触发熔断

	written := ra.streamPayloadWritten.Load()
	if written {
		ra.collectResponse()
	}
	return attemptResult{
		Success:           false,
		Written:           written,
		ResetConversation: statusCode == http.StatusConflict && needsConversationRestart(relayErrorMessage(fwdErr)),
		FirstTokenTimeout: false,
		Err:               fmt.Errorf("channel %s failed: %w", ra.channel.Name, fwdErr),
		StatusCode:        statusCode,
		RetryAfter:        ra.retryAfter,
		DeferredPayload:   ra.deferredStreamPayload,
	}
}

// parseRequest 解析并验证入站请求
// rawBody 用于日志与会话恢复；协议转换统一由 AxonHub 负责。
func parseRequest(inboundType inbound.InboundType, c *gin.Context) ([]byte, *model.InternalLLMRequest, model.Inbound, error) {
	body, err := iolimit.ReadRequestBody(c.Writer, c.Request, iolimit.RequestBodyMaxBytes())
	if err != nil {
		if iolimit.IsTooLarge(err) {
			resp.Error(c, http.StatusRequestEntityTooLarge, "request body too large")
		} else {
			resp.Error(c, http.StatusBadRequest, err.Error())
		}
		return nil, nil, nil, err
	}

	inAdapter := inbound.Get(inboundType)
	var internalRequest *model.InternalLLMRequest
	if native, ok := inAdapter.(*axon.Inbound); ok {
		internalRequest, err = native.TransformHTTPRequest(c.Request.Context(), c.Request, body)
	} else {
		internalRequest, err = inAdapter.TransformRequest(c.Request.Context(), body)
	}
	if err != nil {
		// Malformed or unsupported client payloads are client errors. Returning
		// 500 makes SDKs retry a request that cannot succeed.
		resp.Error(c, http.StatusBadRequest, err.Error())
		return nil, nil, nil, err
	}

	// Pass through the original query parameters
	internalRequest.Query = c.Request.URL.Query()

	if err := internalRequest.Validate(); err != nil {
		resp.Error(c, http.StatusBadRequest, err.Error())
		return nil, nil, nil, err
	}

	return body, internalRequest, inAdapter, nil
}

// forward 转发请求到上游服务
func (ra *relayAttempt) forward() (int, error) {
	ctx := ra.requestContext()

	// 尝试上游 WebSocket（仅 OpenAI Response outbound 类型；必须是客户端 WS 入站且新开关显式启用）
	if ra.channel.Type == outbound.OutboundTypeOpenAIResponse &&
		ra.internalRequest.APIFormat == model.APIFormatOpenAIResponse {

		shouldTryWS := false
		if ra.internalRequest.IsOpenAIExactReplayRequest() {
			shouldTryWS = false
		} else if ra.c == nil {
			wsMode := effectiveResponsesWSMode(ra.channel)
			shouldTryWS = shouldEnableResponsesWS(ra.channel) && wsMode != responsesWSModeOff
		} else if requiresUpstreamWSContinuation(ra.internalRequest) {
			// Safety: HTTP ingress must not proactively use upstream WS for fresh requests,
			// but an explicit continuation cannot be safely failovered as ordinary HTTP.
			shouldTryWS = true
		}

		if shouldTryWS {
			statusCode, err := ra.forwardViaWS(ctx)
			if statusCode != -1 {
				return statusCode, err
			}
			if requiresUpstreamWSContinuation(ra.internalRequest) {
				balancer.DeleteSticky(ra.apiKeyID, ra.requestModel)
				return http.StatusConflict, fmt.Errorf("upstream continuation transport unavailable; please restart the conversation")
			}
			ra.metrics.SetWSRecovery(dbmodel.RelayLogWSRecoveryDowngrade)
			// statusCode == -1 means WS not available, fall through to HTTP
		}
	}

	return ra.forwardViaHTTP(ctx)
}

// forwardViaWS forwards a Responses request over an upstream WebSocket.
// AxonHub owns the transport: its executor keeps the connection pool, frames
// response.create, and handles previous_response_id continuation. Octopus only
// decides whether WS is appropriate, then feeds the resulting event stream
// through the same pipeline used for HTTP.
// Returns statusCode=-1 when WS is unavailable and the caller should fall back
// to HTTP.
func (ra *relayAttempt) forwardViaWS(ctx context.Context) (int, error) {
	if ra.channel.Lines != nil && requiresUpstreamWSContinuation(ra.internalRequest) {
		// A continuation belongs to the node that handled the previous turn.
		base := ra.channel.GetBaseUrl()
		if previous := ra.wsPrevious; previous != nil && previous.ChannelID == ra.channel.ID && previous.ChannelKeyID == ra.usedKey.ID && previous.WSBase != "" {
			ra.wsSessionID = previous.WSSessionID
			base = ""
			for _, candidate := range ra.channel.BaseUrls {
				if strings.TrimSpace(candidate.URL) == previous.WSBase {
					base = previous.WSBase
					break
				}
			}
			if base == "" {
				return http.StatusConflict, errors.New("original endpoint unavailable; please restart the conversation")
			}
		}
		status, err, _ := tryLine(ctx, base, failover.ConnectTimeout, ra.forwardViaWSAt)
		return status, err
	}
	status, err := withChannelLines(ctx, ra.channel, ra.forwardViaWSAt)
	if ra.channel.Lines != nil && err != nil && status == -1 {
		// Pooled WebSockets may have sent a frame without dialing this turn.
		return http.StatusBadGateway, fmt.Errorf("%w: %w", errSubmitted, err)
	}
	return status, err
}

func (ra *relayAttempt) forwardViaWSAt(ctx context.Context, base string) (int, error) {
	continuation := requiresUpstreamWSContinuation(ra.internalRequest)

	proxy, err := wsProxyConfig(ctx, ra.channel)
	if err != nil {
		return 0, err
	}
	wsAdapter := axon.NewWebSocketOutbound(ra.channel.EndpointPath, proxy)
	if err := wsAdapter.Configure(base, ra.usedKey.ChannelKey); err != nil {
		return -1, nil
	}
	scope := axon.WebSocketScope(ra.channel.ID, ra.usedKey.ID, base)
	transport, err := axon.WebSocketTransportFor(scope, proxy)
	if err != nil {
		log.Debugf("upstream WS transport unavailable for channel %s: %v", ra.channel.Name, err)
		return -1, nil
	}

	sessionID := strings.TrimSpace(currentPreviousResponseID(ra.internalRequest))
	if ra.channel.Lines != nil && ra.wsSessionID != "" {
		// AxonHub accepts previous_response_id only on the original live socket.
		sessionID = ra.wsSessionID
	}
	if sessionID == "" {
		sessionID = strings.TrimSpace(ra.requestModel)
	}
	wsCtx := axon.WebSocketSessionContext(ctx, sessionID, scope)
	attempt := &shared.ResponsesAttempt{}
	attempt.SetOrigin(shared.ResponsesOrigin{
		ChannelID: ra.channel.ID,
		Model:     ra.internalRequest.Model,
	})
	wsCtx = shared.WithResponsesAttempt(wsCtx, attempt)

	log.Debugf("upstream WS selected (channel=%s, key=%d, continuation=%t, previous_response_id=%s)",
		ra.channel.Name, ra.usedKey.ID, continuation, currentPreviousResponseID(ra.internalRequest))

	ra.metrics.UsedWS = true
	ra.metrics.SetWSExecMode(dbmodel.RelayLogWSExecModeTransform)
	if ra.metrics.WSMode == nil {
		ra.metrics.SetWSMode(defaultWSModeForRequest(ra.internalRequest))
	}
	if continuation {
		ra.metrics.SetWSRecovery(dbmodel.RelayLogWSRecoveryReconnect)
	}

	wsCtx = ra.upstreamBudget(wsCtx, true)
	defer ra.closeFirstTokenBudget()
	_, err = ra.runPipeline(wsCtx, wsAdapter, transport)
	if status := redactionHTTPStatus(err); status != 0 {
		return status, err
	}
	if err != nil {
		log.Debugf("upstream WS stream failed (channel=%s, key=%d, continuation=%t, written=%t, err=%v)",
			ra.channel.Name, ra.usedKey.ID, continuation, ra.getStreamWriter().Written(), err)
		if ra.channel.Lines != nil {
			// A pool lease is assigned before writing response.create, including
			// when no new HTTP handshake was necessary. Never replay a lost reply.
			if attempt.Origin().Generation != 0 {
				return http.StatusBadGateway, fmt.Errorf("%w: %w", errSubmitted, err)
			}
			var timeout net.Error
			if wsCtx.Err() == nil && errors.As(err, &timeout) && timeout.Timeout() {
				return http.StatusBadGateway, errWSDialTimeout
			}
		}
		if continuation && isContinuationTransportFailure(err) {
			balancer.DeleteSticky(ra.apiKeyID, ra.requestModel)
			return http.StatusConflict, fmt.Errorf("upstream continuation transport unavailable; please restart the conversation")
		}
		if !continuation && !ra.streamPayloadWritten.Load() && isUpstreamWSConnectionBroken(err) {
			return -1, err
		}
		return http.StatusBadGateway, err
	}

	ra.wsBase = base
	ra.recordSuccessfulWSAffinity(nil)
	return http.StatusOK, nil
}

func isContinuationTransportFailure(err error) bool {
	if shared.IsResponsesRecoveryError(err) || errors.Is(err, llm.ErrEmptyResponse) || errors.Is(err, llm.ErrStreamIncomplete) {
		return true
	}
	message := relayErrorMessage(err)
	return isUpstreamWSConnectionBroken(err) ||
		needsConversationRestart(message) ||
		strings.Contains(message, "ws stream ended before first event")
}

func (ra *relayAttempt) clientRequestHeaders() http.Header {
	if ra == nil || ra.c == nil || ra.c.Request == nil {
		return nil
	}
	return ra.c.Request.Header
}

// forwardViaHTTP forwards the request using traditional HTTP.
func (ra *relayAttempt) forwardViaHTTP(ctx context.Context) (int, error) {
	return ra.forwardViaHTTPStandard(ctx)
}

// forwardViaHTTPStandard 使用 AxonHub 处理所有入站和出站协议。
func (ra *relayAttempt) forwardViaHTTPStandard(ctx context.Context) (int, error) {
	return ra.pipelineHTTP(ctx)
}

func defaultWSModeForRequest(req *model.InternalLLMRequest) dbmodel.RelayLogWSMode {
	if requiresUpstreamWSContinuation(req) {
		return dbmodel.RelayLogWSModeContinuation
	}
	return dbmodel.RelayLogWSModeFresh
}

func readOutboundRequestBody(req *http.Request) ([]byte, error) {
	if req == nil || req.Body == nil {
		return nil, nil
	}
	if req.GetBody != nil {
		bodyReader, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		defer bodyReader.Close()
		return iolimit.ReadAll(bodyReader, iolimit.RequestBodyMaxBytes())
	}
	body, err := iolimit.ReadAll(req.Body, iolimit.RequestBodyMaxBytes())
	if err != nil {
		return nil, err
	}
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.ContentLength = int64(len(body))
	return body, nil
}

// getStreamWriter returns the appropriate stream writer for the current request.
func (ra *relayAttempt) getStreamWriter() StreamWriter {
	if ra.streamWriter != nil {
		return ra.streamWriter
	}
	return ra.c.Writer
}

// wsHandshakeHeaders belong to the WebSocket upgrade itself. Forwarding the
// client's values would overwrite what the dialer must generate.
var wsHandshakeHeaders = map[string]bool{
	"connection":               true,
	"upgrade":                  true,
	"sec-websocket-key":        true,
	"sec-websocket-version":    true,
	"sec-websocket-extensions": true,
	"sec-websocket-protocol":   true,
	"sec-websocket-accept":     true,
}

// applyParamOverrideToWire applies the same override chain to an AxonHub
// transport request, whose body lives in bytes rather than an io.Reader.
func (ra *relayAttempt) applyParamOverrideToWire(wire *httpclient.Request) error {
	if wire == nil || len(wire.Body) == 0 {
		return nil
	}
	overrides := op.UpstreamParamOverrideChain(ra.internalRequest.Model)
	if ra.channel.ParamOverride != nil {
		overrides = append(overrides, []byte(*ra.channel.ParamOverride))
	}
	if len(overrides) == 0 {
		return nil
	}
	req, err := axon.HTTPRequest(ra.requestContext(), wire)
	if err != nil {
		return err
	}
	if err := helper.ApplyParamOverrides(req, overrides...); err != nil {
		return err
	}
	body, err := readOutboundRequestBody(req)
	if err != nil {
		return err
	}
	wire.Body = body
	return nil
}

// wsProxyConfig maps the channel's proxy mode onto AxonHub's proxy config so the
// pooled WebSocket dialer honours the same egress path as HTTP requests.
func wsProxyConfig(ctx context.Context, channel *dbmodel.Channel) (*httpclient.ProxyConfig, error) {
	var proxyURL string
	var err error
	switch channel.ProxyMode {
	case dbmodel.ProxyUsageModeSystem:
		if channel.Lines == nil {
			return &httpclient.ProxyConfig{Type: httpclient.ProxyTypeEnvironment}, nil
		}
		proxyURL, err = op.SettingGetString(dbmodel.SettingKeyProxyURL)
	case dbmodel.ProxyUsageModePool:
		if channel.ProxyConfigID != nil {
			proxyURL, err = op.ProxyURLForConfig(*channel.ProxyConfigID, ctx)
		}
	case dbmodel.ProxyUsageModeCustom:
		proxyURL = channel.ProxyURL
	default:
		return &httpclient.ProxyConfig{Type: httpclient.ProxyTypeDisabled}, nil
	}
	proxyURL = strings.TrimSpace(proxyURL)
	if err != nil || proxyURL == "" {
		if channel.Lines != nil {
			return nil, errors.New("channel proxy unavailable")
		}
		return &httpclient.ProxyConfig{Type: httpclient.ProxyTypeDisabled}, nil
	}
	if rest, ok := strings.CutPrefix(proxyURL, "socks://"); ok {
		proxyURL = "socks5://" + rest
	}
	return &httpclient.ProxyConfig{Type: httpclient.ProxyTypeURL, URL: proxyURL}, nil
}

// copyHeaders 复制请求头，过滤 hop-by-hop 头
func (ra *relayAttempt) copyHeaders(outboundRequest *http.Request) {
	if ra.c != nil {
		for key, values := range ra.c.Request.Header {
			lowerKey := strings.ToLower(key)
			if hopByHopHeaders[lowerKey] || wsHandshakeHeaders[lowerKey] || lowerKey == "content-type" {
				continue
			}
			// anthropic-beta 需要与出站默认值合并去重，避免覆盖掉
			// 透传路径预置的 prompt-caching / extended-cache-ttl 基线。
			if lowerKey == "anthropic-beta" {
				existing := outboundRequest.Header.Get(key)
				for _, value := range values {
					existing = mergeBetaHeader(existing, value)
				}
				if existing != "" {
					outboundRequest.Header.Set(key, existing)
				}
				continue
			}
			for _, value := range values {
				outboundRequest.Header.Set(key, value)
			}
		}
	}
	if outboundRequest.Header.Get("User-Agent") == "" {
		outboundRequest.Header.Set("User-Agent", "")
	}
	// 优先级：全局 < 模型规则 < 渠道覆盖，渠道级仍然最后写入。
	// 模型规则按解析后的上游模型名匹配（与参数覆盖口径一致）。
	setUpstreamHeaders(outboundRequest, op.UpstreamGlobalHeaders())
	setUpstreamHeaders(outboundRequest, op.UpstreamModelHeadersFor(ra.internalRequest.Model))
	if len(ra.channel.CustomHeader) > 0 {
		for _, header := range ra.channel.CustomHeader {
			if strings.EqualFold(header.HeaderKey, "Content-Type") {
				continue
			}
			outboundRequest.Header.Set(header.HeaderKey, header.HeaderValue)
		}
	}
}

// setUpstreamHeaders 写入一组自定义请求头，跳过空的 header 名。
func setUpstreamHeaders(outboundRequest *http.Request, headers []dbmodel.CustomHeader) {
	for _, header := range headers {
		if strings.TrimSpace(header.HeaderKey) == "" {
			continue
		}
		outboundRequest.Header.Set(header.HeaderKey, header.HeaderValue)
	}
}

// mergeBetaHeader 合并两个逗号分隔的 anthropic-beta 字段值，去重并保留先后顺序。
func mergeBetaHeader(existing, incoming string) string {
	seen := make(map[string]struct{}, 8)
	merged := make([]string, 0, 8)
	for _, source := range []string{existing, incoming} {
		for _, entry := range strings.Split(source, ",") {
			normalized := strings.TrimSpace(entry)
			if normalized == "" {
				continue
			}
			if _, ok := seen[normalized]; ok {
				continue
			}
			seen[normalized] = struct{}{}
			merged = append(merged, normalized)
		}
	}
	return strings.Join(merged, ",")
}

func channelTypeIncompatibilityReason(request *model.InternalLLMRequest, channelType outbound.OutboundType) string {
	if request == nil {
		return ""
	}
	if request.IsEmbeddingRequest() && !outbound.IsEmbeddingChannelType(channelType) {
		return "channel type not compatible with embedding request"
	}
	if request.IsRerankRequest() && !outbound.IsRerankChannelType(channelType) {
		return "channel type not compatible with rerank request"
	}
	if request.IsSystemOneRequest() && !outbound.IsSystemOneChannelType(channelType) {
		return "channel type not compatible with system one request"
	}
	if request.IsDecisionsRequest() && !outbound.IsDecisionsChannelType(channelType) {
		return "channel type not compatible with decisions request"
	}
	if request.IsChatRequest() && !outbound.IsChatChannelType(channelType) {
		return "channel type not compatible with chat request"
	}
	return ""
}

// collectResponse 收集响应信息
func (ra *relayAttempt) collectResponse() {
	if ra == nil || ra.inAdapter == nil || ra.metrics == nil {
		return
	}
	if !ra.responseCollected.CompareAndSwap(false, true) {
		return
	}
	internalResponse, err := ra.inAdapter.GetInternalResponse(ra.requestContext())
	if err != nil {
		log.Debugf("collectResponse: failed to get internal response: %v", err)
		return
	}
	if internalResponse == nil {
		log.Debugf("collectResponse: internal response is nil (stream may not be complete)")
		return
	}

	actualModel := strings.TrimSpace(internalResponse.Model)
	if actualModel == "" && ra.internalRequest != nil {
		actualModel = strings.TrimSpace(ra.internalRequest.Model)
	}
	ra.metrics.SetInternalResponse(internalResponse, actualModel)
}

// CloseUpstreamWS drains every pooled upstream WebSocket. It runs during
// shutdown so idle sessions close cleanly.
func CloseUpstreamWS() {
	axon.CloseAllWebSocketTransports()
}
