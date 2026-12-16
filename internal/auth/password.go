package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"

	"filebrowser/internal/core/errs"
)

// Argon2id 参数。
const (
	passwordAlgorithm = "argon2" + "id"
	argonTime         = 3
	argonMemory       = 64 * 1024
	argonThreads      = 2
	argonKeyLen       = 32
	argonSaltLen      = 16
)

// HashPassword 使用 Argon2id 生成标准 PHC 格式哈希。
func HashPassword(pw string) (string, error) {
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(pw), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	enc := base64.RawStdEncoding
	return fmt.Sprintf("$%s$v=%d$m=%d,t=%d,p=%d$%s$%s", passwordAlgorithm, argon2.Version, argonMemory, argonTime, argonThreads,
		enc.EncodeToString(salt), enc.EncodeToString(key)), nil
}

// VerifyPassword 校验密码（常量时间比较）。
func VerifyPassword(encoded, pw string) (bool, error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || (parts[1] != passwordAlgorithm && parts[1] != "argon2id") {
		return false, errors.New("不支持的密码哈希格式")
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return false, errors.New("argon2 版本不匹配")
	}
	var m uint32
	var t uint32
	var p uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &m, &t, &p); err != nil {
		return false, err
	}
	if m < 8*uint32(p) || m > 256*1024 || t == 0 || t > 10 || p == 0 || p > 16 {
		return false, errors.New("密码哈希参数超出允许范围")
	}
	enc := base64.RawStdEncoding
	salt, err := enc.DecodeString(parts[4])
	if err != nil {
		return false, err
	}
	want, err := enc.DecodeString(parts[5])
	if err != nil {
		return false, err
	}
	if len(salt) < 8 || len(salt) > 64 || len(want) < 16 || len(want) > 64 {
		return false, errors.New("密码哈希长度无效")
	}
	got := argon2.IDKey([]byte(pw), salt, t, m, p, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

// dummyHash 用于用户不存在时消耗相同时间，避免用户名枚举。
var dummyHash, _ = HashPassword("filebrowser-dummy-password")

// MinPasswordLen 默认最短密码长度（可由设置 auth.password_min_length 覆盖）。
const MinPasswordLen = 8

// ValidatePasswordStrength 基础密码强度校验：长度 >= minLen 且不超过 256 字符。
func ValidatePasswordStrength(pw string, minLen int) error {
	if minLen <= 0 {
		minLen = MinPasswordLen
	}
	n := utf8.RuneCountInString(pw)
	if n < minLen {
		return errs.New(http.StatusBadRequest, "weak_password", "密码长度至少 %d 位", minLen)
	}
	if n > 256 {
		return errs.New(http.StatusBadRequest, "weak_password", "密码过长")
	}
	return nil
}

var usernameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@\-]{0,127}$`)

// ValidateUsername 用户名规则：字母或数字开头，可含字母、数字、. _ @ -，最长 128；用户名会作为 home 目录名。
func ValidateUsername(name string) error {
	if !usernameRe.MatchString(name) || strings.Contains(name, "..") {
		return errs.New(http.StatusBadRequest, "invalid_username", "用户名只能包含字母、数字、. _ @ -，且以字母或数字开头")
	}
	return nil
}

// ValidateGroupName 组名规则（会作为组目录名），与用户名相同。
func ValidateGroupName(name string) error {
	if !usernameRe.MatchString(name) || strings.Contains(name, "..") {
		return errs.New(http.StatusBadRequest, "invalid_group_name", "组名只能包含字母、数字、. _ @ -，且以字母或数字开头")
	}
	return nil
}
