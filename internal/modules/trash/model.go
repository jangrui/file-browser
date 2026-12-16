// Package trash 提供同存储后端内的回收站软删除、恢复与永久删除。
package trash

import "time"

// Entry 是回收站条目。BackendPath、TrashPath 与 MountRoot 均为存储后端相对路径，
// 不保存宿主机/NFS 的绝对文件系统路径。
type Entry struct {
	ID            string    `gorm:"primaryKey;size:64" json:"id"`
	OwnerID       uint      `gorm:"index;not null" json:"owner_id"`
	OwnerUsername string    `gorm:"size:128;not null" json:"owner_username"`
	StorageID     uint      `gorm:"index;not null" json:"storage_id"`
	MountKey      string    `gorm:"size:255;not null" json:"mount_key"`
	MountRoot     string    `gorm:"size:4096;not null" json:"-"`
	BackendPath   string    `gorm:"size:4096;not null" json:"-"`
	TrashPath     string    `gorm:"size:4096;not null" json:"-"`
	VirtualPath   string    `gorm:"size:4096;not null" json:"path"`
	Name          string    `gorm:"size:255;not null" json:"name"`
	IsDir         bool      `json:"is_dir"`
	Size          int64     `json:"size"`
	DeletedAt     time.Time `gorm:"index;not null" json:"deleted_at"`
	CreatedAt     time.Time `json:"created_at"`
}

// TableName 固定表名。
func (Entry) TableName() string { return "trash_entries" }

// View 是不暴露后端相对路径的列表项。
type View struct {
	ID            string    `json:"id"`
	OwnerUsername string    `json:"owner_username"`
	Path          string    `json:"path"`
	Name          string    `json:"name"`
	IsDir         bool      `json:"is_dir"`
	Size          int64     `json:"size"`
	DeletedAt     time.Time `json:"deleted_at"`
}
