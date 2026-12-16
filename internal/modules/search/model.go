package search

import "time"

// PathHistory 记录用户最近访问的目录路径，并按用户和空间隔离。
type PathHistory struct {
	ID        uint      `gorm:"primaryKey" json:"id"`
	UserID    uint      `gorm:"not null;uniqueIndex:idx_search_history_dedupe,priority:1;index:idx_search_history_recent,priority:1" json:"user_id"`
	Mount     string    `gorm:"size:255;not null;uniqueIndex:idx_search_history_dedupe,priority:2;index:idx_search_history_recent,priority:2" json:"mount"`
	PathHash  string    `gorm:"size:64;not null;uniqueIndex:idx_search_history_dedupe,priority:3" json:"-"`
	Path      string    `gorm:"type:text;not null" json:"path"`
	UsedAt    time.Time `gorm:"not null;index:idx_search_history_recent,priority:3" json:"used_at"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// TableName 避免与其他模块的模型表名混淆。
func (PathHistory) TableName() string { return "search_path_histories" }

type historyView struct {
	ID     uint      `json:"id"`
	Mount  string    `json:"mount"`
	Path   string    `json:"path"`
	UsedAt time.Time `json:"used_at"`
}
