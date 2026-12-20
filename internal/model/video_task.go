package model

import "time"

// VideoTask 仅保存异步任务的路由。客户端持有上游 ID，表内不保存原始 ID、密钥或媒体。
type VideoTask struct {
	ID            uint64 `gorm:"primaryKey"`
	APIKeyID      int    `gorm:"not null;uniqueIndex:idx_video_task_owner"`
	TaskIDHash    string `gorm:"size:64;not null;uniqueIndex:idx_video_task_owner"`
	RequestModel  string `gorm:"not null"`
	UpstreamModel string `gorm:"not null"`
	ChannelID     int    `gorm:"not null"`
	ChannelKeyID  int    `gorm:"not null"`
	RouteHash     string `gorm:"size:64;not null"`
	ExpiresAt     int64  `gorm:"not null;index"`
	CreatedAt     time.Time
}
