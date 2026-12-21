package model

// AttemptStatus 尝试状态
type AttemptStatus string

const (
	AttemptSuccess      AttemptStatus = "success"       // 转发成功
	AttemptFailed       AttemptStatus = "failed"        // 转发失败
	AttemptCanceled     AttemptStatus = "canceled"      // 客户端主动取消
	AttemptCircuitBreak AttemptStatus = "circuit_break" // 熔断跳过
	AttemptSkipped      AttemptStatus = "skipped"       // 其他原因跳过（禁用、无Key、类型不兼容等）
)

// ChannelAttempt 记录单次渠道尝试的决策和结果
type ChannelAttempt struct {
	ChannelID    int           `json:"channel_id"`
	ChannelKeyID int           `json:"channel_key_id,omitempty"`
	ChannelName  string        `json:"channel_name"`
	Protocol     string        `json:"protocol,omitempty"` // 出站协议（Chat/Response/Anthropic 等）
	ModelName    string        `json:"model_name"`
	AttemptNum   int           `json:"attempt_num"`
	Status       AttemptStatus `json:"status"`
	Duration     int           `json:"duration"`
	Sticky       bool          `json:"sticky,omitempty"`
	Msg          string        `json:"msg,omitempty"`
	HTTP         *UpstreamHTTP `json:"http,omitempty"`
}

// UpstreamHTTP is an immutable snapshot of an attempt's final HTTP exchange.
// Absent phases are distinct from sub-millisecond phases. No addresses,
// request headers, URLs or payloads are retained here.
type UpstreamHTTP struct {
	Protocol          string `json:"protocol,omitempty"`
	LineIndex         *int   `json:"line_index,omitempty"` // Failover snapshot: 0 = primary, 1+ = backup. No URL or credentials.
	Reused            *bool  `json:"reused,omitempty"`
	IdleMs            int64  `json:"idle_ms,omitempty"`
	TLSResumed        bool   `json:"tls_resumed,omitempty"`
	AcquireMs         *int64 `json:"acquire_ms,omitempty"` // Includes DNS, dialing and TLS.
	DNSMs             *int64 `json:"dns_ms,omitempty"`
	TCPMs             *int64 `json:"tcp_ms,omitempty"`
	TLSMs             *int64 `json:"tls_ms,omitempty"`
	WriteMs           *int64 `json:"write_ms,omitempty"`          // GotConn to WroteRequest, local only.
	RelayToWriteMs    *int64 `json:"relay_to_write_ms,omitempty"` // Relay log start to WroteRequest, including earlier attempts.
	WaitMs            *int64 `json:"wait_ms,omitempty"`           // WroteRequest to GotFirstResponseByte.
	FirstFlushMs      *int64 `json:"first_flush_ms,omitempty"`    // Cumulative from attempt start.
	RequestBytes      int64  `json:"request_bytes,omitempty"`
	ZstdOriginalBytes int64  `json:"zstd_original_bytes,omitempty"`
}

// RelayLogNetworkSummary aggregates HTTP timings for streaming chat logs.
type RelayLogNetworkSummary struct {
	Score        int `json:"score"`         // 5 = good, 3 = degraded, 1 = poor
	HTTPAttempts int `json:"http_attempts"` // Attempts with HTTP trace data
}

// RelayLogWSMode 表示本次上游 WebSocket 的会话/恢复模式。
type RelayLogWSMode string

const (
	RelayLogWSModeFresh        RelayLogWSMode = "fresh"        // 新建 WS 会话
	RelayLogWSModeContinuation RelayLogWSMode = "continuation" // 直接续传上游会话
	RelayLogWSModeReplay       RelayLogWSMode = "replay"       // 续传失败后回放上下文
)

// RelayLogWSExecMode 表示本次上游 WebSocket 的事件处理方式。
type RelayLogWSExecMode string

const (
	RelayLogWSExecModePassthrough RelayLogWSExecMode = "passthrough" // 原生 WS 事件直通
	RelayLogWSExecModeTransform   RelayLogWSExecMode = "transform"   // 经内部 transformer 管线转换
)

// RelayLogWSRecovery 表示本次会话在执行过程中触发的恢复动作。
type RelayLogWSRecovery string

const (
	RelayLogWSRecoveryReconnect RelayLogWSRecovery = "reconnect" // 续传链路失效后，原链路强制重连成功
	RelayLogWSRecoveryReplay    RelayLogWSRecovery = "replay"    // 续传失败后回放上下文成功
	RelayLogWSRecoveryDowngrade RelayLogWSRecovery = "downgrade" // WebSocket 不可用后降级到 HTTP
)

// RelayLogRedactionHit 仅记录脱敏类别、动作、长度和次数。
type RelayLogRedactionHit struct {
	Kind   string `json:"kind"`
	Action string `json:"action"` // mask / warn / block
	Len    int    `json:"len"`
	Count  int    `json:"count"`
}

// RelayLogRedaction 记录单次请求的脱敏统计与命中摘要（仅驻留进程内存）。
type RelayLogRedaction struct {
	MaskedCount     int                    `json:"masked_count,omitempty"`
	WarnedCount     int                    `json:"warned_count,omitempty"`
	Blocked         bool                   `json:"blocked,omitempty"`
	RestoredCount   int                    `json:"restored_count,omitempty"`
	UnresolvedCount int                    `json:"unresolved_count,omitempty"`
	Hits            []RelayLogRedactionHit `json:"hits,omitempty"`
}

// RelayLogVideo 只公开异步任务的显示信息，不包含任务 ID、提示词或媒体地址。
type RelayLogVideo struct {
	Status       string `json:"status"`
	Progress     int    `json:"progress,omitempty"`
	SubmissionMs int    `json:"submission_ms"`
	Estimated    bool   `json:"estimated,omitempty"` // 上游缺少有效起止时间，按本地观测计时
}

type RelayLog struct {
	ID                   int64                   `json:"id" gorm:"primaryKey;autoIncrement:false"` // Snowflake ID
	Time                 int64                   `json:"time"`                                     // 时间戳（秒）
	StartTimeMs          int64                   `json:"start_time_ms,omitempty" gorm:"-"`         // 请求起始时间（毫秒），仅用于进行中实时计时
	ElapsedMs            int64                   `json:"elapsed_ms" gorm:"-"`                      // 发送进行中快照时的服务端耗时（毫秒）
	RequestModelName     string                  `json:"request_model_name"`                       // 请求模型名称
	RequestAPIKeyName    string                  `json:"request_api_key_name"`                     // 请求使用的 API Key 名称
	RequestClientIcon    string                  `json:"request_client_icon,omitempty" gorm:"-"`   // 按客户端 User-Agent 识别的图标
	ChannelId            int                     `json:"channel" gorm:"index"`                     // 实际使用的渠道ID
	ChannelName          string                  `json:"channel_name"`                             // 渠道名称
	Protocol             string                  `json:"protocol,omitempty" gorm:"-"`              // 出站协议（Chat/Response/Anthropic 等）
	ActualModelName      string                  `json:"actual_model_name"`                        // 实际使用模型名称
	InputTokens          int                     `json:"input_tokens"`                             // 输入Token
	TransportInputTokens *int                    `json:"transport_input_tokens,omitempty"`         // 旧日志兼容字段，新请求不再估算
	BillInputTokens      *int                    `json:"bill_input_tokens,omitempty"`              // 按常规输入价格计费的 Token
	CacheReadTokens      *int                    `json:"cache_read_tokens,omitempty"`              // 从缓存读取的 Token
	CacheWriteTokens     *int                    `json:"cache_write_tokens,omitempty"`             // 写入缓存的 Token
	OutputTokens         int                     `json:"output_tokens"`                            // 输出 Token
	FirstResponseTime    int                     `json:"first_response_time"`                      // 旧日志兼容字段，新请求不再采集首响
	Ftut                 int                     `json:"ftut"`                                     // 首个有效输出时间(毫秒)
	UseTime              int                     `json:"use_time"`                                 // 总用时(毫秒)
	RequestContent       string                  `json:"request_content"`                          // 请求内容
	RequestPreview       string                  `json:"request_preview,omitempty" gorm:"-"`       // 最后一条用户消息的有界文本预览
	RequestPreviewGap    int                     `json:"request_preview_gap,omitempty" gorm:"-"`   // 省略标记的 UTF-8 字节偏移，0 表示完整
	ResponseContent      string                  `json:"response_content"`                         // 响应内容
	Error                string                  `json:"error"`                                    // 错误信息
	StatusCode           int                     `json:"status_code,omitempty" gorm:"-"`           // 终态诊断状态码，客户端取消为 499
	Success              bool                    `json:"success" gorm:"not null;default:false"`    // 是否成功，便于状态筛选索引
	Processing           bool                    `json:"processing" gorm:"-"`                      // 是否仍在等待上游响应（仅实时日志）
	Video                *RelayLogVideo          `json:"video,omitempty" gorm:"-"`                 // 异步视频生成状态
	Attempts             []ChannelAttempt        `json:"attempts" gorm:"serializer:json"`          // 所有尝试记录
	TotalAttempts        int                     `json:"total_attempts"`                           // 总尝试次数
	Network              *RelayLogNetworkSummary `json:"network,omitempty" gorm:"-"`               // 日志列表中的网络质量摘要
	UsedWS               bool                    `json:"used_ws" gorm:"default:false"`             // 是否使用了上游WebSocket
	WSMode               *RelayLogWSMode         `json:"ws_mode,omitempty"`                        // 上游 WebSocket 会话模式
	WSExecMode           *RelayLogWSExecMode     `json:"ws_exec_mode,omitempty"`                   // 上游 WebSocket 事件处理方式
	WSRecovery           *RelayLogWSRecovery     `json:"ws_recovery,omitempty"`                    // 本次请求触发的恢复动作
	Redaction            *RelayLogRedaction      `json:"redaction,omitempty" gorm:"-"`             // 隐私脱敏摘要（仅内存）
}
