package op

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/bestruirui/octopus/internal/db"
	"github.com/bestruirui/octopus/internal/failover"
	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/utils/cache"
	"github.com/bestruirui/octopus/internal/utils/log"
	"github.com/bestruirui/octopus/internal/utils/xstrings"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrInvalidChannelLines = errors.New("invalid channel failover settings")

var channelCache = cache.New[int, model.Channel](16)
var channelKeyCache = cache.New[int, model.ChannelKey](16)
var channelKeyCacheNeedUpdate = make(map[int]struct{})
var channelKeyCacheNeedUpdateLock sync.Mutex

func ChannelList(ctx context.Context) ([]model.Channel, error) {
	channels := make([]model.Channel, 0, channelCache.Len())
	for _, channel := range channelCache.GetAll() {
		normalizeChannelProxyFields(&channel)
		channel.ActiveURLIndex = channel.Lines.Current().Index
		channels = append(channels, channel)
	}
	return channels, nil
}

// Keep the current line on unrelated edits and cache refreshes. The pointer is
// shared by all per-request channel snapshots; it is never saved or imported.
func initChannelLines(ch *model.Channel, old model.Channel) {
	ch.ActiveURLIndex, ch.Lines = 0, nil
	if !ch.Enabled || !ch.URLFailover || ch.ValidateFailover() != nil {
		return
	}
	if old.Lines != nil && slices.Equal(old.BaseUrls, ch.BaseUrls) && old.ProxyMode == ch.ProxyMode && old.ProxyURL == ch.ProxyURL &&
		(old.ProxyConfigID == nil && ch.ProxyConfigID == nil || old.ProxyConfigID != nil && ch.ProxyConfigID != nil && *old.ProxyConfigID == *ch.ProxyConfigID) {
		ch.Lines = old.Lines
		return
	}
	ch.Lines = failover.New(len(ch.BaseUrls))
}

func normalizeChannelProxyFields(channel *model.Channel) {
	if channel == nil {
		return
	}
	channel.RedactMode = channel.RedactMode.Normalize()
	if channel.ProxyMode == "" {
		channel.ProxyMode = model.ProxyUsageModeDirect
	}
	if channel.ProxyMode != model.ProxyUsageModePool {
		channel.ProxyConfigID = nil
	}
	if channel.ProxyMode != model.ProxyUsageModeCustom {
		channel.ProxyURL = ""
	}
	channel.Proxy = channel.ProxyMode != model.ProxyUsageModeDirect
	channel.ChannelProxy = nil
}

func ChannelCreate(channel *model.Channel, ctx context.Context) error {
	if channel == nil {
		return fmt.Errorf("channel is nil")
	}
	if err := channel.ValidateFailover(); err != nil {
		return err
	}
	endpointPath, err := model.NormalizeEndpointPath(channel.EndpointPath)
	if err != nil {
		return err
	}
	channel.EndpointPath = endpointPath
	modelListPath, err := model.NormalizeModelListPath(channel.ModelListPath)
	if err != nil {
		return err
	}
	channel.ModelListPath = modelListPath
	channel.RedactMode = channel.RedactMode.Normalize()
	if channel.ProxyMode == "" {
		channel.ProxyMode = model.ProxyUsageModeDirect
	}
	if err := channel.ProxyMode.Validate(false); err != nil {
		return err
	}
	if channel.ProxyMode == model.ProxyUsageModePool {
		if channel.ProxyConfigID == nil || *channel.ProxyConfigID <= 0 {
			return fmt.Errorf("proxy config id is required when proxy mode is pool")
		}
		if _, err := ProxyURLForConfig(*channel.ProxyConfigID, ctx); err != nil {
			return err
		}
	} else {
		channel.ProxyConfigID = nil
	}
	proxyURL, err := model.NormalizeCustomProxyURL(channel.ProxyMode, channel.ProxyURL)
	if err != nil {
		return err
	}
	channel.ProxyURL = proxyURL
	// Channel.Enabled 和 ChannelKey.Enabled 都带 `default:true`，GORM 会把 false
	// 顶替成 true 落库并改掉内存里的值，所以得在 Create 之前记下真实意图，之后再补
	// 写一次。整个过程放进事务，避免补写失败留下一个本该停用却是启用的渠道。
	channelDisabled := !channel.Enabled
	disabledKeyIdx := make([]int, 0, len(channel.Keys))
	for i := range channel.Keys {
		if !channel.Keys[i].Enabled {
			disabledKeyIdx = append(disabledKeyIdx, i)
		}
	}
	if err := db.GetDB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(channel).Error; err != nil {
			return err
		}
		if channelDisabled {
			if err := db.ResetFalseBoolColumn(tx, &model.Channel{}, "enabled", []int{channel.ID}); err != nil {
				return err
			}
			channel.Enabled = false
		}
		if len(disabledKeyIdx) == 0 {
			return nil
		}
		keyIDs := make([]int, 0, len(disabledKeyIdx))
		for _, i := range disabledKeyIdx {
			channel.Keys[i].Enabled = false
			keyIDs = append(keyIDs, channel.Keys[i].ID)
		}
		return db.ResetFalseBoolColumn(tx, &model.ChannelKey{}, "enabled", keyIDs)
	}); err != nil {
		return err
	}
	normalizeChannelProxyFields(channel)
	initChannelLines(channel, model.Channel{})
	channelCache.Set(channel.ID, *channel)
	for _, k := range channel.Keys {
		if k.ID != 0 {
			channelKeyCache.Set(k.ID, k)
		}
	}
	return nil
}

// ChannelKeyUpdate 仅更新 ChannelKey 的内存缓存（不落库），并标记为需要在 SaveCache 时写入数据库。
func ChannelKeyUpdate(key model.ChannelKey) error {
	if key.ID == 0 || key.ChannelID == 0 {
		return fmt.Errorf("invalid channel key")
	}
	_, ok := channelCache.UpdateIfPresent(key.ChannelID, func(ch model.Channel) model.Channel {
		for i, current := range ch.Keys {
			// 已删除或已轮换的凭据不能由在途请求的旧快照写回。
			if current.ID != key.ID || current.ChannelKey != key.ChannelKey {
				continue
			}
			if key.LastUseTimeStamp < current.LastUseTimeStamp {
				return ch
			}
			current.StatusCode = key.StatusCode
			current.LastUseTimeStamp = key.LastUseTimeStamp
			keys := append([]model.ChannelKey(nil), ch.Keys...)
			keys[i] = current
			ch.Keys = keys
			channelKeyCache.UpdateIfPresent(key.ID, func(cached model.ChannelKey) model.ChannelKey {
				if cached.ChannelID == current.ChannelID && cached.ChannelKey == current.ChannelKey {
					cached.StatusCode = current.StatusCode
					cached.LastUseTimeStamp = current.LastUseTimeStamp
				}
				return cached
			})
			channelKeyCacheNeedUpdateLock.Lock()
			channelKeyCacheNeedUpdate[key.ID] = struct{}{}
			channelKeyCacheNeedUpdateLock.Unlock()
			break
		}
		return ch
	})
	if !ok {
		return fmt.Errorf("channel not found")
	}
	return nil
}

// ChannelKeySaveDB 将运行时更新过的 ChannelKey 缓存写入数据库。
func ChannelKeySaveDB(ctx context.Context) error {
	channelKeyCacheNeedUpdateLock.Lock()
	keyIDs := make([]int, 0, len(channelKeyCacheNeedUpdate))
	for id := range channelKeyCacheNeedUpdate {
		keyIDs = append(keyIDs, id)
	}
	channelKeyCacheNeedUpdate = make(map[int]struct{})
	channelKeyCacheNeedUpdateLock.Unlock()

	if len(keyIDs) == 0 {
		return nil
	}

	rows := make([]model.ChannelKey, 0, len(keyIDs))
	for _, id := range keyIDs {
		k, ok := channelKeyCache.Get(id)
		if ok {
			rows = append(rows, k)
		}
	}
	if len(rows) == 0 {
		return nil
	}
	// 只更新仍存在且凭据未轮换的记录，不能用 INSERT/ON CONFLICT 复活已删除的 Key。
	if err := db.GetDB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, key := range rows {
			if err := tx.Model(&model.ChannelKey{}).
				Where("id = ? AND channel_id = ? AND channel_key = ? AND last_use_time_stamp <= ?", key.ID, key.ChannelID, key.ChannelKey, key.LastUseTimeStamp).
				Updates(map[string]interface{}{"status_code": key.StatusCode, "last_use_time_stamp": key.LastUseTimeStamp}).Error; err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		channelKeyCacheNeedUpdateLock.Lock()
		for _, id := range keyIDs {
			channelKeyCacheNeedUpdate[id] = struct{}{}
		}
		channelKeyCacheNeedUpdateLock.Unlock()
		return err
	}
	return nil
}

func ChannelUpdate(req *model.ChannelUpdateRequest, ctx context.Context) (*model.Channel, error) {
	return channelUpdate(req, ctx, false)
}

// ChannelUpdateManual preserves legacy keys, but the management API may only
// add a key to a channel with no keys. Site projections use ChannelUpdate.
func ChannelUpdateManual(req *model.ChannelUpdateRequest, ctx context.Context) (*model.Channel, error) {
	return channelUpdate(req, ctx, true)
}

func channelUpdate(req *model.ChannelUpdateRequest, ctx context.Context, manual bool) (*model.Channel, error) {
	existingChannel, ok := channelCache.Get(req.ID)
	if !ok {
		return nil, fmt.Errorf("channel not found")
	}
	normalizeChannelProxyFields(&existingChannel)
	if !req.BypassManagedCheck {
		if _, managed, err := ChannelManagedBinding(req.ID, ctx); err != nil {
			return nil, err
		} else if managed {
			return nil, fmt.Errorf("managed site channel is read-only; please edit it from the site account")
		}
	}

	tx := db.GetDB().WithContext(ctx).Begin()
	if tx.Error != nil {
		return nil, fmt.Errorf("failed to begin transaction: %w", tx.Error)
	}
	defer func() {
		if r := recover(); r != nil {
			tx.Rollback()
			panic(r)
		}
	}()

	if manual && len(req.KeysToAdd) != 0 {
		var current model.Channel
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").Preload("Keys").First(&current, req.ID).Error; err != nil {
			tx.Rollback()
			return nil, err
		}
		if len(current.Keys) > 0 || len(req.KeysToAdd) > 1 {
			tx.Rollback()
			return nil, fmt.Errorf("%w: only one API key is allowed", ErrInvalidChannelLines)
		}
	}

	var selectFields []string
	updates := model.Channel{ID: req.ID}

	if req.Name != nil {
		selectFields = append(selectFields, "name")
		updates.Name = *req.Name
	}
	if req.Type != nil {
		selectFields = append(selectFields, "type")
		updates.Type = *req.Type
	}
	if req.Enabled != nil {
		selectFields = append(selectFields, "enabled")
		updates.Enabled = *req.Enabled
	}
	if req.BaseUrls != nil {
		selectFields = append(selectFields, "base_urls")
		updates.BaseUrls = *req.BaseUrls
	}
	if req.URLFailover != nil {
		selectFields = append(selectFields, "url_failover")
		updates.URLFailover = *req.URLFailover
	}
	if req.AllowPrivateTest != nil {
		selectFields = append(selectFields, "allow_private_test")
		updates.AllowPrivateTest = *req.AllowPrivateTest
	}
	if req.Model != nil {
		selectFields = append(selectFields, "model")
		updates.Model = *req.Model
	}
	if req.CustomModel != nil {
		selectFields = append(selectFields, "custom_model")
		updates.CustomModel = *req.CustomModel
	}
	if req.ModelTypes != nil {
		selectFields = append(selectFields, "model_types")
		updates.ModelTypes = *req.ModelTypes
	}
	effectiveProxyMode := existingChannel.ProxyMode
	effectiveProxyConfigID := existingChannel.ProxyConfigID
	effectiveProxyURL := existingChannel.ProxyURL
	proxyTouched := false
	if req.ProxyMode != nil {
		proxyTouched = true
		effectiveProxyMode = *req.ProxyMode
		selectFields = append(selectFields, "proxy_mode")
		updates.ProxyMode = *req.ProxyMode
	}
	if req.ProxyConfigID != nil || req.ProxyMode != nil {
		proxyTouched = true
		if effectiveProxyMode == model.ProxyUsageModePool {
			if req.ProxyConfigID != nil {
				selectFields = append(selectFields, "proxy_config_id")
				effectiveProxyConfigID = req.ProxyConfigID
				updates.ProxyConfigID = req.ProxyConfigID
			}
		} else {
			selectFields = append(selectFields, "proxy_config_id")
			effectiveProxyConfigID = nil
			updates.ProxyConfigID = nil
		}
	}
	if req.ProxyURL != nil {
		proxyTouched = true
		effectiveProxyURL = *req.ProxyURL
	}
	if proxyTouched {
		if effectiveProxyMode == "" {
			effectiveProxyMode = model.ProxyUsageModeDirect
		}
		if err := effectiveProxyMode.Validate(false); err != nil {
			tx.Rollback()
			return nil, err
		}
		if effectiveProxyMode == model.ProxyUsageModePool {
			if effectiveProxyConfigID == nil || *effectiveProxyConfigID <= 0 {
				tx.Rollback()
				return nil, fmt.Errorf("proxy config id is required when proxy mode is pool")
			}
			if _, err := ProxyURLForConfig(*effectiveProxyConfigID, ctx); err != nil {
				tx.Rollback()
				return nil, err
			}
		}
		// 自定义代理地址跟随模式：切到自定义时必须有合法地址，切走时一并清空。
		proxyURL, err := model.NormalizeCustomProxyURL(effectiveProxyMode, effectiveProxyURL)
		if err != nil {
			tx.Rollback()
			return nil, err
		}
		selectFields = append(selectFields, "proxy_url")
		updates.ProxyURL = proxyURL
	}
	if req.AutoSync != nil {
		selectFields = append(selectFields, "auto_sync")
		updates.AutoSync = *req.AutoSync
	}
	if req.SkipHealthProbe != nil {
		selectFields = append(selectFields, "skip_health_probe")
		updates.SkipHealthProbe = *req.SkipHealthProbe
	}
	if req.AutoGroup != nil {
		selectFields = append(selectFields, "auto_group")
		updates.AutoGroup = *req.AutoGroup
	}
	if req.CustomHeader != nil {
		selectFields = append(selectFields, "custom_header")
		updates.CustomHeader = *req.CustomHeader
	}
	if req.WSMode != nil {
		selectFields = append(selectFields, "ws_mode")
		updates.WSMode = req.WSMode.Normalize()
	}
	if req.RedactMode != nil {
		selectFields = append(selectFields, "redact_mode")
		updates.RedactMode = req.RedactMode.Normalize()
	}
	if req.RequestZstd != nil {
		selectFields = append(selectFields, "request_zstd")
		updates.RequestZstd = *req.RequestZstd
	}
	if req.UpstreamKeepAlive != nil {
		selectFields = append(selectFields, "upstream_keep_alive")
		updates.UpstreamKeepAlive = *req.UpstreamKeepAlive
	}
	if req.ParamOverride != nil {
		selectFields = append(selectFields, "param_override")
		updates.ParamOverride = req.ParamOverride
	}
	if req.EndpointPath != nil {
		endpointPath, err := model.NormalizeEndpointPath(*req.EndpointPath)
		if err != nil {
			tx.Rollback()
			return nil, err
		}
		selectFields = append(selectFields, "endpoint_path")
		updates.EndpointPath = endpointPath
	}
	if req.ModelListPath != nil {
		modelListPath, err := model.NormalizeModelListPath(*req.ModelListPath)
		if err != nil {
			tx.Rollback()
			return nil, err
		}
		selectFields = append(selectFields, "model_list_path")
		updates.ModelListPath = modelListPath
	}
	if req.MatchRegex != nil {
		selectFields = append(selectFields, "match_regex")
		updates.MatchRegex = req.MatchRegex
	}
	if req.RoundRobin != nil {
		selectFields = append(selectFields, "round_robin")
		updates.RoundRobin = *req.RoundRobin
	}

	// 只有当有字段需要更新时才执行 UPDATE
	if len(selectFields) > 0 {
		if err := tx.Model(&model.Channel{}).Where("id = ?", req.ID).Select(selectFields).Updates(&updates).Error; err != nil {
			tx.Rollback()
			return nil, fmt.Errorf("failed to update channel: %w", err)
		}
	}

	// 删除 keys
	if len(req.KeysToDelete) > 0 {
		if err := tx.Where("id IN ? AND channel_id = ?", req.KeysToDelete, req.ID).Delete(&model.ChannelKey{}).Error; err != nil {
			tx.Rollback()
			return nil, fmt.Errorf("failed to delete channel keys: %w", err)
		}
	}

	// 更新 keys（逐条，只更新提供的字段）
	if len(req.KeysToUpdate) > 0 {
		for _, ku := range req.KeysToUpdate {
			updates := map[string]interface{}{}
			if ku.Enabled != nil {
				updates["enabled"] = *ku.Enabled
			}
			if ku.ChannelKey != nil {
				updates["channel_key"] = *ku.ChannelKey
			}
			if ku.Remark != nil {
				updates["remark"] = *ku.Remark
			}
			if len(updates) == 0 {
				continue
			}
			if err := tx.Model(&model.ChannelKey{}).
				Where("id = ? AND channel_id = ?", ku.ID, req.ID).
				Updates(updates).Error; err != nil {
				tx.Rollback()
				return nil, fmt.Errorf("failed to update channel key %d: %w", ku.ID, err)
			}
		}
	}

	// 新增 keys
	if len(req.KeysToAdd) > 0 {
		newKeys := make([]model.ChannelKey, 0, len(req.KeysToAdd))
		// Enabled 带 `default:true`，GORM 会把 false 顶替成 true，所以先记下哪几条
		// 本该是停用的，Create 拿到自增 ID 后再把这一列补写回去。
		disabledIdx := make([]int, 0, len(req.KeysToAdd))
		for _, ka := range req.KeysToAdd {
			if !ka.Enabled {
				disabledIdx = append(disabledIdx, len(newKeys))
			}
			newKeys = append(newKeys, model.ChannelKey{
				ChannelID:  req.ID,
				Enabled:    ka.Enabled,
				ChannelKey: ka.ChannelKey,
				Remark:     ka.Remark,
			})
		}
		if err := tx.Create(&newKeys).Error; err != nil {
			tx.Rollback()
			return nil, fmt.Errorf("failed to create channel keys: %w", err)
		}
		if len(disabledIdx) > 0 {
			disabledIDs := make([]int, 0, len(disabledIdx))
			for _, i := range disabledIdx {
				disabledIDs = append(disabledIDs, newKeys[i].ID)
			}
			if err := db.ResetFalseBoolColumn(tx, &model.ChannelKey{}, "enabled", disabledIDs); err != nil {
				tx.Rollback()
				return nil, fmt.Errorf("failed to persist disabled channel keys: %w", err)
			}
		}
	}

	if req.URLFailover != nil || req.BaseUrls != nil || len(req.KeysToAdd)+len(req.KeysToUpdate)+len(req.KeysToDelete) > 0 {
		// Check the effective address and key set after applying partial edits.
		var saved model.Channel
		if err := tx.Preload("Keys").First(&saved, req.ID).Error; err != nil {
			tx.Rollback()
			return nil, err
		}
		if err := saved.ValidateFailover(); err != nil {
			tx.Rollback()
			return nil, fmt.Errorf("%w: %v", ErrInvalidChannelLines, err)
		}
	}
	if err := tx.Commit().Error; err != nil {
		return nil, fmt.Errorf("failed to commit transaction: %w", err)
	}

	// 刷新缓存并返回最新数据
	if err := channelRefreshCacheByID(req.ID, ctx); err != nil {
		return nil, err
	}

	channel, _ := channelCache.Get(req.ID)
	normalizeChannelProxyFields(&channel)
	channelCache.Set(req.ID, channel)
	resetBalancerStateForChannel(req.ID)
	if !existingChannel.Enabled && channel.Enabled {
		if err := appendChannelGroupItemsToEnd(req.ID, ctx); err != nil {
			log.Warnf("failed to append re-enabled channel %d to group tails: %v", req.ID, err)
		}
	}
	channel.ActiveURLIndex = channel.Lines.Current().Index
	return &channel, nil
}

func ChannelEnabled(id int, enabled bool, ctx context.Context) error {
	oldChannel, ok := channelCache.Get(id)
	if !ok {
		return fmt.Errorf("channel not found")
	}
	if _, managed, err := ChannelManagedBinding(id, ctx); err != nil {
		return err
	} else if managed {
		return fmt.Errorf("managed site channel is read-only; please enable or disable it from the site account")
	}
	if err := db.GetDB().WithContext(ctx).Model(&model.Channel{}).Where("id = ?", id).Update("enabled", enabled).Error; err != nil {
		return err
	}
	wasDisabled := !oldChannel.Enabled && enabled
	oldChannel.Enabled = enabled
	normalizeChannelProxyFields(&oldChannel)
	initChannelLines(&oldChannel, oldChannel)
	channelCache.Set(id, oldChannel)
	resetBalancerStateForChannel(id)
	if wasDisabled {
		if err := appendChannelGroupItemsToEnd(id, ctx); err != nil {
			log.Warnf("failed to append re-enabled channel %d to group tails: %v", id, err)
		}
	}
	return nil
}

func ChannelEnabledManaged(id int, enabled bool, ctx context.Context) error {
	oldChannel, ok := channelCache.Get(id)
	if !ok {
		return fmt.Errorf("channel not found")
	}
	if err := db.GetDB().WithContext(ctx).Model(&model.Channel{}).Where("id = ?", id).Update("enabled", enabled).Error; err != nil {
		return err
	}
	wasDisabled := !oldChannel.Enabled && enabled
	oldChannel.Enabled = enabled
	normalizeChannelProxyFields(&oldChannel)
	channelCache.Set(id, oldChannel)
	resetBalancerStateForChannel(id)
	if wasDisabled {
		if err := appendChannelGroupItemsToEnd(id, ctx); err != nil {
			log.Warnf("failed to append re-enabled managed channel %d to group tails: %v", id, err)
		}
	}
	return nil
}

// appendChannelGroupItemsToEnd moves a channel's existing group items behind
// the current tail when the channel is re-enabled. Disabled items remain in
// storage so disabling a channel does not destroy the user's group config.
func appendChannelGroupItemsToEnd(channelID int, ctx context.Context) error {
	if channelID <= 0 {
		return nil
	}
	var items []model.GroupItem
	if err := db.GetDB().WithContext(ctx).
		Where("channel_id = ?", channelID).
		Order("priority ASC, id ASC").
		Find(&items).Error; err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}

	groupIDs := make(map[int]struct{}, len(items))
	itemsByGroup := make(map[int][]model.GroupItem)
	for _, item := range items {
		groupIDs[item.GroupID] = struct{}{}
		itemsByGroup[item.GroupID] = append(itemsByGroup[item.GroupID], item)
	}
	groupIDList := make([]int, 0, len(groupIDs))
	for id := range groupIDs {
		groupIDList = append(groupIDList, id)
	}
	var otherItems []model.GroupItem
	if err := db.GetDB().WithContext(ctx).
		Where("group_id IN ? AND channel_id <> ?", groupIDList, channelID).
		Find(&otherItems).Error; err != nil {
		return err
	}
	otherChannelIDs := make([]int, 0)
	seenChannelIDs := make(map[int]struct{})
	for _, item := range otherItems {
		if _, ok := seenChannelIDs[item.ChannelID]; ok {
			continue
		}
		seenChannelIDs[item.ChannelID] = struct{}{}
		otherChannelIDs = append(otherChannelIDs, item.ChannelID)
	}
	bindingMap, err := SiteChannelBindingMapByChannelIDs(otherChannelIDs, ctx)
	if err != nil {
		return err
	}
	managedAvailability, err := managedChannelAvailabilityByChannelIDs(otherChannelIDs, ctx)
	if err != nil {
		return err
	}
	maxVisiblePriority := make(map[int]int, len(groupIDs))
	for _, item := range otherItems {
		channel, ok := channelCache.Get(item.ChannelID)
		if !ok || !channel.Enabled {
			continue
		}
		if _, managed := bindingMap[item.ChannelID]; managed && !managedAvailability[item.ChannelID] {
			continue
		}
		if item.Priority > maxVisiblePriority[item.GroupID] {
			maxVisiblePriority[item.GroupID] = item.Priority
		}
	}

	err = db.GetDB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for groupID, groupItems := range itemsByGroup {
			for index, item := range groupItems {
				if err := tx.Model(&model.GroupItem{}).
					Where("id = ?", item.ID).
					Update("priority", maxVisiblePriority[groupID]+index+1).Error; err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := groupRefreshCacheByIDs(groupIDList, ctx); err != nil {
		return err
	}
	return nil
}

func managedChannelAvailabilityByChannelIDs(channelIDs []int, ctx context.Context) (map[int]bool, error) {
	result := make(map[int]bool)
	if len(channelIDs) == 0 {
		return result, nil
	}
	type row struct {
		ChannelID      int  `gorm:"column:channel_id"`
		SiteEnabled    bool `gorm:"column:site_enabled"`
		AccountEnabled bool `gorm:"column:account_enabled"`
	}
	var rows []row
	if err := db.GetDB().WithContext(ctx).
		Table("site_channel_bindings AS bindings").
		Select("bindings.channel_id, sites.enabled AS site_enabled, site_accounts.enabled AS account_enabled").
		Joins("JOIN sites ON sites.id = bindings.site_id").
		Joins("JOIN site_accounts ON site_accounts.id = bindings.site_account_id").
		Where("bindings.channel_id IN ?", channelIDs).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, item := range rows {
		result[item.ChannelID] = item.SiteEnabled && item.AccountEnabled
	}
	return result, nil
}

func ChannelDel(id int, ctx context.Context) error {
	return channelDel(id, ctx, false)
}

func ChannelDelManaged(id int, ctx context.Context) error {
	if _, managed, err := ChannelManagedBinding(id, ctx); err != nil {
		return err
	} else if !managed {
		return fmt.Errorf("channel is not a managed site channel")
	}
	return channelDel(id, ctx, true)
}

func channelDel(id int, ctx context.Context, bypassManagedCheck bool) error {
	ch, ok := channelCache.Get(id)
	if !ok {
		return fmt.Errorf("channel not found")
	}
	if !bypassManagedCheck {
		if _, managed, err := ChannelManagedBinding(id, ctx); err != nil {
			return err
		} else if managed {
			return fmt.Errorf("managed site channel cannot be deleted directly; delete the site account or site binding instead")
		}
	}

	// 开启事务
	tx := db.GetDB().WithContext(ctx).Begin()
	if tx.Error != nil {
		return fmt.Errorf("failed to begin transaction: %w", tx.Error)
	}
	defer func() {
		if r := recover(); r != nil {
			tx.Rollback()
			panic(r)
		}
	}()

	// 获取所有受影响的 GroupID，用于刷新缓存
	var affectedGroupIDs []int
	if err := tx.Model(&model.GroupItem{}).
		Where("channel_id = ?", id).
		Pluck("group_id", &affectedGroupIDs).Error; err != nil {
		tx.Rollback()
		return fmt.Errorf("failed to get affected groups: %w", err)
	}

	// 删除所有引用该渠道的 GroupItem
	if err := tx.Where("channel_id = ?", id).Delete(&model.GroupItem{}).Error; err != nil {
		tx.Rollback()
		return fmt.Errorf("failed to delete group items: %w", err)
	}

	// 删除渠道 keys
	if err := tx.Where("channel_id = ?", id).Delete(&model.ChannelKey{}).Error; err != nil {
		tx.Rollback()
		return fmt.Errorf("failed to delete channel keys: %w", err)
	}

	// 删除渠道
	if err := tx.Delete(&model.Channel{}, id).Error; err != nil {
		tx.Rollback()
		return fmt.Errorf("failed to delete channel: %w", err)
	}

	if err := tx.Commit().Error; err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	// 删除缓存
	channelCache.Del(id)
	for _, k := range ch.Keys {
		if k.ID != 0 {
			channelKeyCache.Del(k.ID)
		}
	}
	recentChannelHealth.Delete(id)
	resetBalancerStateForChannel(id)

	// 刷新受影响的分组缓存
	for _, groupID := range affectedGroupIDs {
		if err := groupRefreshCacheByID(groupID, ctx); err != nil {
			log.Warnf("failed to refresh group cache for group %d: %v", groupID, err)
		}
	}

	return nil
}

func ChannelLLMList(ctx context.Context) ([]model.LLMChannel, error) {
	channelsByID := channelCache.GetAll()
	channelIDs := make([]int, 0, len(channelsByID))
	for channelID := range channelsByID {
		channelIDs = append(channelIDs, channelID)
	}
	bindingMap, err := SiteChannelBindingMapByChannelIDs(channelIDs, ctx)
	if err != nil {
		return nil, err
	}
	managedAvailability, err := managedChannelAvailabilityByChannelIDs(channelIDs, ctx)
	if err != nil {
		return nil, err
	}
	siteCache := make(map[int]*model.Site)
	accountCache := make(map[int]*model.SiteAccount)

	models := []model.LLMChannel{}
	for _, channel := range channelsByID {
		if !channel.Enabled {
			continue
		}
		var binding *model.SiteChannelBinding
		if item, ok := bindingMap[channel.ID]; ok {
			copy := item
			binding = &copy
			if available, ok := managedAvailability[channel.ID]; !ok || !available {
				continue
			}
		}
		siteName := ""
		siteAccountName := ""
		siteGroupKey := ""
		siteGroupName := ""
		var siteID *int
		var siteAccountID *int
		if binding != nil {
			siteID = &binding.SiteID
			siteAccountID = &binding.SiteAccountID
			// 按协议拆分的站点渠道，绑定键带协议后缀（如 default::openai-response），分组只取前半段。
			siteGroupKey, _ = model.ParseSiteChannelBindingKey(binding.GroupKey)
			if site, ok := siteCache[binding.SiteID]; ok {
				siteName = site.Name
			} else if site, getErr := SiteGet(binding.SiteID, ctx); getErr == nil {
				siteCache[binding.SiteID] = site
				siteName = site.Name
			}
			if account, ok := accountCache[binding.SiteAccountID]; ok {
				siteAccountName = account.Name
			} else if account, getErr := SiteAccountGet(binding.SiteAccountID, ctx); getErr == nil {
				accountCache[binding.SiteAccountID] = account
				siteAccountName = account.Name
			}
			siteGroupName = siteGroupKey
			if binding.SiteUserGroupID != nil && *binding.SiteUserGroupID > 0 {
				if account := accountCache[binding.SiteAccountID]; account != nil {
					for _, group := range account.UserGroups {
						if group.ID == *binding.SiteUserGroupID {
							siteGroupName = model.NormalizeSiteGroupName(group.GroupKey, group.Name)
							siteGroupKey = model.NormalizeSiteGroupKey(group.GroupKey)
							break
						}
					}
				}
			}
			if siteGroupName == "" {
				siteGroupName = model.NormalizeSiteGroupName(siteGroupKey, "")
			}
		}
		modelNames := xstrings.SplitTrimCompact(",", channel.Model, channel.CustomModel)
		for _, modelName := range modelNames {
			if modelName == "" {
				continue
			}
			models = append(models, model.LLMChannel{
				Name:            modelName,
				Enabled:         channel.Enabled,
				ChannelID:       channel.ID,
				ChannelName:     channel.Name,
				SiteID:          siteID,
				SiteAccountID:   siteAccountID,
				SiteGroupKey:    siteGroupKey,
				SiteGroupName:   siteGroupName,
				SiteName:        siteName,
				SiteAccountName: siteAccountName,
				ChannelType:     channel.TypeForModel(modelName),
			})
		}
	}
	return models, nil
}

func ChannelGet(id int, ctx context.Context) (*model.Channel, error) {
	channel, ok := channelCache.Get(id)
	if !ok {
		return nil, fmt.Errorf("channel not found")
	}
	normalizeChannelProxyFields(&channel)
	channel.ActiveURLIndex = channel.Lines.Current().Index
	return &channel, nil
}

// ChannelGetForModel 与 ChannelGet 相同，但 Type 已按模型解析：模型单独设置的出站类型
// 优先于渠道类型。中继按候选模型取渠道时用它，后续转发与协议判断只读 Type 即可。
// ChannelGet 返回的是缓存副本，改写 Type 不会影响缓存。
func ChannelGetForModel(id int, modelName string, ctx context.Context) (*model.Channel, error) {
	channel, err := ChannelGet(id, ctx)
	if err != nil {
		return nil, err
	}
	channel.Type = channel.TypeForModel(modelName)
	return channel, nil
}

func ChannelGetByName(name string, ctx context.Context) (*model.Channel, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return nil, fmt.Errorf("channel name is empty")
	}

	var channel model.Channel
	if err := db.GetDB().WithContext(ctx).
		Preload("Keys").
		Where("name = ?", trimmed).
		First(&channel).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			for id, cached := range channelCache.GetAll() {
				if cached.Name != trimmed {
					continue
				}
				channelCache.Del(id)
				for _, key := range cached.Keys {
					if key.ID != 0 {
						channelKeyCache.Del(key.ID)
					}
				}
			}
		}
		return nil, err
	}

	normalizeChannelProxyFields(&channel)
	channel.Stats = nil
	old, _ := channelCache.Get(channel.ID)
	initChannelLines(&channel, old)
	channelCache.Set(channel.ID, channel)
	for _, k := range channel.Keys {
		if k.ID != 0 {
			channelKeyCache.Set(k.ID, k)
		}
	}

	return &channel, nil
}

func channelRefreshCache(ctx context.Context) error {
	channels := []model.Channel{}
	if err := db.GetDB().WithContext(ctx).
		Preload("Keys").
		Find(&channels).Error; err != nil {
		log.Warnf("failed to get channels: %v", err)
		return err
	}
	previous := channelCache.GetAll()
	channelCache.Clear()
	channelKeyCache.Clear()
	channelKeyCacheNeedUpdateLock.Lock()
	channelKeyCacheNeedUpdate = make(map[int]struct{})
	channelKeyCacheNeedUpdateLock.Unlock()
	for _, channel := range channels {
		normalizeChannelProxyFields(&channel)
		initChannelLines(&channel, previous[channel.ID])
		channelCache.Set(channel.ID, channel)
		for _, k := range channel.Keys {
			if k.ID != 0 {
				channelKeyCache.Set(k.ID, k)
			}
		}
	}
	return nil
}

func channelRefreshCacheByID(id int, ctx context.Context) error {
	old, ok := channelCache.Get(id)
	if ok {
		for _, k := range old.Keys {
			if k.ID != 0 {
				channelKeyCache.Del(k.ID)
			}
		}
	}
	var channel model.Channel
	if err := db.GetDB().WithContext(ctx).
		Preload("Keys").
		First(&channel, id).Error; err != nil {
		return err
	}
	normalizeChannelProxyFields(&channel)
	channel.Stats = nil
	initChannelLines(&channel, old)
	channelCache.Set(channel.ID, channel)
	for _, k := range channel.Keys {
		if k.ID != 0 {
			channelKeyCache.Set(k.ID, k)
		}
	}
	return nil
}
