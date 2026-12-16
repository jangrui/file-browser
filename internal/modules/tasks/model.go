package tasks

import "time"

// 任务状态。
const (
	StatusPending   = "pending"
	StatusRunning   = "running"
	StatusCompleted = "completed"
	StatusFailed    = "failed"
	StatusCanceled  = "canceled"
)

// Task 是按用户隔离的持久化任务记录。
type Task struct {
	ID        string    `gorm:"primaryKey;size:64" json:"id"`
	UserID    uint      `gorm:"index;not null" json:"user_id"`
	Type      string    `gorm:"size:32;not null;index" json:"type"`
	Status    string    `gorm:"size:16;not null;index;default:pending" json:"status"`
	Progress  int64     `json:"progress"`
	Total     int64     `json:"total"`
	Result    string    `gorm:"type:text" json:"result,omitempty"`
	Error     string    `gorm:"type:text" json:"error,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// TaskView 是 API 和 SSE 输出的任务快照。
type TaskView struct {
	ID        string         `json:"id"`
	UserID    uint           `json:"user_id"`
	Type      string         `json:"type"`
	Status    string         `json:"status"`
	Progress  int64          `json:"progress"`
	Total     int64          `json:"total"`
	Result    map[string]any `json:"result,omitempty"`
	Error     string         `json:"error,omitempty"`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
}

// terminal 判断任务是否已结束。
func terminal(status string) bool {
	switch status {
	case StatusCompleted, StatusFailed, StatusCanceled:
		return true
	default:
		return false
	}
}
