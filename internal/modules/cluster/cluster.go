// Package cluster 实现数据库节点心跳、设置轮询、锁和当前多副本能力边界。
package cluster

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm/clause"

	"filebrowser/internal/core"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
)

const (
	// ServiceNodes 是事件模板可使用的节点列表扩展键。
	ServiceNodes = "cluster.nodes"
	// ServiceLock 暴露数据库分布式锁，供模块通过 core.App.Service 使用。
	ServiceLock = "cluster.lock"
)

// Node 是集群节点心跳记录。
type Node struct {
	ID         string    `gorm:"primaryKey;size:191" json:"id"`
	Version    string    `gorm:"size:64" json:"version"`
	Status     string    `gorm:"size:16;index" json:"status"`
	LastSeenAt time.Time `gorm:"index;not null" json:"last_seen_at"`
	StartedAt  time.Time `json:"started_at"`
	Meta       string    `gorm:"type:text" json:"meta,omitempty"`
}

type config struct {
	HeartbeatSeconds int `json:"heartbeat_seconds"`
	OfflineSeconds   int `json:"offline_seconds"`
	PollSeconds      int `json:"poll_seconds"`
	RetentionHours   int `json:"retention_hours"`
}

// Limits 说明当前集群模块的真实能力边界，供 /system/info 诚实展示。
type Limits struct {
	SharedDatabase      bool   `json:"shared_database"`
	DatabaseLocks       bool   `json:"database_locks"`
	SettingsPolling     bool   `json:"settings_polling"`
	AllProtocolsPrescan bool   `json:"all_protocols_upload_prescan"`
	WOPIStateShared     bool   `json:"wopi_state_shared"`
	Note                string `json:"note"`
}

// Module 是集群协调模块。
type Module struct {
	app    *core.App
	mu     sync.RWMutex
	cfg    config
	nodeID string
}

// New 返回集群模块。
func New() core.Module { return &Module{} }

// Name 实现 core.Module。
func (m *Module) Name() string { return "cluster" }

// Init 迁移节点表、注册设置订阅与节点管理 API。
func (m *Module) Init(app *core.App) error {
	m.app = app
	m.nodeID = nodeIdentity(app)
	if err := app.Migrate(&Node{}); err != nil {
		return err
	}
	if err := m.reload(); err != nil {
		return err
	}
	app.Provide(ServiceNodes, m)
	app.Provide(ServiceLock, m)
	app.Settings.Subscribe("cluster.", func(string) { _ = m.reload() })
	app.Admin.Get("/cluster/nodes", m.listNodes)
	app.Admin.Get("/cluster/limits", m.limitsHTTP)
	app.Admin.Get("/cluster/settings", m.getSettings)
	app.Admin.Put("/cluster/settings", m.putSettings)
	limits := Limits{
		SharedDatabase: true, DatabaseLocks: app.Locker != nil, SettingsPolling: true,
		AllProtocolsPrescan: false, WOPIStateShared: true,
		Note: "节点心跳、设置轮询、数据库锁和 WOPI 锁/令牌共享数据库；上传预发布扫描依赖 VFS staging 候选流，当前 VFS 未提供时不能宣称全协议发布前扫描。本地 SQLite 仍需单进程写入，跨主机 HA 需要 PostgreSQL。",
	}
	limitsJSON, _ := json.Marshal(limits)
	var decoded map[string]any
	_ = json.Unmarshal(limitsJSON, &decoded)
	app.SetFeature("cluster", decoded)
	app.OnStart(func(context.Context) error {
		if err := m.heartbeat(context.Background()); err != nil {
			return err
		}
		app.Go("cluster-heartbeat", m.loop)
		return nil
	})
	return nil
}

func nodeIdentity(app *core.App) string {
	host, _ := os.Hostname()
	if host == "" {
		host = "node"
	}
	owner := ""
	if app.Locker != nil {
		owner = app.Locker.Owner()
	}
	if owner == "" {
		owner = uuid.NewString()
	}
	return host + "/" + owner
}

func (m *Module) config() config {
	m.mu.RLock()
	cfg := m.cfg
	m.mu.RUnlock()
	return cfg
}

func (m *Module) reload() error {
	cfg := config{HeartbeatSeconds: 10, OfflineSeconds: 30, PollSeconds: 5, RetentionHours: 24}
	_, err := m.app.Settings.JSON("cluster.settings", &cfg)
	if err != nil {
		return err
	}
	if err := validateConfig(&cfg); err != nil {
		return err
	}
	m.mu.Lock()
	m.cfg = cfg
	m.mu.Unlock()
	return nil
}

func validateConfig(cfg *config) error {
	if cfg.HeartbeatSeconds < 1 || cfg.HeartbeatSeconds > 3600 {
		return errs.BadRequest("心跳间隔必须在 1 到 3600 秒之间")
	}
	if cfg.OfflineSeconds < cfg.HeartbeatSeconds*2 {
		return errs.BadRequest("离线判定必须至少为心跳间隔的 2 倍")
	}
	if cfg.OfflineSeconds > 86400 {
		return errs.BadRequest("离线判定不能超过 86400 秒")
	}
	if cfg.PollSeconds < 1 || cfg.PollSeconds > 3600 {
		return errs.BadRequest("设置轮询间隔必须在 1 到 3600 秒之间")
	}
	if cfg.RetentionHours < 1 || cfg.RetentionHours > 8760 {
		return errs.BadRequest("节点记录保留时长必须在 1 到 8760 小时之间")
	}
	return nil
}

func (m *Module) loop(ctx context.Context) {
	cfg := m.config()
	heartbeat := time.NewTimer(time.Duration(cfg.HeartbeatSeconds) * time.Second)
	poll := time.NewTimer(time.Duration(cfg.PollSeconds) * time.Second)
	defer heartbeat.Stop()
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			_ = m.markOffline(context.Background())
			return
		case <-heartbeat.C:
			_ = m.heartbeat(ctx)
			heartbeat.Reset(time.Duration(m.config().HeartbeatSeconds) * time.Second)
		case <-poll.C:
			if err := m.app.Settings.Reload(ctx); err == nil {
				_ = m.reload()
			}
			poll.Reset(time.Duration(m.config().PollSeconds) * time.Second)
		}
	}
}

func (m *Module) heartbeat(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	now := time.Now().UTC()
	meta, _ := json.Marshal(map[string]any{"db_driver": m.app.Cfg.DB.Driver, "version": core.Version})
	row := Node{ID: m.nodeID, Version: core.Version, Status: "online", LastSeenAt: now, StartedAt: now, Meta: string(meta)}
	err := m.app.DB.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "id"}},
		DoUpdates: clause.Assignments(map[string]any{
			"version": core.Version, "status": "online", "last_seen_at": now, "meta": string(meta),
		}),
	}).Create(&row).Error
	if err != nil {
		return err
	}
	return m.reconcile(ctx, now)
}

func (m *Module) reconcile(ctx context.Context, now time.Time) error {
	cfg := m.config()
	reconcile := func(lockCtx context.Context) error {
		cutoff := now.Add(-time.Duration(cfg.OfflineSeconds) * time.Second)
		if err := m.app.DB.WithContext(lockCtx).Model(&Node{}).
			Where("last_seen_at < ? AND status <> ?", cutoff, "offline").
			Update("status", "offline").Error; err != nil {
			return err
		}
		return m.app.DB.WithContext(lockCtx).
			Where("last_seen_at < ?", now.Add(-time.Duration(cfg.RetentionHours)*time.Hour)).
			Delete(&Node{}).Error
	}
	if m.app.Locker == nil {
		return errs.New(503, errs.CodeUnavailable, "集群协调数据库锁未配置")
	}
	lockCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ran, err := m.app.Locker.WithLock(lockCtx, "cluster.reconcile", 30*time.Second, reconcile)
	if err != nil {
		return err
	}
	if !ran {
		return nil
	}
	return nil
}

func (m *Module) markOffline(ctx context.Context) error {
	shutdown, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return m.app.DB.WithContext(shutdown).Model(&Node{}).Where("id = ?", m.nodeID).Update("status", "offline").Error
}

// Nodes 实现事件模板跨模块节点列表扩展。
func (m *Module) Nodes(ctx context.Context) ([]map[string]any, error) {
	var rows []Node
	if err := m.app.DB.WithContext(ctx).Order("id").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		out = append(out, map[string]any{
			"id": row.ID, "status": row.Status, "last_seen_at": row.LastSeenAt.UTC().Format(time.RFC3339),
			"version": row.Version, "started_at": row.StartedAt.UTC().Format(time.RFC3339),
		})
	}
	return out, nil
}

func (m *Module) listNodes(w http.ResponseWriter, r *http.Request) {
	var rows []Node
	page := httpx.ParsePage(r)
	tx := m.app.DB.WithContext(r.Context()).Model(&Node{}).Order("id")
	var total int64
	if err := tx.Count(&total).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := tx.Limit(page.Limit()).Offset(page.Offset()).Find(&rows).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.OK(w, httpx.NewList(rows, total))
}

func (m *Module) limitsHTTP(w http.ResponseWriter, r *http.Request) {
	httpx.OK(w, Limits{
		SharedDatabase: true, DatabaseLocks: m.app.Locker != nil, SettingsPolling: true,
		AllProtocolsPrescan: false, WOPIStateShared: true,
		Note: "节点心跳、设置轮询、数据库锁和 WOPI 状态共享数据库；上传预发布扫描依赖 VFS staging 候选流，当前 VFS 未提供时不能宣称全协议发布前扫描。本地 SQLite 仍需单进程写入，跨主机 HA 需要 PostgreSQL。",
	})
}

func (m *Module) getSettings(w http.ResponseWriter, r *http.Request) {
	httpx.OK(w, m.config())
}

func (m *Module) putSettings(w http.ResponseWriter, r *http.Request) {
	var next config
	if err := httpx.DecodeJSON(r, &next); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := validateConfig(&next); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := m.app.Settings.Set(r.Context(), "cluster.settings", next); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.OK(w, next)
}

// AcquireLock 用数据库锁保证定时任务单实例执行；锁未取得应立即跳过。
func (m *Module) AcquireLock(ctx context.Context, name string, ttl time.Duration, fn func(context.Context) error) (bool, error) {
	if m.app.Locker == nil {
		return false, errs.New(503, errs.CodeUnavailable, "分布式锁未配置")
	}
	if name == "" || ttl < time.Second {
		return false, errs.BadRequest("锁名称或租约时长无效")
	}
	return m.app.Locker.WithLock(ctx, name, ttl, fn)
}

func (m *Module) setConfigForTest(cfg config) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cfg.HeartbeatSeconds < 1 {
		cfg.HeartbeatSeconds = 1
	}
	if cfg.OfflineSeconds < cfg.HeartbeatSeconds*2 {
		cfg.OfflineSeconds = cfg.HeartbeatSeconds * 3
	}
	if cfg.PollSeconds < 1 {
		cfg.PollSeconds = 1
	}
	m.cfg = cfg
}
