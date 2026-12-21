package model

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/bestruirui/octopus/internal/failover"
	"github.com/bestruirui/octopus/internal/transformer/outbound"
)

// roundRobinKeyIndexes 记录每个渠道 key 轮询的当前游标，key 为渠道 ID。
var roundRobinKeyIndexes sync.Map // int -> *uint64

type AutoGroupType int

const (
	AutoGroupTypeInherit AutoGroupType = -1 //跟随全局默认模式
	AutoGroupTypeNone    AutoGroupType = 0  //不自动分组
	AutoGroupTypeFuzzy   AutoGroupType = 1  //模糊匹配
	AutoGroupTypeExact   AutoGroupType = 2  //准确匹配
	AutoGroupTypeRegex   AutoGroupType = 3  //正则匹配
)

// Valid 判断是否为具体的匹配模式。全局默认模式与站点投影渠道设置只接受具体模式，
// 「跟随全局」不是一个能落到全局设置上的取值。
func (t AutoGroupType) Valid() bool {
	switch t {
	case AutoGroupTypeNone, AutoGroupTypeFuzzy, AutoGroupTypeExact, AutoGroupTypeRegex:
		return true
	default:
		return false
	}
}

// ValidForChannel 渠道自身除了具体模式外，还可以存「跟随全局」。
func (t AutoGroupType) ValidForChannel() bool {
	return t == AutoGroupTypeInherit || t.Valid()
}

func ParseAutoGroupSettingValue(value string) (AutoGroupType, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "false":
		return AutoGroupTypeNone, true
	case "true":
		return AutoGroupTypeFuzzy, true
	}
	parsed, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		return AutoGroupTypeNone, false
	}
	mode := AutoGroupType(parsed)
	return mode, mode.Valid()
}

type ChannelWSMode string

const (
	ChannelWSModeInherit     ChannelWSMode = "inherit"
	ChannelWSModeOff         ChannelWSMode = "off"
	ChannelWSModePassthrough ChannelWSMode = "passthrough"
	ChannelWSModeTransform   ChannelWSMode = "transform"
)

func (m ChannelWSMode) Normalize() ChannelWSMode {
	switch m {
	case ChannelWSModeOff, ChannelWSModePassthrough, ChannelWSModeTransform:
		return m
	default:
		return ChannelWSModeInherit
	}
}

type ChannelRedactMode string

const (
	ChannelRedactModeInherit ChannelRedactMode = "inherit"
	ChannelRedactModeOn      ChannelRedactMode = "on"
	ChannelRedactModeOff     ChannelRedactMode = "off"
)

func (m ChannelRedactMode) Normalize() ChannelRedactMode {
	switch strings.ToLower(strings.TrimSpace(string(m))) {
	case string(ChannelRedactModeOn):
		return ChannelRedactModeOn
	case string(ChannelRedactModeOff):
		return ChannelRedactModeOff
	default:
		return ChannelRedactModeInherit
	}
}

func (m ChannelRedactMode) Valid() bool {
	switch strings.ToLower(strings.TrimSpace(string(m))) {
	case "", string(ChannelRedactModeInherit), string(ChannelRedactModeOn), string(ChannelRedactModeOff):
		return true
	default:
		return false
	}
}

// ChannelModelTypes 为渠道内的单个模型指定出站类型（模型名 -> 类型），
// 优先级高于渠道级 Type；未出现在表里的模型沿用渠道级 Type。
type ChannelModelTypes map[string]outbound.OutboundType

// Normalize 去掉空模型名并校验类型；清理后为空时返回 nil，落库为 NULL。
func (m ChannelModelTypes) Normalize() (ChannelModelTypes, error) {
	normalized := make(ChannelModelTypes, len(m))
	for name, channelType := range m {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if !outbound.IsValidChannelType(channelType) {
			return nil, fmt.Errorf("invalid channel type %d for model %q", channelType, name)
		}
		normalized[name] = channelType
	}
	if len(normalized) == 0 {
		return nil, nil
	}
	return normalized, nil
}

type Channel struct {
	ID                int                   `json:"id" gorm:"primaryKey"`
	Name              string                `json:"name" gorm:"unique;not null"`
	Type              outbound.OutboundType `json:"type"`
	Enabled           bool                  `json:"enabled" gorm:"default:true"`
	BaseUrls          []BaseUrl             `json:"base_urls" gorm:"serializer:json"`
	URLFailover       bool                  `json:"url_failover" gorm:"not null;default:false"`
	AllowPrivateTest  bool                  `json:"allow_private_test" gorm:"not null;default:false"`
	ActiveURLIndex    int                   `json:"active_url_index" gorm:"-"`
	Lines             *failover.State       `json:"-" gorm:"-"`
	Keys              []ChannelKey          `json:"keys" gorm:"foreignKey:ChannelID"`
	Model             string                `json:"model"`
	CustomModel       string                `json:"custom_model"`
	ModelTypes        ChannelModelTypes     `json:"model_types" gorm:"serializer:json"`
	ProxyMode         ProxyUsageMode        `json:"proxy_mode" gorm:"type:varchar(16);not null;default:'direct'"`
	ProxyConfigID     *int                  `json:"proxy_config_id"`
	ProxyURL          string                `json:"proxy_url" gorm:"column:proxy_url;type:varchar(1024);not null;default:''"`
	Proxy             bool                  `json:"-" gorm:"default:false"`
	AutoSync          bool                  `json:"auto_sync" gorm:"default:false"`
	SkipHealthProbe   bool                  `json:"skip_health_probe" gorm:"default:false"`
	AutoGroup         AutoGroupType         `json:"auto_group" gorm:"default:0"`
	CustomHeader      []CustomHeader        `json:"custom_header" gorm:"serializer:json"`
	WSMode            ChannelWSMode         `json:"ws_mode" gorm:"type:varchar(16);not null;default:'inherit'"`
	RedactMode        ChannelRedactMode     `json:"redact_mode" gorm:"type:varchar(16);not null;default:'inherit'"`
	RequestZstd       bool                  `json:"request_zstd" gorm:"not null;default:false"`
	UpstreamKeepAlive bool                  `json:"upstream_keep_alive" gorm:"not null;default:false"`
	ParamOverride     *string               `json:"param_override"`
	// EndpointPath 覆盖出站协议默认的请求路径，例如把 System One 的默认
	// /systemone 改成上游实际暴露的 /decisions。留空时沿用协议默认路径。
	EndpointPath  string                `json:"endpoint_path" gorm:"type:varchar(512);not null;default:''"`
	ModelListPath string                `json:"model_list_path" gorm:"type:varchar(2048);not null;default:''"`
	ChannelProxy  *string               `json:"-" gorm:"column:channel_proxy"`
	Stats         *StatsChannel         `json:"stats,omitempty" gorm:"-"`
	MatchRegex    *string               `json:"match_regex"`
	RoundRobin    bool                  `json:"round_robin" gorm:"default:false"`
	Managed       bool                  `json:"managed" gorm:"-"`
	ManagedSource *ManagedChannelSource `json:"managed_source,omitempty" gorm:"-"`
}

func (c *Channel) UnmarshalJSON(data []byte) error {
	type alias Channel
	aux := struct {
		*alias
		Proxy        *bool   `json:"proxy"`
		ChannelProxy *string `json:"channel_proxy"`
	}{alias: (*alias)(c)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	if aux.Proxy != nil {
		c.Proxy = *aux.Proxy
	}
	if aux.ChannelProxy != nil {
		c.ChannelProxy = aux.ChannelProxy
	}
	return nil
}

type ManagedChannelSource struct {
	SiteID          int    `json:"site_id"`
	SiteAccountID   int    `json:"site_account_id"`
	SiteUserGroupID *int   `json:"site_user_group_id,omitempty"`
	GroupKey        string `json:"group_key"`
}

type BaseUrl struct {
	URL   string `json:"url"`
	Delay int    `json:"delay"`
}

type CustomHeader struct {
	HeaderKey   string `json:"header_key"`
	HeaderValue string `json:"header_value"`
}

type ChannelKey struct {
	ID               int    `json:"id" gorm:"primaryKey"`
	ChannelID        int    `json:"channel_id"`
	Enabled          bool   `json:"enabled" gorm:"default:true"`
	ChannelKey       string `json:"channel_key"`
	StatusCode       int    `json:"status_code"`
	LastUseTimeStamp int64  `json:"last_use_time_stamp"`
	Remark           string `json:"remark"`
}

type ChannelKeySelectOptions struct {
	ExcludeKeyIDs  map[int]struct{}
	PreferredKeyID int
}

// ChannelUpdateRequest 渠道更新请求 - 仅包含变更的数据
type ChannelUpdateRequest struct {
	ID                int                    `json:"id" binding:"required"`
	Name              *string                `json:"name,omitempty"`
	Type              *outbound.OutboundType `json:"type,omitempty"`
	Enabled           *bool                  `json:"enabled,omitempty"`
	BaseUrls          *[]BaseUrl             `json:"base_urls,omitempty"`
	URLFailover       *bool                  `json:"url_failover,omitempty"`
	AllowPrivateTest  *bool                  `json:"allow_private_test,omitempty"`
	Model             *string                `json:"model,omitempty"`
	CustomModel       *string                `json:"custom_model,omitempty"`
	ModelTypes        *ChannelModelTypes     `json:"model_types,omitempty"`
	ProxyMode         *ProxyUsageMode        `json:"proxy_mode,omitempty"`
	ProxyConfigID     *int                   `json:"proxy_config_id,omitempty"`
	ProxyURL          *string                `json:"proxy_url,omitempty"`
	Proxy             *bool                  `json:"-"`
	AutoSync          *bool                  `json:"auto_sync,omitempty"`
	SkipHealthProbe   *bool                  `json:"skip_health_probe,omitempty"`
	AutoGroup         *AutoGroupType         `json:"auto_group,omitempty"`
	CustomHeader      *[]CustomHeader        `json:"custom_header,omitempty"`
	WSMode            *ChannelWSMode         `json:"ws_mode,omitempty"`
	RedactMode        *ChannelRedactMode     `json:"redact_mode,omitempty"`
	RequestZstd       *bool                  `json:"request_zstd,omitempty"`
	UpstreamKeepAlive *bool                  `json:"upstream_keep_alive,omitempty"`
	ChannelProxy      *string                `json:"-"`
	ParamOverride     *string                `json:"param_override,omitempty"`
	EndpointPath      *string                `json:"endpoint_path,omitempty"`
	ModelListPath     *string                `json:"model_list_path,omitempty"`
	MatchRegex        *string                `json:"match_regex,omitempty"`
	RoundRobin        *bool                  `json:"round_robin,omitempty"`

	KeysToAdd    []ChannelKeyAddRequest    `json:"keys_to_add,omitempty"`
	KeysToUpdate []ChannelKeyUpdateRequest `json:"keys_to_update,omitempty"`
	KeysToDelete []int                     `json:"keys_to_delete,omitempty"`

	BypassManagedCheck bool `json:"-"` // 内部使用：允许投影逻辑更新 managed channel
}

type ChannelKeyAddRequest struct {
	Enabled    bool   `json:"enabled"`
	ChannelKey string `json:"channel_key" binding:"required"`
	Remark     string `json:"remark"`
}

type ChannelKeyUpdateRequest struct {
	ID         int     `json:"id" binding:"required"`
	Enabled    *bool   `json:"enabled,omitempty"`
	ChannelKey *string `json:"channel_key,omitempty"`
	Remark     *string `json:"remark,omitempty"`
}

// ChannelFetchModelRequest is used by /channel/fetch-model (not persisted).
type ChannelFetchModelRequest struct {
	Type          outbound.OutboundType `json:"type" binding:"required"`
	BaseURL       string                `json:"base_url" binding:"required"`
	Key           string                `json:"key" binding:"required"`
	ProxyMode     ProxyUsageMode        `json:"proxy_mode"`
	ProxyConfigID *int                  `json:"proxy_config_id"`
}

// TypeForModel 返回指定模型实际使用的出站类型：模型单独设置的类型优先于渠道类型。
func (c *Channel) TypeForModel(modelName string) outbound.OutboundType {
	if channelType, ok := c.ModelTypes[modelName]; ok {
		return channelType
	}
	return c.Type
}

// NormalizeEndpointPath 校验并规范化渠道自定义出站路径。
// 空串表示沿用协议默认路径；非空时必须是以 "/" 开头的站内绝对路径，
// 避免拼出指向其他主机或带查询串的 URL。
func NormalizeEndpointPath(value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", nil
	}
	if !strings.HasPrefix(trimmed, "/") {
		return "", fmt.Errorf("endpoint path must start with /")
	}
	if strings.HasPrefix(trimmed, "//") {
		return "", fmt.Errorf("endpoint path must not start with //")
	}
	if strings.ContainsAny(trimmed, "?#") {
		return "", fmt.Errorf("endpoint path must not contain query or fragment")
	}
	if strings.Contains(trimmed, "://") {
		return "", fmt.Errorf("endpoint path must not contain a scheme")
	}
	return trimmed, nil
}

func NormalizeModelListPath(value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", nil
	}
	if len(trimmed) > 2048 {
		return "", fmt.Errorf("model list path exceeds 2048 bytes")
	}
	if !strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "//") || strings.ContainsAny(trimmed, "#\\ ") {
		return "", fmt.Errorf("model list path must start with a single / and contain no host, fragment, backslash or spaces")
	}
	parsed, err := url.ParseRequestURI(trimmed)
	if err != nil || strings.HasPrefix(parsed.Path, "//") || strings.Contains(parsed.Path, `\`) {
		return "", fmt.Errorf("invalid model list path")
	}
	if _, err := url.ParseQuery(parsed.RawQuery); err != nil {
		return "", fmt.Errorf("invalid model list query parameters")
	}
	return trimmed, nil
}

func (c *Channel) GetBaseUrl() string {
	if c != nil {
		for i := c.Lines.Current().Index; i < len(c.BaseUrls); i++ {
			if base := strings.TrimSpace(c.BaseUrls[i].URL); base != "" {
				return base
			}
		}
	}
	return ""
}

func (c *Channel) ValidateFailover() error {
	if !c.URLFailover {
		return nil
	}
	if len(c.BaseUrls) < 2 {
		return fmt.Errorf("automatic failover requires a primary and at least one backup URL")
	}
	seen := make(map[string]bool)
	for _, item := range c.BaseUrls {
		u, err := url.Parse(strings.TrimSuffix(strings.TrimSpace(item.URL), "##"))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
			return fmt.Errorf("invalid failover URL")
		}
		u.Host = strings.ToLower(u.Host)
		if port := u.Port(); port != "" {
			n, err := strconv.ParseUint(port, 10, 16)
			if err != nil || n == 0 {
				return fmt.Errorf("invalid failover port")
			}
			if u.Scheme == "http" && n == 80 || u.Scheme == "https" && n == 443 {
				u.Host = strings.TrimSuffix(u.Host, ":"+port)
			}
		}
		key := strings.TrimRight(u.String(), "/")
		if seen[key] {
			return fmt.Errorf("duplicate failover URL")
		}
		seen[key] = true
	}
	enabled := 0
	for _, key := range c.Keys {
		if key.Enabled {
			if strings.TrimSpace(key.ChannelKey) == "" {
				return fmt.Errorf("empty failover API key")
			}
			enabled++
		}
	}
	if enabled != 1 {
		return fmt.Errorf("automatic failover requires one enabled API key")
	}
	return nil
}

func (c *Channel) GetChannelKey(opts ...ChannelKeySelectOptions) ChannelKey {
	if c == nil || len(c.Keys) == 0 {
		return ChannelKey{}
	}

	var selectOpts ChannelKeySelectOptions
	if len(opts) > 0 {
		selectOpts = opts[0]
	}

	if selectOpts.PreferredKeyID > 0 {
		for _, k := range c.Keys {
			if k.ID != selectOpts.PreferredKeyID || !k.Enabled || k.ChannelKey == "" {
				continue
			}
			if _, excluded := selectOpts.ExcludeKeyIDs[k.ID]; excluded {
				break
			}
			return k
		}
	}

	// 收集合格 key（启用、非空、未被排除）
	best := ChannelKey{}
	var oldestUse int64
	bestSet := false
	var validKeys []ChannelKey

	for _, k := range c.Keys {
		if !k.Enabled || k.ChannelKey == "" {
			continue
		}
		if _, excluded := selectOpts.ExcludeKeyIDs[k.ID]; excluded {
			continue
		}
		validKeys = append(validKeys, k)
		if !bestSet || k.LastUseTimeStamp < oldestUse {
			best = k
			oldestUse = k.LastUseTimeStamp
			bestSet = true
		}
	}

	if !bestSet {
		return ChannelKey{}
	}

	// 渠道开启轮询时，在合格 key 之间轮流选择
	if c.RoundRobin {
		counter, _ := roundRobinKeyIndexes.LoadOrStore(c.ID, new(uint64))
		idx := atomic.AddUint64(counter.(*uint64), 1) - 1
		return validKeys[idx%uint64(len(validKeys))]
	}

	return best
}
