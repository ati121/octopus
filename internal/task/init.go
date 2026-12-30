package task

import (
	"context"
	"sync"
	"time"

	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/bestruirui/octopus/internal/relay"
	"github.com/bestruirui/octopus/internal/utils/log"
)

const (
	TaskStatsSave         = "stats_save"
	TaskSyncLLM           = "sync_llm"
	TaskCleanLLM          = "clean_llm"
	TaskLineRecovery      = "channel_line_recovery"
	TaskUpstreamKeepAlive = "upstream_keep_alive"
	TaskSiteSync          = "site_sync"
	TaskSiteCheckin       = "site_checkin"
	TaskWSAffinityCleanup = "ws_affinity_cleanup"
	TaskVideoCleanup      = "video_task_cleanup"
	TaskVideoTracking     = "video_task_tracking"
)

var scheduleMu sync.Mutex

// 启动和在线修改共用注册名与时间单位。重新启用只恢复周期，不额外执行启动任务。
func RefreshInterval(key model.SettingKey) {
	scheduleMu.Lock()
	defer scheduleMu.Unlock()
	configureInterval(key, false)
}

func configureInterval(key model.SettingKey, startup bool) {
	name, unit := string(key), time.Hour
	var fn func()
	switch key {
	case model.SettingKeySyncLLMInterval:
		fn = SyncModelsTask
	case model.SettingKeySiteSyncInterval:
		fn = SiteSyncTask
	case model.SettingKeySiteCheckinInterval:
		fn = SiteCheckinTask
	case model.SettingKeyStatsSaveInterval:
		name, unit, fn = TaskStatsSave, time.Minute, op.StatsSaveDBTask
	default:
		return
	}
	n, err := op.SettingGetInt(key)
	if err != nil || n < 0 || n > int((1<<63-1)/unit) || (key == model.SettingKeyStatsSaveInterval && n == 0) {
		// 损坏的同步设置保持停用；统计始终按有效周期保存。
		n = 0
		if key == model.SettingKeyStatsSaveInterval {
			n = 10
		}
		log.Warnf("invalid interval for %s, using %v", key, time.Duration(n)*unit)
	}
	interval := time.Duration(n) * unit
	tasksMu.RLock()
	entry := tasks[name]
	tasksMu.RUnlock()
	if entry != nil {
		Update(name, interval)
	} else if interval > 0 {
		Register(name, interval, startup && unit == time.Hour, fn)
	}
}

func Init() {
	Register(TaskVideoTracking, 5*time.Second, false, relay.PollPendingVideos)
	Register(TaskLineRecovery, 10*time.Second, false, ChannelRecoveryTask)
	// Leave headroom before common 60s gateway idle timeouts, even if a tick
	// arrives just before the 45s activity threshold.
	Register(TaskUpstreamKeepAlive, 10*time.Second, false, ChannelKeepAliveTask)

	scheduleMu.Lock()
	for _, key := range []model.SettingKey{model.SettingKeySyncLLMInterval, model.SettingKeySiteSyncInterval, model.SettingKeySiteCheckinInterval, model.SettingKeyStatsSaveInterval} {
		configureInterval(key, true)
	}
	scheduleMu.Unlock()
	Register(TaskVideoCleanup, time.Hour, false, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := op.VideoTaskCleanup(ctx, time.Now()); err != nil {
			log.Warnf("video task cleanup failed: %v", err)
		}
	})
	Register(TaskWSAffinityCleanup, 10*time.Minute, false, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		deleted, err := op.WSResponseAffinityCleanup(ctx, time.Now())
		if err != nil {
			log.Warnf("ws response affinity cleanup failed: %v", err)
			return
		}
		if deleted > 0 {
			log.Debugf("ws response affinity cleanup removed %d expired rows", deleted)
		}
	})

	// 注册被动离群退役(POR)任务（默认间隔 2 分钟，总开关在任务内判断）
	outlierIntervalMinutes, err := op.SettingGetInt(model.SettingKeyOutlierRetireInterval)
	if err != nil || outlierIntervalMinutes <= 0 {
		outlierIntervalMinutes = 2
	}
	Register(string(model.SettingKeyOutlierRetireInterval), time.Duration(outlierIntervalMinutes)*time.Minute, false, SiteOutlierRetireTask)
}
