package op

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"sync"
	"time"

	"github.com/bestruirui/octopus/internal/db"
	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/utils/cache"
	"github.com/bestruirui/octopus/internal/utils/log"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var statsDailyCache model.StatsDaily
var statsDailyCacheLock sync.RWMutex
var statsDailyGeneration uint64 // 受 statsDailyCacheLock 保护，清空后旧的跨日快照失效。

var statsTotalCache model.StatsTotal
var statsTotalCacheLock sync.RWMutex

var statsHourlyCache [24]model.StatsHourly
var statsHourlyCacheLock sync.RWMutex

var statsChannelCache = cache.New[int, model.StatsChannel](16)
var statsChannelCacheNeedUpdate = make(map[int]struct{})
var statsChannelCacheNeedUpdateLock sync.Mutex

var statsModelCache = cache.New[int, model.StatsModel](16)
var statsModelCacheNeedUpdate = make(map[int]struct{})
var statsModelCacheNeedUpdateLock sync.Mutex

var statsAPIKeyCache = cache.New[int, model.StatsAPIKey](16)
var statsAPIKeyCacheNeedUpdate = make(map[int]struct{})
var statsAPIKeyCacheNeedUpdateLock sync.Mutex

// Serializes stats persistence with destructive resets so an older snapshot
// cannot be written back after a reset completes.
var statsPersistenceLock sync.Mutex

// 只在含统计恢复时独占；日常保存和导出不阻塞请求记账。
var statsRestoreLock sync.RWMutex

// pendingDailyOverrides holds prev-day StatsDaily snapshots whose persistence
// failed. Retried on the next StatsSaveDB cycle so a rollover snapshot is
// never silently dropped after the in-memory cache has advanced.
var pendingDailyOverrides []model.StatsDaily
var pendingDailyOverridesLock sync.Mutex

func enqueuePendingDailyOverride(d model.StatsDaily) {
	if d.Date == "" {
		return
	}
	pendingDailyOverridesLock.Lock()
	pendingDailyOverrides = append(pendingDailyOverrides, d)
	pendingDailyOverridesLock.Unlock()
}

func flushPendingDailyOverrides(ctx context.Context) error {
	pendingDailyOverridesLock.Lock()
	pending := pendingDailyOverrides
	pendingDailyOverrides = nil
	pendingDailyOverridesLock.Unlock()
	if len(pending) == 0 {
		return nil
	}
	dbConn := db.GetDB().WithContext(ctx)
	for i, p := range pending {
		if result := dbConn.Save(&p); result.Error != nil {
			pendingDailyOverridesLock.Lock()
			pendingDailyOverrides = append(pending[i:], pendingDailyOverrides...)
			pendingDailyOverridesLock.Unlock()
			return result.Error
		}
	}
	return nil
}

func StatsSaveDBTask() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	log.Debugf("stats save db task started")
	startTime := time.Now()
	defer func() {
		log.Debugf("stats save db task finished, save time: %s", time.Since(startTime))
	}()
	if err := StatsSaveDB(ctx); err != nil {
		log.Errorf("stats save db error: %v", err)
		return
	}
}

func StatsSaveDB(ctx context.Context) error {
	statsPersistenceLock.Lock()
	defer statsPersistenceLock.Unlock()
	return statsSaveDBLocked(ctx)
}

func statsSaveDBLocked(ctx context.Context) error {
	if err := flushPendingDailyOverrides(ctx); err != nil {
		return err
	}

	statsTotalCacheLock.RLock()
	totalSnap := statsTotalCache
	statsTotalCacheLock.RUnlock()
	if totalSnap.ID == 0 {
		totalSnap.ID = 1
	}

	statsDailyCacheLock.RLock()
	dailySnap := statsDailyCache
	statsDailyCacheLock.RUnlock()

	statsHourlyCacheLock.RLock()
	hourlyAll := statsHourlyCache
	statsHourlyCacheLock.RUnlock()

	statsChannelCacheNeedUpdateLock.Lock()
	channelIDs := make([]int, 0, len(statsChannelCacheNeedUpdate))
	for id := range statsChannelCacheNeedUpdate {
		channelIDs = append(channelIDs, id)
	}
	statsChannelCacheNeedUpdate = make(map[int]struct{})
	statsChannelCacheNeedUpdateLock.Unlock()

	statsModelCacheNeedUpdateLock.Lock()
	modelIDs := make([]int, 0, len(statsModelCacheNeedUpdate))
	for id := range statsModelCacheNeedUpdate {
		modelIDs = append(modelIDs, id)
	}
	statsModelCacheNeedUpdate = make(map[int]struct{})
	statsModelCacheNeedUpdateLock.Unlock()

	statsAPIKeyCacheNeedUpdateLock.Lock()
	apiKeyIDs := make([]int, 0, len(statsAPIKeyCacheNeedUpdate))
	for id := range statsAPIKeyCacheNeedUpdate {
		apiKeyIDs = append(apiKeyIDs, id)
	}
	statsAPIKeyCacheNeedUpdate = make(map[int]struct{})
	statsAPIKeyCacheNeedUpdateLock.Unlock()

	if err := persistStatsSnapshots(ctx, totalSnap, dailySnap, hourlyAll, channelIDs, modelIDs, apiKeyIDs); err != nil {
		restoreStatsDirtyIDs(channelIDs, modelIDs, apiKeyIDs)
		return err
	}
	return nil
}

func persistStatsSnapshots(
	ctx context.Context,
	totalSnap model.StatsTotal,
	dailySnap model.StatsDaily,
	hourlyAll [24]model.StatsHourly,
	channelIDs []int,
	modelIDs []int,
	apiKeyIDs []int,
) error {
	dbConn := db.GetDB().WithContext(ctx)
	if result := dbConn.Save(&totalSnap); result.Error != nil {
		return result.Error
	}
	if result := dbConn.Save(&dailySnap); result.Error != nil {
		return result.Error
	}

	todayDate := time.Now().Format("20060102")
	hourlyStats := make([]model.StatsHourly, 0, 24)
	for hour := 0; hour < 24; hour++ {
		if hourlyAll[hour].Date == todayDate {
			hourlyStats = append(hourlyStats, hourlyAll[hour])
		}
	}
	if len(hourlyStats) > 0 {
		if result := dbConn.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "hour"}},
			UpdateAll: true,
		}).Create(&hourlyStats); result.Error != nil {
			return result.Error
		}
	}

	channelRows := make([]model.StatsChannel, 0, len(channelIDs))
	for _, id := range channelIDs {
		ch, ok := statsChannelCache.Get(id)
		if ok {
			channelRows = append(channelRows, ch)
		}
	}
	if len(channelRows) > 0 {
		if result := dbConn.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "channel_id"}},
			UpdateAll: true,
		}).CreateInBatches(&channelRows, 100); result.Error != nil {
			return result.Error
		}
	}

	modelRows := make([]model.StatsModel, 0, len(modelIDs))
	for _, id := range modelIDs {
		m, ok := statsModelCache.Get(id)
		if ok {
			modelRows = append(modelRows, m)
		}
	}
	if len(modelRows) > 0 {
		if result := dbConn.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "id"}},
			UpdateAll: true,
		}).CreateInBatches(&modelRows, 100); result.Error != nil {
			return result.Error
		}
	}

	apiKeyRows := make([]model.StatsAPIKey, 0, len(apiKeyIDs))
	for _, id := range apiKeyIDs {
		ak, ok := statsAPIKeyCache.Get(id)
		if ok {
			apiKeyRows = append(apiKeyRows, ak)
		}
	}
	if len(apiKeyRows) > 0 {
		if result := dbConn.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "api_key_id"}},
			UpdateAll: true,
		}).CreateInBatches(&apiKeyRows, 100); result.Error != nil {
			return result.Error
		}
	}

	if err := StatsSiteModelHourlySaveDB(ctx); err != nil {
		return err
	}

	return nil
}

func statsSaveDBWithDailyOverride(ctx context.Context, dailyOverride model.StatsDaily, generation uint64) error {
	statsPersistenceLock.Lock()
	defer statsPersistenceLock.Unlock()
	// 清空也持有持久化锁，因此检查通过后直到写入结束都不会再切换代次。
	if generation != statsDailyGeneration {
		return nil
	}

	statsTotalCacheLock.RLock()
	totalSnap := statsTotalCache
	statsTotalCacheLock.RUnlock()
	if totalSnap.ID == 0 {
		totalSnap.ID = 1
	}

	statsHourlyCacheLock.RLock()
	hourlyAll := statsHourlyCache
	statsHourlyCacheLock.RUnlock()

	statsChannelCacheNeedUpdateLock.Lock()
	channelIDs := make([]int, 0, len(statsChannelCacheNeedUpdate))
	for id := range statsChannelCacheNeedUpdate {
		channelIDs = append(channelIDs, id)
	}
	statsChannelCacheNeedUpdate = make(map[int]struct{})
	statsChannelCacheNeedUpdateLock.Unlock()

	statsModelCacheNeedUpdateLock.Lock()
	modelIDs := make([]int, 0, len(statsModelCacheNeedUpdate))
	for id := range statsModelCacheNeedUpdate {
		modelIDs = append(modelIDs, id)
	}
	statsModelCacheNeedUpdate = make(map[int]struct{})
	statsModelCacheNeedUpdateLock.Unlock()

	statsAPIKeyCacheNeedUpdateLock.Lock()
	apiKeyIDs := make([]int, 0, len(statsAPIKeyCacheNeedUpdate))
	for id := range statsAPIKeyCacheNeedUpdate {
		apiKeyIDs = append(apiKeyIDs, id)
	}
	statsAPIKeyCacheNeedUpdate = make(map[int]struct{})
	statsAPIKeyCacheNeedUpdateLock.Unlock()

	if err := persistStatsSnapshots(ctx, totalSnap, dailyOverride, hourlyAll, channelIDs, modelIDs, apiKeyIDs); err != nil {
		restoreStatsDirtyIDs(channelIDs, modelIDs, apiKeyIDs)
		enqueuePendingDailyOverride(dailyOverride)
		return err
	}
	return nil
}

func restoreStatsDirtyIDs(channelIDs []int, modelIDs []int, apiKeyIDs []int) {
	if len(channelIDs) > 0 {
		statsChannelCacheNeedUpdateLock.Lock()
		for _, id := range channelIDs {
			statsChannelCacheNeedUpdate[id] = struct{}{}
		}
		statsChannelCacheNeedUpdateLock.Unlock()
	}
	if len(modelIDs) > 0 {
		statsModelCacheNeedUpdateLock.Lock()
		for _, id := range modelIDs {
			statsModelCacheNeedUpdate[id] = struct{}{}
		}
		statsModelCacheNeedUpdateLock.Unlock()
	}
	if len(apiKeyIDs) > 0 {
		statsAPIKeyCacheNeedUpdateLock.Lock()
		for _, id := range apiKeyIDs {
			statsAPIKeyCacheNeedUpdate[id] = struct{}{}
		}
		statsAPIKeyCacheNeedUpdateLock.Unlock()
	}
}

func StatsDailyUpdate(ctx context.Context, metrics model.StatsMetrics) error {
	statsRestoreLock.RLock()
	today := time.Now().Format("20060102")

	statsDailyCacheLock.Lock()
	if statsDailyCache.Date == today {
		statsDailyCache.StatsMetrics.Add(metrics)
		statsDailyCacheLock.Unlock()
		statsRestoreLock.RUnlock()
		return nil
	}

	prevDaily := statsDailyCache
	generation := statsDailyGeneration
	statsDailyCache = model.StatsDaily{Date: today}
	statsDailyCache.StatsMetrics.Add(metrics)
	statsDailyCacheLock.Unlock()
	// 恢复先获取持久化锁，不能持有读锁等待跨日落库。
	statsRestoreLock.RUnlock()

	return statsSaveDBWithDailyOverride(ctx, prevDaily, generation)
}

func StatsTotalUpdate(metrics model.StatsMetrics) error {
	statsRestoreLock.RLock()
	defer statsRestoreLock.RUnlock()
	statsTotalCacheLock.Lock()
	defer statsTotalCacheLock.Unlock()
	if statsTotalCache.ID == 0 {
		statsTotalCache.ID = 1
	}
	statsTotalCache.StatsMetrics.Add(metrics)
	return nil
}

func StatsChannelUpdate(channelID int, metrics model.StatsMetrics, names ...string) error {
	statsRestoreLock.RLock()
	defer statsRestoreLock.RUnlock()
	channel, _ := channelCache.Get(channelID)
	if channel.Name == "" && len(names) > 0 {
		channel.Name = names[0]
	}
	statsChannelCache.Update(channelID, func(channelCache model.StatsChannel, ok bool) model.StatsChannel {
		if !ok {
			channelCache = model.StatsChannel{ChannelID: channelID, HistoryID: rand.Text()}
		}
		if channel.Name != "" {
			channelCache.Name = channel.Name
		}
		channelCache.StatsMetrics.Add(metrics)
		return channelCache
	})
	statsChannelCacheNeedUpdateLock.Lock()
	statsChannelCacheNeedUpdate[channelID] = struct{}{}
	statsChannelCacheNeedUpdateLock.Unlock()
	for count := int64(0); count < metrics.RequestSuccess; count++ {
		StatsChannelRecentRecord(channelID, true)
	}
	for count := int64(0); count < metrics.RequestFailed; count++ {
		StatsChannelRecentRecord(channelID, false)
	}
	return nil
}

func StatsHourlyUpdate(metrics model.StatsMetrics) error {
	statsRestoreLock.RLock()
	defer statsRestoreLock.RUnlock()
	now := time.Now()
	nowHour := now.Hour()
	todayDate := time.Now().Format("20060102")

	statsHourlyCacheLock.Lock()
	defer statsHourlyCacheLock.Unlock()

	if statsHourlyCache[nowHour].Date != todayDate {
		statsHourlyCache[nowHour] = model.StatsHourly{
			Hour: nowHour,
			Date: todayDate,
		}
	}

	statsHourlyCache[nowHour].StatsMetrics.Add(metrics)
	return nil
}

func StatsModelUpdate(stats model.StatsModel) error {
	statsRestoreLock.RLock()
	defer statsRestoreLock.RUnlock()
	statsModelCache.Update(stats.ID, func(modelCache model.StatsModel, ok bool) model.StatsModel {
		if !ok {
			modelCache = model.StatsModel{
				ID:        stats.ID,
				Name:      stats.Name,
				ChannelID: stats.ChannelID,
			}
		}
		if modelCache.Name == "" && stats.Name != "" {
			modelCache.Name = stats.Name
		}
		if modelCache.ChannelID == 0 && stats.ChannelID != 0 {
			modelCache.ChannelID = stats.ChannelID
		}
		modelCache.StatsMetrics.Add(stats.StatsMetrics)
		return modelCache
	})
	statsModelCacheNeedUpdateLock.Lock()
	statsModelCacheNeedUpdate[stats.ID] = struct{}{}
	statsModelCacheNeedUpdateLock.Unlock()
	return nil
}

func StatsModelNameUpdate(modelName string, channelID int, metrics model.StatsMetrics) error {
	modelName = strings.TrimSpace(modelName)
	if modelName == "" {
		return nil
	}
	return StatsModelUpdate(model.StatsModel{
		ID:           statsModelNameID(modelName),
		Name:         modelName,
		ChannelID:    channelID,
		StatsMetrics: metrics,
	})
}

func statsModelNameID(modelName string) int {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(strings.ToLower(strings.TrimSpace(modelName))))
	id := int(hash.Sum32() & 0x7fffffff)
	if id == 0 {
		return 1
	}
	return id
}

func StatsModelList() []model.StatsModel {
	models := make([]model.StatsModel, 0, statsModelCache.Len())
	for _, value := range statsModelCache.GetAll() {
		models = append(models, value)
	}
	return models
}

func StatsAPIKeyUpdate(apiKeyID int, metrics model.StatsMetrics) error {
	statsRestoreLock.RLock()
	defer statsRestoreLock.RUnlock()
	statsAPIKeyCache.Update(apiKeyID, func(apiKeyCache model.StatsAPIKey, ok bool) model.StatsAPIKey {
		if !ok {
			apiKeyCache = model.StatsAPIKey{APIKeyID: apiKeyID}
		}
		apiKeyCache.StatsMetrics.Add(metrics)
		return apiKeyCache
	})
	statsAPIKeyCacheNeedUpdateLock.Lock()
	statsAPIKeyCacheNeedUpdate[apiKeyID] = struct{}{}
	statsAPIKeyCacheNeedUpdateLock.Unlock()
	return nil
}

// StatsChannelList 与渠道配置生命周期独立，删除渠道不清理历史。
func StatsChannelList() []model.StatsChannel {
	rows := make([]model.StatsChannel, 0, statsChannelCache.Len())
	for _, row := range statsChannelCache.GetAll() {
		if row.RequestSuccess == 0 && row.RequestFailed == 0 && row.InputToken == 0 && row.OutputToken == 0 {
			continue
		}
		if row.Name == "" {
			row.Name = fmt.Sprintf("#%d", row.ChannelID)
		}
		rows = append(rows, row)
	}
	return rows
}

func StatsAPIKeyDel(id int) error {
	statsAPIKeyCache.Del(id)
	statsAPIKeyCacheNeedUpdateLock.Lock()
	delete(statsAPIKeyCacheNeedUpdate, id)
	statsAPIKeyCacheNeedUpdateLock.Unlock()
	return db.GetDB().Where("api_key_id = ?", id).Delete(&model.StatsAPIKey{}).Error
}

func StatsTotalGet() model.StatsTotal {
	statsTotalCacheLock.RLock()
	defer statsTotalCacheLock.RUnlock()
	return statsTotalCache
}

func StatsTodayGet() model.StatsDaily {
	statsDailyCacheLock.RLock()
	defer statsDailyCacheLock.RUnlock()
	return statsDailyCache
}

func StatsChannelGet(id int) model.StatsChannel {
	stats, ok := statsChannelCache.Get(id)
	if !ok {
		return model.StatsChannel{ChannelID: id}
	}
	return stats
}

func StatsAPIKeyGet(id int) model.StatsAPIKey {
	stats, ok := statsAPIKeyCache.Get(id)
	if !ok {
		tmp := model.StatsAPIKey{
			APIKeyID: id,
		}
		statsAPIKeyCache.Set(id, tmp)
		statsAPIKeyCacheNeedUpdateLock.Lock()
		statsAPIKeyCacheNeedUpdate[id] = struct{}{}
		statsAPIKeyCacheNeedUpdateLock.Unlock()
		return tmp
	}
	return stats
}

func StatsAPIKeyList() []model.StatsAPIKey {
	apiKeys := make([]model.StatsAPIKey, 0, statsAPIKeyCache.Len())
	for _, v := range statsAPIKeyCache.GetAll() {
		apiKeys = append(apiKeys, v)
	}
	return apiKeys
}

func StatsHourlyGet() []model.StatsHourly {
	now := time.Now()
	currentHour := now.Hour()
	todayDate := time.Now().Format("20060102")

	statsHourlyCacheLock.RLock()
	defer statsHourlyCacheLock.RUnlock()

	result := make([]model.StatsHourly, 0, currentHour+1)

	for hour := 0; hour <= currentHour; hour++ {
		if statsHourlyCache[hour].Date == todayDate {
			result = append(result, statsHourlyCache[hour])
		} else {
			result = append(result, model.StatsHourly{
				Hour: hour,
				Date: todayDate,
			})
		}
	}

	return result
}

func StatsGetDaily(ctx context.Context) ([]model.StatsDaily, error) {
	var statsDaily []model.StatsDaily
	result := db.GetDB().WithContext(ctx).Find(&statsDaily)
	if result.Error != nil {
		return nil, result.Error
	}
	return statsDaily, nil
}

// StatsClear resets every aggregate statistics table and its in-memory cache.
// Relay logs and application configuration are intentionally preserved.
func StatsClear(ctx context.Context) error {
	statsPersistenceLock.Lock()
	defer statsPersistenceLock.Unlock()

	dbConn := db.GetDB().WithContext(ctx)
	if err := dbConn.Transaction(func(tx *gorm.DB) error {
		for _, value := range []interface{}{
			&model.StatsTotal{},
			&model.StatsDaily{},
			&model.StatsHourly{},
			&model.StatsChannel{},
			&model.StatsModel{},
			&model.StatsAPIKey{},
			&model.StatsSiteModelHourly{},
		} {
			if err := tx.Where("1 = 1").Unscoped().Delete(value).Error; err != nil {
				return err
			}
		}
		return tx.Create(&model.StatsTotal{ID: 1}).Error
	}); err != nil {
		return err
	}

	today := time.Now().Format("20060102")
	statsTotalCacheLock.Lock()
	statsTotalCache = model.StatsTotal{ID: 1}
	statsTotalCacheLock.Unlock()
	statsDailyCacheLock.Lock()
	statsDailyGeneration++
	statsDailyCache = model.StatsDaily{Date: today}
	statsDailyCacheLock.Unlock()
	statsHourlyCacheLock.Lock()
	statsHourlyCache = [24]model.StatsHourly{}
	statsHourlyCacheLock.Unlock()

	statsChannelCache.Clear()
	statsChannelCacheNeedUpdateLock.Lock()
	statsChannelCacheNeedUpdate = make(map[int]struct{})
	statsChannelCacheNeedUpdateLock.Unlock()
	statsModelCache.Clear()
	statsModelCacheNeedUpdateLock.Lock()
	statsModelCacheNeedUpdate = make(map[int]struct{})
	statsModelCacheNeedUpdateLock.Unlock()
	statsAPIKeyCache.Clear()
	statsAPIKeyCacheNeedUpdateLock.Lock()
	statsAPIKeyCacheNeedUpdate = make(map[int]struct{})
	statsAPIKeyCacheNeedUpdateLock.Unlock()

	pendingDailyOverridesLock.Lock()
	pendingDailyOverrides = nil
	pendingDailyOverridesLock.Unlock()
	siteModelHourlyCacheLock.Lock()
	siteModelHourlyCache = make(map[siteModelHourlyKey]*model.StatsSiteModelHourly)
	siteModelHourlyCacheLock.Unlock()

	return nil
}

func statsRefreshCache(ctx context.Context) error {
	dbConn := db.GetDB().WithContext(ctx)
	today := time.Now().Format("20060102")

	var loadedDaily model.StatsDaily
	result := dbConn.Last(&loadedDaily)
	if result.Error != nil && !errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return fmt.Errorf("failed to get daily stats: %v", result.Error)
	}
	if result.RowsAffected == 0 || loadedDaily.Date != today {
		loadedDaily = model.StatsDaily{Date: today}
	}

	var loadedTotal model.StatsTotal
	result = dbConn.First(&loadedTotal)
	if result.Error != nil && !errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return fmt.Errorf("failed to get total stats: %v", result.Error)
	}
	if result.RowsAffected == 0 {
		loadedTotal = model.StatsTotal{ID: 1}
	} else if loadedTotal.ID == 0 {
		loadedTotal.ID = 1
	}

	var loadedChannels []model.StatsChannel
	result = dbConn.Find(&loadedChannels)
	if result.Error != nil {
		return fmt.Errorf("failed to get channels: %v", result.Error)
	}

	var loadedHourly []model.StatsHourly
	result = dbConn.Find(&loadedHourly)
	if result.Error != nil {
		return fmt.Errorf("failed to get hourly stats: %v", result.Error)
	}

	statsDailyCacheLock.Lock()
	statsDailyCache = loadedDaily
	statsDailyCacheLock.Unlock()

	statsTotalCacheLock.Lock()
	statsTotalCache = loadedTotal
	statsTotalCacheLock.Unlock()

	statsChannelCache.Clear()
	statsChannelCacheNeedUpdateLock.Lock()
	statsChannelCacheNeedUpdate = make(map[int]struct{})
	statsChannelCacheNeedUpdateLock.Unlock()
	for _, v := range loadedChannels {
		changed := false
		if v.Name == "" {
			if channel, ok := channelCache.Get(v.ChannelID); ok {
				v.Name = channel.Name
				changed = true
			}
		}
		if v.HistoryID == "" {
			v.HistoryID = rand.Text()
			changed = true
		}
		statsChannelCache.Set(v.ChannelID, v)
		if changed {
			statsChannelCacheNeedUpdateLock.Lock()
			statsChannelCacheNeedUpdate[v.ChannelID] = struct{}{}
			statsChannelCacheNeedUpdateLock.Unlock()
		}
	}

	var loadedAPIKeys []model.StatsAPIKey
	result = dbConn.Find(&loadedAPIKeys)
	if result.Error != nil {
		return fmt.Errorf("failed to get api key stats: %v", result.Error)
	}

	statsAPIKeyCache.Clear()
	statsAPIKeyCacheNeedUpdateLock.Lock()
	statsAPIKeyCacheNeedUpdate = make(map[int]struct{})
	statsAPIKeyCacheNeedUpdateLock.Unlock()
	for _, v := range loadedAPIKeys {
		statsAPIKeyCache.Set(v.APIKeyID, v)
	}

	statsHourlyCacheLock.Lock()
	statsHourlyCache = [24]model.StatsHourly{}
	for _, v := range loadedHourly {
		if v.Hour >= 0 && v.Hour < 24 {
			statsHourlyCache[v.Hour] = v
		}
	}
	statsHourlyCacheLock.Unlock()

	var loadedModels []model.StatsModel
	result = dbConn.Find(&loadedModels)
	if result.Error != nil {
		return fmt.Errorf("failed to get model stats: %v", result.Error)
	}
	statsModelCache.Clear()
	statsModelCacheNeedUpdateLock.Lock()
	statsModelCacheNeedUpdate = make(map[int]struct{})
	statsModelCacheNeedUpdateLock.Unlock()
	for _, value := range loadedModels {
		statsModelCache.Set(value.ID, value)
	}

	return nil
}
