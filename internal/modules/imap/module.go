// Package imap 实现 TLS 邮箱附件入库，按 UIDVALIDITY 与 UID 幂等处理。
package imap

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/mail"
	"strconv"
	"strings"
	"time"

	"filebrowser/internal/core"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// Account 是 IMAP 邮箱账号配置。
type Account struct {
	ID              uint       `gorm:"primaryKey" json:"id"`
	Name            string     `json:"name"`
	Host            string     `json:"host"`
	Port            int        `json:"port"`
	TLSMode         string     `json:"tls_mode"`
	Username        string     `json:"username"`
	PasswordRef     string     `json:"-"`
	UserID          uint       `json:"user_id"`
	Destination     string     `json:"destination"`
	Mailbox         string     `json:"mailbox"`
	Enabled         bool       `json:"enabled"`
	IntervalSeconds int        `json:"interval_seconds"`
	MaxMessageBytes int64      `json:"max_message_bytes"`
	MaxAttachments  int        `json:"max_attachments"`
	AllowedSenders  string     `json:"allowed_senders"`
	UIDValidity     uint32     `json:"uid_validity"`
	LastUID         uint32     `json:"last_uid"`
	LastRunAt       *time.Time `json:"last_run_at,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

func (Account) TableName() string { return "imap_accounts" }

// Message 记录已处理的邮件。
type Message struct {
	AccountID   uint   `gorm:"primaryKey"`
	UIDValidity uint32 `gorm:"primaryKey"`
	UID         uint32 `gorm:"primaryKey"`
	CreatedAt   time.Time
}

func (Message) TableName() string { return "imap_messages" }

// Run 记录一次邮件同步运行。
type Run struct {
	ID          uint       `gorm:"primaryKey" json:"id"`
	AccountID   uint       `gorm:"index" json:"account_id"`
	Status      string     `json:"status"`
	Messages    int        `json:"messages"`
	Attachments int        `json:"attachments"`
	Bytes       int64      `json:"bytes"`
	Error       string     `json:"error,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	FinishedAt  *time.Time `json:"finished_at,omitempty"`
}

func (Run) TableName() string { return "imap_runs" }

type accountRequest struct {
	Name            string `json:"name"`
	Host            string `json:"host"`
	Port            int    `json:"port"`
	TLSMode         string `json:"tls_mode"`
	Username        string `json:"username"`
	Password        string `json:"password"`
	UserID          uint   `json:"user_id"`
	Destination     string `json:"destination"`
	Mailbox         string `json:"mailbox"`
	Enabled         bool   `json:"enabled"`
	IntervalSeconds int    `json:"interval_seconds"`
	MaxMessageBytes int64  `json:"max_message_bytes"`
	MaxAttachments  int    `json:"max_attachments"`
	AllowedSenders  string `json:"allowed_senders"`
}

// Module 实现邮件附件入库模块。
type Module struct {
	app   *core.App
	slots chan struct{}
}

// New 创建邮件附件入库模块。
func New() core.Module       { return &Module{slots: make(chan struct{}, 2)} }
func (*Module) Name() string { return "imap" }
func (m *Module) Init(app *core.App) error {
	m.app = app
	if err := app.Migrate(&Account{}, &Message{}, &Run{}); err != nil {
		return err
	}
	app.Admin.Get("/imap/accounts", m.list)
	app.Admin.Post("/imap/accounts", m.save)
	app.Admin.Put("/imap/accounts/{id}", m.save)
	app.Admin.Delete("/imap/accounts/{id}", m.remove)
	app.Admin.Post("/imap/accounts/{id}/run", m.manual)
	app.Admin.Get("/imap/runs", m.runs)
	app.SetFeature("imap", true)
	app.OnStart(func(context.Context) error { app.Go("imap-poll", m.poll); return nil })
	return nil
}
func (m *Module) list(w http.ResponseWriter, r *http.Request) {
	var items []Account
	if err := m.app.DB.WithContext(r.Context()).Order("id").Find(&items).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.OK(w, httpx.NewList(items, int64(len(items))))
}
func (m *Module) validate(ctx context.Context, req *accountRequest) error {
	if req.Name == "" || len(req.Name) > 255 || req.Host == "" || len(req.Host) > 253 || strings.ContainsAny(req.Host, "/\\ \t\n\r") || (strings.Contains(req.Host, ":") && net.ParseIP(req.Host) == nil) || req.Username == "" {
		return errs.BadRequest("名称、邮箱主机和账号必填，主机不能包含协议或路径")
	}
	if req.TLSMode == "" {
		req.TLSMode = "tls"
	}
	if req.TLSMode != "tls" && req.TLSMode != "starttls" {
		return errs.BadRequest("仅支持 tls 或 starttls")
	}
	if req.Port == 0 {
		if req.TLSMode == "tls" {
			req.Port = 993
		} else {
			req.Port = 143
		}
	}
	if req.Port < 1 || req.Port > 65535 {
		return errs.BadRequest("端口无效")
	}
	if req.Mailbox == "" {
		req.Mailbox = "INBOX"
	}
	if len(req.Mailbox) > 255 || strings.ContainsAny(req.Mailbox, "\x00\r\n") {
		return errs.BadRequest("邮箱目录名无效")
	}
	if req.IntervalSeconds == 0 {
		req.IntervalSeconds = 300
	}
	if req.IntervalSeconds < 60 || req.IntervalSeconds > 86400 {
		return errs.BadRequest("轮询间隔须在 60 至 86400 秒之间")
	}
	if req.MaxMessageBytes == 0 {
		req.MaxMessageBytes = 25 << 20
	}
	if req.MaxMessageBytes < 1 || req.MaxMessageBytes > 100<<20 {
		return errs.BadRequest("单邮件上限须在 1 字节至 100 MiB 之间")
	}
	if req.MaxAttachments == 0 {
		req.MaxAttachments = 32
	}
	if req.MaxAttachments < 1 || req.MaxAttachments > 128 {
		return errs.BadRequest("附件数上限须在 1 至 128 之间")
	}
	clean, err := vfs.CleanPath(req.Destination)
	if err != nil {
		return err
	}
	if clean == "/" {
		return errs.BadRequest("目标必须位于可写空间内")
	}
	req.Destination = clean
	user, err := m.app.Store.GetUser(ctx, req.UserID)
	if err != nil {
		return err
	}
	if !user.Active() {
		return errs.BadRequest("目标用户已禁用")
	}
	fsys, err := m.app.UserFSFor(ctx, user, vfs.ReqMeta{Protocol: vfs.ProtoSystem})
	if err != nil {
		return err
	}
	if err := fsys.Check(ctx, clean, vfs.PermUpload|vfs.PermMkdir, true); err != nil {
		return err
	}
	if req.AllowedSenders != "" {
		for _, sender := range strings.Split(req.AllowedSenders, ",") {
			if _, err := mail.ParseAddress(strings.TrimSpace(sender)); err != nil {
				return errs.BadRequest("发件人白名单格式错误")
			}
		}
	}
	return nil
}
func (m *Module) save(w http.ResponseWriter, r *http.Request) {
	var req accountRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := m.validate(r.Context(), &req); err != nil {
		httpx.Error(w, r, err)
		return
	}
	var old Account
	id := chi.URLParam(r, "id")
	if id != "" {
		if err := m.app.DB.WithContext(r.Context()).First(&old, "id = ?", id).Error; err != nil {
			httpx.Error(w, r, store.NotFoundAs(err, "邮箱配置不存在"))
			return
		}
	}
	if old.ID == 0 && req.Password == "" {
		httpx.Error(w, r, errs.BadRequest("首次配置必须提供密码或应用密码"))
		return
	}
	if old.ID != 0 && (old.Host != req.Host || old.Username != req.Username || old.Mailbox != req.Mailbox) {
		httpx.Error(w, r, errs.BadRequest("变更邮箱身份或目录请新建配置，以保留独立的邮件游标"))
		return
	}
	account := Account{ID: old.ID, Name: req.Name, Host: req.Host, Port: req.Port, TLSMode: req.TLSMode, Username: req.Username, PasswordRef: old.PasswordRef, UserID: req.UserID, Destination: req.Destination, Mailbox: req.Mailbox, Enabled: req.Enabled, IntervalSeconds: req.IntervalSeconds, MaxMessageBytes: req.MaxMessageBytes, MaxAttachments: req.MaxAttachments, AllowedSenders: req.AllowedSenders, UIDValidity: old.UIDValidity, LastUID: old.LastUID, LastRunAt: old.LastRunAt, CreatedAt: old.CreatedAt}
	if old.ID != 0 && (old.Host != account.Host || old.Username != account.Username || old.Mailbox != account.Mailbox) {
		account.UIDValidity = 0
		account.LastUID = 0
	}
	if req.Password != "" {
		account.PasswordRef = "imap.password." + uuid.NewString()
		if err := m.app.Settings.SetSecret(r.Context(), account.PasswordRef, req.Password); err != nil {
			httpx.Error(w, r, err)
			return
		}
	}
	if err := m.app.DB.WithContext(r.Context()).Save(&account).Error; err != nil {
		if account.PasswordRef != old.PasswordRef {
			_ = m.app.Settings.Delete(r.Context(), account.PasswordRef)
		}
		httpx.Error(w, r, err)
		return
	}
	if old.PasswordRef != "" && old.PasswordRef != account.PasswordRef {
		_ = m.app.Settings.Delete(r.Context(), old.PasswordRef)
	}
	if id == "" {
		httpx.Created(w, account)
	} else {
		httpx.OK(w, account)
	}
}
func lockName(id uint) string { return fmt.Sprintf("imap.account.%d", id) }
func (m *Module) remove(w http.ResponseWriter, r *http.Request) {
	var account Account
	if err := m.app.DB.First(&account, "id = ?", chi.URLParam(r, "id")).Error; err != nil {
		httpx.Error(w, r, store.NotFoundAs(err, "邮箱配置不存在"))
		return
	}
	lease, ok, err := m.app.Locker.TryLock(r.Context(), lockName(account.ID), 10*time.Second)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if !ok {
		httpx.Error(w, r, errs.Conflict("邮箱正在处理中"))
		return
	}
	defer lease.Unlock(context.WithoutCancel(r.Context()))
	if err := m.app.DB.Delete(&account).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	_ = m.app.Settings.Delete(r.Context(), account.PasswordRef)
	httpx.NoContent(w)
}
func (m *Module) manual(w http.ResponseWriter, r *http.Request) {
	var account Account
	if err := m.app.DB.First(&account, "id = ?", chi.URLParam(r, "id")).Error; err != nil {
		httpx.Error(w, r, store.NotFoundAs(err, "邮箱配置不存在"))
		return
	}
	run, err := m.enqueue(account)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusAccepted, run)
}
func (m *Module) runs(w http.ResponseWriter, r *http.Request) {
	page := httpx.ParsePage(r)
	db := m.app.DB.WithContext(r.Context()).Model(&Run{})
	if id := r.URL.Query().Get("account_id"); id != "" {
		if _, err := strconv.ParseUint(id, 10, 64); err != nil {
			httpx.Error(w, r, errs.BadRequest("account_id 无效"))
			return
		}
		db = db.Where("account_id = ?", id)
	}
	var total int64
	if err := db.Count(&total).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	var items []Run
	if err := db.Order("id DESC").Offset(page.Offset()).Limit(page.Limit()).Find(&items).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.OK(w, httpx.NewList(items, total))
}
func (m *Module) enqueue(account Account) (*Run, error) {
	run := &Run{AccountID: account.ID, Status: "queued"}
	if err := m.app.DB.Create(run).Error; err != nil {
		return nil, err
	}
	_ = m.app.DB.Model(&Account{}).Where("id = ?", account.ID).Update("last_run_at", time.Now().UTC()).Error
	runID := run.ID
	m.app.Go("imap-import", func(ctx context.Context) { m.execute(ctx, account.ID, runID) })
	return run, nil
}
func (m *Module) poll(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			var accounts []Account
			if err := m.app.DB.WithContext(ctx).Where("enabled = ?", true).Find(&accounts).Error; err != nil {
				continue
			}
			now := time.Now()
			for _, account := range accounts {
				if account.LastRunAt == nil || now.Sub(*account.LastRunAt) >= time.Duration(account.IntervalSeconds)*time.Second {
					_, _ = m.enqueue(account)
				}
			}
		}
	}
}
