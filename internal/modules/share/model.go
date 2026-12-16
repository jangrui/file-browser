// Package share 实现公开链接、受限访问与内部共享。
package share

import (
	"time"

	"github.com/google/uuid"
)

// 公开链接访问模式。
const (
	ModeReadOnly  = "read_only"
	ModeUpload    = "upload"
	ModeReadWrite = "read_write"
)

// 公开链接记录。密码仅保存 Argon2id 哈希；访问凭据只保存摘要。
type Link struct {
	ID             string     `gorm:"primaryKey;size:64" json:"id"`
	TokenHash      string     `gorm:"size:64;uniqueIndex;not null" json:"-"`
	TokenEncrypted string     `gorm:"size:1024" json:"-"`
	OwnerID        uint       `gorm:"index;not null" json:"owner_id"`
	OwnerUsername  string     `gorm:"size:128;not null" json:"owner_username"`
	Path           string     `gorm:"size:4096;not null" json:"path"`
	Name           string     `gorm:"size:255" json:"name"`
	Mode           string     `gorm:"size:16;not null" json:"mode"`
	PasswordHash   string     `gorm:"size:255" json:"-"`
	ExpiresAt      *time.Time `gorm:"index" json:"expires_at,omitempty"`
	MaxDownloads   int64      `json:"max_downloads"` // 0 不限
	Downloads      int64      `json:"downloads"`
	IPRules        string     `gorm:"size:4096" json:"ip_rules,omitempty"`
	Emails         string     `gorm:"size:8192" json:"emails,omitempty"` // 逗号分隔白名单
	RequireOTP     bool       `json:"require_otp"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

// TableName 固定表名，避免与其他模块模型冲突。
func (Link) TableName() string { return "share_links" }

// 访问会话。SecretHash 存随机凭据摘要，PasswordOK / EmailOK 分别记录两项校验状态。
type Session struct {
	ID         string    `gorm:"primaryKey;size:64" json:"id"`
	LinkID     string    `gorm:"size:64;index;not null" json:"link_id"`
	SecretHash string    `gorm:"size:64;not null" json:"-"`
	IP         string    `gorm:"size:64" json:"ip"`
	PasswordOK bool      `json:"password_ok"`
	EmailOK    bool      `json:"email_ok"`
	Email      string    `gorm:"size:255" json:"email,omitempty"`
	ExpiresAt  time.Time `gorm:"index;not null" json:"expires_at"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// TableName 固定表名。
func (Session) TableName() string { return "share_sessions" }

// OTP 记录只存验证码的 HMAC 摘要；同一邮箱短时间限次。
type Challenge struct {
	ID        uint      `gorm:"primaryKey" json:"id"`
	LinkID    string    `gorm:"size:64;index;not null" json:"link_id"`
	Email     string    `gorm:"size:255;not null" json:"email"`
	IP        string    `gorm:"size:64;not null" json:"ip"`
	CodeHash  string    `gorm:"size:64;not null" json:"-"`
	Attempts  int       `json:"attempts"`
	SentCount int       `json:"sent_count"`
	ExpiresAt time.Time `gorm:"index;not null" json:"expires_at"`
	ResendAt  time.Time `json:"resend_at"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// TableName 固定表名。
func (Challenge) TableName() string { return "share_otp_challenges" }

// 内部共享目标类型。
const (
	TargetUser   = "user"
	TargetGroup  = "group"
	TargetPublic = "public"
)

// InternalShare 记录一次目录/文件复制共享，路径均为虚拟路径，不含用户 OS 路径。
type InternalShare struct {
	ID            uint      `gorm:"primaryKey" json:"id"`
	OwnerID       uint      `gorm:"index;not null" json:"owner_id"`
	OwnerUsername string    `gorm:"size:128;not null" json:"owner_username"`
	SourcePath    string    `gorm:"size:4096;not null" json:"source_path"`
	TargetPath    string    `gorm:"size:4096;not null" json:"target_path"`
	Name          string    `gorm:"size:255;not null" json:"name"`
	Target        string    `gorm:"size:16;not null" json:"target"`
	TargetID      uint      `json:"target_id,omitempty"`
	IsDir         bool      `json:"is_dir"`
	CreatedAt     time.Time `json:"created_at"`
}

// TableName 固定表名。
func (InternalShare) TableName() string { return "share_internal" }

func newID() string { return uuid.NewString() }
