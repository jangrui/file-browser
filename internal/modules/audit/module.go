// Package audit 记录文件和账户操作审计日志，并提供查询、导出与保留策略。
package audit

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"gorm.io/gorm"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/bus"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
	"filebrowser/internal/vfs"
)

type requestAuditMeta struct {
	Path   string
	Method string
	Status int
}

var errAuditImmutable = errors.New("审计记录不可修改或删除")

type auditBypassKey struct{}

type retentionConfig struct {
	RetentionDays int `yaml:"retention_days"`
}

// Module 实现审计模块。
type Module struct {
	app           *core.App
	retentionDays int
	writeOK       atomic.Bool
}

// New 创建审计模块。
func New() core.Module {
	module := &Module{retentionDays: 90}
	module.writeOK.Store(true)
	return module
}

func (*Module) Name() string { return "audit" }

// Healthy 反映最近一次审计持久化结果，供就绪探针识别只读或写入故障。
func (m *Module) Healthy() bool { return m.writeOK.Load() }

func (m *Module) Init(app *core.App) error {
	if app == nil || app.DB == nil || app.Admin == nil || app.Auth == nil || app.Bus == nil {
		return errs.Internal(errors.New("audit 初始化参数不完整"))
	}
	if err := app.Migrate(&Entry{}); err != nil {
		return errs.Internal(err)
	}
	if app.DB == nil {
		return errs.Internal(errors.New("审计数据库句柄无效"))
	}
	executor := app.DB
	if err := executor.Callback().Create().Before("gorm:create").Register("audit:immutable-create", func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Schema != nil && tx.Statement.Schema.Table == "audit_entries" {
			if allowed, _ := tx.Statement.Context.Value(auditBypassKey{}).(bool); !allowed {
				tx.AddError(errAuditImmutable)
			}
		}
	}); err != nil {
		return errs.Internal(err)
	}
	if err := executor.Callback().Update().Before("gorm:update").Register("audit:immutable-update", func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Schema != nil && tx.Statement.Schema.Table == "audit_entries" {
			tx.AddError(errAuditImmutable)
		}
	}); err != nil {
		return errs.Internal(err)
	}
	if err := executor.Callback().Delete().Before("gorm:delete").Register("audit:immutable-delete", func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Schema != nil && tx.Statement.Schema.Table == "audit_entries" {
			if allowed, _ := tx.Statement.Context.Value(auditBypassKey{}).(bool); !allowed {
				tx.AddError(errAuditImmutable)
			}
		}
	}); err != nil {
		return errs.Internal(err)
	}
	cfg := retentionConfig{RetentionDays: 90}
	if app.Cfg != nil {
		if _, err := app.Cfg.Module(m.Name(), &cfg); err != nil {
			return errs.Internal(err)
		}
	}
	if cfg.RetentionDays < 0 || cfg.RetentionDays > 3650 {
		return errs.BadRequest("audit.retention_days 必须在 0 到 3650 之间")
	}
	m.app = app
	m.retentionDays = cfg.RetentionDays
	m.writeOK.Store(true)
	app.Bus.Subscribe("audit", bus.Wildcard, func(ctx context.Context, event core.Event) {
		if err := m.persist(ctx, event, "event", requestAuditMeta{}); err != nil {
			m.logError("写入审计事件失败", err)
		}
	})
	app.Bus.OnPre(bus.Wildcard, func(ctx context.Context, event *core.Event) error {
		if err := m.persist(ctx, *event, "pre", requestAuditMeta{}); err != nil {
			return errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "审计日志暂不可用，操作已拒绝").Wrap(err)
		}
		return nil
	})
	app.Use(m.httpMiddleware())
	m.registerRoutes()
	app.OnStart(func(ctx context.Context) error {
		if err := m.cleanupOnce(ctx); err != nil {
			return errs.Internal(err)
		}
		app.Go("audit-retention", func(lifecycle context.Context) {
			ticker := time.NewTicker(time.Hour)
			defer ticker.Stop()
			for {
				select {
				case <-lifecycle.Done():
					return
				case <-ticker.C:
					cctx, cancel := context.WithTimeout(lifecycle, 30*time.Second)
					err := m.cleanupOnce(cctx)
					cancel()
					if err != nil {
						m.logError("自动清理审计日志失败", err)
					}
				}
			}
		})
		return nil
	})
	app.SetFeature("audit", true)
	app.Provide("audit", m)
	return nil
}

func (m *Module) httpMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			startedAt := time.Now().UTC()
			identity := auth.FromContext(request.Context())
			if identity == nil {
				resolved, err := m.app.Auth.Identify(request)
				if err == nil {
					identity = resolved
				}
			}
			recorder := &statusWriter{ResponseWriter: writer}
			next.ServeHTTP(recorder, request)
			status := recorder.status
			if status == 0 {
				status = http.StatusOK
			}
			event := core.Event{
				Type:     "http-request",
				Time:     startedAt,
				Protocol: vfs.ProtoHTTP,
				IP:       httpx.ClientIP(request),
				Status:   bus.StatusOK,
				Extra: map[string]any{
					"duration_ms": time.Since(startedAt).Milliseconds(),
				},
			}
			if status >= http.StatusBadRequest {
				event.Status = bus.StatusFailed
				event.Error = fmt.Sprintf("HTTP %d", status)
			}
			if identity != nil && identity.User != nil {
				event.UserID = identity.User.ID
				event.Username = identity.User.Username
				event.Extra["auth_method"] = identity.Method
				event.Extra["session_id"] = identity.SessionID
			}
			event.Extra["request_path"] = request.URL.Path
			event.Extra["request_method"] = request.Method
			event.Extra["request_status"] = status
			m.app.Bus.Publish(context.Background(), event)
		})
	}
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
		w.ResponseWriter.WriteHeader(status)
	}
}

func (w *statusWriter) Write(value []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(value)
}

func (w *statusWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		if w.status == 0 {
			w.WriteHeader(http.StatusOK)
		}
		flusher.Flush()
	}
}

func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("底层响应不支持 Hijack")
	}
	return hijacker.Hijack()
}

func (w *statusWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (m *Module) persist(ctx context.Context, event core.Event, phase string, meta requestAuditMeta) error {
	extra := make(map[string]any, len(event.Extra)+4)
	for key, value := range event.Extra {
		extra[key] = value
	}
	if phase != "" {
		extra["audit_phase"] = phase
	}
	if meta.Path == "" {
		meta.Path, _ = extra["request_path"].(string)
	}
	if meta.Method == "" {
		meta.Method, _ = extra["request_method"].(string)
	}
	if meta.Status == 0 {
		switch value := extra["request_status"].(type) {
		case int:
			meta.Status = value
		case float64:
			meta.Status = int(value)
		}
	}
	var extraBuffer bytes.Buffer
	encoder := json.NewEncoder(&extraBuffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(extra); err != nil {
		m.writeOK.Store(false)
		return err
	}
	extraJSON := bytes.TrimSpace(extraBuffer.Bytes())
	eventTime := event.Time
	if eventTime.IsZero() {
		eventTime = time.Now().UTC()
	}
	status := event.Status
	if status == "" {
		status = bus.StatusOK
	}
	protocol := event.Protocol
	if protocol == "" {
		protocol = vfs.ProtoSystem
	}
	entry := Entry{
		EventID:       event.ID,
		Type:          event.Type,
		Time:          eventTime.UTC(),
		Username:      event.Username,
		UserID:        event.UserID,
		Protocol:      protocol,
		IP:            event.IP,
		VirtualPath:   event.VirtualPath,
		TargetPath:    event.TargetPath,
		Size:          event.Size,
		Status:        status,
		Error:         event.Error,
		ExtraJSON:     string(extraJSON),
		RequestPath:   meta.Path,
		RequestMethod: meta.Method,
		RequestStatus: meta.Status,
	}
	storeContext, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	writeContext := context.WithValue(storeContext, auditBypassKey{}, true)
	if err := m.app.DB.WithContext(writeContext).Create(&entry).Error; err != nil {
		m.writeOK.Store(false)
		return err
	}
	m.writeOK.Store(true)
	return nil
}

func (m *Module) cleanupOnce(ctx context.Context) error {
	days := m.retentionDays
	if m.app != nil && m.app.Settings != nil {
		days = m.app.Settings.Int("audit.retention_days", days)
	}
	if days <= 0 {
		return nil
	}
	if days > 3650 {
		return errors.New("audit.retention_days 超出允许范围")
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -days)
	cleanupContext := context.WithValue(ctx, auditBypassKey{}, true)
	if err := m.app.DB.WithContext(cleanupContext).Where("time < ?", cutoff).Delete(&Entry{}).Error; err != nil {
		return err
	}
	return nil
}

func (m *Module) logError(message string, err error) {
	if m.app != nil && m.app.Log != nil {
		m.app.Log.Error(message, "err", err)
	}
}
