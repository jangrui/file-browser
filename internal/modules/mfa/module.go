// Package mfa 实现 TOTP 两步验证、一次性恢复码与本地登录二次校验。
package mfa

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
	"filebrowser/internal/store"
)

const (
	recoveryCodeCount = 10
	maxMFAAttempts    = 5
	mfaLockDuration   = 5 * time.Minute
	totpPeriodSeconds = 30
)

// Module 实现 TOTP 两步验证和恢复码。
type Module struct {
	app *core.App
}

// New 创建 MFA 模块。
func New() core.Module { return &Module{} }

func (m *Module) Name() string { return "mfa" }

func (m *Module) Init(app *core.App) error {
	if app == nil || app.DB == nil || app.Auth == nil || app.Settings == nil || app.API == nil || app.Admin == nil {
		return errors.New("mfa 模块依赖不完整")
	}
	if err := app.Migrate(&mfaConfig{}, &recoveryCode{}); err != nil {
		return err
	}
	m.app = app
	app.Auth.AddLoginHook(auth.LoginHookFuncs{After: m.afterCredentials})

	app.API.Get("/auth/mfa", m.handleStatus)
	app.API.Get("/auth/mfa/setup", m.handleStatus)
	app.API.Post("/auth/mfa/setup", m.handleSetup)
	app.API.Post("/auth/mfa/enable", m.handleEnable)
	app.API.Post("/auth/mfa/disable", m.handleDisable)
	app.API.Get("/auth/mfa/recovery-codes", m.handleRecoveryCodesStatus)
	app.API.Post("/auth/mfa/recovery-codes", m.handleRecoveryCodesRotate)
	app.Admin.Post("/mfa/reset", m.handleAdminReset)
	app.Admin.Post("/mfa/users/{id}/reset", m.handleAdminReset)
	app.SetFeature("mfa", true)
	return nil
}

type mfaConfig struct {
	ID               uint       `gorm:"primaryKey"`
	UserID           uint       `gorm:"uniqueIndex;not null"`
	SecretEnc        string     `gorm:"type:text"`
	PendingSecretEnc string     `gorm:"type:text"`
	Enabled          bool       `gorm:"not null;default:false"`
	EnabledAt        *time.Time `gorm:"column:enabled_at"`
	LastTOTPStep     int64      `gorm:"not null;default:0"`
	FailedCount      int        `gorm:"not null;default:0"`
	LockedUntil      *time.Time `gorm:"column:locked_until"`
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

func (mfaConfig) TableName() string { return "mfa_configs" }

type recoveryCode struct {
	ID        uint       `gorm:"primaryKey"`
	UserID    uint       `gorm:"index;not null"`
	Salt      string     `gorm:"size:64;not null"`
	Hash      string     `gorm:"size:64;not null;index"`
	UsedAt    *time.Time `gorm:"column:used_at;index"`
	CreatedAt time.Time
}

func (recoveryCode) TableName() string { return "mfa_recovery_codes" }

func (m *Module) db(ctx context.Context) *gorm.DB { return m.app.DB.WithContext(ctx) }

type mfaRequest struct {
	Code     string `json:"code"`
	Password string `json:"password"`
}

type statusView struct {
	Enabled       bool       `json:"enabled"`
	Pending       bool       `json:"pending"`
	RecoveryCodes int64      `json:"recovery_codes"`
	LockedUntil   *time.Time `json:"locked_until,omitempty"`
}

type setupView struct {
	Secret      string `json:"secret"`
	OTPAuthURL  string `json:"otpauth_url"`
	Pending     bool   `json:"pending"`
	RecoveryURL string `json:"recovery_url"`
}

type enableView struct {
	Enabled       bool     `json:"enabled"`
	RecoveryCodes []string `json:"recovery_codes"`
}

func fail(w http.ResponseWriter, r *http.Request, err error) { httpx.Error(w, r, err) }

func decodeOptional(r *http.Request, out any) error {
	if r.Body == nil {
		return nil
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, httpx.MaxJSONBody))
	if err := dec.Decode(out); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return errs.BadRequest("请求体 JSON 格式错误：%v", err)
	}
	return nil
}

func (m *Module) identity(r *http.Request) (*auth.Identity, error) {
	id := auth.FromContext(r.Context())
	if id == nil || id.User == nil {
		return nil, errs.Unauthorized("请先登录")
	}
	if id.Method == auth.MethodAPIKey {
		return nil, errs.Forbidden("API Key 不能管理两步验证配置")
	}
	return id, nil
}

func (m *Module) handleStatus(w http.ResponseWriter, r *http.Request) {
	id, err := m.identity(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	cfg, err := m.loadConfig(r.Context(), id.User.ID)
	if err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	view := statusView{}
	if cfg != nil {
		view.Enabled = cfg.Enabled
		view.Pending = cfg.PendingSecretEnc != ""
		if cfg.LockedUntil != nil && cfg.LockedUntil.After(time.Now().UTC()) {
			view.LockedUntil = cfg.LockedUntil
		}
	}
	if err := m.db(r.Context()).Model(&recoveryCode{}).
		Where("user_id = ? AND used_at IS NULL", id.User.ID).Count(&view.RecoveryCodes).Error; err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	httpx.OK(w, view)
}

func (m *Module) handleSetup(w http.ResponseWriter, r *http.Request) {
	id, err := m.identity(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	var req mfaRequest
	if err := decodeOptional(r, &req); err != nil {
		fail(w, r, err)
		return
	}
	cfg, err := m.loadConfig(r.Context(), id.User.ID)
	if err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	if cfg != nil && cfg.Enabled {
		if err := m.reauthenticate(r.Context(), id.User, cfg, req); err != nil {
			fail(w, r, err)
			return
		}
	}
	key, err := totp.Generate(totp.GenerateOpts{
		Issuer:      m.app.Settings.String("mfa.issuer", "FileBrowser"),
		AccountName: id.User.Username,
		Period:      totpPeriodSeconds,
		SecretSize:  20,
		Digits:      otp.DigitsSix,
		Algorithm:   otp.AlgorithmSHA1,
	})
	if err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	enc, err := m.app.Settings.Encrypt([]byte(key.Secret()))
	if err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	now := time.Now().UTC()
	row := mfaConfig{UserID: id.User.ID, PendingSecretEnc: enc, CreatedAt: now, UpdatedAt: now}
	err = m.db(r.Context()).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "user_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"pending_secret_enc", "updated_at"}),
	}).Create(&row).Error
	if err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	httpx.OK(w, setupView{
		Secret: key.Secret(), OTPAuthURL: key.URL(), Pending: true,
		RecoveryURL: "/api/v1/auth/mfa/recovery-codes",
	})
}

func (m *Module) handleEnable(w http.ResponseWriter, r *http.Request) {
	id, err := m.identity(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	var req mfaRequest
	if err := decodeOptional(r, &req); err != nil {
		fail(w, r, err)
		return
	}
	if err := verifyPassword(id.User, req.Password); err != nil {
		fail(w, r, err)
		return
	}
	cfg, err := m.loadConfig(r.Context(), id.User.ID)
	if err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	if cfg == nil || cfg.PendingSecretEnc == "" {
		fail(w, r, errs.BadRequest("请先初始化两步验证"))
		return
	}
	secret, err := m.app.Settings.Decrypt(cfg.PendingSecretEnc)
	if err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	if !validPendingCode(req.Code, string(secret)) {
		fail(w, r, errs.New(http.StatusUnauthorized, "invalid_mfa_code", "验证码无效"))
		return
	}
	plain, rows, err := generateRecoveryCodes(id.User.ID, recoveryCodeCount)
	if err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	now := time.Now().UTC()
	err = m.db(r.Context()).Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&mfaConfig{}).
			Where("user_id = ? AND pending_secret_enc = ?", id.User.ID, cfg.PendingSecretEnc).
			Updates(map[string]any{
				"secret_enc": cfg.PendingSecretEnc, "pending_secret_enc": "", "enabled": true,
				"enabled_at": now, "last_totp_step": 0, "failed_count": 0,
				"locked_until": nil, "updated_at": now,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return errs.Conflict("两步验证配置已变化，请重新初始化")
		}
		if err := tx.Where("user_id = ?", id.User.ID).Delete(&recoveryCode{}).Error; err != nil {
			return err
		}
		for i := range rows {
			if err := tx.Create(&rows[i]).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		fail(w, r, err)
		return
	}
	httpx.OK(w, enableView{Enabled: true, RecoveryCodes: plain})
}

func (m *Module) handleDisable(w http.ResponseWriter, r *http.Request) {
	id, err := m.identity(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	var req mfaRequest
	if err := decodeOptional(r, &req); err != nil {
		fail(w, r, err)
		return
	}
	cfg, err := m.loadConfig(r.Context(), id.User.ID)
	if err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	if cfg == nil || !cfg.Enabled {
		fail(w, r, errs.BadRequest("两步验证尚未启用"))
		return
	}
	if err := m.reauthenticate(r.Context(), id.User, cfg, req); err != nil {
		fail(w, r, err)
		return
	}
	if err := m.deleteConfig(r.Context(), id.User.ID); err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	httpx.NoContent(w)
}

func (m *Module) handleRecoveryCodesStatus(w http.ResponseWriter, r *http.Request) {
	id, err := m.identity(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	var count int64
	if err := m.db(r.Context()).Model(&recoveryCode{}).
		Where("user_id = ? AND used_at IS NULL", id.User.ID).Count(&count).Error; err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	httpx.OK(w, httpx.NewList([]string{}, count))
}

func (m *Module) handleRecoveryCodesRotate(w http.ResponseWriter, r *http.Request) {
	id, err := m.identity(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	var req mfaRequest
	if err := decodeOptional(r, &req); err != nil {
		fail(w, r, err)
		return
	}
	cfg, err := m.loadConfig(r.Context(), id.User.ID)
	if err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	if cfg == nil || !cfg.Enabled {
		fail(w, r, errs.BadRequest("两步验证尚未启用"))
		return
	}
	if err := m.reauthenticate(r.Context(), id.User, cfg, req); err != nil {
		fail(w, r, err)
		return
	}
	plain, rows, err := generateRecoveryCodes(id.User.ID, recoveryCodeCount)
	if err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	err = m.db(r.Context()).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("user_id = ?", id.User.ID).Delete(&recoveryCode{}).Error; err != nil {
			return err
		}
		for i := range rows {
			if err := tx.Create(&rows[i]).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	httpx.OK(w, httpx.NewList(plain, int64(len(plain))))
}

type adminResetRequest struct {
	UserID uint `json:"user_id"`
}

func (m *Module) handleAdminReset(w http.ResponseWriter, r *http.Request) {
	id, err := m.identity(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	if !id.User.IsAdmin() {
		fail(w, r, errs.Forbidden("需要管理员权限"))
		return
	}
	var req adminResetRequest
	if err := decodeOptional(r, &req); err != nil {
		fail(w, r, err)
		return
	}
	if req.UserID == 0 {
		if raw := chi.URLParam(r, "id"); raw != "" {
			n, err := strconv.ParseUint(raw, 10, 64)
			if err != nil || n == 0 {
				fail(w, r, errs.BadRequest("用户 ID 无效"))
				return
			}
			req.UserID = uint(n)
		}
	}
	if req.UserID == 0 {
		fail(w, r, errs.BadRequest("请指定用户 ID"))
		return
	}
	user, err := m.app.Store.GetUser(r.Context(), req.UserID)
	if err != nil {
		fail(w, r, err)
		return
	}
	if err := m.deleteConfig(r.Context(), req.UserID); err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	if err := m.app.Auth.RevokeSessions(r.Context(), user); err != nil {
		fail(w, r, errs.Internal(err))
		return
	}
	if m.app.Bus != nil {
		m.app.Bus.Publish(r.Context(), core.Event{
			Type: "mfa-reset", Username: id.User.Username, UserID: id.User.ID,
			Protocol: "http", IP: httpx.ClientIP(r),
			Extra: map[string]any{"target_user_id": req.UserID, "target_username": user.Username},
		})
	}
	httpx.NoContent(w)
}

func (m *Module) afterCredentials(ctx context.Context, a *auth.LoginAttempt, u *store.User) error {
	if a == nil || u == nil {
		return errs.Internal(errors.New("登录信息不完整"))
	}
	if a.Method == auth.MethodAPIKey || a.Method == "external" {
		return nil
	}
	cfg, err := m.loadConfig(ctx, u.ID)
	if err != nil {
		return errs.Internal(err)
	}
	if cfg == nil || !cfg.Enabled {
		return nil
	}
	if cfg.SecretEnc == "" {
		return errs.Internal(errors.New("两步验证密钥缺失"))
	}
	now := time.Now().UTC()
	if cfg.LockedUntil != nil {
		if cfg.LockedUntil.After(now) {
			return errs.New(http.StatusTooManyRequests, errs.CodeRateLimited, "尝试次数过多，请稍后再试")
		}
		if err := m.resetFailures(ctx, u.ID); err != nil {
			return errs.Internal(err)
		}
		cfg.FailedCount, cfg.LockedUntil = 0, nil
	}
	if strings.TrimSpace(a.OTP) == "" {
		return auth.ErrMFARequired()
	}
	ok, err := m.consumeCode(ctx, cfg, a.OTP)
	if err != nil {
		return errs.Internal(err)
	}
	if !ok {
		if err := m.noteFailure(ctx, cfg); err != nil {
			return errs.Internal(err)
		}
		return errs.New(http.StatusUnauthorized, "invalid_mfa_code", "两步验证码或恢复码无效")
	}
	return nil
}

func (m *Module) reauthenticate(ctx context.Context, u *store.User, cfg *mfaConfig, req mfaRequest) error {
	if err := verifyPassword(u, req.Password); err != nil {
		return err
	}
	ok, err := m.consumeCode(ctx, cfg, req.Code)
	if err != nil {
		return errs.Internal(err)
	}
	if !ok {
		if err := m.noteFailure(ctx, cfg); err != nil {
			return errs.Internal(err)
		}
		return errs.New(http.StatusUnauthorized, "invalid_mfa_code", "两步验证码或恢复码无效")
	}
	return nil
}

func verifyPassword(u *store.User, password string) error {
	if u.PasswordHash == "" {
		return nil
	}
	if password == "" {
		return errs.BadRequest("请输入登录密码")
	}
	ok, err := auth.VerifyPassword(u.PasswordHash, password)
	if err != nil || !ok {
		return errs.New(http.StatusBadRequest, errs.CodeInvalidCredentials, "登录密码错误")
	}
	return nil
}

func (m *Module) loadConfig(ctx context.Context, userID uint) (*mfaConfig, error) {
	var cfg mfaConfig
	err := m.db(ctx).Where("user_id = ?", userID).First(&cfg).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (m *Module) consumeCode(ctx context.Context, cfg *mfaConfig, code string) (bool, error) {
	secret, err := m.app.Settings.Decrypt(cfg.SecretEnc)
	if err != nil {
		return false, err
	}
	ok, err := m.consumeTOTP(ctx, cfg, string(secret), normalizeTOTPCode(code))
	if err != nil || ok {
		return ok, err
	}
	ok, err = m.consumeRecoveryCode(ctx, cfg.UserID, code)
	if err != nil || !ok {
		return ok, err
	}
	return true, m.resetFailures(ctx, cfg.UserID)
}

func (m *Module) consumeTOTP(ctx context.Context, cfg *mfaConfig, secret, code string) (bool, error) {
	step, ok, err := totpStep(code, secret)
	if err != nil || !ok {
		return false, err
	}
	now := time.Now().UTC()
	res := m.db(ctx).Model(&mfaConfig{}).
		Where("user_id = ? AND last_totp_step < ?", cfg.UserID, step).
		Updates(map[string]any{
			"last_totp_step": step, "failed_count": 0, "locked_until": nil, "updated_at": now,
		})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}

func (m *Module) consumeRecoveryCode(ctx context.Context, userID uint, plain string) (bool, error) {
	code, err := normalizeRecoveryCode(plain)
	if err != nil {
		return false, nil
	}
	var rows []recoveryCode
	if err := m.db(ctx).Where("user_id = ? AND used_at IS NULL", userID).Find(&rows).Error; err != nil {
		return false, err
	}
	for _, row := range rows {
		ok, err := matchesRecoveryCode(row, code)
		if err != nil {
			return false, err
		}
		if !ok {
			continue
		}
		now := time.Now().UTC()
		res := m.db(ctx).Model(&recoveryCode{}).
			Where("id = ? AND used_at IS NULL", row.ID).
			Updates(map[string]any{"used_at": now})
		if res.Error != nil {
			return false, res.Error
		}
		return res.RowsAffected == 1, nil
	}
	return false, nil
}

func (m *Module) noteFailure(ctx context.Context, cfg *mfaConfig) error {
	now := time.Now().UTC()
	count := cfg.FailedCount + 1
	var locked any
	if count >= maxMFAAttempts {
		until := now.Add(mfaLockDuration)
		locked = &until
	}
	res := m.db(ctx).Model(&mfaConfig{}).Where("user_id = ?", cfg.UserID).
		Updates(map[string]any{"failed_count": count, "locked_until": locked, "updated_at": now})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return errors.New("两步验证失败计数更新失败")
	}
	return nil
}

func (m *Module) resetFailures(ctx context.Context, userID uint) error {
	return m.db(ctx).Model(&mfaConfig{}).Where("user_id = ?", userID).
		Updates(map[string]any{"failed_count": 0, "locked_until": nil, "updated_at": time.Now().UTC()}).Error
}

func (m *Module) deleteConfig(ctx context.Context, userID uint) error {
	return m.db(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("user_id = ?", userID).Delete(&recoveryCode{}).Error; err != nil {
			return err
		}
		return tx.Where("user_id = ?", userID).Delete(&mfaConfig{}).Error
	})
}

func normalizeTOTPCode(code string) string {
	replacer := strings.NewReplacer(" ", "", "-", "", "\t", "", "\r", "", "\n", "")
	return replacer.Replace(strings.TrimSpace(code))
}

func validPendingCode(code, secret string) bool {
	code = normalizeTOTPCode(code)
	if len(code) != 6 {
		return false
	}
	for _, c := range code {
		if c < '0' || c > '9' {
			return false
		}
	}
	ok, err := totp.ValidateCustom(code, secret, time.Now().UTC(), totp.ValidateOpts{
		Period: totpPeriodSeconds, Skew: 1, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1,
	})
	return err == nil && ok
}

func totpStep(code, secret string) (int64, bool, error) {
	if len(code) != 6 {
		return 0, false, nil
	}
	for _, c := range code {
		if c < '0' || c > '9' {
			return 0, false, nil
		}
	}
	current := time.Now().UTC().Unix() / totpPeriodSeconds
	for offset := int64(1); offset >= -1; offset-- {
		candidate := current + offset
		at := time.Unix(candidate*totpPeriodSeconds+totpPeriodSeconds/2, 0).UTC()
		ok, err := totp.ValidateCustom(code, secret, at, totp.ValidateOpts{
			Period: totpPeriodSeconds, Skew: 0, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1,
		})
		if err != nil {
			return 0, false, err
		}
		if ok {
			return candidate, true, nil
		}
	}
	return 0, false, nil
}

func generateRecoveryCodes(userID uint, count int) ([]string, []recoveryCode, error) {
	plain := make([]string, 0, count)
	rows := make([]recoveryCode, 0, count)
	enc := base32.StdEncoding.WithPadding(base32.NoPadding)
	now := time.Now().UTC()
	for i := 0; i < count; i++ {
		buf := make([]byte, 20)
		if _, err := rand.Read(buf); err != nil {
			return nil, nil, err
		}
		raw := enc.EncodeToString(buf)
		formatted := raw[0:8] + "-" + raw[8:16] + "-" + raw[16:24] + "-" + raw[24:32]
		salt := make([]byte, 16)
		if _, err := rand.Read(salt); err != nil {
			return nil, nil, err
		}
		digest := recoveryDigest(raw, salt)
		plain = append(plain, formatted)
		rows = append(rows, recoveryCode{
			UserID: userID, Salt: base64.RawStdEncoding.EncodeToString(salt),
			Hash: base64.RawStdEncoding.EncodeToString(digest[:]), CreatedAt: now,
		})
	}
	return plain, rows, nil
}

func normalizeRecoveryCode(plain string) (string, error) {
	replacer := strings.NewReplacer("-", "", " ", "", "\t", "", "\r", "", "\n", "")
	raw := strings.ToUpper(replacer.Replace(strings.TrimSpace(plain)))
	if len(raw) != 32 {
		return "", errors.New("恢复码长度无效")
	}
	decoded, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(raw)
	if err != nil || len(decoded) != 20 {
		return "", errors.New("恢复码格式无效")
	}
	return raw, nil
}

func recoveryDigest(code string, salt []byte) [32]byte {
	h := sha256.New()
	_, _ = h.Write(salt)
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(code))
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func matchesRecoveryCode(row recoveryCode, code string) (bool, error) {
	salt, err := base64.RawStdEncoding.DecodeString(row.Salt)
	if err != nil {
		return false, errors.New("恢复码盐值损坏")
	}
	want, err := base64.RawStdEncoding.DecodeString(row.Hash)
	if err != nil || len(want) != sha256.Size {
		return false, errors.New("恢复码摘要损坏")
	}
	got := recoveryDigest(code, salt)
	return subtle.ConstantTimeCompare(got[:], want) == 1, nil
}
