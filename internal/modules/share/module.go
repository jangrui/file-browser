package share

import (
	"archive/zip"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	mail "github.com/wneessen/go-mail"
	"gorm.io/gorm"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

const (
	settingSMTP       = "events.smtp"
	settingSMTPSecret = "events.smtp.password"
	settingForcePass  = "share.require_password"
	settingMaxDays    = "share.max_expiry_days"
	settingDenyPublic = "share.deny_public_links"
	settingBaseURL    = "share.base_url"
	otpTTL            = 10 * time.Minute
	otpResendInterval = 60 * time.Second
	otpMaxSends       = 3
	otpMaxAttempts    = 5
	sessionTTL        = 12 * time.Hour
	linkTokenBytes    = 32
	secretBytes       = 32
)

// SMTPConfig 复用事件模块的 SMTP 设置；密码仅从加密设置读取。
type SMTPConfig struct {
	Host           string `json:"host"`
	Port           int    `json:"port"`
	From           string `json:"from"`
	Username       string `json:"username"`
	AllowHost      string `json:"allow_host,omitempty"`
	SSL            bool   `json:"ssl"`
	AllowInsecure  bool   `json:"allow_insecure"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

// Module 是分享功能模块。
type Module struct {
	app *core.App
	mu  sync.Mutex
}

// New 返回分享模块实例。
func New() core.Module { return &Module{} }

// Name 实现 core.Module。
func (*Module) Name() string { return "share" }

// Init 迁移模型并注册登录、公开访问与内部共享路由。
func (m *Module) Init(app *core.App) error {
	if app == nil || app.DB == nil || app.VFS == nil || app.API == nil || app.Public == nil || app.Cfg == nil {
		return errors.New("share 初始化参数无效")
	}
	m.app = app
	if err := app.Migrate(&Link{}, &Session{}, &Challenge{}, &InternalShare{}); err != nil {
		return err
	}
	app.VFS.AddMountResolver("share", m.resolveScopeMount)
	app.API.Route("/shares", func(r chi.Router) {
		r.Post("/", m.create)
		r.Get("/", m.list)
		r.Get("/{id}", m.get)
		r.Put("/{id}", m.update)
		r.Delete("/{id}", m.remove)
		r.Post("/internal", m.createInternal)
		r.Get("/internal", m.listInternal)
		r.Delete("/internal/{id}", m.removeInternal)
	})
	app.Public.Route("/s/{token}", func(r chi.Router) {
		r.Get("/info", m.publicInfo)
		r.Post("/auth", m.publicAuth)
		r.Get("/list", m.publicList)
		r.Get("/download", m.publicDownload)
		r.Post("/upload", m.publicUpload)
		r.Post("/otp", m.publicOTP)
	})
	app.SetFeature("share", true)
	app.OnStart(func(ctx context.Context) error {
		app.Go("share-expiration", func(ctx context.Context) { m.cleanupLoop(ctx) })
		return nil
	})
	return nil
}

func (m *Module) cleanupLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			now := time.Now().UTC()
			_ = m.app.DB.WithContext(ctx).Where("expires_at < ?", now).Delete(&Session{}).Error
			_ = m.app.DB.WithContext(ctx).Where("expires_at < ?", now.Add(24*time.Hour)).Delete(&Challenge{}).Error
		}
	}
}

func hash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func hmacCode(key, value string) string {
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = mac.Write([]byte(value))
	return hex.EncodeToString(mac.Sum(nil))
}

func nowUTC() time.Time { return time.Now().UTC() }

func (m *Module) identity(r *http.Request) (*auth.Identity, error) {
	id := core.CurrentUser(r)
	if id == nil || id.User == nil || !id.User.Active() {
		return nil, errs.Unauthorized("请先登录")
	}
	return id, nil
}

func (m *Module) userFS(ctx context.Context, u *store.User, r *http.Request) (vfs.UserFS, error) {
	return m.app.UserFSFor(ctx, u, vfs.ReqMeta{
		Protocol: vfs.ProtoShare, IP: httpx.ClientIP(r), UserAgent: r.UserAgent(),
	})
}

func (m *Module) baseURL(r *http.Request) string {
	if base := strings.TrimRight(m.app.Cfg.Server.HTTP.BaseURL, "/"); base != "" {
		return base
	}
	if base := strings.TrimRight(m.app.Settings.String(settingBaseURL, ""), "/"); base != "" {
		u, err := url.Parse(base)
		if err == nil && u.Host != "" && (u.Scheme == "http" || u.Scheme == "https") {
			return strings.TrimRight(base, "/")
		}
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func splitList(value string) []string {
	parts := strings.FieldsFunc(value, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == '\r'
	})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if v := strings.TrimSpace(p); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func normalizeEmail(value string) string { return strings.ToLower(strings.TrimSpace(value)) }

func validEmail(value string) bool {
	value = normalizeEmail(value)
	if len(value) > 254 || strings.Count(value, "@") != 1 {
		return false
	}
	local, domain, _ := strings.Cut(value, "@")
	return local != "" && domain != "" && !strings.ContainsAny(value, " \t\r\n<>,\"'") && strings.Contains(domain, ".")
}

func parseTime(value string) (*time.Time, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(value))
	if err != nil {
		return nil, errs.BadRequest("过期时间必须是 RFC3339 格式")
	}
	t = t.UTC()
	return &t, nil
}

func parseMode(value string) (string, error) {
	switch value {
	case "", ModeReadOnly:
		return ModeReadOnly, nil
	case ModeUpload, ModeReadWrite:
		return value, nil
	default:
		return "", errs.BadRequest("mode 只能是 read_only、upload 或 read_write")
	}
}

func permsForMode(mode string) vfs.Perm {
	base := vfs.PermList | vfs.PermDownload
	switch mode {
	case ModeUpload:
		return base | vfs.PermUpload | vfs.PermMkdir
	case ModeReadWrite:
		return base | vfs.PermUpload | vfs.PermMkdir | vfs.PermOverwrite | vfs.PermDelete | vfs.PermRename
	default:
		return base
	}
}

func parseIPRules(value string) ([]netip.Prefix, error) {
	rules := splitList(value)
	out := make([]netip.Prefix, 0, len(rules))
	for _, rule := range rules {
		rule = strings.TrimSpace(rule)
		if p, err := netip.ParsePrefix(rule); err == nil {
			out = append(out, p)
			continue
		}
		addr, err := netip.ParseAddr(rule)
		if err != nil {
			return nil, errs.BadRequest("IP 限制 %q 不是合法的 IP 或 CIDR", rule)
		}
		out = append(out, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return out, nil
}

func ipAllowed(r *http.Request, rules string) (bool, error) {
	if strings.TrimSpace(rules) == "" {
		return true, nil
	}
	prefixes, err := parseIPRules(rules)
	if err != nil {
		return false, err
	}
	raw := httpx.ClientIP(r)
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		return false, errs.Forbidden("客户端 IP 无法识别，拒绝访问")
	}
	addr = addr.Unmap()
	for _, p := range prefixes {
		if p.Contains(addr) {
			return true, nil
		}
	}
	return false, nil
}

func emailAllowed(email, rules string) bool {
	if strings.TrimSpace(rules) == "" {
		return true
	}
	email = normalizeEmail(email)
	for _, item := range splitList(rules) {
		if normalizeEmail(item) == email {
			return true
		}
	}
	return false
}

func (m *Module) governance() (requirePassword bool, maxDays int, denyPublic bool) {
	return m.app.Settings.Bool(settingForcePass, false), m.app.Settings.Int(settingMaxDays, 0),
		m.app.Settings.Bool(settingDenyPublic, false)
}

type linkRequest struct {
	Path           string   `json:"path"`
	Mode           string   `json:"mode"`
	Password       string   `json:"password,omitempty"`
	ExpiresAt      string   `json:"expires_at,omitempty"`
	MaxDownloads   int64    `json:"max_downloads"`
	IPRules        string   `json:"ip_rules,omitempty"`
	Emails         []string `json:"emails,omitempty"`
	RequireOTP     *bool    `json:"require_otp"`
	ClearPassword  bool     `json:"clear_password,omitempty"`
	ClearExpires   bool     `json:"clear_expires,omitempty"`
	ClearDownloads bool     `json:"clear_downloads,omitempty"`
	ClearIPRules   bool     `json:"clear_ip_rules,omitempty"`
	ClearEmails    bool     `json:"clear_emails,omitempty"`
}

type linkView struct {
	Link
	URL              string `json:"url"`
	Token            string `json:"token,omitempty"`
	HasPassword      bool   `json:"has_password"`
	RequiresPassword bool   `json:"requires_password,omitempty"`
	RequiresOTP      bool   `json:"requires_otp"`
	IPAllowed        bool   `json:"ip_allowed,omitempty"`
}

func (m *Module) view(link *Link, r *http.Request, token string) linkView {
	if token == "" && link.TokenEncrypted != "" {
		if raw, err := m.app.Settings.Decrypt(link.TokenEncrypted); err == nil {
			token = string(raw)
		}
	}
	view := linkView{
		Link: *link, Token: token,
		HasPassword: link.PasswordHash != "", RequiresPassword: link.PasswordHash != "",
		RequiresOTP: link.RequireOTP,
	}
	if token != "" {
		view.URL = m.baseURL(r) + "/s/" + token
	}
	view.PasswordHash = ""
	allowed, err := ipAllowed(r, link.IPRules)
	view.IPAllowed = err == nil && allowed
	return view
}

func (m *Module) create(w http.ResponseWriter, r *http.Request) {
	id, err := m.identity(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var req linkRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, r, err)
		return
	}
	p, err := vfs.CleanPath(req.Path)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if p == "/" {
		httpx.Error(w, r, errs.BadRequest("不能分享虚拟根目录"))
		return
	}
	mode, err := parseMode(req.Mode)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	forcePassword, maxDays, denyPublic := m.governance()
	if denyPublic {
		httpx.Error(w, r, errs.Forbidden("管理员已禁止创建公开链接"))
		return
	}
	if forcePassword && req.Password == "" {
		httpx.Error(w, r, errs.BadRequest("管理员要求公开链接必须设置密码"))
		return
	}
	if req.MaxDownloads < 0 {
		httpx.Error(w, r, errs.BadRequest("下载次数上限不能为负数"))
		return
	}
	if len(req.IPRules) > 4096 || len(req.Emails) > 100 {
		httpx.Error(w, r, errs.BadRequest("IP 规则或邮箱白名单过长"))
		return
	}
	if _, err := parseIPRules(req.IPRules); err != nil {
		httpx.Error(w, r, err)
		return
	}
	emails := make([]string, 0, len(req.Emails))
	for _, email := range req.Emails {
		email = normalizeEmail(email)
		if !validEmail(email) {
			httpx.Error(w, r, errs.BadRequest("邮箱 %q 格式无效", email))
			return
		}
		emails = append(emails, email)
	}
	requireOTP := req.RequireOTP != nil && *req.RequireOTP
	if requireOTP && len(emails) == 0 {
		httpx.Error(w, r, errs.BadRequest("启用邮箱验证码时必须配置邮箱白名单"))
		return
	}
	if requireOTP {
		if _, _, err := m.smtpConfig(); err != nil {
			httpx.Error(w, r, err)
			return
		}
	}
	expires, err := parseTime(req.ExpiresAt)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	now := nowUTC()
	if expires != nil && !expires.After(now) {
		httpx.Error(w, r, errs.BadRequest("过期时间必须晚于当前时间"))
		return
	}
	if maxDays > 0 {
		limit := now.AddDate(0, 0, maxDays)
		if expires == nil || expires.After(limit) {
			httpx.Error(w, r, errs.BadRequest("公开链接有效期不能超过 %d 天", maxDays))
			return
		}
	}
	ufs, err := m.userFS(r.Context(), id.User, r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	resolved, err := ufs.Resolve(r.Context(), p)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if resolved.Mount == nil || resolved.Rel == "" {
		httpx.Error(w, r, errs.BadRequest("不能分享挂载根目录或虚拟目录"))
		return
	}
	info, err := ufs.Stat(r.Context(), p)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := ufs.Check(r.Context(), p, vfs.PermShare, false); err != nil {
		httpx.Error(w, r, err)
		return
	}
	write := mode == ModeUpload || mode == ModeReadWrite
	if err := ufs.Check(r.Context(), p, permsForMode(mode)&^vfs.PermShare, write); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if !info.IsDir && mode != ModeReadOnly {
		httpx.Error(w, r, errs.BadRequest("单文件分享只能使用 read_only 模式"))
		return
	}
	if info.IsSymlink {
		httpx.Error(w, r, errs.Forbidden("不能公开分享符号链接"))
		return
	}
	token, err := randomToken(linkTokenBytes)
	if err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	tokenEncrypted, err := m.app.Settings.Encrypt([]byte(token))
	if err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	link := &Link{
		ID: newID(), TokenHash: hash(token), TokenEncrypted: tokenEncrypted, OwnerID: id.User.ID, OwnerUsername: id.User.Username,
		Path: p, Name: info.Name, Mode: mode, ExpiresAt: expires, MaxDownloads: req.MaxDownloads,
		IPRules: strings.TrimSpace(req.IPRules), Emails: strings.Join(emails, ","), RequireOTP: requireOTP,
	}
	if req.Password != "" {
		link.PasswordHash, err = auth.HashPassword(req.Password)
		if err != nil {
			httpx.Error(w, r, errs.Internal(err))
			return
		}
	}
	if err := m.app.DB.WithContext(r.Context()).Create(link).Error; err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	httpx.Created(w, m.view(link, r, token))
}

func (m *Module) list(w http.ResponseWriter, r *http.Request) {
	id, err := m.identity(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	tx := m.app.DB.WithContext(r.Context()).Model(&Link{})
	if !id.User.IsAdmin() {
		clauses := []string{"owner_id = ?"}
		args := []any{id.User.ID}
		for _, group := range id.Groups {
			if !group.IsAdmin {
				continue
			}
			clauses = append(clauses, "path LIKE ?")
			args = append(args, "/groups/"+group.Name+"/%")
		}
		tx = tx.Where("("+strings.Join(clauses, " OR ")+")", args...)
	}
	if q := strings.TrimSpace(r.URL.Query().Get("q")); q != "" {
		tx = tx.Where("name LIKE ? OR path LIKE ?", "%"+q+"%", "%"+q+"%")
	}
	var total int64
	if err := tx.Count(&total).Error; err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	page := httpx.ParsePage(r)
	var links []Link
	if err := tx.Order("created_at DESC").Offset(page.Offset()).Limit(page.Limit()).Find(&links).Error; err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	items := make([]linkView, 0, len(links))
	for i := range links {
		items = append(items, m.view(&links[i], r, ""))
	}
	httpx.OK(w, httpx.NewList(items, total))
}

func (m *Module) ownedLink(ctx context.Context, id *auth.Identity, linkID string, allowDelegated bool) (*Link, error) {
	var link Link
	if err := m.app.DB.WithContext(ctx).First(&link, "id = ?", linkID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errs.NotFound("公开链接不存在")
		}
		return nil, errs.Internal(err)
	}
	if link.OwnerID == id.User.ID || id.User.IsAdmin() {
		return &link, nil
	}
	if allowDelegated && m.canManagePath(ctx, id, link.Path) {
		return &link, nil
	}
	return nil, errs.Forbidden("只能管理自己创建的公开链接")
}

func (m *Module) canManagePath(ctx context.Context, id *auth.Identity, p string) bool {
	for _, group := range id.Groups {
		if !group.IsAdmin {
			continue
		}
		prefix := "/groups/" + group.Name
		if vfs.IsPathUnder(p, prefix) {
			return true
		}
	}
	return false
}

func (m *Module) get(w http.ResponseWriter, r *http.Request) {
	id, err := m.identity(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	link, err := m.ownedLink(r.Context(), id, chi.URLParam(r, "id"), true)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.OK(w, m.view(link, r, ""))
}

func (m *Module) update(w http.ResponseWriter, r *http.Request) {
	id, err := m.identity(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	link, err := m.ownedLink(r.Context(), id, chi.URLParam(r, "id"), true)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var req linkRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, r, err)
		return
	}
	nextMode := link.Mode
	if req.Mode != "" {
		nextMode, err = parseMode(req.Mode)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
	}
	owner, err := m.app.Store.GetUser(r.Context(), link.OwnerID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	ownerFS, err := m.userFS(r.Context(), owner, r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	info, err := ownerFS.Stat(r.Context(), link.Path)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if info.IsSymlink || (!info.IsDir && nextMode != ModeReadOnly) {
		httpx.Error(w, r, errs.Forbidden("当前路径不能使用所选公开分享模式"))
		return
	}
	write := nextMode == ModeUpload || nextMode == ModeReadWrite
	if err := ownerFS.Check(r.Context(), link.Path, vfs.PermShare|permsForMode(nextMode), write); err != nil {
		httpx.Error(w, r, err)
		return
	}
	fields := map[string]any{}
	if req.Mode != "" {
		fields["mode"] = nextMode
	}
	if req.Password != "" {
		hash, err := auth.HashPassword(req.Password)
		if err != nil {
			httpx.Error(w, r, errs.Internal(err))
			return
		}
		fields["password_hash"] = hash
	} else if req.ClearPassword {
		if m.app.Settings.Bool(settingForcePass, false) {
			httpx.Error(w, r, errs.BadRequest("管理员要求公开链接必须设置密码"))
			return
		}
		fields["password_hash"] = ""
	}
	if req.ExpiresAt != "" {
		expires, err := parseTime(req.ExpiresAt)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		fields["expires_at"] = expires
	} else if req.ClearExpires {
		fields["expires_at"] = nil
	}
	if req.MaxDownloads > 0 || req.ClearDownloads {
		fields["max_downloads"] = req.MaxDownloads
	}
	if req.IPRules != "" || req.ClearIPRules {
		if _, err := parseIPRules(req.IPRules); err != nil {
			httpx.Error(w, r, err)
			return
		}
		fields["ip_rules"] = strings.TrimSpace(req.IPRules)
	}
	if len(req.Emails) > 0 || req.ClearEmails {
		emails := make([]string, 0, len(req.Emails))
		for _, email := range req.Emails {
			email = normalizeEmail(email)
			if !validEmail(email) {
				httpx.Error(w, r, errs.BadRequest("邮箱 %q 格式无效", email))
				return
			}
			emails = append(emails, email)
		}
		fields["emails"] = strings.Join(emails, ",")
	}
	nextRequireOTP := link.RequireOTP
	if req.RequireOTP != nil {
		nextRequireOTP = *req.RequireOTP
	}
	if req.ClearEmails {
		nextRequireOTP = false
	}
	fields["require_otp"] = nextRequireOTP
	nextEmails, ok := fields["emails"].(string)
	if !ok {
		nextEmails = link.Emails
	}
	if nextRequireOTP && len(splitList(nextEmails)) == 0 {
		httpx.Error(w, r, errs.BadRequest("启用邮箱验证码时必须配置邮箱白名单"))
		return
	}
	if nextRequireOTP {
		if _, _, err := m.smtpConfig(); err != nil {
			httpx.Error(w, r, err)
			return
		}
	}
	if expires, ok := fields["expires_at"].(*time.Time); ok && expires != nil {
		now := nowUTC()
		if !expires.After(now) {
			httpx.Error(w, r, errs.BadRequest("过期时间必须晚于当前时间"))
			return
		}
		if maxDays := m.app.Settings.Int(settingMaxDays, 0); maxDays > 0 && expires.After(now.AddDate(0, 0, maxDays)) {
			httpx.Error(w, r, errs.BadRequest("公开链接有效期不能超过 %d 天", maxDays))
			return
		}
	} else if !ok {
		if maxDays := m.app.Settings.Int(settingMaxDays, 0); maxDays > 0 && (link.ExpiresAt == nil || link.ExpiresAt.After(nowUTC().AddDate(0, 0, maxDays))) {
			httpx.Error(w, r, errs.BadRequest("公开链接有效期不能超过 %d 天", maxDays))
			return
		}
	} else if m.app.Settings.Int(settingMaxDays, 0) > 0 {
		httpx.Error(w, r, errs.BadRequest("公开链接必须设置有效期"))
		return
	}
	if err := m.app.DB.WithContext(r.Context()).Model(&Link{}).Where("id = ?", link.ID).Updates(fields).Error; err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	if err := m.app.DB.WithContext(r.Context()).First(link, "id = ?", link.ID).Error; err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	httpx.OK(w, m.view(link, r, ""))
}

func (m *Module) remove(w http.ResponseWriter, r *http.Request) {
	id, err := m.identity(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	link, err := m.ownedLink(r.Context(), id, chi.URLParam(r, "id"), true)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	err = m.app.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("link_id = ?", link.ID).Delete(&Session{}).Error; err != nil {
			return err
		}
		if err := tx.Where("link_id = ?", link.ID).Delete(&Challenge{}).Error; err != nil {
			return err
		}
		return tx.Delete(&Link{}, "id = ?", link.ID).Error
	})
	if err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	httpx.NoContent(w)
}

func (m *Module) loadLink(ctx context.Context, token string) (*Link, error) {
	if len(token) < 20 || len(token) > 128 {
		return nil, errs.NotFound("公开链接不存在")
	}
	var link Link
	if err := m.app.DB.WithContext(ctx).First(&link, "token_hash = ?", hash(token)).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errs.NotFound("公开链接不存在")
		}
		return nil, errs.Internal(err)
	}
	if link.ExpiresAt != nil && !link.ExpiresAt.After(nowUTC()) {
		return nil, errs.New(http.StatusGone, "link_expired", "公开链接已过期")
	}
	return &link, nil
}

func (m *Module) loadOwner(ctx context.Context, link *Link) (*store.User, error) {
	u, err := m.app.Store.GetUser(ctx, link.OwnerID)
	if err != nil {
		return nil, err
	}
	if !u.Active() {
		return nil, errs.Forbidden("分享者账号已停用")
	}
	return u, nil
}

func (m *Module) scopedFS(ctx context.Context, link *Link, r *http.Request) (vfs.UserFS, *store.User, error) {
	u, err := m.loadOwner(ctx, link)
	if err != nil {
		return nil, nil, err
	}
	groups, err := m.app.Store.UserMemberships(ctx, u.ID)
	if err != nil {
		return nil, nil, err
	}
	meta := vfs.ReqMeta{Protocol: vfs.ProtoShare, IP: httpx.ClientIP(r), UserAgent: r.UserAgent()}
	ownerPrincipal := vfs.NewPrincipal(u, groups)
	ownerPrincipal.Role = store.RoleUser
	ownerFS := m.app.VFS.For(ctx, ownerPrincipal, meta)
	write := link.Mode == ModeUpload || link.Mode == ModeReadWrite
	if err := ownerFS.Check(ctx, link.Path, vfs.PermShare|permsForMode(link.Mode), write); err != nil {
		return nil, nil, err
	}
	p := vfs.NewPrincipal(u, groups)
	p.Role = store.RoleUser
	p.QuotaBytes, p.QuotaFiles = 0, 0
	p.Scope = &vfs.Scope{
		Root: shareScopeRoot(link.ID), Perms: permsForMode(link.Mode) & vfs.ParsePerms(u.Permissions),
		ShareID: link.ID, ReadOnly: link.Mode == ModeReadOnly,
		Extra: map[string]any{
			"token_hash": link.TokenHash, shareScopePathKey: link.Path, shareScopeLinkKey: link.ID,
		},
	}
	if !p.Scope.Perms.Has(vfs.PermList) && !p.Scope.Perms.Has(vfs.PermDownload) {
		return nil, nil, errs.Forbidden("分享者没有可分享的读取权限")
	}
	return m.app.VFS.For(ctx, p, meta), u, nil
}

func secretFromRequest(r *http.Request) string {
	if value := r.Header.Get("X-Share-Session"); value != "" {
		return value
	}
	if c, err := r.Cookie("fb_share_" + chi.URLParam(r, "token")); err == nil {
		return c.Value
	}
	return ""
}

func (m *Module) sessionFor(ctx context.Context, link *Link, r *http.Request) (*Session, error) {
	secret := secretFromRequest(r)
	if secret == "" {
		return nil, nil
	}
	parts := strings.SplitN(secret, ".", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil, nil
	}
	var session Session
	if err := m.app.DB.WithContext(ctx).First(&session,
		"id = ? AND link_id = ? AND secret_hash = ? AND expires_at > ?",
		parts[0], link.ID, hash(parts[1]), nowUTC()).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, errs.Internal(err)
	}
	if session.IP != httpx.ClientIP(r) {
		return nil, errs.Forbidden("访问会话与客户端 IP 不匹配")
	}
	return &session, nil
}

func (m *Module) accessState(link *Link, session *Session) (passwordOK, otpOK bool, email string) {
	if session != nil {
		return session.PasswordOK, session.EmailOK, session.Email
	}
	return false, false, ""
}

func (m *Module) publicInfo(w http.ResponseWriter, r *http.Request) {
	link, err := m.loadLink(r.Context(), chi.URLParam(r, "token"))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	allowed, err := ipAllowed(r, link.IPRules)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if !allowed {
		httpx.Error(w, r, errs.Forbidden("客户端 IP 不在允许范围内"))
		return
	}
	session, err := m.sessionFor(r.Context(), link, r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	passwordOK, otpOK, email := m.accessState(link, session)
	passwordRequired := link.PasswordHash != "" && !passwordOK
	otpRequired := link.RequireOTP && !otpOK
	ufs, _, err := m.scopedFS(r.Context(), link, r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	info, err := ufs.Stat(r.Context(), "/")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	remaining := int64(-1)
	if link.MaxDownloads > 0 {
		remaining = link.MaxDownloads - link.Downloads
		if remaining < 0 {
			remaining = 0
		}
	}
	httpx.OK(w, map[string]any{
		"id": link.ID, "name": link.Name, "path": link.Path, "is_dir": info.IsDir,
		"mode": link.Mode, "expires_at": link.ExpiresAt, "remaining_downloads": remaining,
		"requires_password": passwordRequired, "requires_otp": otpRequired, "email": email,
		"ip_allowed": true, "authenticated": !passwordRequired && !otpRequired,
	})
}

type authRequest struct {
	Password string `json:"password,omitempty"`
	Email    string `json:"email,omitempty"`
	Code     string `json:"code,omitempty"`
}

func (m *Module) saveSession(ctx context.Context, link *Link, r *http.Request, state *Session) (string, error) {
	secret, err := randomToken(secretBytes)
	if err != nil {
		return "", errs.Internal(err)
	}
	sessionID, err := randomToken(secretBytes)
	if err != nil {
		return "", errs.Internal(err)
	}
	state.ID = sessionID
	state.LinkID = link.ID
	state.SecretHash = hash(secret)
	state.IP = httpx.ClientIP(r)
	state.ExpiresAt = nowUTC().Add(sessionTTL)
	if err := m.app.DB.WithContext(ctx).Create(state).Error; err != nil {
		return "", errs.Internal(err)
	}
	return sessionID + "." + secret, nil
}

func setShareCookie(w http.ResponseWriter, r *http.Request, token, secret string) {
	http.SetCookie(w, &http.Cookie{
		Name: "fb_share_" + token, Value: secret, Path: "/api/v1/s/" + token,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Expires: nowUTC().Add(sessionTTL),
		Secure: r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"),
	})
}

func (m *Module) publicAuth(w http.ResponseWriter, r *http.Request) {
	link, err := m.loadLink(r.Context(), chi.URLParam(r, "token"))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if allowed, err := ipAllowed(r, link.IPRules); err != nil {
		httpx.Error(w, r, err)
		return
	} else if !allowed {
		httpx.Error(w, r, errs.Forbidden("客户端 IP 不在允许范围内"))
		return
	}
	var req authRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, r, err)
		return
	}
	state := &Session{}
	if existing, err := m.sessionFor(r.Context(), link, r); err != nil {
		httpx.Error(w, r, err)
		return
	} else if existing != nil {
		state = existing
	}
	if link.PasswordHash != "" && !state.PasswordOK {
		ok, err := auth.VerifyPassword(link.PasswordHash, req.Password)
		if err != nil || !ok {
			httpx.Error(w, r, errs.New(http.StatusUnauthorized, errs.CodeInvalidCredentials, "分享密码错误"))
			return
		}
		state.PasswordOK = true
	}
	if link.RequireOTP && !state.EmailOK {
		if err := m.verifyOTP(r.Context(), link, state, req); err != nil {
			httpx.Error(w, r, err)
			return
		}
	}
	if (!state.PasswordOK && link.PasswordHash != "") || (!state.EmailOK && link.RequireOTP) {
		httpx.Error(w, r, errs.Unauthorized("请先完成密码或邮箱验证"))
		return
	}
	secret := secretFromRequest(r)
	if state.ID == "" {
		secret, err = m.saveSession(r.Context(), link, r, state)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
	} else {
		if err := m.app.DB.WithContext(r.Context()).Model(&Session{}).Where("id = ?", state.ID).
			Updates(map[string]any{"password_ok": state.PasswordOK, "email_ok": state.EmailOK, "email": state.Email}).Error; err != nil {
			httpx.Error(w, r, errs.Internal(err))
			return
		}
	}
	setShareCookie(w, r, chi.URLParam(r, "token"), secret)
	httpx.OK(w, map[string]any{
		"session": secret, "requires_password": false, "requires_otp": false,
		"email": state.Email, "expires_at": state.ExpiresAt,
	})
}

func (m *Module) challengeFilter(link *Link, email, ip string) map[string]any {
	return map[string]any{"link_id": link.ID, "email": email, "ip": ip}
}

func (m *Module) smtpConfig() (SMTPConfig, string, error) {
	var config SMTPConfig
	ok, err := m.app.Settings.JSON(settingSMTP, &config)
	if err != nil {
		return config, "", errs.New(503, errs.CodeUnavailable, "SMTP 配置格式错误：%v", err)
	}
	if !ok || strings.TrimSpace(config.Host) == "" || strings.TrimSpace(config.From) == "" {
		return config, "", errs.New(503, errs.CodeUnavailable, "未配置 SMTP，不能发送邮箱验证码")
	}
	password, _, err := m.app.Settings.Secret(settingSMTPSecret)
	if err != nil {
		return config, "", errs.New(503, errs.CodeUnavailable, "SMTP 密码读取失败：%v", err)
	}
	if config.Port == 0 {
		config.Port = 587
	}
	return config, password, nil
}

func (m *Module) sendOTP(ctx context.Context, link *Link, email, ip string, code string) error {
	config, password, err := m.smtpConfig()
	if err != nil {
		return err
	}
	msg := mail.NewMsg()
	if err := msg.From(config.From); err != nil {
		return errs.New(503, errs.CodeUnavailable, "SMTP 发件人无效：%v", err)
	}
	if err := msg.To(email); err != nil {
		return errs.BadRequest("邮箱地址无效：%v", err)
	}
	msg.Subject("文件分享验证码")
	msg.SetBodyString(mail.TypeTextPlain, "本次文件分享验证码："+code+"\n验证码 10 分钟内有效，请勿转发。")
	timeout := time.Duration(config.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	host, err := m.verifySMTPHost(ctx, config)
	if err != nil {
		return err
	}
	opts := []mail.Option{
		mail.WithPort(config.Port), mail.WithTimeout(timeout),
		mail.WithDialContextFunc(m.smtpDialer(config, timeout)),
	}
	if config.SSL {
		opts = append(opts, mail.WithSSL(), mail.WithTLSPolicy(mail.NoTLS))
	} else if config.AllowInsecure {
		opts = append(opts, mail.WithTLSPolicy(mail.NoTLS))
	} else {
		opts = append(opts, mail.WithTLSPolicy(mail.TLSMandatory))
	}
	if config.Username != "" {
		if password == "" {
			return errs.New(503, errs.CodeUnavailable, "SMTP 账号密码未配置，不能发送邮箱验证码")
		}
		opts = append(opts, mail.WithSMTPAuth(mail.SMTPAuthPlain), mail.WithUsername(config.Username), mail.WithPassword(password))
	} else {
		opts = append(opts, mail.WithSMTPAuth(mail.SMTPAuthNoAuth))
	}
	client, err := mail.NewClient(host, opts...)
	if err != nil {
		return errs.New(502, "email_failed", "创建 SMTP 客户端失败：%v", err)
	}
	sendCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := client.DialAndSendWithContext(sendCtx, msg); err != nil {
		return errs.New(502, "email_failed", "验证码发送失败：%v", err)
	}
	return nil
}

func (m *Module) verifySMTPHost(ctx context.Context, config SMTPConfig) (string, error) {
	host := strings.TrimSpace(config.Host)
	if host == "" || strings.ContainsAny(host, "/\\@ \t") {
		return "", errs.New(503, errs.CodeUnavailable, "SMTP 主机配置无效")
	}
	var addrs []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		addrs = append(addrs, ip.Unmap())
	} else {
		records, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return "", errs.New(502, "email_failed", "SMTP 域名解析失败：%v", err)
		}
		for _, record := range records {
			if addr, ok := netip.AddrFromSlice(record.IP); ok {
				addrs = append(addrs, addr.Unmap())
			}
		}
	}
	if len(addrs) == 0 {
		return "", errs.New(502, "email_failed", "SMTP 主机没有可解析地址")
	}
	for _, addr := range addrs {
		if !config.AllowInsecure && (addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsUnspecified()) {
			return "", errs.Forbidden("SMTP 地址指向受限网络")
		}
	}
	return host, nil
}

func (m *Module) smtpDialer(config SMTPConfig, timeout time.Duration) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return nil, errs.BadRequest("SMTP 地址格式错误：%v", err)
		}
		if !strings.EqualFold(host, config.Host) {
			return nil, errs.Forbidden("SMTP 连接地址与配置不一致")
		}
		return (&net.Dialer{Timeout: timeout}).DialContext(ctx, network, address)
	}
}

func (m *Module) publicOTP(w http.ResponseWriter, r *http.Request) {
	link, err := m.loadLink(r.Context(), chi.URLParam(r, "token"))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if !link.RequireOTP {
		httpx.Error(w, r, errs.BadRequest("该链接未启用邮箱验证码"))
		return
	}
	if allowed, err := ipAllowed(r, link.IPRules); err != nil {
		httpx.Error(w, r, err)
		return
	} else if !allowed {
		httpx.Error(w, r, errs.Forbidden("客户端 IP 不在允许范围内"))
		return
	}
	var req authRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, r, err)
		return
	}
	email := normalizeEmail(req.Email)
	if !validEmail(email) || !emailAllowed(email, link.Emails) {
		httpx.Error(w, r, errs.Forbidden("邮箱不在分享白名单内"))
		return
	}
	ip := httpx.ClientIP(r)
	filter := m.challengeFilter(link, email, ip)
	var challenge Challenge
	err = m.app.DB.WithContext(r.Context()).Where(filter).First(&challenge).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		challenge = Challenge{LinkID: link.ID, Email: email, IP: ip}
	} else if err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	now := nowUTC()
	if challenge.ID != 0 && now.Before(challenge.ResendAt) {
		httpx.Error(w, r, errs.New(429, errs.CodeRateLimited, "验证码发送过于频繁，请稍后再试"))
		return
	}
	if challenge.ID == 0 || !now.Before(challenge.ExpiresAt) {
		challenge.Attempts, challenge.SentCount = 0, 0
	}
	if challenge.SentCount >= otpMaxSends {
		httpx.Error(w, r, errs.New(429, errs.CodeRateLimited, "验证码发送次数已达上限"))
		return
	}
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	code := strconv.FormatUint(1_000_000+binary.BigEndian.Uint64(buf)%1_000_000, 10)[1:]
	state := &Session{}
	if existing, err := m.sessionFor(r.Context(), link, r); err != nil {
		httpx.Error(w, r, err)
		return
	} else if existing != nil {
		state = existing
	}
	if link.PasswordHash != "" && !state.PasswordOK {
		ok, err := auth.VerifyPassword(link.PasswordHash, req.Password)
		if err != nil || !ok {
			httpx.Error(w, r, errs.New(http.StatusUnauthorized, errs.CodeInvalidCredentials, "分享密码错误"))
			return
		}
		state.PasswordOK = true
	}
	if err := m.sendOTP(r.Context(), link, email, ip, code); err != nil {
		httpx.Error(w, r, err)
		return
	}
	challenge.CodeHash = hmacCode(hash(link.TokenHash), email+"|"+ip+"|"+code)
	challenge.ExpiresAt = now.Add(otpTTL)
	challenge.ResendAt = now.Add(otpResendInterval)
	challenge.SentCount++
	if err := m.app.DB.WithContext(r.Context()).Save(&challenge).Error; err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	if state.ID == "" {
		secret, err := m.saveSession(r.Context(), link, r, state)
		if err != nil {
			_ = m.app.DB.WithContext(context.Background()).Delete(&Challenge{}, challenge.ID).Error
			httpx.Error(w, r, err)
			return
		}
		setShareCookie(w, r, chi.URLParam(r, "token"), secret)
	} else if err := m.app.DB.WithContext(r.Context()).Model(&Session{}).Where("id = ?", state.ID).
		Update("password_ok", state.PasswordOK).Error; err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	httpx.OK(w, map[string]any{"email": email, "expires_at": challenge.ExpiresAt, "resend_at": challenge.ResendAt})
}

func (m *Module) verifyOTP(ctx context.Context, link *Link, state *Session, req authRequest) error {
	email := normalizeEmail(req.Email)
	if email == "" {
		email = normalizeEmail(state.Email)
	}
	if !validEmail(email) || !emailAllowed(email, link.Emails) || strings.TrimSpace(req.Code) == "" {
		return errs.Unauthorized("邮箱或验证码不正确")
	}
	var challenge Challenge
	where := m.challengeFilter(link, email, state.IP)
	if err := m.app.DB.WithContext(ctx).Where(where).First(&challenge).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errs.Unauthorized("请先获取邮箱验证码")
		}
		return errs.Internal(err)
	}
	now := nowUTC()
	if !now.Before(challenge.ExpiresAt) || challenge.Attempts >= otpMaxAttempts {
		return errs.Unauthorized("验证码已过期，请重新获取")
	}
	want := hmacCode(hash(link.TokenHash), email+"|"+state.IP+"|"+strings.TrimSpace(req.Code))
	if subtle.ConstantTimeCompare([]byte(want), []byte(challenge.CodeHash)) != 1 {
		_ = m.app.DB.WithContext(ctx).Model(&Challenge{}).Where("id = ?", challenge.ID).
			UpdateColumn("attempts", gorm.Expr("attempts + 1")).Error
		return errs.Unauthorized("邮箱或验证码不正确")
	}
	if err := m.app.DB.WithContext(ctx).Delete(&Challenge{}, challenge.ID).Error; err != nil {
		return errs.Internal(err)
	}
	state.EmailOK, state.Email = true, email
	return nil
}

func (m *Module) authorizePublic(r *http.Request) (*Link, *Session, vfs.UserFS, error) {
	link, err := m.loadLink(r.Context(), chi.URLParam(r, "token"))
	if err != nil {
		return nil, nil, nil, err
	}
	if allowed, err := ipAllowed(r, link.IPRules); err != nil {
		return nil, nil, nil, err
	} else if !allowed {
		return nil, nil, nil, errs.Forbidden("客户端 IP 不在允许范围内")
	}
	session, err := m.sessionFor(r.Context(), link, r)
	if err != nil {
		return nil, nil, nil, err
	}
	passwordOK, otpOK, _ := m.accessState(link, session)
	if link.PasswordHash != "" && !passwordOK {
		return nil, nil, nil, errs.Unauthorized("请先验证分享密码")
	}
	if link.RequireOTP && !otpOK {
		return nil, nil, nil, errs.Unauthorized("请先完成邮箱验证码验证")
	}
	ufs, _, err := m.scopedFS(r.Context(), link, r)
	if err != nil {
		return nil, nil, nil, err
	}
	return link, session, ufs, nil
}

func (m *Module) publicList(w http.ResponseWriter, r *http.Request) {
	_, _, ufs, err := m.authorizePublic(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	p := r.URL.Query().Get("path")
	if p == "" {
		p = "/"
	}
	info, err := ufs.Stat(r.Context(), p)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if !info.IsDir {
		httpx.OK(w, httpx.NewList([]vfs.FileInfo{info}, 1))
		return
	}
	items, err := ufs.ReadDir(r.Context(), p)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	page := httpx.ParsePage(r)
	httpx.OK(w, httpx.NewList(httpx.Slice(items, page), int64(len(items))))
}

func (m *Module) publicDownload(w http.ResponseWriter, r *http.Request) {
	link, _, ufs, err := m.authorizePublic(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	p := r.URL.Query().Get("path")
	if p == "" {
		p = "/"
	}
	info, err := ufs.Stat(r.Context(), p)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if info.IsDir {
		if err := m.reserveDownload(r, link); err != nil {
			httpx.Error(w, r, err)
			return
		}
		if err := m.downloadArchive(w, r, link, ufs, p); err != nil {
			m.releaseDownload(r.Context(), link.ID)
			// 响应已经可能写出部分 ZIP 数据，不再追加 JSON；连接关闭由 net/http 处理。
			return
		}
		return
	}
	if err := m.reserveDownload(r, link); err != nil {
		httpx.Error(w, r, err)
		return
	}
	reader, err := ufs.Open(r.Context(), p)
	if err != nil {
		m.releaseDownload(r.Context(), link.ID)
		httpx.Error(w, r, err)
		return
	}
	defer func() { _ = reader.Close() }()
	filename := info.Name
	if filename == "" {
		filename = path.Base(link.Path)
	}
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", httpx.ContentDisposition("attachment", filename))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "private, no-store")
	http.ServeContent(w, r, filename, info.ModTime, reader)
}

func (m *Module) reserveDownload(r *http.Request, link *Link) error {
	reserve := m.app.DB.WithContext(r.Context()).Model(&Link{}).
		Where("id = ? AND (expires_at IS NULL OR expires_at > ?)", link.ID, nowUTC())
	if link.MaxDownloads > 0 {
		reserve = reserve.Where("downloads < max_downloads")
	}
	reserve = reserve.UpdateColumn("downloads", gorm.Expr("downloads + 1"))
	if reserve.Error != nil {
		return errs.Internal(reserve.Error)
	}
	if reserve.RowsAffected != 1 {
		return errs.New(http.StatusGone, "download_limit_reached", "公开链接下载次数已用尽")
	}
	return nil
}

func (m *Module) releaseDownload(ctx context.Context, linkID string) {
	_ = m.app.DB.WithContext(context.WithoutCancel(ctx)).Model(&Link{}).Where("id = ?", linkID).
		UpdateColumn("downloads", gorm.Expr("downloads - 1")).Error
}

func (m *Module) downloadArchive(w http.ResponseWriter, r *http.Request, link *Link, ufs vfs.UserFS, p string) error {
	rootName := path.Base(strings.TrimSuffix(p, "/"))
	if rootName == "." || rootName == "/" || rootName == "" {
		rootName = link.Name
	}
	if rootName == "" {
		rootName = "share"
	}
	h := w.Header()
	h.Set("Content-Type", "application/zip")
	h.Set("Content-Disposition", httpx.ContentDisposition("attachment", rootName+".zip"))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "private, no-store")
	zw := zip.NewWriter(w)
	var files int
	err := vfs.Walk(r.Context(), ufs, p, func(name string, info vfs.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if info.IsSymlink {
			if info.IsDir {
				return fs.SkipDir
			}
			return nil
		}
		rel := strings.TrimPrefix(name, p)
		rel = strings.TrimPrefix(rel, "/")
		if rel == "" || rel == "." {
			rel = rootName
		} else {
			rel = path.Join(rootName, rel)
		}
		if info.IsDir {
			header := &zip.FileHeader{Name: strings.TrimSuffix(rel, "/") + "/", Method: zip.Store}
			header.SetMode(info.Mode)
			header.SetModTime(info.ModTime)
			_, err := zw.CreateHeader(header)
			return err
		}
		maxFiles := m.app.Cfg.Upload.MaxZipFiles
		if maxFiles > 0 && files >= maxFiles {
			return errs.TooLarge("目录下载文件数超过上限")
		}
		files++
		reader, err := ufs.Open(r.Context(), name)
		if err != nil {
			return err
		}
		header := &zip.FileHeader{Name: rel, Method: zip.Deflate}
		header.SetMode(info.Mode)
		header.SetModTime(info.ModTime)
		writer, err := zw.CreateHeader(header)
		if err != nil {
			_ = reader.Close()
			return err
		}
		_, copyErr := vfs.CopyStream(r.Context(), writer, reader, nil)
		closeErr := reader.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
	if err != nil {
		_ = zw.Close()
		return err
	}
	return zw.Close()
}

func (m *Module) publicUpload(w http.ResponseWriter, r *http.Request) {
	link, _, ufs, err := m.authorizePublic(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if !permsForMode(link.Mode).Has(vfs.PermUpload) {
		httpx.Error(w, r, errs.Forbidden("该公开链接不允许上传"))
		return
	}
	maxUpload := m.app.VFS.MaxFileSize()
	if maxUpload > 0 {
		// 为 multipart 边界和文件头预留少量空间，实际文件上限仍由 UserFS 强制检查。
		limit := maxUpload + (16 << 20)
		r.Body = http.MaxBytesReader(w, r.Body, limit)
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			httpx.Error(w, r, errs.TooLarge("上传文件超过单文件大小上限"))
		} else {
			httpx.Error(w, r, errs.BadRequest("缺少 file 上传字段：%v", err))
		}
		return
	}
	defer file.Close()
	if maxUpload > 0 && header.Size > maxUpload {
		httpx.Error(w, r, errs.TooLarge("上传文件超过单文件大小上限"))
		return
	}
	name := path.Base(header.Filename)
	if err := vfs.ValidateName(name); err != nil {
		httpx.Error(w, r, err)
		return
	}
	base := r.URL.Query().Get("path")
	if base == "" {
		base = "/"
	}
	baseInfo, err := ufs.Stat(r.Context(), base)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	target := name
	if baseInfo.IsDir {
		target, err = vfs.Join(base, name)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
	} else {
		httpx.Error(w, r, errs.BadRequest("上传目标必须是目录"))
		return
	}
	writer, err := ufs.Create(r.Context(), target, vfs.CreateOptions{Overwrite: httpx.QueryBool(r, "overwrite")})
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	n, err := vfs.CopyStream(r.Context(), writer, file, nil)
	if err != nil {
		_ = writer.Abort()
		httpx.Error(w, r, err)
		return
	}
	if err := writer.Close(); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.Created(w, map[string]any{"path": target, "size": writer.Written(), "read": n})
}

type internalRequest struct {
	Paths          []string `json:"paths"`
	Target         string   `json:"target"`
	TargetID       uint     `json:"target_id"`
	TargetUsername string   `json:"target_username,omitempty"`
	Dest           string   `json:"dest"`
}

func (m *Module) internalDestination(ctx context.Context, id *auth.Identity, req *internalRequest, sourceFS vfs.UserFS) (string, vfs.UserFS, error) {
	var base string
	targetFS := sourceFS
	if req.Target != TargetUser && strings.TrimSpace(req.TargetUsername) != "" {
		return "", nil, errs.BadRequest("target_username 仅适用于 user 目标")
	}
	switch req.Target {
	case TargetPublic:
		base = "/public"
	case TargetGroup:
		if req.TargetID == 0 {
			return "", nil, errs.BadRequest("缺少 target_id")
		}
		membership, ok := id.Principal().InGroup(req.TargetID)
		if !ok && !id.User.IsAdmin() {
			return "", nil, errs.Forbidden("不能共享到未加入的组")
		}
		if id.User.IsAdmin() && !ok {
			group, err := m.app.Store.GetGroup(ctx, req.TargetID)
			if err != nil {
				return "", nil, err
			}
			membership = store.Membership{GroupID: group.ID, Name: group.Name, DisplayName: group.DisplayName, GID: group.GID}
			groups := append([]store.Membership(nil), id.Principal().Groups...)
			groups = append(groups, membership)
			targetFS = m.app.VFS.For(ctx, vfs.NewPrincipal(id.User, groups), vfs.ReqMeta{Protocol: vfs.ProtoShare})
		}
		base = "/groups/" + membership.Name
	case TargetUser:
		username := strings.TrimSpace(req.TargetUsername)
		var (
			user *store.User
			err  error
		)
		if username != "" {
			user, err = m.app.Store.GetUserByUsername(ctx, username)
			if err != nil {
				return "", nil, err
			}
			if req.TargetID != 0 && req.TargetID != user.ID {
				return "", nil, errs.BadRequest("target_id 与 target_username 不一致")
			}
			req.TargetID = user.ID
		} else {
			if req.TargetID == 0 {
				return "", nil, errs.BadRequest("缺少 target_id 或 target_username")
			}
			user, err = m.app.Store.GetUser(ctx, req.TargetID)
			if err != nil {
				return "", nil, err
			}
		}
		if !user.Active() {
			return "", nil, errs.Forbidden("目标用户账号已停用")
		}
		targetFS, err = m.app.UserFSFor(ctx, user, vfs.ReqMeta{Protocol: vfs.ProtoShare})
		if err != nil {
			return "", nil, err
		}
		mounts, err := targetFS.Mounts(ctx)
		if err != nil {
			return "", nil, err
		}
		for _, mount := range mounts {
			if mount.Kind == store.MountHome {
				base = mount.Path
				break
			}
		}
		if base == "" {
			return "", nil, errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "目标用户没有可用的个人空间")
		}
	default:
		return "", nil, errs.BadRequest("target 只能是 group、public 或 user")
	}
	if req.Dest != "" {
		dest, err := vfs.Join(base, req.Dest)
		if err != nil {
			return "", nil, err
		}
		if !vfs.IsPathUnder(dest, base) {
			return "", nil, errs.Forbidden("目标目录超出共享空间")
		}
		base = dest
	}
	info, err := targetFS.Stat(ctx, base)
	if err != nil {
		return "", nil, err
	}
	if !info.IsDir {
		return "", nil, errs.BadRequest("共享目标必须是目录")
	}
	if err := targetFS.Check(ctx, base, vfs.PermUpload, true); err != nil {
		return "", nil, err
	}
	return base, targetFS, nil
}

// copyBetweenFS 只通过两个经过认证的 UserFS 访问文件，用于跨用户/组/公共目录共享。
func (m *Module) copyBetweenFS(ctx context.Context, srcFS, dstFS vfs.UserFS, src, dst string, info vfs.FileInfo) error {
	if info.IsSymlink {
		return errs.Forbidden("不能共享符号链接")
	}
	if info.IsDir {
		if existing, err := dstFS.Stat(ctx, dst); err == nil {
			if !existing.IsDir {
				return errs.Conflict("共享目标不是目录")
			}
		} else if errs.IsCode(err, errs.CodeNotFound) {
			if err := dstFS.Mkdir(ctx, dst); err != nil {
				return err
			}
		} else {
			return err
		}
		children, err := srcFS.ReadDir(ctx, src)
		if err != nil {
			return err
		}
		for _, child := range children {
			if child.IsSymlink {
				return errs.Forbidden("不能共享包含符号链接的目录")
			}
			if err := m.copyBetweenFS(ctx, srcFS, dstFS, path.Join(src, child.Name), path.Join(dst, child.Name), child); err != nil {
				return err
			}
		}
		return nil
	}
	if max := m.app.VFS.MaxFileSize(); max > 0 && info.Size > max {
		return errs.TooLarge("共享文件超过单文件大小上限")
	}
	reader, err := srcFS.Open(ctx, src)
	if err != nil {
		return err
	}
	defer func() { _ = reader.Close() }()
	writer, err := dstFS.Create(ctx, dst, vfs.CreateOptions{Size: info.Size})
	if err != nil {
		return err
	}
	if _, err := vfs.CopyStream(ctx, writer, reader, nil); err != nil {
		_ = writer.Abort()
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	return nil
}

func (m *Module) createInternal(w http.ResponseWriter, r *http.Request) {
	id, err := m.identity(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var req internalRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if len(req.Paths) == 0 || len(req.Paths) > 100 {
		httpx.Error(w, r, errs.BadRequest("paths 必须包含 1 至 100 个路径"))
		return
	}
	ufs, err := m.userFS(r.Context(), id.User, r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	dest, targetFS, err := m.internalDestination(r.Context(), id, &req, ufs)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	records := make([]InternalShare, 0, len(req.Paths))
	for _, raw := range req.Paths {
		source, err := vfs.CleanPath(raw)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		info, err := ufs.Stat(r.Context(), source)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		if err := ufs.Check(r.Context(), source, vfs.PermDownload|vfs.PermShare, false); err != nil {
			httpx.Error(w, r, err)
			return
		}
		target, err := vfs.Join(dest, info.Name)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		if target == source {
			httpx.Error(w, r, errs.BadRequest("源与目标相同"))
			return
		}
		if _, err := targetFS.Stat(r.Context(), target); err == nil {
			httpx.Error(w, r, errs.AlreadyExists("目标 %s 已存在", target))
			return
		} else if !errs.IsCode(err, errs.CodeNotFound) {
			httpx.Error(w, r, err)
			return
		}
		if err := m.copyBetweenFS(r.Context(), ufs, targetFS, source, target, info); err != nil {
			httpx.Error(w, r, err)
			return
		}
		records = append(records, InternalShare{
			OwnerID: id.User.ID, OwnerUsername: id.User.Username, SourcePath: source,
			TargetPath: target, Name: info.Name, Target: req.Target, TargetID: req.TargetID, IsDir: info.IsDir,
		})
	}
	if err := m.app.DB.WithContext(r.Context()).Create(&records).Error; err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	httpx.Created(w, httpx.NewList(records, int64(len(records))))
}

func (m *Module) listInternal(w http.ResponseWriter, r *http.Request) {
	id, err := m.identity(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	tx := m.app.DB.WithContext(r.Context()).Model(&InternalShare{})
	if !id.User.IsAdmin() {
		clauses := []string{"owner_id = ?", "(target = ? AND target_id = ?)"}
		args := []any{id.User.ID, TargetUser, id.User.ID}
		for _, group := range id.Groups {
			if group.IsAdmin {
				clauses = append(clauses, "target_path LIKE ?")
				args = append(args, "/groups/"+group.Name+"/%")
			}
		}
		tx = tx.Where("("+strings.Join(clauses, " OR ")+")", args...)
	}
	var total int64
	if err := tx.Count(&total).Error; err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	page := httpx.ParsePage(r)
	var items []InternalShare
	if err := tx.Order("created_at DESC").Offset(page.Offset()).Limit(page.Limit()).Find(&items).Error; err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	httpx.OK(w, httpx.NewList(items, total))
}

func (m *Module) removeInternal(w http.ResponseWriter, r *http.Request) {
	id, err := m.identity(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	shareID, err := strconv.ParseUint(chi.URLParam(r, "id"), 10, 64)
	if err != nil || shareID == 0 {
		httpx.Error(w, r, errs.BadRequest("共享 ID 无效"))
		return
	}
	var record InternalShare
	if err := m.app.DB.WithContext(r.Context()).First(&record, shareID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			httpx.Error(w, r, errs.NotFound("内部共享不存在"))
			return
		}
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	canManage := record.OwnerID == id.User.ID || id.User.IsAdmin() ||
		(record.Target == TargetUser && record.TargetID == id.User.ID) ||
		m.canManagePath(r.Context(), id, record.TargetPath)
	if !canManage {
		httpx.Error(w, r, errs.Forbidden("只能取消自己创建或所管理组内的共享"))
		return
	}
	var ufs vfs.UserFS
	if record.Target == TargetUser {
		targetUser, err := m.app.Store.GetUser(r.Context(), record.TargetID)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		ufs, err = m.app.UserFSFor(r.Context(), targetUser, vfs.ReqMeta{Protocol: vfs.ProtoShare, IP: httpx.ClientIP(r)})
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
	} else {
		ufs, err = m.userFS(r.Context(), id.User, r)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
	}
	if _, err := ufs.Stat(r.Context(), record.TargetPath); err == nil {
		ctx := vfs.WithPermanentDelete(r.Context())
		if record.IsDir {
			err = ufs.RemoveAll(ctx, record.TargetPath)
		} else {
			err = ufs.Remove(ctx, record.TargetPath)
		}
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
	} else if !errs.IsCode(err, errs.CodeNotFound) {
		httpx.Error(w, r, err)
		return
	}
	if err := m.app.DB.WithContext(r.Context()).Delete(&InternalShare{}, shareID).Error; err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	httpx.NoContent(w)
}
