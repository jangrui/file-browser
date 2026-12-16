package audit

import (
	"encoding/json"
	"strings"
	"time"
	"unicode"

	"gorm.io/gorm"
)

// Entry 是一条持久化的审计日志。
type Entry struct {
	ID            uint      `gorm:"primaryKey" json:"id"`
	EventID       string    `gorm:"size:64;index" json:"event_id"`
	Type          string    `gorm:"size:64;index;not null" json:"type"`
	Time          time.Time `gorm:"index;not null" json:"time"`
	Username      string    `gorm:"size:128;index" json:"username,omitempty"`
	UserID        uint      `gorm:"index" json:"user_id,omitempty"`
	Protocol      string    `gorm:"size:32;index" json:"protocol,omitempty"`
	IP            string    `gorm:"size:64;index" json:"ip,omitempty"`
	VirtualPath   string    `gorm:"type:text" json:"virtual_path,omitempty"`
	TargetPath    string    `gorm:"type:text" json:"target_path,omitempty"`
	Size          int64     `json:"size"`
	Status        string    `gorm:"size:32;index" json:"status,omitempty"`
	Error         string    `gorm:"type:text" json:"error,omitempty"`
	ExtraJSON     string    `gorm:"column:extra;type:text" json:"-"`
	RequestPath   string    `gorm:"size:1024;index" json:"request_path,omitempty"`
	RequestMethod string    `gorm:"size:16" json:"request_method,omitempty"`
	RequestStatus int       `json:"request_status,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}

func (Entry) TableName() string { return "audit_entries" }

type auditView struct {
	ID            uint           `json:"id"`
	EventID       string         `json:"event_id"`
	Type          string         `json:"type"`
	Time          time.Time      `json:"time"`
	Username      string         `json:"username,omitempty"`
	UserID        uint           `json:"user_id,omitempty"`
	Protocol      string         `json:"protocol,omitempty"`
	IP            string         `json:"ip,omitempty"`
	VirtualPath   string         `json:"virtual_path,omitempty"`
	TargetPath    string         `json:"target_path,omitempty"`
	Size          int64          `json:"size"`
	Status        string         `json:"status,omitempty"`
	Error         string         `json:"error,omitempty"`
	Extra         map[string]any `json:"extra,omitempty"`
	RequestPath   string         `json:"request_path,omitempty"`
	RequestMethod string         `json:"request_method,omitempty"`
	RequestStatus int            `json:"request_status,omitempty"`
	CreatedAt     time.Time      `json:"created_at"`
}

type auditFilter struct {
	User     string
	Type     string
	Protocol string
	Path     string
	IP       string
	Status   string
	From     *time.Time
	To       *time.Time
}

func (f auditFilter) apply(query *gorm.DB) *gorm.DB {
	query = query.Model(&Entry{})
	if f.User != "" {
		query = query.Where("username LIKE ?", "%"+f.User+"%")
	}
	if f.Type != "" {
		query = query.Where("type = ?", f.Type)
	}
	if f.Protocol != "" {
		query = query.Where("protocol = ?", f.Protocol)
	}
	if f.Path != "" {
		pattern := "%" + f.Path + "%"
		query = query.Where("virtual_path LIKE ? OR target_path LIKE ? OR request_path LIKE ?", pattern, pattern, pattern)
	}
	if f.IP != "" {
		query = query.Where("ip = ?", f.IP)
	}
	if f.Status != "" {
		query = query.Where("status = ?", f.Status)
	}
	if f.From != nil {
		query = query.Where("time >= ?", *f.From)
	}
	if f.To != nil {
		query = query.Where("time <= ?", *f.To)
	}
	return query
}

func viewFromEntry(entry Entry) (auditView, error) {
	extra := map[string]any{}
	if strings.TrimSpace(entry.ExtraJSON) != "" {
		if err := json.Unmarshal([]byte(entry.ExtraJSON), &extra); err != nil {
			return auditView{}, err
		}
	}
	return auditView{
		ID:            entry.ID,
		EventID:       entry.EventID,
		Type:          entry.Type,
		Time:          entry.Time,
		Username:      entry.Username,
		UserID:        entry.UserID,
		Protocol:      entry.Protocol,
		IP:            entry.IP,
		VirtualPath:   entry.VirtualPath,
		TargetPath:    entry.TargetPath,
		Size:          entry.Size,
		Status:        entry.Status,
		Error:         entry.Error,
		Extra:         extra,
		RequestPath:   entry.RequestPath,
		RequestMethod: entry.RequestMethod,
		RequestStatus: entry.RequestStatus,
		CreatedAt:     entry.CreatedAt,
	}, nil
}

func sanitizeCSV(value string) string {
	if value == "" {
		return ""
	}
	trimmed := strings.TrimLeftFunc(value, func(char rune) bool {
		return unicode.IsSpace(char) || unicode.In(char, unicode.Cf)
	})
	if trimmed == "" {
		return value
	}
	first, _ := utf8FirstRune(trimmed)
	if first == '=' || first == '+' || first == '-' || first == '@' || unicode.IsControl(first) {
		return "'" + value
	}
	return value
}

func utf8FirstRune(value string) (rune, int) {
	for _, char := range value {
		return char, len(string(char))
	}
	return 0, 0
}
