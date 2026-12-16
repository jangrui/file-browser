package quota

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"
)

const (
	userKeyPrefix  = "user:"
	groupKeyPrefix = "group:"
)

// Usage is a persisted, rescan-based quota snapshot. Stale is intentionally
// fail-closed: writes are rejected until an administrator runs a full rescan.
type Usage struct {
	Key       string    `gorm:"primaryKey;size:191" json:"key"`
	Kind      string    `gorm:"size:16;index;not null" json:"kind"`
	SubjectID uint      `gorm:"index;not null" json:"subject_id"`
	Bytes     int64     `gorm:"not null;default:0" json:"bytes"`
	Files     int64     `gorm:"not null;default:0" json:"files"`
	Dirs      int64     `gorm:"not null;default:0" json:"dirs"`
	Stale     bool      `gorm:"not null;default:true;index" json:"stale"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (Usage) TableName() string { return "quota_usage" }

// Reservation accounts for writes that passed CheckWrite but have not yet
// produced a bus.Upload event. It is keyed by upload identity so the
// asynchronous completion event can finalize the same reservation.
type Reservation struct {
	Key           string    `gorm:"primaryKey;size:64"`
	UserID        uint      `gorm:"index;not null"`
	VirtualPath   string    `gorm:"size:4096;not null"`
	Protocol      string    `gorm:"size:32"`
	IP            string    `gorm:"size:128"`
	SessionID     string    `gorm:"size:255"`
	OldSize       int64     `gorm:"not null;default:0"`
	ExpectedBytes int64     `gorm:"not null;default:0"`
	KnownSize     bool      `gorm:"not null;default:false"`
	NewFile       bool      `gorm:"not null;default:false"`
	ExpiresAt     time.Time `gorm:"index;not null"`
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

func (Reservation) TableName() string { return "quota_reservation" }

// ReservationSubject maps one write reservation to the user and group quota
// rows it affects.
type ReservationSubject struct {
	ReservationKey string `gorm:"primaryKey;size:64"`
	SubjectKey     string `gorm:"primaryKey;size:191"`
	ExpectedBytes  int64  `gorm:"not null;default:0"`
	NewFile        bool   `gorm:"not null;default:false"`
}

func (ReservationSubject) TableName() string { return "quota_reservation_subject" }

type target struct {
	Key        string
	Kind       string
	ID         uint
	LimitBytes int64
	LimitFiles int64
}

func userKey(id uint) string  { return fmt.Sprintf("%s%d", userKeyPrefix, id) }
func groupKey(id uint) string { return fmt.Sprintf("%s%d", groupKeyPrefix, id) }

func reservationKey(userID uint, virtualPath, protocol, ip, sessionID string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d\x00%s\x00%s\x00%s\x00%s", userID, virtualPath, protocol, ip, sessionID)))
	return hex.EncodeToString(sum[:])
}

func eventSessionID(ev map[string]any) string {
	if ev == nil {
		return ""
	}
	v, _ := ev["session_id"].(string)
	return v
}

func anyValues[T any](values []T) []any {
	out := make([]any, len(values))
	for i := range values {
		out[i] = values[i]
	}
	return out
}
