// Package events 实现事件规则、条件、动作、持久化运行记录、重试、cron 与 Bus 触发。
package events

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	stdmail "net/mail"
	"net/netip"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/robfig/cron/v3"
	"github.com/wneessen/go-mail"
	"gorm.io/gorm"

	"filebrowser/internal/core"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

const cronOptions = cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor

func jsonBytes(value any) ([]byte, error) { return json.Marshal(value) }

// Rule 是持久化的事件规则。
type Rule struct {
	ID          uint      `gorm:"primaryKey" json:"id"`
	Name        string    `gorm:"size:255;not null" json:"name"`
	Enabled     bool      `gorm:"not null;default:true" json:"enabled"`
	Triggers    string    `gorm:"type:text;not null" json:"triggers"`
	Cron        string    `gorm:"size:128" json:"cron,omitempty"`
	Conditions  string    `gorm:"type:text;not null" json:"conditions"`
	ActionIDs   string    `gorm:"type:text;not null" json:"action_ids"`
	MaxRetries  int       `gorm:"not null;default:0" json:"max_retries"`
	Description string    `gorm:"size:1024" json:"description,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// Action 是持久化的动作定义；字符串字段支持 text/template。
type Action struct {
	ID             uint              `gorm:"primaryKey" json:"id"`
	Name           string            `gorm:"size:255;not null" json:"name"`
	Type           string            `gorm:"size:64;not null" json:"type"`
	Scope          string            `gorm:"size:16;not null;default:system" json:"scope"`
	URL            string            `gorm:"type:text" json:"url,omitempty"`
	Method         string            `gorm:"size:16" json:"method,omitempty"`
	Headers        map[string]string `gorm:"-" json:"headers,omitempty"`
	HeadersJSON    string            `gorm:"column:headers;type:text" json:"-"`
	Body           string            `gorm:"type:text" json:"body,omitempty"`
	To             string            `gorm:"size:1024" json:"to,omitempty"`
	Subject        string            `gorm:"size:1024" json:"subject,omitempty"`
	Source         string            `gorm:"type:text" json:"source,omitempty"`
	Path           string            `gorm:"type:text" json:"path,omitempty"`
	Operation      string            `gorm:"size:32" json:"operation,omitempty"`
	Key            string            `gorm:"size:255" json:"key,omitempty"`
	Overwrite      bool              `json:"overwrite"`
	DeleteSource   bool              `json:"delete_source"`
	RetentionDays  int               `json:"retention_days"`
	ArchivePath    string            `gorm:"type:text" json:"archive_path,omitempty"`
	TimeoutSeconds int               `json:"timeout_seconds"`
	CreatedAt      time.Time         `json:"created_at"`
	UpdatedAt      time.Time         `json:"updated_at"`
}

// Condition 是事件匹配条件；全部满足才执行规则。
type Condition struct {
	Type     string   `json:"type"`
	Value    string   `json:"value,omitempty"`
	Values   []string `json:"values,omitempty"`
	MinBytes int64    `json:"min_bytes,omitempty"`
	MaxBytes int64    `json:"max_bytes,omitempty"`
	Negate   bool     `json:"negate,omitempty"`
}

// Run 是一次规则执行的持久记录。
type Run struct {
	ID          uint       `gorm:"primaryKey" json:"id"`
	RuleID      uint       `gorm:"index;not null" json:"rule_id"`
	Trigger     string     `gorm:"size:64;not null" json:"trigger"`
	EventID     string     `gorm:"size:64;index" json:"event_id,omitempty"`
	EventType   string     `gorm:"size:64" json:"event_type,omitempty"`
	VirtualPath string     `gorm:"type:text" json:"virtual_path,omitempty"`
	Status      string     `gorm:"size:16;not null;index" json:"status"`
	Attempts    int        `gorm:"not null" json:"attempts"`
	MaxRetries  int        `gorm:"not null" json:"max_retries"`
	NextRetryAt *time.Time `gorm:"index" json:"next_retry_at,omitempty"`
	StartedAt   time.Time  `json:"started_at"`
	FinishedAt  *time.Time `json:"finished_at,omitempty"`
	Error       string     `gorm:"type:text" json:"error,omitempty"`
	Payload     string     `gorm:"type:text" json:"-"`
	Details     string     `gorm:"type:text" json:"details,omitempty"`
}

type ruleView struct {
	Rule
	TriggerList  []string    `json:"trigger_list"`
	ConditionSet []Condition `json:"condition_set"`
	Actions      []uint      `json:"actions"`
}

type runRequest struct {
	Path      string         `json:"path,omitempty"`
	UserID    uint           `json:"user_id,omitempty"`
	Protocol  string         `json:"protocol,omitempty"`
	Size      int64          `json:"size,omitempty"`
	Trigger   string         `json:"trigger,omitempty"`
	Extra     map[string]any `json:"extra,omitempty"`
	EventType string         `json:"event_type,omitempty"`
}

type smtpConfig struct {
	Host           string `json:"host"`
	Port           int    `json:"port"`
	From           string `json:"from"`
	Username       string `json:"username"`
	Password       string `json:"password,omitempty"`
	PasswordSet    bool   `json:"password_set,omitempty"`
	AllowHost      string `json:"allow_host,omitempty"`
	SSL            bool   `json:"ssl"`
	AllowInsecure  bool   `json:"allow_insecure"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

type webhookConfig struct {
	TimeoutSeconds int      `json:"timeout_seconds"`
	MaxBodyBytes   int64    `json:"max_body_bytes"`
	AllowedCIDRs   []string `json:"allowed_cidrs"`
	BlockPrivate   bool     `json:"block_private"`
}

type smtpConfigInput struct {
	Host           string `json:"host"`
	Port           int    `json:"port"`
	From           string `json:"from"`
	Username       string `json:"username"`
	Password       string `json:"password,omitempty"`
	ClearPassword  bool   `json:"clear_password,omitempty"`
	SSL            bool   `json:"ssl"`
	AllowInsecure  bool   `json:"allow_insecure"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

// WebhookPolicy 控制 webhook 超时、响应上限和出站地址白名单。
type WebhookPolicy struct {
	Timeout      time.Duration
	MaxBodyBytes int64
	AllowedCIDRs []string
	BlockPrivate bool
	Dial         func(ctx context.Context, network, address string) (net.Conn, error)
}

// ActionTemplate 是动作模板的数据视图。
type ActionTemplate struct {
	Event      core.Event
	Rule       Rule
	Action     Action
	User       store.User
	Path       string
	TargetPath string
	Base       string
	Ext        string
	Size       int64
	Now        time.Time
}

type actionContext struct {
	m       *Module
	ctx     context.Context
	rule    Rule
	action  Action
	ev      core.Event
	tpl     ActionTemplate
	userFS  vfs.UserFS
	user    *store.User
	details []string
}

// Module 是事件管理器。
type Module struct {
	app     *core.App
	mu      sync.RWMutex
	webhook WebhookPolicy
	adminID uint
	cron    *cron.Cron
	entries map[uint]cron.EntryID
	started bool
}

// New 返回事件模块。
func New() core.Module { return &Module{entries: map[uint]cron.EntryID{}} }

// Name 实现 core.Module。
func (m *Module) Name() string { return "events" }

// Init 迁移模型、注册路由、订阅 Bus、暴露扩展并准备后台执行。
func (m *Module) Init(app *core.App) error {
	m.app = app
	m.cron = cron.New(cron.WithParser(cron.NewParser(cronOptions)))
	m.webhook = WebhookPolicy{
		Timeout: 5 * time.Second, MaxBodyBytes: 1 << 20,
		AllowedCIDRs: []string{"127.0.0.1/32", "::1/128"}, BlockPrivate: true,
	}
	if err := m.reloadWebhookConfig(); err != nil {
		return err
	}
	if err := app.Migrate(&Rule{}, &Action{}, &Run{}); err != nil {
		return err
	}
	app.Provide(ServiceEventRun, ManualRunner(m))
	app.Settings.Subscribe("events.webhook.", func(string) { _ = m.reloadWebhookConfig() })
	app.Bus.Subscribe("events", "*", func(_ context.Context, ev core.Event) { m.onEvent(ev) })
	app.OnStart(func(context.Context) error {
		m.mu.Lock()
		if m.started {
			m.mu.Unlock()
			return nil
		}
		m.started = true
		m.mu.Unlock()
		if err := m.reloadCron(); err != nil {
			return err
		}
		m.cron.Start()
		app.Go("events-retry", m.retryLoop)
		return nil
	})
	app.OnStop(func(context.Context) error {
		m.mu.Lock()
		started := m.started
		m.started = false
		m.mu.Unlock()
		if started {
			m.cron.Stop()
		}
		return nil
	})
	m.routes()
	return nil
}

func (m *Module) routes() {
	m.app.Admin.Get("/event-rules", m.listRules)
	m.app.Admin.Post("/event-rules", m.createRule)
	m.app.Admin.Route("/event-rules", func(r chi.Router) {
		r.Get("/{id}", m.getRule)
		r.Put("/{id}", m.updateRule)
		r.Delete("/{id}", m.deleteRule)
		r.Post("/{id}/run", m.runRuleHTTP)
	})
	m.app.Admin.Get("/event-actions", m.listActions)
	m.app.Admin.Post("/event-actions", m.createActionHTTP)
	m.app.Admin.Route("/event-actions", func(r chi.Router) {
		r.Get("/{id}", m.getActionHTTP)
		r.Put("/{id}", m.updateActionHTTP)
		r.Delete("/{id}", m.deleteActionHTTP)
	})
	m.app.Admin.Get("/event-runs", m.listRuns)
	m.app.Admin.Get("/event-runs/{id}", m.getRunHTTP)
	m.app.Admin.Post("/event-runs/{id}/retry", m.retryRunHTTP)
	m.app.Admin.Get("/event-settings/webhook", m.getWebhookSettings)
	m.app.Admin.Put("/event-settings/webhook", m.putWebhookSettings)
	m.app.Admin.Get("/event-settings/smtp", m.getSMTPSettings)
	m.app.Admin.Put("/event-settings/smtp", m.putSMTPSettings)
}

// Run 实现 ManualRunner；手动触发不要求额外事件参数。
func (m *Module) Run(ctx context.Context, ruleID uint, trigger string) (uint, error) {
	if trigger == "" {
		trigger = "manual"
	}
	rule, err := m.loadRule(ctx, ruleID)
	if err != nil {
		return 0, err
	}
	ev := core.Event{
		ID: uuid.NewString(), Type: trigger, Time: time.Now().UTC(),
		Protocol: vfs.ProtoSystem, Status: "ok",
		Extra: map[string]any{"trigger": trigger, "rule_id": rule.ID},
	}
	return m.createRun(ctx, rule, trigger, ev, true)
}

func (m *Module) createRun(ctx context.Context, rule Rule, trigger string, ev core.Event, synchronous bool) (uint, error) {
	if !rule.Enabled {
		return 0, errs.Forbidden("规则已停用")
	}
	if !containsString(decodeStringList(rule.Triggers), trigger) {
		return 0, errs.BadRequest("规则未启用 %s 触发器", trigger)
	}
	matched, err := m.conditionsMatch(ctx, rule, ev)
	if err != nil {
		return 0, err
	}
	if !matched {
		return 0, errs.PreconditionFailed("事件不满足规则条件")
	}
	if err := m.checkActions(ctx, rule, ev); err != nil {
		return 0, err
	}
	run := Run{
		RuleID: rule.ID, Trigger: trigger, EventID: ev.ID, EventType: ev.Type,
		VirtualPath: ev.VirtualPath, Status: "running",
		MaxRetries: rule.MaxRetries, StartedAt: time.Now().UTC(), Payload: marshalEvent(ev),
	}
	if err := m.app.DB.WithContext(ctx).Create(&run).Error; err != nil {
		return 0, err
	}
	if synchronous {
		run.Attempts = 1
		if err := m.app.DB.WithContext(ctx).Model(&run).Update("attempts", run.Attempts).Error; err != nil {
			return 0, err
		}
		m.finishRun(ctx, run, ev)
	} else {
		go m.executeRun(run.ID, cloneEvent(ev))
	}
	return run.ID, nil
}

func (m *Module) onEvent(ev core.Event) {
	if ev.Protocol == "event-action" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var rules []Rule
	if err := m.app.DB.WithContext(ctx).Where("enabled = ?", true).Find(&rules).Error; err != nil {
		return
	}
	for _, rule := range rules {
		if !containsString(decodeStringList(rule.Triggers), ev.Type) {
			continue
		}
		matched, err := m.conditionsMatch(ctx, rule, ev)
		if err != nil || !matched || m.checkActions(ctx, rule, ev) != nil {
			continue
		}
		_, _ = m.createRun(ctx, rule, ev.Type, ev, false)
	}
}

func (m *Module) executeRun(runID uint, ev core.Event) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	run, err := m.loadRun(ctx, runID)
	if err != nil || run.Status == "success" {
		return
	}
	run.Attempts++
	run.Status, run.Error, run.NextRetryAt = "running", "", nil
	if err := m.app.DB.WithContext(ctx).Save(&run).Error; err != nil {
		return
	}
	m.finishRun(ctx, run, ev)
}

func (m *Module) finishRun(ctx context.Context, run Run, ev core.Event) {
	rule, err := m.loadRule(ctx, run.RuleID)
	if err != nil {
		m.markRun(run, err, nil)
		return
	}
	var details []string
	for _, id := range decodeUintList(rule.ActionIDs) {
		action, err := m.loadAction(ctx, id)
		if err != nil {
			m.markRun(run, err, details)
			return
		}
		ac, err := m.newActionContext(ctx, rule, action, ev)
		if err != nil {
			m.markRun(run, err, details)
			return
		}
		if err := ac.execute(); err != nil {
			m.markRun(run, err, append(details, ac.details...))
			return
		}
		details = append(details, ac.details...)
	}
	m.markRun(run, nil, details)
}

func (m *Module) markRun(run Run, actionErr error, details []string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	now := time.Now().UTC()
	run.Details = strings.Join(details, "\n")
	if actionErr == nil {
		run.Status, run.Error, run.NextRetryAt, run.FinishedAt = "success", "", nil, &now
	} else {
		run.Error = actionErr.Error()
		run.FinishedAt = nil
		if run.Attempts <= run.MaxRetries {
			run.Status = "pending"
			retryAt := now.Add(time.Duration(run.Attempts) * 5 * time.Second)
			run.NextRetryAt = &retryAt
		} else {
			run.Status, run.NextRetryAt, run.FinishedAt = "failed", nil, &now
		}
	}
	_ = m.app.DB.WithContext(ctx).Save(&run).Error
}

func (m *Module) retryLoop(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.retryDue(ctx)
		}
	}
}

func (m *Module) retryDue(ctx context.Context) {
	if m.app.Locker == nil {
		return
	}
	lockCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, _ = m.app.Locker.WithLock(lockCtx, "events.retry", 15*time.Second, func(lockCtx context.Context) error {
		var runs []Run
		if err := m.app.DB.WithContext(lockCtx).Where("status = ? AND next_retry_at <= ?", "pending", time.Now().UTC()).Limit(20).Find(&runs).Error; err != nil {
			return err
		}
		for _, run := range runs {
			var ev core.Event
			if err := json.Unmarshal([]byte(run.Payload), &ev); err != nil {
				continue
			}
			run.Status, run.NextRetryAt = "running", nil
			if err := m.app.DB.WithContext(lockCtx).Save(&run).Error; err == nil {
				go m.executeRun(run.ID, ev)
			}
		}
		return nil
	})
}

func (m *Module) reloadCron() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cron == nil || m.app == nil {
		return nil
	}
	for _, entry := range m.entries {
		m.cron.Remove(entry)
	}
	m.entries = map[uint]cron.EntryID{}
	var rules []Rule
	if err := m.app.DB.Where("enabled = ?", true).Find(&rules).Error; err != nil {
		return err
	}
	for _, rule := range rules {
		if !containsString(decodeStringList(rule.Triggers), "cron") {
			continue
		}
		ruleCopy := rule
		entry, err := m.cron.AddFunc(rule.Cron, func() { m.fireCron(ruleCopy) })
		if err != nil {
			return fmt.Errorf("规则 %d 的 cron 无效: %w", rule.ID, err)
		}
		m.entries[rule.ID] = entry
	}
	return nil
}

func (m *Module) fireCron(rule Rule) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ev := core.Event{
		ID: uuid.NewString(), Type: "cron", Time: time.Now().UTC(), Status: "ok",
		Protocol: vfs.ProtoSystem, Extra: map[string]any{"trigger": "cron", "rule_id": rule.ID},
	}
	action := func(ctx context.Context) error {
		_, err := m.createRun(ctx, rule, "cron", ev, false)
		return err
	}
	if m.app.Locker == nil {
		_ = action(ctx)
		return
	}
	_, _ = m.app.Locker.WithLock(ctx, "events.cron."+strconv.FormatUint(uint64(rule.ID), 10), 30*time.Second, action)
}

func (m *Module) checkActions(ctx context.Context, rule Rule, ev core.Event) error {
	for _, id := range decodeUintList(rule.ActionIDs) {
		action, err := m.loadAction(ctx, id)
		if err != nil {
			return err
		}
		if action.Scope == "user" && ev.UserID == 0 {
			return errs.Forbidden("动作需要事件关联用户")
		}
		if isFileAction(action.Type) && strings.TrimSpace(ev.VirtualPath) == "" {
			return errs.BadRequest("动作需要事件关联文件路径")
		}
	}
	return nil
}

func (m *Module) newActionContext(ctx context.Context, rule Rule, action Action, ev core.Event) (*actionContext, error) {
	user, err := m.userForContext(ctx, ev)
	if err != nil {
		return nil, err
	}
	fs, err := m.app.UserFSFor(ctx, user, vfs.ReqMeta{Protocol: "event-action"})
	if err != nil {
		return nil, err
	}
	tpl := ActionTemplate{
		Event: ev, Rule: rule, Action: action, User: *user,
		Path: ev.VirtualPath, TargetPath: ev.TargetPath,
		Base: path.Base(ev.VirtualPath), Ext: path.Ext(ev.VirtualPath), Size: ev.Size,
		Now: time.Now().UTC(),
	}
	if tpl.Base == "/" || tpl.Base == "." {
		tpl.Base = ""
	}
	return &actionContext{m: m, ctx: ctx, rule: rule, action: action, ev: ev, tpl: tpl, userFS: fs, user: user}, nil
}

func (a *actionContext) execute() error {
	switch a.action.Type {
	case "webhook":
		return a.webhook()
	case "email":
		return a.email()
	case "copy", "move", "delete", "mkdir", "archive", "retention":
		return a.file()
	case "quota_rescan":
		return a.extension(ServiceQuotaRescan, func(service any) error {
			s, ok := service.(QuotaRescanner)
			if !ok {
				return errs.New(503, errs.CodeUnavailable, "配额重算扩展接口不匹配")
			}
			return s.Rescan(a.ctx)
		})
	case "icap_scan":
		return a.extension(ServiceICAPScan, func(service any) error {
			s, ok := service.(Scanner)
			if !ok {
				return errs.New(503, errs.CodeUnavailable, "ICAP 扫描扩展接口不匹配")
			}
			virtualPath := a.ev.VirtualPath
			if rendered, err := renderString(a.action.Path, a.tpl); err == nil && strings.TrimSpace(rendered) != "" {
				virtualPath = rendered
			}
			clean, detail, err := s.Scan(a.ctx, a.user.ID, virtualPath)
			if detail != "" {
				a.details = append(a.details, detail)
			}
			if err != nil {
				return err
			}
			if !clean {
				return errs.Rejected("文件扫描未通过：%s", detail)
			}
			return nil
		})
	case "pgp", "pgp_encrypt", "pgp_decrypt":
		return a.extension(ServicePGPTransform, func(service any) error {
			s, ok := service.(PGPTransformer)
			if !ok {
				return errs.New(503, errs.CodeUnavailable, "PGP 扩展接口不匹配")
			}
			operation := a.action.Type
			if operation == "pgp" {
				operation = a.action.Operation
			}
			destination, err := renderString(a.action.Path, a.tpl)
			if err != nil {
				return err
			}
			return s.Transform(a.ctx, a.user.ID, operation, a.ev.VirtualPath, destination, a.action.Key)
		})
	case "wopi_token_cleanup":
		return a.extension(ServiceWOPITokenCleanup, func(service any) error {
			s, ok := service.(TokenCleaner)
			if !ok {
				return errs.New(503, errs.CodeUnavailable, "WOPI 清理扩展接口不匹配")
			}
			n, err := s.Cleanup(a.ctx)
			if err == nil {
				a.details = append(a.details, "清理令牌数："+strconv.FormatInt(n, 10))
			}
			return err
		})
	default:
		return errs.BadRequest("未知动作类型：%s", a.action.Type)
	}
}

func (a *actionContext) extension(name string, fn func(any) error) error {
	service, ok := a.m.app.Service(name)
	if !ok || service == nil {
		return errs.New(503, errs.CodeUnavailable, "扩展 %s 未注册", name)
	}
	return fn(service)
}

func (a *actionContext) render(value string) (string, error) {
	return renderString(value, a.tpl)
}

func renderString(value string, data any) (string, error) {
	if value == "" {
		return "", nil
	}
	parsed, err := template.New("action").Option("missingkey=zero").Parse(value)
	if err != nil {
		return "", errs.BadRequest("动作模板语法错误：%v", err)
	}
	var buf bytes.Buffer
	if err := parsed.Execute(&buf, data); err != nil {
		return "", errs.BadRequest("动作模板执行失败：%v", err)
	}
	return buf.String(), nil
}

func (a *actionContext) webhook() error {
	rawURL, err := a.render(a.action.URL)
	if err != nil {
		return err
	}
	method := strings.ToUpper(strings.TrimSpace(a.action.Method))
	if method == "" {
		method = http.MethodPost
	}
	if method != http.MethodGet && method != http.MethodPost && method != http.MethodPut {
		return errs.BadRequest("webhook 方法只能是 GET、POST 或 PUT")
	}
	body, err := a.render(a.action.Body)
	if err != nil {
		return err
	}
	policy := a.m.policy()
	u, ips, port, err := resolveWebhookAddress(a.ctx, rawURL, policy)
	if err != nil {
		return err
	}
	client := webhookClient(u, ips, port, policy)
	ctx, cancel := context.WithTimeout(a.ctx, policy.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, u.String(), strings.NewReader(body))
	if err != nil {
		return errs.BadRequest("webhook 请求无效：%v", err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	for key, value := range a.action.Headers {
		rendered, err := a.render(value)
		if err != nil {
			return err
		}
		req.Header.Set(key, rendered)
	}
	resp, err := client.Do(req)
	if err != nil {
		return errs.New(502, "webhook_failed", "webhook 请求失败：%v", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, policy.MaxBodyBytes+1))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return errs.New(502, "webhook_failed", "webhook 返回 HTTP %d", resp.StatusCode)
	}
	return nil
}

func (m *Module) reloadWebhookConfig() error {
	cfg := webhookConfig{
		TimeoutSeconds: 5,
		MaxBodyBytes:   1 << 20,
		AllowedCIDRs:   []string{"127.0.0.1/32", "::1/128"},
		BlockPrivate:   true,
	}
	if _, err := m.app.Settings.JSON("events.webhook", &cfg); err != nil {
		return err
	}
	if err := validateWebhookConfig(&cfg); err != nil {
		return err
	}
	m.mu.Lock()
	m.webhook = WebhookPolicy{
		Timeout: time.Duration(cfg.TimeoutSeconds) * time.Second, MaxBodyBytes: cfg.MaxBodyBytes,
		AllowedCIDRs: append([]string(nil), cfg.AllowedCIDRs...), BlockPrivate: cfg.BlockPrivate,
	}
	m.mu.Unlock()
	return nil
}

func validateWebhookConfig(cfg *webhookConfig) error {
	if cfg.TimeoutSeconds < 1 || cfg.TimeoutSeconds > 60 {
		return errs.BadRequest("webhook 超时必须在 1 到 60 秒之间")
	}
	if cfg.MaxBodyBytes < 1 || cfg.MaxBodyBytes > 16<<20 {
		return errs.BadRequest("webhook 响应上限必须在 1 字节到 16 MiB 之间")
	}
	if len(cfg.AllowedCIDRs) == 0 {
		return errs.BadRequest("webhook 地址白名单不能为空")
	}
	seen := make(map[string]struct{}, len(cfg.AllowedCIDRs))
	for i, raw := range cfg.AllowedCIDRs {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(raw))
		if err != nil {
			return errs.BadRequest("webhook 白名单 %q 格式错误", raw)
		}
		prefix = prefix.Masked()
		cfg.AllowedCIDRs[i] = prefix.String()
		seen[prefix.String()] = struct{}{}
	}
	cfg.AllowedCIDRs = cfg.AllowedCIDRs[:0]
	for prefix := range seen {
		cfg.AllowedCIDRs = append(cfg.AllowedCIDRs, prefix)
	}
	sort.Strings(cfg.AllowedCIDRs)
	return nil
}

func (m *Module) getWebhookSettings(w http.ResponseWriter, r *http.Request) {
	policy := m.policy()
	httpx.OK(w, webhookConfig{
		TimeoutSeconds: int(policy.Timeout / time.Second),
		MaxBodyBytes:   policy.MaxBodyBytes,
		AllowedCIDRs:   append([]string(nil), policy.AllowedCIDRs...),
		BlockPrivate:   policy.BlockPrivate,
	})
}

func (m *Module) putWebhookSettings(w http.ResponseWriter, r *http.Request) {
	var next webhookConfig
	if err := httpx.DecodeJSON(r, &next); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := validateWebhookConfig(&next); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := m.app.Settings.Set(r.Context(), "events.webhook", next); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := m.reloadWebhookConfig(); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.OK(w, next)
}

func (m *Module) policy() WebhookPolicy {
	m.mu.RLock()
	policy := m.webhook
	m.mu.RUnlock()
	if policy.Timeout <= 0 {
		policy.Timeout = 5 * time.Second
	}
	if policy.MaxBodyBytes <= 0 {
		policy.MaxBodyBytes = 1 << 20
	}
	return policy
}

func webhookClient(u *url.URL, ips []netip.Addr, port string, policy WebhookPolicy) *http.Client {
	addrPort := port
	if addrPort == "" {
		if u.Scheme == "https" {
			addrPort = "443"
		} else {
			addrPort = "80"
		}
	}
	dial := policy.Dial
	if dial == nil {
		dialer := &net.Dialer{Timeout: policy.Timeout}
		dial = dialer.DialContext
	}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var errsOut []error
			for _, ip := range ips {
				conn, err := dial(ctx, network, net.JoinHostPort(ip.String(), addrPort))
				if err == nil {
					return conn, nil
				}
				errsOut = append(errsOut, err)
			}
			return nil, errors.Join(errsOut...)
		},
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			ServerName: u.Hostname(),
		},
		ForceAttemptHTTP2: true,
	}
	return &http.Client{
		Timeout:   policy.Timeout,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func resolveWebhookAddress(ctx context.Context, rawURL string, policy WebhookPolicy) (*url.URL, []netip.Addr, string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, nil, "", errs.BadRequest("webhook URL 仅支持 http 或 https")
	}
	host := u.Hostname()
	if host == "" || u.User != nil || u.Fragment != "" {
		return nil, nil, "", errs.BadRequest("webhook URL 主机无效或包含凭据")
	}
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return nil, nil, "", errs.BadRequest("webhook URL 端口无效")
	}
	prefixes := make([]netip.Prefix, 0, len(policy.AllowedCIDRs))
	for _, item := range policy.AllowedCIDRs {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(item))
		if err != nil {
			return nil, nil, "", errs.BadRequest("webhook 白名单 %q 格式错误", item)
		}
		prefixes = append(prefixes, prefix.Masked())
	}
	if len(prefixes) == 0 {
		return nil, nil, "", errs.Forbidden("webhook 地址白名单为空，拒绝出站")
	}
	records, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(records) == 0 {
		return nil, nil, "", errs.New(502, "webhook_failed", "webhook 域名解析失败：%v", err)
	}
	ips := make([]netip.Addr, 0, len(records))
	seen := make(map[netip.Addr]struct{}, len(records))
	for _, record := range records {
		ip, ok := netip.AddrFromSlice(record.IP)
		if !ok {
			return nil, nil, "", errs.BadRequest("webhook 域名解析结果无效")
		}
		ip = ip.Unmap()
		if policy.BlockPrivate && isRestrictedIP(ip) {
			return nil, nil, "", errs.Forbidden("webhook 地址指向受限网络")
		}
		allowed := false
		for _, prefix := range prefixes {
			if prefix.Contains(ip) {
				allowed = true
				break
			}
		}
		if !allowed {
			return nil, nil, "", errs.Forbidden("webhook 地址不在允许列表内")
		}
		if _, ok := seen[ip]; !ok {
			seen[ip] = struct{}{}
			ips = append(ips, ip)
		}
	}
	return u, ips, port, nil
}

// validateWebhookAddress 保留集中校验入口，便于测试和调用方只验证不发起请求。
func validateWebhookAddress(ctx context.Context, rawURL string, policy WebhookPolicy) error {
	_, _, _, err := resolveWebhookAddress(ctx, rawURL, policy)
	return err
}

func isRestrictedIP(ip netip.Addr) bool {
	if !ip.IsValid() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() ||
		ip.IsInterfaceLocalMulticast() {
		return true
	}
	blocked := []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("203.0.113.0/24"),
		netip.MustParsePrefix("240.0.0.0/4"),
		netip.MustParsePrefix("2001:db8::/32"),
	}
	for _, prefix := range blocked {
		if prefix.Contains(ip) {
			return true
		}
	}
	return false
}

func (m *Module) getSMTPSettings(w http.ResponseWriter, r *http.Request) {
	cfg, err := m.mailConfig()
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	_, passwordSet, err := m.app.Settings.Secret("events.smtp.password")
	if err != nil {
		httpx.Error(w, r, errs.New(502, "email_failed", "读取 SMTP 密码状态失败"))
		return
	}
	cfg.Password = ""
	cfg.PasswordSet = passwordSet
	httpx.OK(w, cfg)
}

func (m *Module) putSMTPSettings(w http.ResponseWriter, r *http.Request) {
	var input smtpConfigInput
	if err := httpx.DecodeJSON(r, &input); err != nil {
		httpx.Error(w, r, err)
		return
	}
	cfg := smtpConfig{
		Host: strings.TrimSpace(input.Host), Port: input.Port, From: strings.TrimSpace(input.From),
		Username: strings.TrimSpace(input.Username), SSL: input.SSL, AllowInsecure: input.AllowInsecure,
		TimeoutSeconds: input.TimeoutSeconds,
	}
	if cfg.Host == "" && cfg.From == "" {
		if input.Password != "" || input.ClearPassword {
			httpx.Error(w, r, errs.BadRequest("SMTP 未启用时不应设置密码"))
			return
		}
	} else {
		if cfg.Host == "" || cfg.From == "" {
			httpx.Error(w, r, errs.BadRequest("SMTP 必须同时配置主机与发件人"))
			return
		}
		normalizedHost, err := normalizeSMTPHost(cfg.Host)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		cfg.Host = normalizedHost
		if _, err := stdmail.ParseAddress(cfg.From); err != nil {
			httpx.Error(w, r, errs.BadRequest("SMTP 发件人格式错误"))
			return
		}
	}
	if cfg.Port == 0 {
		cfg.Port = 587
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		httpx.Error(w, r, errs.BadRequest("SMTP 端口必须在 1 到 65535 之间"))
		return
	}
	if cfg.TimeoutSeconds == 0 {
		cfg.TimeoutSeconds = 10
	}
	if cfg.TimeoutSeconds < 1 || cfg.TimeoutSeconds > 60 {
		httpx.Error(w, r, errs.BadRequest("SMTP 超时必须在 1 到 60 秒之间"))
		return
	}
	if input.ClearPassword && input.Password != "" {
		httpx.Error(w, r, errs.BadRequest("不能同时清除和设置 SMTP 密码"))
		return
	}
	if input.Password != "" && cfg.Username == "" {
		httpx.Error(w, r, errs.BadRequest("设置 SMTP 密码时必须配置用户名"))
		return
	}
	if err := m.app.Settings.Set(r.Context(), "events.smtp", cfg); err != nil {
		httpx.Error(w, r, err)
		return
	}
	switch {
	case input.ClearPassword:
		if err := m.app.Settings.Delete(r.Context(), "events.smtp.password"); err != nil {
			httpx.Error(w, r, err)
			return
		}
	case input.Password != "":
		if err := m.app.Settings.SetSecret(r.Context(), "events.smtp.password", input.Password); err != nil {
			httpx.Error(w, r, errs.New(502, "email_failed", "加密保存 SMTP 密码失败"))
			return
		}
	}
	_, passwordSet, err := m.app.Settings.Secret("events.smtp.password")
	if err != nil {
		httpx.Error(w, r, errs.New(502, "email_failed", "读取 SMTP 密码状态失败"))
		return
	}
	cfg.PasswordSet = passwordSet
	httpx.OK(w, cfg)
}

func (a *actionContext) email() error {
	config, err := a.m.mailConfig()
	if err != nil {
		return err
	}
	if config.Host == "" || config.From == "" {
		return errs.New(503, errs.CodeUnavailable, "SMTP 未配置：请设置 events.smtp.host 与 events.smtp.from")
	}
	to, err := a.render(a.action.To)
	if err != nil {
		return err
	}
	recipients := splitAddresses(to)
	if len(recipients) == 0 {
		return errs.BadRequest("邮件动作缺少收件人")
	}
	subject, err := a.render(a.action.Subject)
	if err != nil {
		return err
	}
	body, err := a.render(a.action.Body)
	if err != nil {
		return err
	}
	msg := mail.NewMsg()
	if err := msg.From(config.From); err != nil {
		return errs.BadRequest("SMTP 发件人格式错误：%v", err)
	}
	if err := msg.To(recipients...); err != nil {
		return errs.BadRequest("邮件收件人格式错误：%v", err)
	}
	msg.Subject(subject)
	msg.SetBodyString(mail.TypeTextPlain, body)
	timeout := time.Duration(config.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	dial, err := smtpDialer(a.ctx, config, timeout)
	if err != nil {
		return err
	}
	opts := []mail.Option{
		mail.WithPort(config.Port), mail.WithTimeout(timeout),
		mail.WithTLSPolicy(mail.TLSMandatory),
		mail.WithTLSConfig(&tls.Config{ServerName: config.Host, MinVersion: tls.VersionTLS12}),
		mail.WithDialContextFunc(dial),
	}
	if config.SSL {
		opts = append(opts, mail.WithSSL())
	}
	if config.Username != "" {
		opts = append(opts, mail.WithSMTPAuth(mail.SMTPAuthPlain), mail.WithUsername(config.Username), mail.WithPassword(config.Password))
	} else {
		opts = append(opts, mail.WithSMTPAuth(mail.SMTPAuthNoAuth))
	}
	client, err := mail.NewClient(config.Host, opts...)
	if err != nil {
		return errs.New(502, "email_failed", "创建 SMTP 客户端失败：%v", err)
	}
	ctx, cancel := context.WithTimeout(a.ctx, timeout)
	defer cancel()
	if err := client.DialAndSendWithContext(ctx, msg); err != nil {
		return errs.New(502, "email_failed", "SMTP 发送失败：%v", err)
	}
	return nil
}

func (m *Module) mailConfig() (smtpConfig, error) {
	var config smtpConfig
	ok, err := m.app.Settings.JSON("events.smtp", &config)
	if err != nil {
		return config, errs.BadRequest("SMTP 配置格式错误：%v", err)
	}
	if !ok {
		return config, nil
	}
	host, err := normalizeSMTPHost(config.Host)
	if err != nil {
		return config, err
	}
	config.Host = host
	password, ok, err := m.app.Settings.Secret("events.smtp.password")
	if err != nil {
		return config, errs.New(502, "email_failed", "读取 SMTP 密码失败：%v", err)
	}
	if ok {
		config.Password = password
	} else if config.Password != "" {
		return config, errs.New(503, "email_failed", "SMTP 密码必须通过 events.smtp.password 加密保存")
	}
	if config.Port == 0 {
		config.Port = 587
	}
	return config, nil
}

func smtpDialer(ctx context.Context, config smtpConfig, timeout time.Duration) (func(context.Context, string, string) (net.Conn, error), error) {
	host, err := normalizeSMTPHost(config.Host)
	if err != nil {
		return nil, err
	}
	records, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(records) == 0 {
		return nil, errs.New(502, "email_failed", "SMTP 域名解析失败：%v", err)
	}
	ips := make([]netip.Addr, 0, len(records))
	seen := make(map[netip.Addr]struct{}, len(records))
	for _, record := range records {
		ip, ok := netip.AddrFromSlice(record.IP)
		if !ok {
			return nil, errs.New(502, "email_failed", "SMTP 域名解析结果无效")
		}
		ip = ip.Unmap()
		if !config.AllowInsecure && isRestrictedIP(ip) {
			return nil, errs.Forbidden("SMTP 地址指向受限网络")
		}
		if _, ok := seen[ip]; !ok {
			seen[ip] = struct{}{}
			ips = append(ips, ip)
		}
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		if network != "tcp" {
			return nil, errs.Forbidden("SMTP 只允许 TCP 连接")
		}
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return nil, errs.BadRequest("SMTP 地址格式错误：%v", err)
		}
		expectedHost, err := normalizeSMTPHost(config.Host)
		if err != nil {
			return nil, err
		}
		if !strings.EqualFold(host, expectedHost) {
			return nil, errs.Forbidden("SMTP 连接地址与配置不一致")
		}
		port := strconv.Itoa(config.Port)
		dialer := &net.Dialer{Timeout: timeout}
		var errsOut []error
		for _, ip := range ips {
			conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), port))
			if err != nil {
				errsOut = append(errsOut, err)
				continue
			}
			// 隐式 TLS 由 go-mail 的 WithSSL 在自定义拨号器返回后完成，
			// 这里只建立已验证 IP 的 TCP 连接，避免重复 TLS 包装。
			return conn, nil
		}
		return nil, errors.Join(errsOut...)
	}, nil
}

func normalizeSMTPHost(raw string) (string, error) {
	host := strings.TrimSpace(raw)
	if host == "" {
		return "", errs.New(503, errs.CodeUnavailable, "SMTP 主机未配置")
	}
	host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.String(), nil
	}
	if strings.ContainsAny(host, "/\\:@\x00\r\n\t ") {
		return "", errs.BadRequest("SMTP 主机名无效；端口请使用 port 配置项")
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 {
			return "", errs.BadRequest("SMTP 主机名无效")
		}
	}
	return host, nil
}

func splitAddresses(value string) []string {
	parts := strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ';' || r == '\n' || r == '\r' })
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func (a *actionContext) file() error {
	source := a.ev.VirtualPath
	if a.action.Source != "" {
		rendered, err := a.render(a.action.Source)
		if err != nil {
			return err
		}
		source = rendered
	}
	if source == "" {
		return errs.BadRequest("文件动作缺少源路径")
	}
	target, err := a.render(a.action.Path)
	if err != nil {
		return err
	}
	switch a.action.Type {
	case "copy":
		return a.userFS.Copy(a.ctx, source, target, vfs.CopyOptions{Overwrite: a.action.Overwrite})
	case "move":
		return a.userFS.Rename(a.ctx, source, target)
	case "delete":
		return a.userFS.Remove(a.ctx, source)
	case "mkdir":
		if target == "" {
			target = source
		}
		return a.userFS.MkdirAll(a.ctx, target)
	case "archive":
		return a.archive(source, target)
	case "retention":
		return a.retention(source)
	default:
		return errs.BadRequest("未知文件动作")
	}
}

func (a *actionContext) archive(source, target string) error {
	if target == "" {
		return errs.BadRequest("归档动作缺少目标路径")
	}
	info, err := a.userFS.Stat(a.ctx, source)
	if err != nil {
		return err
	}
	if info.IsDir {
		return errs.BadRequest("归档动作只支持单个文件")
	}
	reader, err := a.userFS.Open(a.ctx, source)
	if err != nil {
		return err
	}
	defer reader.Close()
	writer, err := a.userFS.Create(a.ctx, target, vfs.CreateOptions{Overwrite: a.action.Overwrite, Size: info.Size, MkdirAll: true})
	if err != nil {
		return err
	}
	if _, err := vfs.CopyStream(a.ctx, writer, reader, nil); err != nil {
		_ = writer.Abort()
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	if a.action.DeleteSource {
		return a.userFS.Remove(a.ctx, source)
	}
	return nil
}

func (a *actionContext) retention(root string) error {
	if a.action.RetentionDays <= 0 {
		return errs.BadRequest("保留天数必须大于 0")
	}
	cutoff := a.tpl.Now.AddDate(0, 0, -a.action.RetentionDays)
	var expired []string
	if err := vfs.Walk(a.ctx, a.userFS, root, func(p string, info vfs.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if p != root && !info.IsDir && !info.ModTime.IsZero() && info.ModTime.Before(cutoff) {
			expired = append(expired, p)
		}
		return nil
	}); err != nil {
		return err
	}
	archivePath, err := a.render(a.action.ArchivePath)
	if err != nil {
		return err
	}
	for _, p := range expired {
		if archivePath != "" {
			dest, err := vfs.Join(archivePath, path.Base(p))
			if err != nil {
				return err
			}
			if err := a.userFS.Copy(a.ctx, p, dest, vfs.CopyOptions{Overwrite: a.action.Overwrite}); err != nil {
				return err
			}
		}
		if err := a.userFS.Remove(a.ctx, p); err != nil {
			return err
		}
		a.details = append(a.details, "清理："+p)
	}
	return nil
}

func (m *Module) userForContext(ctx context.Context, ev core.Event) (*store.User, error) {
	if ev.UserID != 0 {
		return m.app.Store.GetUser(ctx, ev.UserID)
	}
	m.mu.RLock()
	adminID := m.adminID
	m.mu.RUnlock()
	if adminID != 0 {
		return m.app.Store.GetUser(ctx, adminID)
	}
	var admin store.User
	if err := m.app.DB.WithContext(ctx).Where("role = ? AND status = ?", store.RoleAdmin, store.StatusActive).Order("id").First(&admin).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errs.New(503, errs.CodeUnavailable, "没有可代表系统执行动作的管理员账号")
		}
		return nil, err
	}
	m.mu.Lock()
	if m.adminID == 0 {
		m.adminID = admin.ID
	}
	m.mu.Unlock()
	return &admin, nil
}

func (m *Module) loadRule(ctx context.Context, id uint) (Rule, error) {
	var rule Rule
	if err := m.app.DB.WithContext(ctx).First(&rule, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return rule, errs.NotFound("规则不存在")
		}
		return rule, err
	}
	return rule, nil
}

func (m *Module) loadAction(ctx context.Context, id uint) (Action, error) {
	var action Action
	if err := m.app.DB.WithContext(ctx).First(&action, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return action, errs.NotFound("动作不存在")
		}
		return action, err
	}
	_ = json.Unmarshal([]byte(action.HeadersJSON), &action.Headers)
	return action, nil
}

func (m *Module) loadRun(ctx context.Context, id uint) (Run, error) {
	var run Run
	if err := m.app.DB.WithContext(ctx).First(&run, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return run, errs.NotFound("运行记录不存在")
		}
		return run, err
	}
	return run, nil
}

func (m *Module) validateRule(rule *Rule) error {
	rule.Name = strings.TrimSpace(rule.Name)
	if rule.Name == "" {
		return errs.BadRequest("规则名称不能为空")
	}
	triggers := decodeStringList(rule.Triggers)
	if len(triggers) == 0 {
		return errs.BadRequest("规则至少需要一个触发器")
	}
	for _, trigger := range triggers {
		if trigger != "manual" && trigger != "cron" && !validEventType(trigger) {
			return errs.BadRequest("未知触发器：%s", trigger)
		}
	}
	if containsString(triggers, "cron") {
		if _, err := cron.NewParser(cronOptions).Parse(rule.Cron); err != nil {
			return errs.BadRequest("cron 表达式无效：%v", err)
		}
	} else {
		rule.Cron = ""
	}
	var conditions []Condition
	if err := json.Unmarshal([]byte(rule.Conditions), &conditions); err != nil {
		return errs.BadRequest("条件格式错误：%v", err)
	}
	for i := range conditions {
		if err := validateCondition(&conditions[i]); err != nil {
			return err
		}
	}
	ids := decodeUintList(rule.ActionIDs)
	if len(ids) == 0 {
		return errs.BadRequest("规则至少需要一个动作")
	}
	if rule.MaxRetries < 0 || rule.MaxRetries > 10 {
		return errs.BadRequest("重试次数必须在 0 到 10 之间")
	}
	for _, id := range ids {
		if _, err := m.loadAction(context.Background(), id); err != nil {
			return err
		}
	}
	rule.Triggers = encodeStringList(triggers)
	encoded, _ := jsonBytes(conditions)
	rule.Conditions = string(encoded)
	rule.ActionIDs = encodeUintList(ids)
	return nil
}

func (m *Module) validateAction(action *Action) error {
	action.Name = strings.TrimSpace(action.Name)
	action.Type = strings.TrimSpace(action.Type)
	if action.Name == "" || action.Type == "" {
		return errs.BadRequest("动作名称与类型不能为空")
	}
	switch action.Scope {
	case "":
		action.Scope = "system"
	case "system", "user":
	default:
		return errs.BadRequest("动作执行主体只能是 system 或 user")
	}
	for _, value := range []string{action.URL, action.Body, action.Subject, action.To, action.Source, action.Path, action.ArchivePath} {
		if _, err := template.New("action").Option("missingkey=zero").Parse(value); err != nil {
			return errs.BadRequest("动作模板语法错误：%v", err)
		}
	}
	for _, value := range action.Headers {
		if _, err := template.New("header").Option("missingkey=zero").Parse(value); err != nil {
			return errs.BadRequest("请求头模板语法错误：%v", err)
		}
	}
	if action.Type == "webhook" && strings.TrimSpace(action.URL) == "" {
		return errs.BadRequest("webhook 动作需要 URL")
	}
	if action.Type == "email" && strings.TrimSpace(action.To) == "" {
		return errs.BadRequest("邮件动作需要收件人")
	}
	if isTargetAction(action.Type) && strings.TrimSpace(action.Path) == "" {
		return errs.BadRequest("动作需要目标路径模板")
	}
	if action.Type == "retention" && action.RetentionDays <= 0 {
		return errs.BadRequest("保留策略需要正数保留天数")
	}
	if action.Type == "pgp" && action.Operation != "encrypt" && action.Operation != "decrypt" {
		return errs.BadRequest("PGP 操作只能是 encrypt 或 decrypt")
	}
	if !isKnownAction(action.Type) {
		return errs.BadRequest("未知动作类型：%s", action.Type)
	}
	encoded, err := jsonBytes(action.Headers)
	if err != nil {
		return errs.BadRequest("请求头格式错误")
	}
	action.HeadersJSON = string(encoded)
	return nil
}

func validateCondition(condition *Condition) error {
	switch condition.Type {
	case "path", "path_glob", "glob":
		if condition.Value == "" && len(condition.Values) > 0 {
			condition.Value = condition.Values[0]
		}
		if condition.Value == "" || strings.Contains(condition.Value, "..") || strings.ContainsAny(condition.Value, "\x00") {
			return errs.BadRequest("路径条件无效")
		}
		if _, err := path.Match(condition.Value, "/x"); err != nil {
			return errs.BadRequest("路径 glob 无效：%v", err)
		}
	case "extension":
		for i := range condition.Values {
			condition.Values[i] = strings.ToLower(strings.TrimPrefix(condition.Values[i], "."))
		}
		if condition.Value != "" {
			condition.Values = append(condition.Values, strings.ToLower(strings.TrimPrefix(condition.Value, ".")))
		}
		if len(condition.Values) == 0 {
			return errs.BadRequest("扩展名条件至少需要一个值")
		}
	case "size":
		if condition.MinBytes < 0 || condition.MaxBytes < 0 || (condition.MaxBytes > 0 && condition.MinBytes > condition.MaxBytes) {
			return errs.BadRequest("大小条件范围无效")
		}
	case "user", "group", "protocol":
		if condition.Value != "" {
			condition.Values = append(condition.Values, condition.Value)
		}
		for i := range condition.Values {
			condition.Values[i] = strings.ToLower(strings.TrimSpace(condition.Values[i]))
		}
		if len(condition.Values) == 0 {
			return errs.BadRequest("%s 条件至少需要一个值", condition.Type)
		}
	default:
		return errs.BadRequest("未知条件类型：%s", condition.Type)
	}
	return nil
}

func (m *Module) conditionsMatch(ctx context.Context, rule Rule, ev core.Event) (bool, error) {
	var conditions []Condition
	if err := json.Unmarshal([]byte(rule.Conditions), &conditions); err != nil {
		return false, err
	}
	for _, condition := range conditions {
		matched, err := m.conditionMatch(ctx, condition, ev)
		if err != nil {
			return false, err
		}
		if condition.Negate {
			matched = !matched
		}
		if !matched {
			return false, nil
		}
	}
	return true, nil
}

func (m *Module) conditionMatch(ctx context.Context, condition Condition, ev core.Event) (bool, error) {
	switch condition.Type {
	case "path", "path_glob", "glob":
		return path.Match(condition.Value, ev.VirtualPath)
	case "extension":
		ext := strings.ToLower(strings.TrimPrefix(path.Ext(ev.VirtualPath), "."))
		for _, value := range condition.Values {
			if strings.ToLower(strings.TrimPrefix(strings.TrimSpace(value), ".")) == ext {
				return true, nil
			}
		}
		return false, nil
	case "size":
		return !(condition.MinBytes > 0 && ev.Size < condition.MinBytes) && !(condition.MaxBytes > 0 && ev.Size > condition.MaxBytes), nil
	case "user":
		return containsString(lowerStrings(condition.Values), strings.ToLower(ev.Username)), nil
	case "protocol":
		return containsString(lowerStrings(condition.Values), strings.ToLower(ev.Protocol)), nil
	case "group":
		if ev.UserID == 0 {
			return false, nil
		}
		groups, err := m.app.Store.UserMemberships(ctx, ev.UserID)
		if err != nil {
			return false, err
		}
		for _, group := range groups {
			if containsString(lowerStrings(condition.Values), strings.ToLower(group.Name)) || containsString(condition.Values, strconv.FormatUint(uint64(group.GroupID), 10)) {
				return true, nil
			}
		}
		return false, nil
	default:
		return false, errs.BadRequest("未知条件类型：%s", condition.Type)
	}
}

func validEventType(name string) bool {
	if name == "" || strings.HasPrefix(name, "pre-") || strings.HasPrefix(name, "first-") || name == "config-change" {
		return false
	}
	for i, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || i > 0 && c == '-') {
			return false
		}
	}
	return true
}

func isKnownAction(name string) bool {
	switch name {
	case "webhook", "email", "copy", "move", "delete", "mkdir", "archive", "retention",
		"quota_rescan", "icap_scan", "pgp", "pgp_encrypt", "pgp_decrypt", "wopi_token_cleanup":
		return true
	default:
		return false
	}
}

func isFileAction(name string) bool {
	switch name {
	case "copy", "move", "delete", "mkdir", "archive", "retention", "icap_scan", "pgp", "pgp_encrypt", "pgp_decrypt":
		return true
	default:
		return false
	}
}

func isTargetAction(name string) bool {
	return name == "copy" || name == "move" || name == "archive"
}

func (m *Module) view(rule Rule) ruleView {
	var conditions []Condition
	_ = json.Unmarshal([]byte(rule.Conditions), &conditions)
	return ruleView{Rule: rule, TriggerList: decodeStringList(rule.Triggers), ConditionSet: conditions, Actions: decodeUintList(rule.ActionIDs)}
}

func (m *Module) listRules(w http.ResponseWriter, r *http.Request) {
	rules, total, err := listModels[Rule](m.app, r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	out := make([]ruleView, 0, len(rules))
	for _, rule := range rules {
		out = append(out, m.view(rule))
	}
	httpx.OK(w, httpx.NewList(out, total))
}

func (m *Module) createRule(w http.ResponseWriter, r *http.Request) {
	var body ruleView
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	rule := m.ruleFromView(body)
	rule.Enabled = true
	if err := m.validateRule(&rule); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := m.app.DB.WithContext(r.Context()).Create(&rule).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	_ = m.reloadCron()
	httpx.Created(w, m.view(rule))
}

func (m *Module) ruleFromView(body ruleView) Rule {
	rule := body.Rule
	if body.TriggerList != nil {
		rule.Triggers = encodeStringList(body.TriggerList)
	}
	if body.ConditionSet != nil {
		encoded, _ := jsonBytes(body.ConditionSet)
		rule.Conditions = string(encoded)
	}
	if body.Actions != nil {
		rule.ActionIDs = encodeUintList(body.Actions)
	}
	if rule.Conditions == "" {
		rule.Conditions = "[]"
	}
	return rule
}

func (m *Module) getRule(w http.ResponseWriter, r *http.Request) {
	rule, err := m.loadRule(r.Context(), idParam(r))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.OK(w, m.view(rule))
}

func (m *Module) updateRule(w http.ResponseWriter, r *http.Request) {
	current, err := m.loadRule(r.Context(), idParam(r))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var body ruleView
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, r, err)
		return
	}
	rule := m.ruleFromView(body)
	rule.ID, rule.CreatedAt = current.ID, current.CreatedAt
	if err := m.validateRule(&rule); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := m.app.DB.WithContext(r.Context()).Save(&rule).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	_ = m.reloadCron()
	httpx.OK(w, m.view(rule))
}

func (m *Module) deleteRule(w http.ResponseWriter, r *http.Request) {
	res := m.app.DB.WithContext(r.Context()).Delete(&Rule{}, idParam(r))
	if res.Error != nil {
		httpx.Error(w, r, res.Error)
		return
	}
	if res.RowsAffected == 0 {
		httpx.Error(w, r, errs.NotFound("规则不存在"))
		return
	}
	_ = m.reloadCron()
	httpx.NoContent(w)
}

func (m *Module) listActions(w http.ResponseWriter, r *http.Request) {
	actions, total, err := listModels[Action](m.app, r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	for i := range actions {
		_ = json.Unmarshal([]byte(actions[i].HeadersJSON), &actions[i].Headers)
	}
	httpx.OK(w, httpx.NewList(actions, total))
}

func (m *Module) createActionHTTP(w http.ResponseWriter, r *http.Request) {
	var action Action
	if err := httpx.DecodeJSON(r, &action); err != nil {
		httpx.Error(w, r, err)
		return
	}
	action.ID = 0
	if err := m.validateAction(&action); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := m.app.DB.WithContext(r.Context()).Create(&action).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.Created(w, action)
}

func (m *Module) getActionHTTP(w http.ResponseWriter, r *http.Request) {
	action, err := m.loadAction(r.Context(), idParam(r))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.OK(w, action)
}

func (m *Module) updateActionHTTP(w http.ResponseWriter, r *http.Request) {
	current, err := m.loadAction(r.Context(), idParam(r))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var action Action
	if err := httpx.DecodeJSON(r, &action); err != nil {
		httpx.Error(w, r, err)
		return
	}
	action.ID, action.CreatedAt = current.ID, current.CreatedAt
	if err := m.validateAction(&action); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := m.app.DB.WithContext(r.Context()).Save(&action).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.OK(w, action)
}

func (m *Module) deleteActionHTTP(w http.ResponseWriter, r *http.Request) {
	id := idParam(r)
	var rules []Rule
	if err := m.app.DB.WithContext(r.Context()).Find(&rules).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	for _, rule := range rules {
		if containsUint(decodeUintList(rule.ActionIDs), id) {
			httpx.Error(w, r, errs.Conflict("动作仍被规则引用"))
			return
		}
	}
	res := m.app.DB.WithContext(r.Context()).Delete(&Action{}, id)
	if res.Error != nil {
		httpx.Error(w, r, res.Error)
		return
	}
	if res.RowsAffected == 0 {
		httpx.Error(w, r, errs.NotFound("动作不存在"))
		return
	}
	httpx.NoContent(w)
}

func (m *Module) runRuleHTTP(w http.ResponseWriter, r *http.Request) {
	rule, err := m.loadRule(r.Context(), idParam(r))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var req runRequest
	if r.Body != nil && r.Body != http.NoBody {
		if err := httpx.DecodeJSON(r, &req); err != nil {
			httpx.Error(w, r, err)
			return
		}
	}
	trigger := req.Trigger
	if trigger == "" {
		trigger = "manual"
	}
	ev := core.Event{
		ID: uuid.NewString(), Type: "manual", Time: time.Now().UTC(), Status: "ok",
		UserID: req.UserID, Protocol: req.Protocol, VirtualPath: req.Path, Size: req.Size,
		Extra: req.Extra,
	}
	if ev.Extra == nil {
		ev.Extra = map[string]any{}
	}
	ev.Extra["trigger"] = trigger
	if req.EventType != "" {
		ev.Type = req.EventType
	}
	if ev.Protocol == "" {
		ev.Protocol = vfs.ProtoHTTP
	}
	if req.UserID != 0 {
		if user, err := m.app.Store.GetUser(r.Context(), req.UserID); err == nil {
			ev.Username = user.Username
		}
	}
	runID, err := m.createRun(r.Context(), rule, trigger, ev, true)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	run, err := m.loadRun(r.Context(), runID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.Created(w, run)
}

func (m *Module) listRuns(w http.ResponseWriter, r *http.Request) {
	page := httpx.ParsePage(r)
	tx := m.app.DB.WithContext(r.Context()).Model(&Run{}).Order("id desc")
	if status := r.URL.Query().Get("status"); status != "" {
		tx = tx.Where("status = ?", status)
	}
	if ruleID, _ := strconv.ParseUint(r.URL.Query().Get("rule_id"), 10, 64); ruleID != 0 {
		tx = tx.Where("rule_id = ?", ruleID)
	}
	var total int64
	if err := tx.Count(&total).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	var runs []Run
	if err := tx.Limit(page.Limit()).Offset(page.Offset()).Find(&runs).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.OK(w, httpx.NewList(runs, total))
}

func (m *Module) getRunHTTP(w http.ResponseWriter, r *http.Request) {
	run, err := m.loadRun(r.Context(), idParam(r))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.OK(w, run)
}

func (m *Module) retryRunHTTP(w http.ResponseWriter, r *http.Request) {
	run, err := m.loadRun(r.Context(), idParam(r))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if run.Status == "running" {
		httpx.Error(w, r, errs.Conflict("运行记录正在执行"))
		return
	}
	var ev core.Event
	if err := json.Unmarshal([]byte(run.Payload), &ev); err != nil {
		httpx.Error(w, r, errs.Internal(fmt.Errorf("运行事件快照损坏: %w", err)))
		return
	}
	run.Status, run.Attempts, run.NextRetryAt, run.Error, run.FinishedAt = "running", 0, nil, "", nil
	if err := m.app.DB.WithContext(r.Context()).Save(&run).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	go m.executeRun(run.ID, ev)
	httpx.OK(w, run)
}

func listModels[T any](app *core.App, r *http.Request) ([]T, int64, error) {
	page := httpx.ParsePage(r)
	tx := app.DB.WithContext(r.Context()).Model(new(T)).Order("id desc")
	var total int64
	if err := tx.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var out []T
	if err := tx.Limit(page.Limit()).Offset(page.Offset()).Find(&out).Error; err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

func idParam(r *http.Request) uint {
	id, _ := strconv.ParseUint(chi.URLParam(r, "id"), 10, 64)
	return uint(id)
}

func marshalEvent(ev core.Event) string {
	b, _ := jsonBytes(ev)
	return string(b)
}

func cloneEvent(ev core.Event) core.Event {
	out := ev
	out.Extra = map[string]any{}
	for key, value := range ev.Extra {
		out.Extra[key] = fmt.Sprint(value)
	}
	return out
}

func decodeStringList(raw string) []string {
	var out []string
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

func encodeStringList(values []string) string {
	b, _ := jsonBytes(values)
	return string(b)
}

func decodeUintList(raw string) []uint {
	var out []uint
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

func encodeUintList(values []uint) string {
	b, _ := jsonBytes(values)
	return string(b)
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func lowerStrings(values []string) []string {
	out := make([]string, len(values))
	for i, value := range values {
		out[i] = strings.ToLower(value)
	}
	return out
}

func containsUint(values []uint, target uint) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func (m *Module) setPolicyForTest(policy WebhookPolicy) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.webhook = policy
}
