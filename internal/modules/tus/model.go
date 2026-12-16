package tus

import "time"

// Upload 是持久化的 TUS 上传记录。分片数据只保存在共享临时目录，
// 完成后才通过 UserFS 发布到目标虚拟路径。
type Upload struct {
	ID                 string    `gorm:"primaryKey;size:64" json:"id"`
	UserID             uint      `gorm:"index;not null" json:"user_id"`
	Username           string    `gorm:"size:128;not null" json:"username"`
	VirtualPath        string    `gorm:"size:4096;not null" json:"virtual_path"`
	Filename           string    `gorm:"size:255;not null" json:"filename"`
	TempName           string    `gorm:"size:128;not null;uniqueIndex" json:"-"`
	Length             int64     `gorm:"not null" json:"length"`
	Offset             int64     `gorm:"not null;default:0" json:"offset"`
	NoReplace          bool      `gorm:"not null;default:false" json:"no_replace"`
	Metadata           string    `gorm:"type:text" json:"-"`
	ChecksumAlg        string    `gorm:"size:32" json:"checksum_algorithm,omitempty"`
	Checksum           string    `gorm:"size:256" json:"checksum,omitempty"`
	PublicationReceipt string    `gorm:"size:64" json:"-"`
	PublicationSHA256  string    `gorm:"size:64" json:"-"`
	ContentSHA256      string    `gorm:"size:64" json:"content_sha256,omitempty"`
	Published          bool      `gorm:"not null;default:false" json:"published"`
	PublicationStatus  string    `gorm:"size:16;not null;default:uploading;index" json:"publication_status"`
	PublicationError   string    `gorm:"size:512" json:"publication_error,omitempty"`
	ExpiresAt          time.Time `gorm:"index;not null" json:"expires_at"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// capacityReservation keeps declared upload bytes accounted for before the
// file is published. The row is deleted in the same transaction that marks
// publication complete, so a failed request cannot under-reserve the disk.
type capacityReservation struct {
	UploadID  string `gorm:"primaryKey;size:64"`
	Bytes     int64  `gorm:"not null"`
	CreatedAt time.Time
}
