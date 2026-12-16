// Package quota provides user/group quota snapshots and fail-closed write
// checks. Scans and writes are serialized across replicas through core.Locker.
package quota

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"filebrowser/internal/core"
	"filebrowser/internal/core/bus"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

const (
	defaultLeaseTTL       = 30 * time.Second
	defaultReservationTTL = 24 * time.Hour
)

var limitations = []string{
	"外部进程直接写入 NFS 的变更不会实时可见，只有成功执行全量重算后才计入配额。",
	"仅启用字节数或文件数配额的主体执行 fail-closed 检查；未配置任何配额的用户不会因统计快照过期而被阻断。",
	"写入 reservation 默认 24 小时过期，可通过 quota.reservation_ttl 调整；当前 VFS 不提供写进度心跳，上传时间超过该值时应在过期前完成或提高配置。",
	"启用配额的主体在 reservation 过期后会以 quota_stale 拒绝后续写入，并需要管理员成功执行全量重算恢复。",
	"多实例写前检查通过数据库租约与事务串行化；NFS 文件锁不作为配额正确性的依据。",
	"公共/自定义挂载中的文件仅在可解析 UID/GID 时归属用户或组。",
}

// Module implements vfs.QuotaChecker and the quota HTTP endpoints.
type Module struct {
	app       *core.App
	previous  vfs.QuotaChecker
	cancelSub func()
}

// New returns the quota module.
func New() core.Module { return &Module{} }

// Name implements core.Module.
func (*Module) Name() string { return "quota" }

// Init wires quota checks, event finalization, rescan service, and routes.
func (m *Module) Init(app *core.App) error {
	if app == nil || app.DB == nil || app.API == nil || app.Admin == nil ||
		app.VFS == nil || app.Bus == nil || app.Locker == nil {
		return errors.New("配额模块初始化参数无效")
	}
	if err := app.Migrate(&Usage{}, &Reservation{}, &ReservationSubject{}); err != nil {
		return err
	}
	m.app = app
	m.previous = app.VFS.QuotaChecker()
	if err := m.ensureRows(context.Background(), nil); err != nil {
		return err
	}
	app.VFS.SetQuotaChecker(m)
	app.API.Get("/quota", m.handleSelf)
	app.Admin.Get("/quota", m.handleAdmin)
	app.Admin.Post("/quota/rescan", m.handleRescan)
	app.Admin.Put("/quota/settings", m.handleSettings)
	cancelUpload := app.Bus.Subscribe("quota-upload", bus.Upload, m.handleUpload)
	cancelConfig := app.Bus.Subscribe("quota-config", bus.ConfigChange, m.handleConfigChange)
	m.cancelSub = func() {
		cancelUpload()
		cancelConfig()
	}
	app.Provide("quota.rescan", rescanService{m: m})
	app.SetFeature("quota", true)
	app.OnStart(func(context.Context) error {
		app.Go("quota-initial-rescan", func(ctx context.Context) {
			if err := m.Rescan(ctx); err != nil {
				app.Log.Warn("初始配额重算失败，写入将保持安全拒绝", "err", err)
			}
		})
		app.Go("quota-periodic-rescan", m.periodicRescan)
		return nil
	})
	app.OnStop(func(context.Context) error {
		if m.cancelSub != nil {
			m.cancelSub()
		}
		if m.previous != nil {
			app.VFS.SetQuotaChecker(m.previous)
		} else {
			app.VFS.SetQuotaChecker(vfs.NoQuota{})
		}
		return nil
	})
	return nil
}

type rescanService struct{ m *Module }

// Rescan fulfills the shared cross-module contract. Callers must not need to
// import this package or inspect Module fields.
func (s rescanService) Rescan(ctx context.Context) error { return s.m.Rescan(ctx) }

var _ interface{ Rescan(context.Context) error } = rescanService{}

func (m *Module) periodicRescan(ctx context.Context) {
	interval := m.app.Settings.Duration("quota.rescan_interval", time.Hour)
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := m.Rescan(ctx); err != nil && !errors.Is(err, context.Canceled) {
				m.app.Log.Warn("定期配额重算失败", "err", err)
			}
		}
	}
}

func (m *Module) leaseTTL() time.Duration {
	ttl := m.app.Settings.Duration("quota.lock_ttl", defaultLeaseTTL)
	if ttl < time.Second {
		return defaultLeaseTTL
	}
	return ttl
}

func (m *Module) reservationTTL() time.Duration {
	ttl := m.app.Settings.Duration("quota.reservation_ttl", defaultReservationTTL)
	if ttl < time.Second {
		return defaultReservationTTL
	}
	return ttl
}

// handleConfigChange invalidates quota rows when limits or applicable group
// membership can change. The admin API publishes this event after saving
// users, groups and membership edits.
func (m *Module) handleConfigChange(ctx context.Context, ev bus.Event) {
	if ev.Extra == nil {
		return
	}
	kind, _ := ev.Extra["kind"].(string)
	action, _ := ev.Extra["action"].(string)
	id, _ := ev.Extra["id"].(uint)
	if id == 0 {
		switch v := ev.Extra["id"].(type) {
		case int:
			if v > 0 {
				id = uint(v)
			}
		case int64:
			if v > 0 {
				id = uint(v)
			}
		case float64:
			if v > 0 && v == float64(uint(v)) {
				id = uint(v)
			}
		}
	}
	if id == 0 {
		return
	}
	var keys []string
	switch kind {
	case "user":
		if id != 0 {
			if action != "delete" {
				keys = append(keys, userKey(id))
			}
		}
	case "group":
		if id != 0 {
			if action != "delete" {
				keys = append(keys, groupKey(id))
			}
		}
	default:
		return
	}
	if len(keys) == 0 && action != "delete" {
		return
	}
	lease, ok, err := m.app.Locker.TryLock(ctx, "quota.write", m.leaseTTL())
	if err != nil || !ok {
		m.app.Log.Warn("配额配置变更后无法立即标记快照过期", "kind", kind, "id", id, "err", err)
		return
	}
	defer func() { _ = lease.Unlock(context.WithoutCancel(ctx)) }()
	if len(keys) != 0 {
		if err := m.app.DB.WithContext(ctx).Model(&Usage{}).
			Where(clause.IN{Column: clause.Column{Name: "key"}, Values: anyValues(keys)}).
			Update("stale", true).Error; err != nil {
			m.app.Log.Warn("配额配置变更后标记快照过期失败", "kind", kind, "id", id, "err", err)
			return
		}
	}
	if kind == "user" {
		var reservationKeys []string
		if err := m.app.DB.WithContext(ctx).Model(&Reservation{}).
			Where(clause.Eq{Column: clause.Column{Name: "user_id"}, Value: id}).
			Pluck("key", &reservationKeys).Error; err != nil {
			m.app.Log.Warn("配额配置变更后读取用户 reservation 失败", "id", id, "err", err)
			return
		}
		if len(reservationKeys) != 0 {
			if err := m.app.DB.WithContext(ctx).
				Where(clause.IN{Column: clause.Column{Name: "reservation_key"}, Values: anyValues(reservationKeys)}).
				Delete(&ReservationSubject{}).Error; err != nil {
				m.app.Log.Warn("配额配置变更后清理用户 reservation subject 失败", "id", id, "err", err)
				return
			}
		}
		if err := m.app.DB.WithContext(ctx).
			Where(clause.Eq{Column: clause.Column{Name: "user_id"}, Value: id}).
			Delete(&Reservation{}).Error; err != nil {
			m.app.Log.Warn("配额配置变更后清理用户 reservation 失败", "id", id, "err", err)
		}
	}
	if kind == "group" {
		var reservationKeys []string
		if err := m.app.DB.WithContext(ctx).Model(&ReservationSubject{}).
			Where(clause.Eq{Column: clause.Column{Name: "subject_key"}, Value: groupKey(id)}).
			Pluck("reservation_key", &reservationKeys).Error; err != nil {
			m.app.Log.Warn("配额配置变更后读取组 reservation 失败", "id", id, "err", err)
			return
		}
		if err := m.app.DB.WithContext(ctx).
			Where(clause.Eq{Column: clause.Column{Name: "subject_key"}, Value: groupKey(id)}).
			Delete(&ReservationSubject{}).Error; err != nil {
			m.app.Log.Warn("配额配置变更后清理组 reservation 失败", "id", id, "err", err)
			return
		}
		for _, reservationKey := range reservationKeys {
			var remaining int64
			if err := m.app.DB.WithContext(ctx).Model(&ReservationSubject{}).
				Where(clause.Eq{Column: clause.Column{Name: "reservation_key"}, Value: reservationKey}).
				Count(&remaining).Error; err != nil {
				m.app.Log.Warn("配额配置变更后检查组 reservation 失败", "id", id, "err", err)
				return
			}
			if remaining == 0 {
				if err := m.app.DB.WithContext(ctx).
					Where(clause.Eq{Column: clause.Column{Name: "key"}, Value: reservationKey}).
					Delete(&Reservation{}).Error; err != nil {
					m.app.Log.Warn("配额配置变更后清理孤立组 reservation 失败", "id", id, "err", err)
					return
				}
			}
		}
	}
	if action == "delete" {
		key := userKey(id)
		if kind == "group" {
			key = groupKey(id)
		}
		if err := m.app.DB.WithContext(ctx).
			Where(clause.Eq{Column: clause.Column{Name: "key"}, Value: key}).
			Delete(&Usage{}).Error; err != nil {
			m.app.Log.Warn("配额配置删除后清理 usage 失败", "kind", kind, "id", id, "err", err)
		}
	}
}

func (m *Module) ensureRows(ctx context.Context, extra []target) error {
	targets, err := m.allTargets(ctx)
	if err != nil {
		return err
	}
	seen := make(map[string]bool, len(targets)+len(extra))
	rows := make([]Usage, 0, len(targets)+len(extra))
	add := func(t target) {
		if t.Key == "" || seen[t.Key] {
			return
		}
		seen[t.Key] = true
		rows = append(rows, Usage{
			Key: t.Key, Kind: t.Kind, SubjectID: t.ID, Stale: true, UpdatedAt: time.Now().UTC(),
		})
	}
	for _, t := range targets {
		add(t)
	}
	for _, t := range extra {
		add(t)
	}
	if len(rows) == 0 {
		return nil
	}
	return m.app.DB.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&rows).Error
}

func (m *Module) allTargets(ctx context.Context) ([]target, error) {
	users, _, err := m.app.Store.ListUsers(ctx, store.UserQuery{})
	if err != nil {
		return nil, err
	}
	groups, _, err := m.app.Store.ListGroups(ctx, "", 0, 0)
	if err != nil {
		return nil, err
	}
	out := make([]target, 0, len(users)+len(groups))
	for i := range users {
		out = append(out, target{
			Key: userKey(users[i].ID), Kind: "user", ID: users[i].ID,
			LimitBytes: users[i].QuotaBytes, LimitFiles: users[i].QuotaFiles,
		})
	}
	for i := range groups {
		out = append(out, target{
			Key: groupKey(groups[i].ID), Kind: "group", ID: groups[i].ID,
			LimitBytes: groups[i].QuotaBytes, LimitFiles: groups[i].QuotaFiles,
		})
	}
	return out, nil
}

func targetFromUsage(u Usage) target {
	return target{Key: u.Key, Kind: u.Kind, ID: u.SubjectID}
}

func (m *Module) staleError() error {
	return errs.New(503, "quota_stale", "配额统计已失效，请联系管理员执行重算")
}

func usageKeyExists(rows []Usage, key string) bool {
	for i := range rows {
		if rows[i].Key == key {
			return true
		}
	}
	return false
}

func quotaExceeded(kind string, id uint, what string) error {
	return errs.QuotaExceeded("%s配额已用满（%s #%d）", what, kind, id)
}

func (m *Module) rowLock(tx *gorm.DB) *gorm.DB {
	if m.app.DB.Dialector.Name() == "sqlite" {
		return tx
	}
	return tx.Clauses(clause.Locking{Strength: "UPDATE"})
}

var _ core.Module = (*Module)(nil)
var _ vfs.QuotaChecker = (*Module)(nil)
