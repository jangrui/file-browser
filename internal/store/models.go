package store

import (
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// 用户角色。
const (
	RoleAdmin = "admin"
	RoleUser  = "user"
)

// 用户状态。
const (
	StatusActive   = "active"
	StatusDisabled = "disabled"
)

// 用户来源。
const (
	SourceLocal = "local"
	SourceOIDC  = "oidc"
	SourceLDAP  = "ldap"
)

// 挂载种类。
const (
	MountHome    = "home"
	MountGroup   = "group"
	MountPublic  = "public"
	MountDataset = "dataset"
	MountCustom  = "custom"
)

// 存储类型。
const (
	StorageLocal = "local"
	StorageS3    = "s3"
)

// User 用户。
type User struct {
	ID           uint   `gorm:"primaryKey" json:"id"`
	Username     string `gorm:"size:128;uniqueIndex;not null" json:"username"`
	DisplayName  string `gorm:"size:255" json:"display_name"`
	Email        string `gorm:"size:255;index" json:"email"`
	PasswordHash string `gorm:"size:255" json:"-"`
	Role         string `gorm:"size:16;not null;default:user" json:"role"`
	Status       string `gorm:"size:16;not null;default:active" json:"status"`
	// UID/GID 为 POSIX 属主；0 表示未设置（不 chown）。
	UID            int    `gorm:"column:uid" json:"uid"`
	GID            int    `gorm:"column:gid" json:"gid"`
	PrimaryGroupID *uint  `json:"primary_group_id"`
	QuotaBytes     int64  `json:"quota_bytes"` // 0 不限
	QuotaFiles     int64  `json:"quota_files"` // 0 不限
	Source         string `gorm:"size:16;not null;default:local" json:"source"`
	// ExternalID 外部身份标识（如 oidc 的 provider|sub）。
	ExternalID string `gorm:"size:255;index" json:"external_id,omitempty"`
	// Permissions 逗号分隔的权限位，"*" 表示全部；见 vfs.Perm。
	Permissions string `gorm:"size:255;not null;default:*" json:"permissions"`
	// TokenVersion 每次改密码/禁用时递增，使旧会话失效。
	TokenVersion    int        `gorm:"not null;default:0" json:"-"`
	FirstUploadAt   *time.Time `json:"first_upload_at,omitempty"`
	FirstDownloadAt *time.Time `json:"first_download_at,omitempty"`
	LastLoginAt     *time.Time `json:"last_login_at,omitempty"`
	Description     string     `gorm:"size:1024" json:"description"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

// IsAdmin 是否管理员。
func (u *User) IsAdmin() bool { return u != nil && u.Role == RoleAdmin }

// Active 是否可用。
func (u *User) Active() bool { return u != nil && u.Status == StatusActive }

// Group 用户组。
type Group struct {
	ID          uint      `gorm:"primaryKey" json:"id"`
	Name        string    `gorm:"size:128;uniqueIndex;not null" json:"name"`
	DisplayName string    `gorm:"size:255" json:"display_name"`
	GID         int       `gorm:"column:gid" json:"gid"`
	QuotaBytes  int64     `json:"quota_bytes"`
	QuotaFiles  int64     `json:"quota_files"`
	Source      string    `gorm:"size:16;not null;default:local" json:"source"`
	Description string    `gorm:"size:1024" json:"description"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// UserGroup 用户-组成员关系。
type UserGroup struct {
	UserID    uint      `gorm:"primaryKey" json:"user_id"`
	GroupID   uint      `gorm:"primaryKey;index" json:"group_id"`
	ReadOnly  bool      `json:"read_only"` // 只读成员
	IsAdmin   bool      `json:"is_admin"`  // 组管理员（组委派）
	CreatedAt time.Time `json:"created_at"`
}

// Membership 用户所在组的展开视图。
type Membership struct {
	GroupID     uint   `json:"group_id"`
	Name        string `json:"name"`
	DisplayName string `json:"display_name,omitempty"`
	GID         int    `gorm:"column:gid" json:"gid"`
	ReadOnly    bool   `json:"read_only"`
	IsAdmin     bool   `json:"is_admin"`
}

// Storage 存储后端实例。
type Storage struct {
	ID   uint   `gorm:"primaryKey" json:"id"`
	Name string `gorm:"size:128;uniqueIndex;not null" json:"name"`
	Type string `gorm:"size:32;not null" json:"type"` // local|s3|...
	// Config 后端配置 JSON。local: {"root": "/data"}；敏感字段由后端工厂自行用 SettingsStore 主密钥加解密。
	Config    JSON      `gorm:"type:text" json:"config"`
	IsPrimary bool      `json:"is_primary"`
	Enabled   bool      `gorm:"not null;default:true" json:"enabled"`
	OwnerID   *uint     `json:"owner_id,omitempty"` // 用户自配存储（如个人 S3）的属主，nil 为系统存储
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Grant 挂载授权项。
type Grant struct {
	Type     string `json:"type"` // user|group
	ID       uint   `json:"id"`
	ReadOnly bool   `json:"read_only"`
}

// Mount 用户可见的一级空间。
type Mount struct {
	ID   uint   `gorm:"primaryKey" json:"id"`
	Key  string `gorm:"size:128;uniqueIndex;not null" json:"key"` // 虚拟路径首段，如 home、groups、public、datasets、home@nfs2
	Kind string `gorm:"size:16;not null" json:"kind"`             // home|group|public|dataset|custom
	Name string `gorm:"size:255" json:"name"`                     // 显示名
	// StorageID 所在存储。
	StorageID uint `gorm:"index;not null" json:"storage_id"`
	// PathTemplate 后端内相对路径模板，占位符 {username} {uid} {group}。
	PathTemplate string `gorm:"size:1024;not null" json:"path_template"`
	// ReadOnly 对非管理员只读（public/dataset 默认 true）。
	ReadOnly bool `json:"read_only"`
	// RequireGrant 开启后仅 Grants 中的主体可见（dataset 授权开关、custom 挂载）。
	RequireGrant bool      `json:"require_grant"`
	Grants       GrantList `gorm:"type:text" json:"grants"`
	AutoCreate   bool      `json:"auto_create"` // 解析时自动创建目录
	Enabled      bool      `gorm:"not null;default:true" json:"enabled"`
	SortOrder    int       `json:"sort_order"`
	Description  string    `gorm:"size:1024" json:"description"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// Setting 键值设置（SettingsStore 的持久层）。
type Setting struct {
	Key       string    `gorm:"primaryKey;size:191" json:"key"`
	Value     string    `gorm:"type:text" json:"value"`
	Secret    bool      `json:"secret"`
	UpdatedAt time.Time `json:"updated_at"`
}

// SSHKey 用户 SSH 公钥（SFTP 公钥登录）。
type SSHKey struct {
	ID          uint       `gorm:"primaryKey" json:"id"`
	UserID      uint       `gorm:"index;not null" json:"user_id"`
	Name        string     `gorm:"size:255" json:"name"`
	PublicKey   string     `gorm:"type:text;not null" json:"public_key"`
	Fingerprint string     `gorm:"size:128;uniqueIndex;not null" json:"fingerprint"` // SHA256:...
	LastUsedAt  *time.Time `json:"last_used_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
}

// Lock 分布式锁记录。
type Lock struct {
	Name      string    `gorm:"primaryKey;size:191"`
	Owner     string    `gorm:"size:128;not null"`
	ExpiresAt time.Time `gorm:"index;not null"`
}

// AllModels 返回基础模型列表（AutoMigrate 使用）。
func AllModels() []any {
	return []any{&User{}, &Group{}, &UserGroup{}, &Storage{}, &Mount{}, &Setting{}, &SSHKey{}, &Lock{}}
}

// JSON 以文本列存储的原始 JSON。
type JSON json.RawMessage

// Value 实现 driver.Valuer。
func (j JSON) Value() (driver.Value, error) {
	if len(j) == 0 {
		return "{}", nil
	}
	return string(j), nil
}

// Scan 实现 sql.Scanner。
func (j *JSON) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*j = nil
	case string:
		*j = JSON(v)
	case []byte:
		*j = append(JSON(nil), v...)
	default:
		return fmt.Errorf("JSON 列类型不支持: %T", src)
	}
	return nil
}

// MarshalJSON 输出原始 JSON。
func (j JSON) MarshalJSON() ([]byte, error) {
	if len(j) == 0 {
		return []byte("{}"), nil
	}
	return []byte(j), nil
}

// UnmarshalJSON 保存原始 JSON。
func (j *JSON) UnmarshalJSON(b []byte) error {
	if !json.Valid(b) {
		return errors.New("无效的 JSON")
	}
	*j = append(JSON(nil), b...)
	return nil
}

// Decode 解码到 out。
func (j JSON) Decode(out any) error {
	if len(j) == 0 {
		return nil
	}
	return json.Unmarshal(j, out)
}

// MustJSON 编码任意值为 JSON（失败时返回 {}）。
func MustJSON(v any) JSON {
	b, err := json.Marshal(v)
	if err != nil {
		return JSON("{}")
	}
	return JSON(b)
}

// GrantList 授权列表（JSON 文本列）。
type GrantList []Grant

// Value 实现 driver.Valuer。
func (g GrantList) Value() (driver.Value, error) {
	if g == nil {
		return "[]", nil
	}
	b, err := json.Marshal(g)
	return string(b), err
}

// Scan 实现 sql.Scanner。
func (g *GrantList) Scan(src any) error {
	var b []byte
	switch v := src.(type) {
	case nil:
		*g = nil
		return nil
	case string:
		b = []byte(v)
	case []byte:
		b = v
	default:
		return fmt.Errorf("GrantList 列类型不支持: %T", src)
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		*g = nil
		return nil
	}
	return json.Unmarshal(b, g)
}
