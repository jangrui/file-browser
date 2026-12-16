// Package dataexchange 实现跨实例文件归集：按持久任务通过 TUS 上传到远端，
// 校验远端完整 SHA256 后记录回执，可选安全清理源文件。
package dataexchange

import (
	"time"
)

// TableName 固定数据交换模块表名，避免泛型推断表名与其他模块冲突。
func (Job) TableName() string { return "data_exchange_jobs" }

// TableName 固定执行记录表名。
func (Run) TableName() string { return "data_exchange_runs" }

// TableName 固定文件回执表名。
func (Item) TableName() string { return "data_exchange_items" }

// Job 是持久化归集任务配置。API Key 永远只保存在 KeyRef 指向的加密设置中。
type Job struct {
	Revision       uint       `gorm:"not null;default:1" json:"revision"`
	ID             uint       `gorm:"primaryKey" json:"id"`
	Name           string     `gorm:"size:128;uniqueIndex;not null" json:"name"`
	Enabled        bool       `gorm:"not null;default:true" json:"enabled"`
	SourceUserID   uint       `gorm:"column:source_user_id;index;not null" json:"source_user_id"`
	SourceRoot     string     `gorm:"size:4096;not null" json:"source_root"`
	TargetBaseURL  string     `gorm:"column:target_base_url;size:2048;not null" json:"target_base_url"`
	TargetRoot     string     `gorm:"size:4096;not null" json:"target_root"`
	VersionPrefix  string     `gorm:"column:version_prefix;size:64;not null;default:dx" json:"version_prefix"`
	Cron           string     `gorm:"size:128" json:"cron,omitempty"`
	NextRunAt      *time.Time `gorm:"index" json:"next_run_at,omitempty"`
	ChunkSize      int64      `gorm:"not null;default:4194304" json:"chunk_size"`
	RateLimit      int64      `gorm:"column:rate_limit;not null;default:0" json:"rate_limit"`
	CleanupEnabled bool       `gorm:"column:cleanup_enabled;not null;default:false" json:"cleanup_enabled"`
	RetentionDays  int        `gorm:"column:retention_days;not null;default:0" json:"retention_days"`
	KeyRef         string     `gorm:"column:key_ref;size:191" json:"key_ref,omitempty"`
	HasKey         bool       `gorm:"column:has_key;not null;default:false" json:"has_key"`
	LastRunAt      *time.Time `json:"last_run_at,omitempty"`
	LastStatus     string     `gorm:"size:16" json:"last_status,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

// Run 是一次归集执行记录。
type Run struct {
	JobRevision   uint       `gorm:"not null;default:0" json:"job_revision"`
	ExecutionID   string     `gorm:"size:64" json:"-"`
	ID            uint       `gorm:"primaryKey" json:"id"`
	JobID         uint       `gorm:"index;not null;uniqueIndex:idx_data_exchange_active_job,where:status = 'pending' OR status = 'running'" json:"job_id"`
	Status        string     `gorm:"size:16;index;not null;default:pending" json:"status"`
	Scheduled     bool       `gorm:"not null;default:false" json:"scheduled"`
	VersionDir    string     `gorm:"column:version_dir;size:4096;not null" json:"version_dir"`
	TotalItems    int        `gorm:"column:total_items;not null;default:0" json:"total_items"`
	VerifiedItems int        `gorm:"column:verified_items;not null;default:0" json:"verified_items"`
	FailedItems   int        `gorm:"column:failed_items;not null;default:0" json:"failed_items"`
	DeletedItems  int        `gorm:"column:deleted_items;not null;default:0" json:"deleted_items"`
	ManifestReady bool       `gorm:"column:manifest_ready;not null;default:false" json:"manifest_ready"`
	Message       string     `gorm:"size:1024" json:"message,omitempty"`
	StartedAt     *time.Time `json:"started_at,omitempty"`
	FinishedAt    *time.Time `json:"finished_at,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

// Item 是一个源文件的持久化版本与远端回执。
type Item struct {
	ID           uint      `gorm:"primaryKey" json:"id"`
	RunID        uint      `gorm:"index;not null" json:"run_id"`
	JobID        uint      `gorm:"index;not null" json:"job_id"`
	SourcePath   string    `gorm:"column:source_path;size:4096;not null" json:"source_path"`
	RelativePath string    `gorm:"column:relative_path;size:4096;not null" json:"relative_path"`
	TargetDir    string    `gorm:"column:target_dir;size:4096;not null" json:"target_dir"`
	TargetPath   string    `gorm:"column:target_path;size:4096;not null" json:"target_path"`
	Size         int64     `gorm:"not null" json:"size"`
	ModTime      time.Time `gorm:"column:mod_time;not null" json:"mod_time"`
	SHA256       string    `gorm:"column:sha256;size:64;index" json:"sha256"`
	Status       string    `gorm:"size:16;index;not null;default:pending" json:"status"`
	UploadID     string    `gorm:"column:upload_id;size:255;index" json:"upload_id,omitempty"`
	UploadOffset int64     `gorm:"column:upload_offset;not null;default:0" json:"upload_offset"`
	UploadSHA256 string    `gorm:"column:upload_sha256;size:64" json:"upload_sha256,omitempty"`
	UploadSize   int64     `gorm:"column:upload_size;not null;default:0" json:"upload_size"`
	RemoteSHA256 string    `gorm:"column:remote_sha256;size:64" json:"remote_sha256,omitempty"`
	RemoteStatus bool      `gorm:"column:remote_status;not null;default:false" json:"remote_published"`
	Verified     bool      `gorm:"not null;default:false" json:"verified"`
	Error        string    `gorm:"size:1024" json:"error,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// 任务与执行状态。
const (
	StatusPending   = "pending"
	StatusRunning   = "running"
	StatusCanceled  = "canceled"
	StatusSucceeded = "succeeded"
	StatusPartial   = "partial"
	StatusFailed    = "failed"
	StatusVerified  = "verified"
	StatusUploading = "uploading"
	StatusVerifying = "verifying"
	StatusSkipped   = "skipped"
	StatusDeleted   = "deleted"
)
