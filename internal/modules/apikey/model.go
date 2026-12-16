package apikey

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"gorm.io/gorm"

	"filebrowser/internal/core/errs"
)

const (
	ScopeRead  = "read"
	ScopeWrite = "write"

	tokenPrefix      = "fbk_"
	tokenRandomBytes = 32
)

// Key 是 API Key 的持久化记录；哈希之外不保存原始凭据。
type Key struct {
	ID         uint       `gorm:"primaryKey" json:"id"`
	UserID     uint       `gorm:"index;not null" json:"user_id"`
	Name       string     `gorm:"size:128;not null" json:"name"`
	Prefix     string     `gorm:"size:32;not null;index" json:"prefix"`
	Hash       string     `gorm:"size:64;uniqueIndex;not null" json:"-"`
	ScopeLevel string     `gorm:"column:scope;size:16;not null" json:"scope"`
	ExpiresAt  *time.Time `gorm:"index" json:"expires_at,omitempty"`
	RevokedAt  *time.Time `gorm:"index" json:"revoked_at,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
}

func (Key) TableName() string { return "api_keys" }

func (k *Key) active(now time.Time) bool {
	return k != nil && k.RevokedAt == nil && (k.ExpiresAt == nil || now.Before(*k.ExpiresAt))
}

func (k *Key) scopes() []string {
	if k == nil || k.ScopeLevel == "" {
		return []string{ScopeRead}
	}
	return []string{k.ScopeLevel}
}

func normalizeScope(value string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case ScopeRead, "read-only":
		return ScopeRead, nil
	case ScopeWrite, "readwrite", "read-write", "rw":
		return ScopeWrite, nil
	case "admin", "full":
		return "", errs.BadRequest("admin scope 不支持，请使用 read 或 write")
	default:
		return "", errs.BadRequest("API Key scope 只能是 read、write 或 admin")
	}
}

func normalizeScopes(values []string) (string, error) {
	if len(values) == 0 {
		return "", errs.BadRequest("API Key scope 不能为空")
	}
	hasRead := false
	hasWrite := false
	for _, value := range values {
		scope, err := normalizeScope(value)
		if err != nil {
			return "", err
		}
		if scope == ScopeWrite {
			hasWrite = true
		} else {
			hasRead = true
		}
	}
	if hasWrite {
		if hasRead || len(values) > 1 {
			return ScopeWrite, nil
		}
		return ScopeWrite, nil
	}
	return ScopeRead, nil
}

func validateKeyName(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errs.BadRequest("API Key 名称不能为空")
	}
	if !utf8.ValidString(value) || utf8.RuneCountInString(value) > 128 {
		return "", errs.BadRequest("API Key 名称无效或过长")
	}
	for _, char := range value {
		if char == 0 || unicode.IsControl(char) {
			return "", errs.BadRequest("API Key 名称包含非法字符")
		}
	}
	return value, nil
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func generateToken() (string, string, string, error) {
	raw := make([]byte, tokenRandomBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", "", "", err
	}
	token := tokenPrefix + base64.RawURLEncoding.EncodeToString(raw)
	prefix := token
	if len(prefix) > 12 {
		prefix = prefix[:12]
	}
	return token, prefix, hashToken(token), nil
}

func validTokenShape(token string) bool {
	if !strings.HasPrefix(token, tokenPrefix) {
		return false
	}
	expected := len(tokenPrefix) + base64.RawURLEncoding.EncodedLen(tokenRandomBytes)
	if len(token) != expected {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(token, tokenPrefix))
	return err == nil
}

func expiryFromRaw(raw []byte, expiresIn *string, now time.Time) (*time.Time, bool, error) {
	if len(raw) > 0 && expiresIn != nil {
		return nil, true, errs.BadRequest("expires_at 和 expires_in 只能提供一个")
	}
	if len(raw) > 0 {
		if string(raw) == "null" {
			return nil, true, nil
		}
		var value string
		if err := jsonUnmarshal(raw, &value); err != nil {
			return nil, true, errs.BadRequest("expires_at 必须是 RFC3339 时间字符串或 null")
		}
		expiry, err := parseExpiry(value, now)
		if err != nil {
			return nil, true, err
		}
		return expiry, true, nil
	}
	if expiresIn != nil {
		value := strings.TrimSpace(*expiresIn)
		if value == "" {
			return nil, true, errs.BadRequest("expires_in 不能为空")
		}
		duration, err := time.ParseDuration(value)
		if err != nil || duration <= 0 {
			return nil, true, errs.BadRequest("expires_in 必须是正的时间长度")
		}
		expiry := now.Add(duration)
		return &expiry, true, nil
	}
	return nil, false, nil
}

func parseExpiry(value string, now time.Time) (*time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, errs.BadRequest("expires_at 不能为空")
	}
	expiry, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return nil, errs.BadRequest("expires_at 必须是 RFC3339 时间")
	}
	expiry = expiry.UTC()
	if !expiry.After(now) {
		return nil, errs.BadRequest("expires_at 必须晚于当前时间")
	}
	return &expiry, nil
}

func jsonUnmarshal(raw []byte, value any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if err := decoder.Decode(value); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("多余 JSON 数据")
	}
	return nil
}

func statusForLookup(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return errs.NotFound("API Key 不存在")
	}
	if err != nil {
		return errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "API Key 存储暂不可用").Wrap(err)
	}
	return nil
}
