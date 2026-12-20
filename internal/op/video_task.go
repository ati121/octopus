package op

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"github.com/bestruirui/octopus/internal/db"
	"github.com/bestruirui/octopus/internal/model"
	"gorm.io/gorm"
)

func videoTaskHash(id string) string {
	h := sha256.Sum256([]byte(id))
	return hex.EncodeToString(h[:])
}

// 只允许新增，避免不同上游返回相同 ID 时覆盖已有任务。
func VideoTaskCreate(ctx context.Context, id string, task model.VideoTask) error {
	task.TaskIDHash = videoTaskHash(id)
	return db.GetDB().WithContext(ctx).Create(&task).Error
}

func VideoTaskGet(ctx context.Context, owner int, id string) (*model.VideoTask, error) {
	var task model.VideoTask
	err := db.GetDB().WithContext(ctx).Where("api_key_id = ? AND task_id_hash = ? AND (expires_at = 0 OR expires_at > ?)", owner, videoTaskHash(id), time.Now().Unix()).Take(&task).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	return &task, err
}

// Existing jobs survive changes in group membership, but disabling a managed
// site or account must also stop access to its video tasks.
func VideoTaskChannel(ctx context.Context, task *model.VideoTask) (*model.Channel, error) {
	ch, err := ChannelGetForModel(task.ChannelID, task.UpstreamModel, ctx)
	if err != nil {
		return nil, err
	}
	_, managed, err := ChannelManagedBinding(ch.ID, ctx)
	if err != nil {
		return nil, err
	}
	if managed {
		available, err := managedChannelAvailabilityByChannelIDs([]int{ch.ID}, ctx)
		if err != nil {
			return nil, err
		}
		if !available[ch.ID] {
			return nil, errors.New("video task account disabled")
		}
	}
	return ch, nil
}

// 有些上游只在完成后的查询结果里提供 expires_at。
func VideoTaskSetExpiry(ctx context.Context, id uint64, expiry int64) error {
	return db.GetDB().WithContext(ctx).Model(&model.VideoTask{}).Where("id = ?", id).Update("expires_at", expiry).Error
}

func VideoTaskDelete(ctx context.Context, id uint64) error {
	return db.GetDB().WithContext(ctx).Delete(&model.VideoTask{}, id).Error
}

func VideoTaskCleanup(ctx context.Context, now time.Time) error {
	// 没有 expires_at 时保留可用任务，删除调用方或上游密钥后回收孤立记录。
	conn := db.GetDB().WithContext(ctx)
	return conn.Where("expires_at > 0 AND expires_at <= ?", now.Unix()).
		Or("api_key_id NOT IN (?)", conn.Model(&model.APIKey{}).Select("id")).
		Or("channel_key_id NOT IN (?)", conn.Model(&model.ChannelKey{}).Select("id")).
		Delete(&model.VideoTask{}).Error
}
