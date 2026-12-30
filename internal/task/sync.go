package task

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bestruirui/octopus/internal/helper"
	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/bestruirui/octopus/internal/utils/diff"
	"github.com/bestruirui/octopus/internal/utils/log"
	"github.com/bestruirui/octopus/internal/utils/xstrings"
)

var (
	modelsSyncMu       sync.Mutex
	lastSyncModelsTime atomic.Pointer[time.Time]
	ErrSyncModelsBusy  = errors.New("channel sync already running")
)

type SyncModelsResult struct {
	Succeeded int `json:"succeeded"`
	Failed    int `json:"failed"`
}

// SyncModelsTask 同步模型任务
func SyncModelsTask() {
	if _, err := SyncModels(); err != nil {
		log.Warnf("sync models: %v", err)
	}
}

// SyncModels 也供手动触发使用；与定时器的注册锁独立，不排队重复执行。
func SyncModels() (SyncModelsResult, error) {
	var result SyncModelsResult
	if !modelsSyncMu.TryLock() {
		return result, ErrSyncModelsBusy
	}
	defer modelsSyncMu.Unlock()

	log.Debugf("sync models task started")
	startTime := time.Now()
	defer func() {
		log.Debugf("sync models task finished, sync time: %s", time.Since(startTime))
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	channels, err := op.ChannelList(ctx)
	if err != nil {
		log.Errorf("failed to list channels: %v", err)
		return result, err
	}
	for _, channel := range channels {
		if !channel.AutoSync {
			continue
		}
		fetchModels, err := helper.FetchModels(ctx, channel)
		if err != nil {
			result.Failed++
			log.Warnf("failed to fetch models for channel %s: %v", channel.Name, err)
			continue
		}
		oldModels := xstrings.SplitTrimCompact(",", channel.Model)
		newModels := xstrings.TrimCompact(fetchModels)
		deletedModels, addedModels := diff.Diff(oldModels, newModels)
		if len(deletedModels) > 0 || len(addedModels) > 0 {
			fetchModelStr := strings.Join(newModels, ",")
			updatedChannel, err := op.ChannelUpdate(&model.ChannelUpdateRequest{
				ID:    channel.ID,
				Model: &fetchModelStr,
			}, ctx)
			if err != nil {
				result.Failed++
				log.Errorf("failed to update channel %s: %v", channel.Name, err)
				continue
			}
			channel = *updatedChannel
		}
		// 每次成功同步都清理失效映射，也修复历史遗留条目；自定义模型仍然有效。
		if len(deletedModels) > 0 {
			log.Infof("deleted channel %s models: %v", channel.Name, deletedModels)
		}
		if err := op.GroupItemPruneUnavailableForChannel(channel, ctx); err != nil {
			result.Failed++
			log.Errorf("failed to prune group items for channel %s: %v", channel.Name, err)
			continue
		}

		// 自动分组使用最新模型快照；空的同步列表也可能包含自定义模型。
		if err := helper.ChannelAutoGroup(&channel, ctx); err != nil {
			result.Failed++
			continue
		}
		result.Succeeded++
	}
	if result.Succeeded > 0 {
		now := time.Now()
		lastSyncModelsTime.Store(&now)
	}
	return result, nil
}

func GetLastSyncModelsTime() time.Time {
	if last := lastSyncModelsTime.Load(); last != nil {
		return *last
	}
	return time.Time{}
}
