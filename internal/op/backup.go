package op

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/bestruirui/octopus/internal/conf"
	"github.com/bestruirui/octopus/internal/db"
	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/utils/log"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	dbDumpVersion = 1

	// Keep import batches small enough for SQLite builds with low SQL variable limits.
	// Some exported tables have many columns, so a conservative row count avoids
	// "too many SQL variables" during bulk insert/upsert.
	dbImportBatchSize = 20
)

// 导入时需要保住的布尔列。这些字段带 `default:true`，GORM 在 INSERT 时会把 false 当
// 成“未赋值”换成 true 落库（详见 db.CreatePreservingFalseBools），不点名补写的话导
// 入备份之后所有停用的代理、渠道、Key、站点、账号和 API Key 都会变成启用状态。
//
// 两个 map 均为只读常量，不要在运行时改动。
var (
	enabledBoolColumn = map[string]string{"Enabled": "enabled"}

	siteAccountBoolColumns = map[string]string{
		"Enabled":     "enabled",
		"AutoSync":    "auto_sync",
		"AutoCheckin": "auto_checkin",
	}
)

func DBExportAll(ctx context.Context, includeLogs, includeStats bool) (*model.DBDump, error) {
	conn := db.GetDB().WithContext(ctx)

	d := &model.DBDump{
		Version:      dbDumpVersion,
		ExportedAt:   time.Now().UTC(),
		IncludeLogs:  includeLogs,
		IncludeStats: includeStats,
	}

	if err := conn.Find(&d.Channels).Error; err != nil {
		return nil, fmt.Errorf("export channels: %w", err)
	}
	if err := conn.Find(&d.ChannelKeys).Error; err != nil {
		return nil, fmt.Errorf("export channel_keys: %w", err)
	}
	if err := conn.Find(&d.ProxyConfigurations).Error; err != nil {
		return nil, fmt.Errorf("export proxy_configurations: %w", err)
	}
	if err := conn.Find(&d.Sites).Error; err != nil {
		return nil, fmt.Errorf("export sites: %w", err)
	}
	if err := conn.Find(&d.SiteAccounts).Error; err != nil {
		return nil, fmt.Errorf("export site_accounts: %w", err)
	}
	if err := conn.Find(&d.SiteTokens).Error; err != nil {
		return nil, fmt.Errorf("export site_tokens: %w", err)
	}
	if err := conn.Find(&d.SiteUserGroups).Error; err != nil {
		return nil, fmt.Errorf("export site_user_groups: %w", err)
	}
	if err := conn.Find(&d.SiteModels).Error; err != nil {
		return nil, fmt.Errorf("export site_models: %w", err)
	}
	if err := conn.Find(&d.SiteModelStateOverrides).Error; err != nil {
		return nil, fmt.Errorf("export site_model_state_overrides: %w", err)
	}
	if err := conn.Find(&d.SiteChannelBindings).Error; err != nil {
		return nil, fmt.Errorf("export site_channel_bindings: %w", err)
	}
	if err := conn.Find(&d.Groups).Error; err != nil {
		return nil, fmt.Errorf("export groups: %w", err)
	}
	if err := conn.Find(&d.GroupItems).Error; err != nil {
		return nil, fmt.Errorf("export group_items: %w", err)
	}
	if err := conn.Find(&d.APIKeys).Error; err != nil {
		return nil, fmt.Errorf("export api_keys: %w", err)
	}
	if err := exportableSettings(conn).Find(&d.Settings).Error; err != nil {
		return nil, fmt.Errorf("export settings: %w", err)
	}

	if includeStats {
		if err := exportStatsSnapshot(ctx, d); err != nil {
			return nil, err
		}
	}

	if includeLogs {
		if err := exportRelayLogsFromMemory(ctx, d); err != nil {
			return nil, err
		}
	}

	return d, nil
}

type statsDumpTable struct {
	name string
	rows any
}

func statsDumpTables(d *model.DBDump) []statsDumpTable {
	return []statsDumpTable{
		{"stats_total", &d.StatsTotal},
		{"stats_daily", &d.StatsDaily},
		{"stats_hourly", &d.StatsHourly},
		{"stats_model", &d.StatsModel},
		{"stats_channel", &d.StatsChannel},
		{"stats_api_key", &d.StatsAPIKey},
		{"stats_site_model_hourly", &d.StatsSiteModelHourly},
	}
}

// 两种格式共用同一组表。落库和读取期间排除清空及其他保存，写客户端前释放锁。
func exportStatsSnapshot(ctx context.Context, d *model.DBDump) error {
	return withStatsSnapshot(ctx, func(tx *gorm.DB) error {
		for _, table := range statsDumpTables(d) {
			if err := tx.Find(table.rows).Error; err != nil {
				return fmt.Errorf("export %s: %w", table.name, err)
			}
		}
		return nil
	})
}

func withStatsSnapshot(ctx context.Context, read func(*gorm.DB) error) error {
	statsPersistenceLock.Lock()
	defer statsPersistenceLock.Unlock()
	if err := statsSaveDBLocked(ctx); err != nil {
		return fmt.Errorf("flush stats before export: %w", err)
	}
	return db.GetDB().WithContext(ctx).Transaction(read)
}

func exportRelayLogsFromMemory(ctx context.Context, d *model.DBDump) error {
	result, err := RelayLogListWithFilter(ctx, RelayLogListFilter{
		Limit:          relayLogRecentMaxSize,
		IncludeContent: true,
		WithTotal:      false,
		Pagination:     "cursor",
	})
	if err != nil {
		return fmt.Errorf("export in-memory relay logs: %w", err)
	}
	d.RelayLogs = append(d.RelayLogs, result.Logs...)
	return nil
}

// DBImportAndRefresh 在恢复统计到刷新缓存之间排除定时保存、导出落库和清空。
func DBImportAndRefresh(ctx context.Context, dump *model.DBDump) (*model.DBImportResult, error) {
	importDump := DBImportIncremental
	if dump != nil && dump.IncludeStats {
		importDump = importWithStats
	}
	result, err := importDump(ctx, dump)
	if err != nil {
		return result, err
	}
	return result, RefreshCache(false)
}

func importWithStats(ctx context.Context, dump *model.DBDump) (*model.DBImportResult, error) {
	statsPersistenceLock.Lock()
	defer statsPersistenceLock.Unlock()
	statsRestoreLock.Lock()
	defer statsRestoreLock.Unlock()
	// 先保存未覆盖的本地行。随后仍由导入事务决定各表覆盖或保留规则。
	if err := statsSaveDBLocked(ctx); err != nil {
		return nil, fmt.Errorf("flush stats before import: %w", err)
	}
	result, err := DBImportIncremental(ctx, dump)
	if err != nil {
		return nil, err
	}
	statsDailyCacheLock.Lock()
	statsDailyGeneration++
	statsDailyCacheLock.Unlock()
	// 提交后优先刷新统计，不受客户端断开影响，也无需等待其他配置缓存刷新。
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), conf.CacheInitTimeout())
	defer cancel()
	return result, statsRefreshCache(refreshCtx)
}

func DBImportIncremental(ctx context.Context, dump *model.DBDump) (*model.DBImportResult, error) {
	if dump == nil {
		return nil, fmt.Errorf("empty dump")
	}

	if dump.Version != 0 && dump.Version != dbDumpVersion {
		return nil, fmt.Errorf("unsupported dump version: %d", dump.Version)
	}

	conn := db.GetDB().WithContext(ctx)
	res := &model.DBImportResult{RowsAffected: map[string]int64{}}

	var importedRelayLogs []model.RelayLog
	err := conn.Transaction(func(tx *gorm.DB) error {
		channelIDMap := make(map[int]int)
		proxyConfigIDMap := make(map[int]int)
		siteIDMap := make(map[int]int)
		accountIDMap := make(map[int]int)
		userGroupIDMap := make(map[int]int)
		groupIDMap := make(map[int]int)
		apiKeyIDMap := make(map[int]int)

		migrateLegacyDumpProxyFields(dump)

		// 1. ProxyConfigurations (dedup by url; disambiguate name conflicts)
		for i := range dump.ProxyConfigurations {
			proxyConfig := dump.ProxyConfigurations[i]
			oldID := proxyConfig.ID
			proxyConfig.ID = 0
			proxyConfig.ReferenceCount = 0
			if err := proxyConfig.Validate(); err != nil {
				return fmt.Errorf("import proxy_configurations: %w", err)
			}

			var existing model.ProxyConfiguration
			if err := tx.Where("url = ?", proxyConfig.URL).First(&existing).Error; err == nil {
				if proxyConfig.Enabled && !existing.Enabled {
					if err := tx.Model(&existing).Update("enabled", true).Error; err != nil {
						return fmt.Errorf("import proxy_configurations: %w", err)
					}
				}
				proxyConfigIDMap[oldID] = existing.ID
				continue
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("import proxy_configurations: %w", err)
			}
			if err := tx.Where("name = ?", proxyConfig.Name).First(&existing).Error; err == nil {
				oldName := proxyConfig.Name
				proxyConfig.Name = uniqueProxyConfigName(proxyConfig.Name, tx)
				log.Warnw("proxy configuration name conflict during import",
					"old_id", oldID,
					"existing_id", existing.ID,
					"existing_url", existing.URL,
					"import_url", proxyConfig.URL,
					"old_name", oldName,
					"new_name", proxyConfig.Name,
				)
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("import proxy_configurations: %w", err)
			}
			if err := db.CreatePreservingFalseBools(tx, &proxyConfig, enabledBoolColumn); err != nil {
				return fmt.Errorf("import proxy_configurations: %w", err)
			}
			proxyConfigIDMap[oldID] = proxyConfig.ID
			res.RowsAffected["proxy_configurations"]++
		}

		// 2. Channels (dedup by name)
		for i := range dump.Channels {
			ch := dump.Channels[i]
			oldID := ch.ID
			ch.ID = 0
			ch.Keys = nil
			ch.Stats = nil
			remapProxyConfigID(&ch.ProxyMode, &ch.ProxyConfigID, proxyConfigIDMap)

			var existing model.Channel
			if err := tx.Where("name = ?", ch.Name).First(&existing).Error; err == nil {
				channelIDMap[oldID] = existing.ID
				continue
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("import channels: %w", err)
			}
			if err := db.CreatePreservingFalseBools(tx.Omit("Keys", "Stats"), &ch, enabledBoolColumn); err != nil {
				return fmt.Errorf("import channels: %w", err)
			}
			channelIDMap[oldID] = ch.ID
			res.RowsAffected["channels"]++
		}

		// 3. ChannelKeys (remap channel_id, dedup by channel_id+channel_key)
		for i := range dump.ChannelKeys {
			key := dump.ChannelKeys[i]
			key.ID = 0
			if newID, ok := channelIDMap[key.ChannelID]; ok {
				key.ChannelID = newID
			}
			var existing model.ChannelKey
			if err := tx.Where("channel_id = ? AND channel_key = ?", key.ChannelID, key.ChannelKey).First(&existing).Error; err == nil {
				continue
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("import channel_keys: %w", err)
			}
			if err := db.CreatePreservingFalseBools(tx, &key, enabledBoolColumn); err != nil {
				return fmt.Errorf("import channel_keys: %w", err)
			}
			res.RowsAffected["channel_keys"]++
		}

		// 4. Sites (dedup by platform+base_url)
		for i := range dump.Sites {
			site := dump.Sites[i]
			oldID := site.ID
			site.ID = 0
			site.Accounts = nil
			remapProxyConfigID(&site.ProxyMode, &site.ProxyConfigID, proxyConfigIDMap)

			// Preserve the path in base_url (e.g. https://opencode.ai/zen/v1):
			// native backups already hold full, canonical URLs. Only trim like
			// Site.Normalize so dedup compares against the stored value. (Do not
			// use normalizeImportBaseURL here — it strips the path, which is only
			// correct for third-party imports.)
			site.BaseURL = strings.TrimRight(strings.TrimSpace(site.BaseURL), "/")

			var existing model.Site
			if err := tx.Where("platform = ? AND base_url = ?", site.Platform, site.BaseURL).First(&existing).Error; err == nil {
				siteIDMap[oldID] = existing.ID
				continue
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("import sites: %w", err)
			}
			site.Name = uniqueSiteName(tx, site.Name)
			if err := db.CreatePreservingFalseBools(tx.Omit("Accounts"), &site, enabledBoolColumn); err != nil {
				return fmt.Errorf("import sites: %w", err)
			}
			siteIDMap[oldID] = site.ID
			res.RowsAffected["sites"]++
		}

		// 5. SiteAccounts (remap site_id, dedup by site_id+name)
		for i := range dump.SiteAccounts {
			account := dump.SiteAccounts[i]
			oldID := account.ID
			account.ID = 0
			account.Tokens = nil
			account.UserGroups = nil
			account.Models = nil
			account.ChannelBindings = nil
			remapProxyConfigID(&account.ProxyMode, &account.ProxyConfigID, proxyConfigIDMap)

			if newSiteID, ok := siteIDMap[account.SiteID]; ok {
				account.SiteID = newSiteID
			}

			var existing model.SiteAccount
			if err := tx.Where("site_id = ? AND name = ?", account.SiteID, strings.TrimSpace(account.Name)).First(&existing).Error; err == nil {
				accountIDMap[oldID] = existing.ID
				continue
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("import site_accounts: %w", err)
			}
			if err := db.CreatePreservingFalseBools(
				tx.Omit("Tokens", "UserGroups", "Models", "ChannelBindings"),
				&account,
				siteAccountBoolColumns,
			); err != nil {
				return fmt.Errorf("import site_accounts: %w", err)
			}
			accountIDMap[oldID] = account.ID
			res.RowsAffected["site_accounts"]++
		}

		// 6. SiteTokens (remap site_account_id, dedup by site_account_id+token+group_key)
		for i := range dump.SiteTokens {
			token := dump.SiteTokens[i]
			token.ID = 0
			if newID, ok := accountIDMap[token.SiteAccountID]; ok {
				token.SiteAccountID = newID
			}
			var existing model.SiteToken
			if err := tx.Where("site_account_id = ? AND token = ? AND group_key = ?", token.SiteAccountID, token.Token, token.GroupKey).First(&existing).Error; err == nil {
				continue
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("import site_tokens: %w", err)
			}
			if err := db.CreatePreservingFalseBools(tx, &token, enabledBoolColumn); err != nil {
				return fmt.Errorf("import site_tokens: %w", err)
			}
			res.RowsAffected["site_tokens"]++
		}

		// 7. SiteUserGroups (remap site_account_id, dedup by uniqueIndex)
		for i := range dump.SiteUserGroups {
			group := dump.SiteUserGroups[i]
			oldID := group.ID
			group.ID = 0
			if newID, ok := accountIDMap[group.SiteAccountID]; ok {
				group.SiteAccountID = newID
			}
			var existing model.SiteUserGroup
			if err := tx.Where("site_account_id = ? AND group_key = ?", group.SiteAccountID, group.GroupKey).First(&existing).Error; err == nil {
				userGroupIDMap[oldID] = existing.ID
				continue
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("import site_user_groups: %w", err)
			}
			if err := tx.Create(&group).Error; err != nil {
				return fmt.Errorf("import site_user_groups: %w", err)
			}
			userGroupIDMap[oldID] = group.ID
			res.RowsAffected["site_user_groups"]++
		}

		// 8. SiteModels (remap site_account_id, dedup by uniqueIndex)
		for i := range dump.SiteModels {
			m := dump.SiteModels[i]
			m.ID = 0
			if newID, ok := accountIDMap[m.SiteAccountID]; ok {
				m.SiteAccountID = newID
			}
			var existing model.SiteModel
			if err := tx.Where("site_account_id = ? AND group_key = ? AND model_name = ?", m.SiteAccountID, m.GroupKey, m.ModelName).First(&existing).Error; err == nil {
				continue
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("import site_models: %w", err)
			}
			if err := tx.Create(&m).Error; err != nil {
				return fmt.Errorf("import site_models: %w", err)
			}
			res.RowsAffected["site_models"]++
		}

		// 即使模型暂时从上游消失，用户的显式启停选择也要保留。
		var overrides []model.SiteModelStateOverride
		for _, row := range dump.SiteModelStateOverrides {
			id, ok := accountIDMap[row.SiteAccountID]
			if !ok {
				continue
			}
			row.ID = 0
			row.SiteAccountID = id
			overrides = append(overrides, row)
		}
		if n, err := createDoNothing(tx, overrides); err != nil {
			return fmt.Errorf("import site_model_state_overrides: %w", err)
		} else {
			res.RowsAffected["site_model_state_overrides"] = n
		}

		// 9. SiteChannelBindings (remap all FKs, dedup by both unique constraints)
		for i := range dump.SiteChannelBindings {
			binding := dump.SiteChannelBindings[i]
			binding.ID = 0
			if newID, ok := siteIDMap[binding.SiteID]; ok {
				binding.SiteID = newID
			}
			if newID, ok := accountIDMap[binding.SiteAccountID]; ok {
				binding.SiteAccountID = newID
			}
			if binding.SiteUserGroupID != nil {
				if newID, ok := userGroupIDMap[*binding.SiteUserGroupID]; ok {
					binding.SiteUserGroupID = &newID
				}
			}
			if newID, ok := channelIDMap[binding.ChannelID]; ok {
				binding.ChannelID = newID
			}

			var existing model.SiteChannelBinding
			if err := tx.Where("site_account_id = ? AND group_key = ?", binding.SiteAccountID, binding.GroupKey).First(&existing).Error; err == nil {
				continue
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("import site_channel_bindings: %w", err)
			}
			if err := tx.Where("channel_id = ?", binding.ChannelID).First(&existing).Error; err == nil {
				continue
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("import site_channel_bindings: %w", err)
			}
			if err := tx.Create(&binding).Error; err != nil {
				return fmt.Errorf("import site_channel_bindings: %w", err)
			}
			res.RowsAffected["site_channel_bindings"]++
		}

		// 10. Groups (dedup by name)
		for i := range dump.Groups {
			g := dump.Groups[i]
			oldID := g.ID
			g.ID = 0
			g.Items = nil

			var existing model.Group
			if err := tx.Where("name = ?", g.Name).First(&existing).Error; err == nil {
				groupIDMap[oldID] = existing.ID
				continue
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("import groups: %w", err)
			}
			if err := tx.Omit("Items").Create(&g).Error; err != nil {
				return fmt.Errorf("import groups: %w", err)
			}
			groupIDMap[oldID] = g.ID
			res.RowsAffected["groups"]++
		}

		// 11. GroupItems (remap group_id+channel_id, dedup by uniqueIndex)
		for i := range dump.GroupItems {
			item := dump.GroupItems[i]
			item.ID = 0
			if newID, ok := groupIDMap[item.GroupID]; ok {
				item.GroupID = newID
			}
			if newID, ok := channelIDMap[item.ChannelID]; ok {
				item.ChannelID = newID
			}
			var existing model.GroupItem
			if err := tx.Where("group_id = ? AND channel_id = ? AND model_name = ?", item.GroupID, item.ChannelID, item.ModelName).First(&existing).Error; err == nil {
				continue
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("import group_items: %w", err)
			}
			if err := tx.Create(&item).Error; err != nil {
				return fmt.Errorf("import group_items: %w", err)
			}
			res.RowsAffected["group_items"]++
		}

		// 13. APIKeys (dedup by api_key field)
		for i := range dump.APIKeys {
			key := dump.APIKeys[i]
			oldID := key.ID
			key.ID = 0

			var existing model.APIKey
			if err := tx.Where("api_key = ?", key.APIKey).First(&existing).Error; err == nil {
				apiKeyIDMap[oldID] = existing.ID
				continue
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("import api_keys: %w", err)
			}
			if err := db.CreatePreservingFalseBools(tx, &key, enabledBoolColumn); err != nil {
				return fmt.Errorf("import api_keys: %w", err)
			}
			apiKeyIDMap[oldID] = key.ID
			res.RowsAffected["api_keys"]++
		}

		// 14. Settings (upsert by key - unchanged)
		if n, err := createUpsertSettings(tx, dump.Settings); err != nil {
			return fmt.Errorf("import settings: %w", err)
		} else {
			res.RowsAffected["settings"] = n
		}

		// 15. Stats (remap FK IDs, then upsert)
		if dump.IncludeStats {
			if n, err := createUpsertAll(tx, dump.StatsTotal, []clause.Column{{Name: "id"}}); err != nil {
				return fmt.Errorf("import stats_total: %w", err)
			} else {
				res.RowsAffected["stats_total"] = n
			}
			if n, err := createUpsertAll(tx, dump.StatsDaily, []clause.Column{{Name: "date"}}); err != nil {
				return fmt.Errorf("import stats_daily: %w", err)
			} else {
				res.RowsAffected["stats_daily"] = n
			}
			if n, err := createUpsertAll(tx, dump.StatsHourly, []clause.Column{{Name: "hour"}}); err != nil {
				return fmt.Errorf("import stats_hourly: %w", err)
			} else {
				res.RowsAffected["stats_hourly"] = n
			}

			// 模型榜按名称累计，与渠道是否仍存在无关。
			filteredStatsModel := make([]model.StatsModel, 0, len(dump.StatsModel))
			for _, row := range dump.StatsModel {
				row.ID = statsModelNameID(row.Name)
				row.ChannelID = channelIDMap[row.ChannelID]
				filteredStatsModel = append(filteredStatsModel, row)
			}
			if n, err := createDoNothing(tx, filteredStatsModel); err != nil {
				return fmt.Errorf("import stats_model: %w", err)
			} else {
				res.RowsAffected["stats_model"] = n
			}

			// 已删除渠道使用负数本地主键，避免与未来新建渠道混用；HistoryID 保证重复导入幂等。
			filteredStatsChannel := make([]model.StatsChannel, 0, len(dump.StatsChannel))
			for _, row := range dump.StatsChannel {
				newID, ok := channelIDMap[row.ChannelID]
				if !ok {
					if row.HistoryID == "" {
						row.HistoryID = fmt.Sprintf("legacy:%d:%s", row.ChannelID, row.Name)
					}
					var existing model.StatsChannel
					err := tx.Where("history_id = ?", row.HistoryID).First(&existing).Error
					if err == nil {
						newID = existing.ChannelID
					} else if errors.Is(err, gorm.ErrRecordNotFound) {
						var lowest int
						if err := tx.Model(&model.StatsChannel{}).Select("COALESCE(MIN(channel_id), 0)").Scan(&lowest).Error; err != nil {
							return err
						}
						newID = min(lowest, 0) - 1
						for _, pending := range filteredStatsChannel {
							if pending.ChannelID <= newID {
								newID = pending.ChannelID - 1
							}
						}
					} else {
						return err
					}
				}
				row.ChannelID = newID
				filteredStatsChannel = append(filteredStatsChannel, row)
			}
			if n, err := createUpsertAll(tx, filteredStatsChannel, []clause.Column{{Name: "channel_id"}}); err != nil {
				return fmt.Errorf("import stats_channel: %w", err)
			} else {
				res.RowsAffected["stats_channel"] = n
			}

			// StatsAPIKey: remap APIKeyID (which is the PK). Skip orphaned rows whose
			// API key is not present in the dump, otherwise SQLite foreign keys can fail.
			filteredStatsAPIKey := make([]model.StatsAPIKey, 0, len(dump.StatsAPIKey))
			for _, row := range dump.StatsAPIKey {
				newID, ok := apiKeyIDMap[row.APIKeyID]
				if !ok {
					continue
				}
				row.APIKeyID = newID
				filteredStatsAPIKey = append(filteredStatsAPIKey, row)
			}
			if n, err := createUpsertAll(tx, filteredStatsAPIKey, []clause.Column{{Name: "api_key_id"}}); err != nil {
				return fmt.Errorf("import stats_api_key: %w", err)
			} else {
				res.RowsAffected["stats_api_key"] = n
			}

			// StatsSiteModelHourly: remap SiteAccountID (composite PK)
			filteredSiteModelHourly := make([]model.StatsSiteModelHourly, 0, len(dump.StatsSiteModelHourly))
			for _, row := range dump.StatsSiteModelHourly {
				newID, ok := accountIDMap[row.SiteAccountID]
				if !ok {
					continue
				}
				row.SiteAccountID = newID
				filteredSiteModelHourly = append(filteredSiteModelHourly, row)
			}
			if n, err := createUpsertAll(tx, filteredSiteModelHourly, []clause.Column{
				{Name: "hour"}, {Name: "site_account_id"}, {Name: "group_key"}, {Name: "model_name"},
			}); err != nil {
				return fmt.Errorf("import stats_site_model_hourly: %w", err)
			} else {
				res.RowsAffected["stats_site_model_hourly"] = n
			}
		}

		// Relay logs are process-local now. Keep legacy backup imports useful by
		// staging them and adding them after the database transaction commits.
		if dump.IncludeLogs {
			importedRelayLogs = append(importedRelayLogs, dump.RelayLogs...)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}
	// The import transaction has already committed; cache refresh failures are non-fatal
	// and can be recovered by a later InitCache/refresh cycle.
	if err := proxyConfigurationRefreshCache(ctx); err != nil {
		log.Warnw("refresh proxy configuration cache after import failed",
			"operation", "db_import_incremental",
			"error", err,
		)
	}
	if len(importedRelayLogs) > 0 {
		imported := int64(0)
		for _, entry := range importedRelayLogs {
			if err := RelayLogAdd(ctx, entry); err != nil {
				return nil, fmt.Errorf("import in-memory relay logs: %w", err)
			}
			imported++
		}
		res.RowsAffected["relay_logs"] = imported
	}
	return res, nil
}

func migrateLegacyDumpProxyFields(dump *model.DBDump) {
	if dump == nil {
		return
	}
	proxyIDByURL := make(map[string]int)
	for _, proxyConfig := range dump.ProxyConfigurations {
		if normalized, err := model.NormalizeProxyURL(proxyConfig.URL); err == nil && proxyConfig.ID > 0 {
			proxyIDByURL[normalized] = proxyConfig.ID
		}
	}
	ensureProxyConfig := func(raw string) *int {
		normalized, err := model.NormalizeProxyURL(raw)
		if err != nil {
			return nil
		}
		if id, ok := proxyIDByURL[normalized]; ok {
			return &id
		}
		id := -len(proxyIDByURL) - 1
		proxyIDByURL[normalized] = id
		dump.ProxyConfigurations = append(dump.ProxyConfigurations, model.ProxyConfiguration{
			ID:      id,
			Name:    fmt.Sprintf("Imported Proxy %d", len(proxyIDByURL)),
			URL:     normalized,
			Enabled: true,
			Remark:  "由历史备份代理配置迁移生成",
		})
		return &id
	}
	for i := range dump.Channels {
		ch := &dump.Channels[i]
		if ch.ProxyMode != "" {
			continue
		}
		if !ch.Proxy {
			ch.ProxyMode = model.ProxyUsageModeDirect
			ch.ProxyConfigID = nil
		} else if ch.ChannelProxy != nil && strings.TrimSpace(*ch.ChannelProxy) != "" {
			ch.ProxyMode = model.ProxyUsageModePool
			ch.ProxyConfigID = ensureProxyConfig(*ch.ChannelProxy)
		} else {
			ch.ProxyMode = model.ProxyUsageModeSystem
			ch.ProxyConfigID = nil
		}
	}
	for i := range dump.Sites {
		site := &dump.Sites[i]
		if site.ProxyMode != "" {
			continue
		}
		if site.Proxy {
			if site.SiteProxy != nil && strings.TrimSpace(*site.SiteProxy) != "" {
				site.ProxyMode = model.ProxyUsageModePool
				site.ProxyConfigID = ensureProxyConfig(*site.SiteProxy)
			} else {
				site.ProxyMode = model.ProxyUsageModeSystem
				site.ProxyConfigID = nil
			}
		} else if site.UseSystemProxy {
			site.ProxyMode = model.ProxyUsageModeSystem
			site.ProxyConfigID = nil
		} else {
			site.ProxyMode = model.ProxyUsageModeDirect
			site.ProxyConfigID = nil
		}
	}
	for i := range dump.SiteAccounts {
		account := &dump.SiteAccounts[i]
		if account.ProxyMode != "" {
			continue
		}
		if account.AccountProxy != nil && strings.TrimSpace(*account.AccountProxy) != "" {
			account.ProxyMode = model.ProxyUsageModePool
			account.ProxyConfigID = ensureProxyConfig(*account.AccountProxy)
		} else {
			account.ProxyMode = model.ProxyUsageModeInherit
			account.ProxyConfigID = nil
		}
	}
}

func uniqueProxyConfigName(baseName string, tx *gorm.DB) string {
	baseName = strings.TrimSpace(baseName)
	if baseName == "" {
		baseName = "imported-proxy"
	}
	candidate := baseName
	index := 2
	for {
		var count int64
		if err := tx.Model(&model.ProxyConfiguration{}).Where("name = ?", candidate).Count(&count).Error; err != nil {
			return candidate
		}
		if count == 0 {
			return candidate
		}
		candidate = fmt.Sprintf("%s (%d)", baseName, index)
		index++
	}
}

func remapProxyConfigID(mode *model.ProxyUsageMode, id **int, idMap map[int]int) {
	if mode == nil || id == nil || *mode != model.ProxyUsageModePool {
		if id != nil {
			*id = nil
		}
		return
	}
	if *id == nil {
		log.Warnw("remapProxyConfigID downgraded proxy mode",
			"original_mode", *mode,
			"proxy_config_id", nil,
			"reason", "nil",
		)
		*mode = model.ProxyUsageModeDirect
		*id = nil
		return
	}
	if newID, ok := idMap[**id]; ok {
		*id = &newID
		return
	}
	if **id <= 0 {
		log.Warnw("remapProxyConfigID downgraded proxy mode",
			"original_mode", *mode,
			"proxy_config_id", **id,
			"reason", "invalid",
		)
		*mode = model.ProxyUsageModeDirect
		*id = nil
		return
	}
	log.Warnw("remapProxyConfigID downgraded proxy mode",
		"original_mode", *mode,
		"proxy_config_id", **id,
		"reason", "not found in idMap",
	)
	*mode = model.ProxyUsageModeDirect
	*id = nil
}

func createDoNothing[T any](tx *gorm.DB, rows []T) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	result := tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(&rows, dbImportBatchSize)
	return result.RowsAffected, result.Error
}

func createUpsertAll[T any](tx *gorm.DB, rows []T, columns []clause.Column) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	result := tx.Clauses(clause.OnConflict{
		Columns:   columns,
		UpdateAll: true,
	}).CreateInBatches(&rows, dbImportBatchSize)
	return result.RowsAffected, result.Error
}

func exportableSettings(conn *gorm.DB) *gorm.DB {
	return conn.Where(clause.Neq{Column: "key", Value: model.SettingKeyRedactHMACKey})
}

func createUpsertSettings(tx *gorm.DB, rows []model.Setting) (int64, error) {
	// 旧备份不能重新引入已移除的模块设置，且不能原地修改调用方的备份。
	activeRows := make([]model.Setting, 0, len(rows))
	for _, row := range rows {
		if row.Key == model.SettingKeyRedactHMACKey {
			continue
		}
		if isRedactSettingKey(row.Key) {
			if err := row.Validate(); err != nil {
				return 0, err
			}
		}
		if !slices.Contains(removedSettingKeys, row.Key) {
			activeRows = append(activeRows, row)
		}
	}
	rows = activeRows
	if len(rows) == 0 {
		return 0, nil
	}
	result := tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "key"}},
		DoUpdates: clause.AssignmentColumns([]string{"value"}),
	}).CreateInBatches(&rows, dbImportBatchSize)
	return result.RowsAffected, result.Error
}

// 逐表压缩到临时文件，释放本表后再读下一张。慢客户端下载期间不持有数据库事务或统计锁。
func stageStatsZip(ctx context.Context, file *os.File) (*zip.Reader, error) {
	zw := zip.NewWriter(file)
	err := withStatsSnapshot(ctx, func(tx *gorm.DB) error {
		var dump model.DBDump
		for _, table := range statsDumpTables(&dump) {
			if err := tx.Find(table.rows).Error; err != nil {
				return fmt.Errorf("export %s: %w", table.name, err)
			}
			if err := writeZipJSON(zw, table.name+".json", table.rows); err != nil {
				return err
			}
			dump = model.DBDump{}
		}
		return nil
	})
	closeErr := zw.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	return zip.NewReader(file, info.Size())
}

// DBExportZip streams the database dump as a ZIP archive. Database tables become
// JSON files; when requested, the current process-local relay log snapshot (at
// most relayLogRecentMaxSize completed records plus any active requests) becomes
// NDJSON. The writer
// is consumed once, so failures partway through cannot return a JSON error to the
// client; callers should validate inputs before invoking.
func DBExportZip(ctx context.Context, w io.Writer, includeLogs, includeStats bool) (err error) {
	var snapshot *zip.Reader
	if includeStats {
		file, err := os.CreateTemp("", "octopus-stats-*.zip")
		if err != nil {
			return err
		}
		defer os.Remove(file.Name())
		defer file.Close()
		snapshot, err = stageStatsZip(ctx, file)
		if err != nil {
			return err
		}
	}
	zw := zip.NewWriter(w)
	defer func() {
		if closeErr := zw.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	conn := db.GetDB().WithContext(ctx)

	manifest := map[string]any{
		"version":       dbDumpVersion,
		"exported_at":   time.Now().UTC().Format(time.RFC3339),
		"include_logs":  includeLogs,
		"include_stats": includeStats,
		"format":        "zip-v1",
	}
	if err := writeZipJSON(zw, "manifest.json", manifest); err != nil {
		return err
	}

	if err := writeZipTable(ctx, zw, conn, "channels.json", &[]model.Channel{}); err != nil {
		return err
	}
	if err := writeZipTable(ctx, zw, conn, "channel_keys.json", &[]model.ChannelKey{}); err != nil {
		return err
	}
	if err := writeZipTable(ctx, zw, conn, "proxy_configurations.json", &[]model.ProxyConfiguration{}); err != nil {
		return err
	}
	if err := writeZipTable(ctx, zw, conn, "sites.json", &[]model.Site{}); err != nil {
		return err
	}
	if err := writeZipTable(ctx, zw, conn, "site_accounts.json", &[]model.SiteAccount{}); err != nil {
		return err
	}
	if err := writeZipTable(ctx, zw, conn, "site_tokens.json", &[]model.SiteToken{}); err != nil {
		return err
	}
	if err := writeZipTable(ctx, zw, conn, "site_user_groups.json", &[]model.SiteUserGroup{}); err != nil {
		return err
	}
	if err := writeZipTable(ctx, zw, conn, "site_models.json", &[]model.SiteModel{}); err != nil {
		return err
	}
	if err := writeZipTable(ctx, zw, conn, "site_model_state_overrides.json", &[]model.SiteModelStateOverride{}); err != nil {
		return err
	}
	if err := writeZipTable(ctx, zw, conn, "site_channel_bindings.json", &[]model.SiteChannelBinding{}); err != nil {
		return err
	}
	if err := writeZipTable(ctx, zw, conn, "groups.json", &[]model.Group{}); err != nil {
		return err
	}
	if err := writeZipTable(ctx, zw, conn, "group_items.json", &[]model.GroupItem{}); err != nil {
		return err
	}
	if err := writeZipTable(ctx, zw, conn, "api_keys.json", &[]model.APIKey{}); err != nil {
		return err
	}
	if err := writeZipTable(ctx, zw, exportableSettings(conn), "settings.json", &[]model.Setting{}); err != nil {
		return err
	}

	if includeStats {
		for _, file := range snapshot.File {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := zw.Copy(file); err != nil {
				return err
			}
		}
	}

	if includeLogs {
		if err := writeZipRelayLogsNDJSON(ctx, zw); err != nil {
			return err
		}
	}

	return nil
}

func writeZipJSON(zw *zip.Writer, name string, value any) error {
	f, err := zw.Create(name)
	if err != nil {
		return fmt.Errorf("zip create %s: %w", name, err)
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", "")
	if err := enc.Encode(value); err != nil {
		return fmt.Errorf("zip encode %s: %w", name, err)
	}
	return nil
}

func writeZipTable[T any](ctx context.Context, zw *zip.Writer, conn *gorm.DB, name string, dest *[]T) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	if err := conn.Find(dest).Error; err != nil {
		return fmt.Errorf("zip read %s: %w", name, err)
	}
	return writeZipJSON(zw, name, dest)
}

func writeZipRelayLogsNDJSON(ctx context.Context, zw *zip.Writer) error {
	f, err := zw.Create("relay_logs.ndjson")
	if err != nil {
		return fmt.Errorf("zip create relay_logs.ndjson: %w", err)
	}
	enc := json.NewEncoder(f)
	result, err := RelayLogListWithFilter(ctx, RelayLogListFilter{
		Limit:          relayLogRecentMaxSize,
		IncludeContent: true,
		Pagination:     "cursor",
	})
	if err != nil {
		return fmt.Errorf("zip read in-memory relay_logs: %w", err)
	}
	for i := range result.Logs {
		if err := enc.Encode(&result.Logs[i]); err != nil {
			return fmt.Errorf("zip encode relay_log: %w", err)
		}
	}
	return nil
}
