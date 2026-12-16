// Package wopi 实现绑定用户、文件与有效期的 WOPI Host，以及 Collabora 编辑器集成。
package wopi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"

	"filebrowser/internal/core"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

// ServiceTokenCleanup 是事件模块使用的统一扩展键。
const ServiceTokenCleanup = "wopi" + ".token_cleanup"

// Token 是 WOPI 访问令牌的哈希记录；原始令牌只在 /wopi/open 响应中出现。
type Token struct {
	ID          uint      `gorm:"primaryKey" json:"-"`
	Hash        string    `gorm:"size:64;uniqueIndex;not null" json:"-"`
	FileID      string    `gorm:"size:64;index;not null" json:"file_id"`
	UserID      uint      `gorm:"index;not null" json:"user_id"`
	VirtualPath string    `gorm:"type:text" json:"virtual_path,omitempty"`
	CanWrite    bool      `json:"can_write"`
	ExpiresAt   time.Time `gorm:"index;not null" json:"expires_at"`
	CreatedAt   time.Time `json:"created_at"`
}

// FileLock 是 WOPI 文件锁。
type FileLock struct {
	FileID    string    `gorm:"primaryKey;size:64" json:"file_id"`
	LockID    string    `gorm:"size:1024;not null" json:"lock_id"`
	ExpiresAt time.Time `gorm:"index;not null" json:"expires_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type editorConfig struct {
	EditorURL string `json:"editor_url"`
	HostURL   string `json:"host_url"`
	TTLSecs   int    `json:"ttl_seconds"`
	MaxBytes  int64  `json:"max_bytes"`
}

// Module 是 WOPI Host 模块。
type Module struct {
	app *core.App
	mu  sync.RWMutex
	cfg editorConfig
}

// New 返回 WOPI 模块。
func New() core.Module { return &Module{} }

// Name 实现 core.Module。
func (m *Module) Name() string { return "wopi" }

// Init 迁移令牌与锁、注册编辑器设置订阅、WOPI 协议路由和清理扩展。
func (m *Module) Init(app *core.App) error {
	m.app = app
	if err := app.Migrate(&Token{}, &FileLock{}); err != nil {
		return err
	}
	if err := m.reload(); err != nil {
		return err
	}
	app.Provide(ServiceTokenCleanup, m)
	app.Settings.Subscribe("wopi.", func(string) { _ = m.reload() })
	app.API.Get("/wopi/open", m.open)
	app.Admin.Get("/wopi/settings", m.getSettings)
	app.Admin.Put("/wopi/settings", m.putSettings)
	app.Router.Get("/wopi/files/{id}", m.checkFileInfo)
	app.Router.Post("/wopi/files/{id}", m.operation)
	app.Router.Get("/wopi/files/{id}/contents", m.getFile)
	app.Router.Post("/wopi/files/{id}/contents", m.putFile)
	app.SetFeature("wopi", map[string]any{"enabled": true, "editor_configured": m.config().EditorURL != ""})
	return nil
}

// Cleanup 实现事件模块调用的令牌清理扩展。
func (m *Module) Cleanup(ctx context.Context) (int64, error) {
	now := time.Now().UTC()
	tokens := m.app.DB.WithContext(ctx).Where("expires_at <= ?", now).Delete(&Token{})
	if tokens.Error != nil {
		return 0, tokens.Error
	}
	locks := m.app.DB.WithContext(ctx).Where("expires_at <= ?", now).Delete(&FileLock{})
	if locks.Error != nil {
		return tokens.RowsAffected, locks.Error
	}
	return tokens.RowsAffected + locks.RowsAffected, nil
}

func (m *Module) config() editorConfig {
	m.mu.RLock()
	cfg := m.cfg
	m.mu.RUnlock()
	return cfg
}

func (m *Module) reload() error {
	cfg := editorConfig{HostURL: m.app.Cfg.Server.HTTP.BaseURL, TTLSecs: 3600, MaxBytes: 50 << 20}
	_, err := m.app.Settings.JSON("wopi.settings", &cfg)
	if err != nil {
		return err
	}
	if cfg.HostURL == "" {
		cfg.HostURL = m.app.Cfg.Server.HTTP.BaseURL
	}
	if cfg.TTLSecs <= 0 || cfg.TTLSecs > 86400 {
		cfg.TTLSecs = 3600
	}
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = 50 << 20
	}
	if cfg.EditorURL != "" {
		u, err := validateEditorURL(cfg.EditorURL)
		if err != nil {
			return err
		}
		if u.Fragment != "" {
			return errs.BadRequest("Collabora editor_url 不能包含片段")
		}
	}
	if cfg.HostURL != "" {
		u, err := validateEditorURL(cfg.HostURL)
		if err != nil {
			return err
		}
		if u.RawQuery != "" || u.Fragment != "" {
			return errs.BadRequest("WOPI Host URL 不能包含查询串或片段")
		}
	}
	m.mu.Lock()
	m.cfg = cfg
	m.mu.Unlock()
	return nil
}

func validateEditorURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return nil, errs.BadRequest("WOPI 地址必须是无凭据的 http(s) URL")
	}
	return u, nil
}

func (m *Module) getSettings(w http.ResponseWriter, r *http.Request) {
	httpx.OK(w, m.config())
}

func (m *Module) putSettings(w http.ResponseWriter, r *http.Request) {
	var next editorConfig
	if err := httpx.DecodeJSON(r, &next); err != nil {
		httpx.Error(w, r, err)
		return
	}
	next.EditorURL = strings.TrimSpace(next.EditorURL)
	next.HostURL = strings.TrimSpace(next.HostURL)
	if next.TTLSecs == 0 {
		next.TTLSecs = 3600
	}
	if next.TTLSecs < 60 || next.TTLSecs > 86400 {
		httpx.Error(w, r, errs.BadRequest("WOPI token 有效期必须在 60 到 86400 秒之间"))
		return
	}
	if next.MaxBytes == 0 {
		next.MaxBytes = 50 << 20
	}
	if next.MaxBytes < 1 || next.MaxBytes > 20<<30 {
		httpx.Error(w, r, errs.BadRequest("WOPI 文件大小上限必须在 1 字节到 20 GiB 之间"))
		return
	}
	if next.EditorURL != "" {
		if _, err := validateEditorURL(next.EditorURL); err != nil {
			httpx.Error(w, r, err)
			return
		}
	}
	if next.HostURL != "" {
		u, err := validateEditorURL(next.HostURL)
		if err != nil || u.RawQuery != "" || u.Fragment != "" {
			httpx.Error(w, r, errs.BadRequest("WOPI Host URL 不能包含查询串或片段"))
			return
		}
	}
	if err := m.app.Settings.Set(r.Context(), "wopi.settings", next); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := m.reload(); err != nil {
		httpx.Error(w, r, err)
		return
	}
	m.app.SetFeature("wopi", map[string]any{"enabled": true, "editor_configured": next.EditorURL != ""})
	httpx.OK(w, m.config())
}

func (m *Module) open(w http.ResponseWriter, r *http.Request) {
	identity := core.CurrentUser(r)
	if identity == nil || identity.User == nil {
		httpx.Error(w, r, errs.Unauthorized("请先登录"))
		return
	}
	virtualPath := strings.TrimSpace(r.URL.Query().Get("path"))
	if virtualPath == "" {
		httpx.Error(w, r, errs.BadRequest("缺少 path 参数"))
		return
	}
	fs, err := m.app.UserFS(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	info, err := fs.Stat(r.Context(), virtualPath)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if info.IsDir {
		httpx.Error(w, r, errs.BadRequest("只能在线编辑文件"))
		return
	}
	resolved, fileID, err := resolvePhysicalFileID(r.Context(), fs, info.Path)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	virtualPath = resolved.VirtualPath
	cfg := m.config()
	editorURL, err := validateEditorURL(cfg.EditorURL)
	if err != nil || cfg.EditorURL == "" {
		httpx.Error(w, r, errs.New(503, errs.CodeUnavailable, "Collabora editor_url 未配置"))
		return
	}
	hostURL, err := validateEditorURL(cfg.HostURL)
	if err != nil || cfg.HostURL == "" {
		httpx.Error(w, r, errs.New(503, errs.CodeUnavailable, "WOPI host_url 未配置"))
		return
	}
	rawToken, err := randomToken()
	if err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	now := time.Now().UTC()
	canWrite := fs.Check(r.Context(), virtualPath, vfs.PermUpload, true) == nil &&
		fs.Check(r.Context(), virtualPath, vfs.PermOverwrite, true) == nil
	row := Token{
		Hash: tokenHash(rawToken), FileID: fileID, UserID: identity.User.ID, VirtualPath: virtualPath,
		CanWrite: canWrite, ExpiresAt: now.Add(time.Duration(cfg.TTLSecs) * time.Second), CreatedAt: now,
	}
	if err := m.app.DB.WithContext(r.Context()).Create(&row).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	wopiSrc := strings.TrimRight(hostURL.String(), "/") + "/wopi/files/" + url.PathEscape(fileID)
	query := editorURL.Query()
	query.Set("WOPISrc", wopiSrc)
	editorURL.RawQuery = query.Encode()
	httpx.OK(w, map[string]any{
		"editor_url": editorURL.String(), "access_token": rawToken,
		"access_token_ttl": row.ExpiresAt, "file_id": fileID, "wopi_src": wopiSrc,
	})
}

type tokenContext struct {
	token       Token
	fileID      string
	virtualPath string
	user        *store.User
	fs          vfs.UserFS
	canWrite    bool
}

func (m *Module) authorize(r *http.Request) (*tokenContext, error) {
	raw := r.URL.Query().Get("access_token")
	if raw == "" {
		if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
			raw = strings.TrimPrefix(auth, "Bearer ")
		}
	}
	if raw == "" {
		return nil, errs.Unauthorized("缺少 WOPI access_token")
	}
	fileID := chi.URLParam(r, "id")
	hash := tokenHash(raw)
	var row Token
	if err := m.app.DB.WithContext(r.Context()).Where("hash = ? AND file_id = ?", hash, fileID).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errs.Unauthorized("WOPI access_token 无效")
		}
		return nil, err
	}
	if subtle.ConstantTimeCompare([]byte(row.Hash), []byte(hash)) != 1 || !row.ExpiresAt.After(time.Now().UTC()) {
		return nil, errs.Unauthorized("WOPI access_token 已过期")
	}
	if strings.TrimSpace(row.VirtualPath) == "" {
		return nil, errs.Unauthorized("WOPI access_token 缺少文件绑定")
	}
	user, err := m.app.Store.GetUser(r.Context(), row.UserID)
	if err != nil {
		return nil, errs.Unauthorized("WOPI 令牌用户不可用")
	}
	if !user.Active() {
		return nil, errs.Unauthorized("WOPI 令牌用户已禁用")
	}
	fs, err := m.app.UserFSFor(r.Context(), user, vfs.ReqMeta{Protocol: vfs.ProtoWOPI})
	if err != nil {
		return nil, err
	}
	resolved, currentFileID, err := resolvePhysicalFileID(r.Context(), fs, row.VirtualPath)
	if err != nil {
		return nil, errs.Unauthorized("WOPI 令牌文件已不可访问")
	}
	if subtle.ConstantTimeCompare([]byte(currentFileID), []byte(fileID)) != 1 {
		return nil, errs.Forbidden("WOPI 令牌与当前物理文件不匹配")
	}
	if err := fs.Check(r.Context(), resolved.VirtualPath, vfs.PermDownload, false); err != nil {
		return nil, errs.Unauthorized("WOPI 令牌当前用户没有读取权限")
	}
	if _, err := fs.Stat(r.Context(), resolved.VirtualPath); err != nil {
		return nil, errs.Unauthorized("WOPI 令牌对应文件不可用")
	}
	canWrite := row.CanWrite &&
		fs.Check(r.Context(), resolved.VirtualPath, vfs.PermUpload, true) == nil &&
		fs.Check(r.Context(), resolved.VirtualPath, vfs.PermOverwrite, true) == nil
	return &tokenContext{
		token: row, fileID: fileID, virtualPath: resolved.VirtualPath,
		user: user, fs: fs, canWrite: canWrite,
	}, nil
}

func (m *Module) checkFileInfo(w http.ResponseWriter, r *http.Request) {
	tc, err := m.authorize(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	info, err := tc.fs.Stat(r.Context(), tc.virtualPath)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if info.IsDir {
		httpx.Error(w, r, errs.BadRequest("WOPI 目标不是文件"))
		return
	}
	cfg := m.config()
	httpx.OK(w, map[string]any{
		"BaseFileName": path.Base(tc.virtualPath), "OwnerId": strconv.FormatUint(uint64(tc.user.ID), 10),
		"UserId": strconv.FormatUint(uint64(tc.user.ID), 10), "UserFriendlyName": tc.user.DisplayName,
		"Size": info.Size, "Version": strconv.FormatInt(info.ModTime.UnixNano(), 10),
		"LastModifiedTime": info.ModTime.UTC().Format(time.RFC3339),
		"SupportsLocks":    true, "SupportsUpdate": true, "SupportsRename": false,
		"UserCanWrite": tc.canWrite, "ReadOnly": !tc.canWrite,
		"UserCanNotWriteRelative": true, "EnableOwnerTermination": false,
		"MaxFileSize": cfg.MaxBytes,
	})
}

func (m *Module) getFile(w http.ResponseWriter, r *http.Request) {
	tc, err := m.authorize(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	reader, err := tc.fs.Open(r.Context(), tc.virtualPath)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	defer reader.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = io.Copy(w, reader)
}

func (m *Module) putFile(w http.ResponseWriter, r *http.Request) {
	tc, err := m.authorize(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	cfg := m.config()
	if !tc.canWrite {
		httpx.Error(w, r, errs.Forbidden("WOPI 令牌仅允许只读访问"))
		return
	}
	body := http.MaxBytesReader(w, r.Body, cfg.MaxBytes)
	lockID, err := m.requireLock(r.Context(), tc.fileID, r.Header.Get("X-WOPI-Lock"))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if lockID == "" {
		httpx.Error(w, r, errs.Conflict("写入前必须取得 WOPI 文件锁"))
		return
	}
	writer, err := tc.fs.Create(r.Context(), tc.virtualPath, vfs.CreateOptions{Overwrite: true, Size: r.ContentLength})
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if _, err := vfs.CopyStream(r.Context(), writer, body, nil); err != nil {
		_ = writer.Abort()
		httpx.Error(w, r, err)
		return
	}
	if err := writer.Close(); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.OK(w, map[string]any{"status": "ok"})
}

func (m *Module) operation(w http.ResponseWriter, r *http.Request) {
	tc, err := m.authorize(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	override := strings.ToUpper(r.Header.Get("X-WOPI-Override"))
	lockID := r.Header.Get("X-WOPI-Lock")
	oldLock := r.Header.Get("X-WOPI-OldLock")
	now := time.Now().UTC()
	expires := now.Add(30 * time.Minute)
	if override != "GET_LOCK" && !tc.canWrite {
		httpx.Error(w, r, errs.Forbidden("只读 WOPI 令牌不能修改文件锁"))
		return
	}
	switch override {
	case "LOCK":
		if lockID == "" {
			httpx.Error(w, r, errs.BadRequest("缺少 X-WOPI-Lock"))
			return
		}
		updated := m.app.DB.WithContext(r.Context()).Model(&FileLock{}).
			Where("file_id = ? AND (lock_id = ? OR expires_at <= ?)", tc.fileID, lockID, now).
			Updates(map[string]any{"lock_id": lockID, "expires_at": expires, "updated_at": now})
		if updated.Error != nil {
			httpx.Error(w, r, updated.Error)
			return
		}
		if updated.RowsAffected == 0 {
			row := FileLock{FileID: tc.fileID, LockID: lockID, ExpiresAt: expires, UpdatedAt: now}
			created := m.app.DB.WithContext(r.Context()).Create(&row)
			if created.Error != nil {
				var current FileLock
				lookupErr := m.app.DB.WithContext(r.Context()).First(&current, "file_id = ?", tc.fileID).Error
				if lookupErr == nil && current.ExpiresAt.After(now) && current.LockID != lockID {
					w.Header().Set("X-WOPI-Lock", current.LockID)
					httpx.Error(w, r, errs.Conflict("文件已被其他会话锁定"))
					return
				}
				httpx.Error(w, r, created.Error)
				return
			}
		}
		httpx.OK(w, map[string]any{"status": "ok"})
	case "REFRESH_LOCK":
		if lockID == "" {
			httpx.Error(w, r, errs.BadRequest("缺少 X-WOPI-Lock"))
			return
		}
		res := m.app.DB.WithContext(r.Context()).Model(&FileLock{}).
			Where("file_id = ? AND lock_id = ? AND expires_at > ?", tc.fileID, lockID, now).
			Updates(map[string]any{"expires_at": expires, "updated_at": now})
		if res.Error != nil {
			httpx.Error(w, r, res.Error)
			return
		}
		if res.RowsAffected == 0 {
			httpx.Error(w, r, errs.Conflict("锁不存在、已过期或不匹配"))
			return
		}
		httpx.OK(w, map[string]any{"status": "ok"})
	case "UNLOCK":
		if lockID == "" {
			httpx.Error(w, r, errs.BadRequest("缺少 X-WOPI-Lock"))
			return
		}
		res := m.app.DB.WithContext(r.Context()).Where("file_id = ? AND lock_id = ? AND expires_at > ?", tc.fileID, lockID, now).Delete(&FileLock{})
		if res.Error != nil {
			httpx.Error(w, r, res.Error)
			return
		}
		if res.RowsAffected == 0 {
			httpx.Error(w, r, errs.Conflict("锁不存在或不匹配"))
			return
		}
		httpx.OK(w, map[string]any{"status": "ok"})
	case "UNLOCK_AND_RELOCK":
		if oldLock == "" || lockID == "" {
			httpx.Error(w, r, errs.BadRequest("UNLOCK_AND_RELOCK 需要新旧锁标识"))
			return
		}
		res := m.app.DB.WithContext(r.Context()).Model(&FileLock{}).
			Where("file_id = ? AND lock_id = ? AND expires_at > ?", tc.fileID, oldLock, now).
			Updates(map[string]any{"lock_id": lockID, "expires_at": expires, "updated_at": now})
		if res.Error != nil {
			httpx.Error(w, r, res.Error)
			return
		}
		if res.RowsAffected == 0 {
			httpx.Error(w, r, errs.Conflict("旧锁不存在或不匹配"))
			return
		}
		httpx.OK(w, map[string]any{"status": "ok"})
	case "GET_LOCK":
		var current FileLock
		if err := m.app.DB.WithContext(r.Context()).Where("file_id = ? AND expires_at > ?", tc.fileID, now).First(&current).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				w.Header().Set("X-WOPI-Lock", "")
				httpx.OK(w, map[string]any{"lock": ""})
				return
			}
			httpx.Error(w, r, err)
			return
		}
		w.Header().Set("X-WOPI-Lock", current.LockID)
		httpx.OK(w, map[string]any{"lock": current.LockID, "expires_at": current.ExpiresAt})
	default:
		httpx.Error(w, r, errs.BadRequest("不支持的 WOPI 操作：%s", override))
	}
}

func (m *Module) requireLock(ctx context.Context, fileID, lockID string) (string, error) {
	if lockID == "" {
		return "", nil
	}
	var row FileLock
	if err := m.app.DB.WithContext(ctx).Where("file_id = ? AND expires_at > ?", fileID, time.Now().UTC()).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", nil
		}
		return "", err
	}
	if subtle.ConstantTimeCompare([]byte(row.LockID), []byte(lockID)) != 1 {
		return "", errs.Conflict("WOPI 锁不匹配")
	}
	return row.LockID, nil
}

func physicalFileID(storageID uint, backendPath string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d\x00%s", storageID, backendPath)))
	return hex.EncodeToString(sum[:])
}

func resolvePhysicalFileID(ctx context.Context, fs vfs.UserFS, virtualPath string) (*vfs.Resolved, string, error) {
	resolved, err := fs.Resolve(ctx, virtualPath)
	if err != nil {
		return nil, "", err
	}
	if resolved.Mount == nil || resolved.Mount.StorageID == 0 {
		return nil, "", errs.BadRequest("WOPI 目标不是可绑定的物理文件")
	}
	return resolved, physicalFileID(resolved.Mount.StorageID, resolved.BackendPath), nil
}

func randomToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (m *Module) setConfigForTest(cfg editorConfig) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cfg.TTLSecs <= 0 {
		cfg.TTLSecs = 3600
	}
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = 50 << 20
	}
	m.cfg = cfg
}
