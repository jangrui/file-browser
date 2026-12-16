// Package security 提供登录失败封禁、IP 规则、限流和安全设置。
package security

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/bus"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

// Module 实现安全设置、IP 规则和登录保护。
type Module struct {
	app *core.App

	stateMu sync.Mutex
	states  map[string]*failureState

	failureMu   sync.Mutex
	rateMu      sync.Mutex
	rateWindows map[string]*rateWindow
	lastSweep   time.Time
}

// New 创建安全模块。
func New() core.Module {
	return &Module{
		states:      map[string]*failureState{},
		rateWindows: map[string]*rateWindow{},
	}
}

func (*Module) Name() string { return "security" }

func (m *Module) Init(app *core.App) error {
	if app == nil || app.DB == nil || app.API == nil || app.Admin == nil || app.Auth == nil || app.Bus == nil || app.Settings == nil {
		return errs.Internal(errors.New("security 初始化参数不完整"))
	}
	if err := app.Migrate(&IPRule{}, &Ban{}); err != nil {
		return errs.Internal(err)
	}
	m.app = app
	m.states = map[string]*failureState{}
	m.rateWindows = map[string]*rateWindow{}
	if err := m.loadBans(app.Context()); err != nil {
		return errs.Internal(err)
	}
	app.Use(m.middleware())
	app.Auth.AddLoginHook(auth.LoginHookFuncs{
		Before:  m.beforeLogin,
		Failure: m.onFailure,
		Success: m.onSuccess,
	})
	m.registerRoutes()
	app.SetFeature("security", true)
	app.Provide("security", m)
	return nil
}

func (m *Module) loadSettings() (securitySettings, error) {
	if m.app == nil || m.app.Settings == nil {
		return securitySettings{}, errors.New("设置存储未初始化")
	}
	settings := securitySettings{
		MaxLoginFailures:       m.app.Settings.Int(settingMaxLoginFailures, defaultMaxLoginFailures),
		FailureWindow:          m.app.Settings.Duration(settingFailureWindow, defaultFailureWindow),
		BanDuration:            m.app.Settings.Duration(settingBanDuration, defaultBanDuration),
		RateLimitEnabled:       m.app.Settings.Bool(settingRateLimitEnabled, true),
		RateLimitRequests:      m.app.Settings.Int(settingRateLimitRequests, defaultRateLimitRequests),
		RateLimitWindow:        m.app.Settings.Duration(settingRateLimitWindow, defaultRateLimitWindow),
		LoginProtectionEnabled: m.app.Settings.Bool(settingLoginProtection, true),
	}
	if settings.MaxLoginFailures < 1 || settings.MaxLoginFailures > maxLoginFailureLimit {
		return securitySettings{}, errors.New("security.max_login_failures 超出允许范围")
	}
	if settings.FailureWindow <= 0 || settings.FailureWindow > maxFailureWindow {
		return securitySettings{}, errors.New("security.failure_window 超出允许范围")
	}
	if settings.BanDuration <= 0 || settings.BanDuration > maxBanDuration {
		return securitySettings{}, errors.New("security.ban_duration 超出允许范围")
	}
	if settings.RateLimitEnabled {
		if settings.RateLimitRequests < 1 || settings.RateLimitRequests > maxRateLimitRequests {
			return securitySettings{}, errors.New("security.rate_limit_requests 超出允许范围")
		}
		if settings.RateLimitWindow <= 0 || settings.RateLimitWindow > maxRateLimitWindow {
			return securitySettings{}, errors.New("security.rate_limit_window 超出允许范围")
		}
	} else {
		if settings.RateLimitRequests < 1 || settings.RateLimitRequests > maxRateLimitRequests {
			settings.RateLimitRequests = defaultRateLimitRequests
		}
		if settings.RateLimitWindow <= 0 || settings.RateLimitWindow > maxRateLimitWindow {
			settings.RateLimitWindow = defaultRateLimitWindow
		}
	}
	return settings, nil
}

func (m *Module) middleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			settings, err := m.loadSettings()
			if err != nil {
				m.publishDenied(request, "安全设置不可用")
				httpx.Error(writer, request, securityUnavailable(err))
				return
			}
			address, rawAddress, err := requestAddress(request)
			if err != nil {
				m.publishDenied(request, "无法识别客户端 IP")
				httpx.Error(writer, request, errs.BadRequest("无法识别客户端 IP"))
				return
			}
			allowed, err := m.ipAllowed(request.Context(), address, time.Now().UTC())
			if err != nil {
				m.publishDenied(request, "IP 名单检查失败")
				httpx.Error(writer, request, securityUnavailable(err))
				return
			}
			if !allowed {
				m.publishDenied(request, "IP 名单拒绝")
				httpx.Error(writer, request, errs.Forbidden("访问来源已被安全策略禁止"))
				return
			}
			allowed, retryAfter := m.allowRate(rawAddress, settings)
			if !allowed {
				writer.Header().Set("Retry-After", strconv.Itoa(max(1, int(retryAfter.Seconds()))))
				m.publishDenied(request, "访问频率超限")
				httpx.Error(writer, request, errs.New(http.StatusTooManyRequests, errs.CodeRateLimited, "请求过于频繁，请稍后重试"))
				return
			}
			next.ServeHTTP(writer, request)
		})
	}
}

func requestAddress(request *http.Request) (netip.Addr, string, error) {
	return normalizeAddress(httpx.ClientIP(request))
}

func (m *Module) ipAllowed(ctx context.Context, address netip.Addr, now time.Time) (bool, error) {
	var rules []IPRule
	if err := m.app.DB.WithContext(ctx).Where("enabled = ?", true).Find(&rules).Error; err != nil {
		return false, err
	}
	matchers := make([]ipMatcher, 0, len(rules))
	for _, rule := range rules {
		ruleType := strings.ToLower(strings.TrimSpace(rule.Type))
		if !validRuleType(ruleType) {
			return false, errors.New("IP 名单规则类型无效")
		}
		prefix, _, err := normalizeCIDR(rule.CIDR)
		if err != nil {
			return false, err
		}
		matchers = append(matchers, ipMatcher{Type: ruleType, Prefix: prefix})
	}
	for _, matcher := range matchers {
		if matcher.Type == RuleDeny && addressInPrefix(address, matcher.Prefix) {
			return false, nil
		}
	}
	hasAllow := false
	allowed := false
	for _, matcher := range matchers {
		if matcher.Type == RuleAllow {
			hasAllow = true
			if addressInPrefix(address, matcher.Prefix) {
				allowed = true
			}
		}
	}
	if hasAllow && !allowed {
		return false, nil
	}
	banned, err := m.networkBanContains(ctx, address, now)
	if err != nil {
		return false, err
	}
	return !banned, nil
}

func (m *Module) allowRate(address string, settings securitySettings) (bool, time.Duration) {
	if !settings.RateLimitEnabled {
		return true, 0
	}
	now := time.Now()
	m.rateMu.Lock()
	defer m.rateMu.Unlock()
	if m.rateWindows == nil {
		m.rateWindows = map[string]*rateWindow{}
	}
	if m.lastSweep.IsZero() || now.Sub(m.lastSweep) >= time.Minute || len(m.rateWindows) > 10000 {
		for key, window := range m.rateWindows {
			if now.Sub(window.StartedAt) >= settings.RateLimitWindow {
				delete(m.rateWindows, key)
			}
		}
		m.lastSweep = now
	}
	window := m.rateWindows[address]
	if window == nil || now.Sub(window.StartedAt) >= settings.RateLimitWindow {
		window = &rateWindow{StartedAt: now}
		m.rateWindows[address] = window
	}
	window.Count++
	if window.Count <= settings.RateLimitRequests {
		return true, 0
	}
	retry := window.StartedAt.Add(settings.RateLimitWindow).Sub(now)
	if retry <= 0 {
		retry = time.Second
	}
	return false, retry
}

func (m *Module) beforeLogin(ctx context.Context, attempt *auth.LoginAttempt) error {
	if attempt == nil {
		return nil
	}
	address, rawAddress, err := normalizeAddress(attempt.IP)
	if err != nil {
		return errs.BadRequest("无法识别登录来源 IP")
	}
	settings, err := m.loadSettings()
	if err != nil {
		return securityUnavailable(err)
	}
	allowed, err := m.ipAllowed(ctx, address, time.Now().UTC())
	if err != nil {
		return securityUnavailable(err)
	}
	if !allowed {
		return errs.New(http.StatusTooManyRequests, errs.CodeRateLimited, "登录来源已被安全策略禁止")
	}
	if !strings.EqualFold(strings.TrimSpace(attempt.Protocol), vfs.ProtoHTTP) {
		allowed, _ = m.allowRate("login:"+rawAddress+":"+strings.ToLower(strings.TrimSpace(attempt.Protocol)), settings)
		if !allowed {
			return errs.New(http.StatusTooManyRequests, errs.CodeRateLimited, "登录请求过于频繁，请稍后重试")
		}
	}
	username := strings.ToLower(strings.TrimSpace(attempt.Username))
	for _, subject := range []struct {
		kind  string
		value string
	}{
		{kind: BanIP, value: rawAddress},
		{kind: BanUser, value: username},
	} {
		if subject.value == "" {
			continue
		}
		active, err := m.activeBan(ctx, subject.kind, subject.value, time.Now().UTC())
		if err != nil {
			return securityUnavailable(err)
		}
		if active {
			return errs.New(http.StatusTooManyRequests, errs.CodeRateLimited, "登录失败次数过多，请稍后重试")
		}
	}
	return nil
}

func (m *Module) onFailure(ctx context.Context, attempt *auth.LoginAttempt, loginErr error) {
	if attempt == nil {
		return
	}
	if errs.IsCode(loginErr, errs.CodeRateLimited) || errs.IsCode(loginErr, errs.CodeUnavailable) {
		return
	}
	settings, err := m.loadSettings()
	if err != nil {
		m.logError("读取登录失败策略失败", err)
		return
	}
	if !settings.LoginProtectionEnabled {
		return
	}
	address, rawAddress, err := normalizeAddress(attempt.IP)
	if err != nil {
		m.logError("记录登录失败时来源 IP 无效", err)
		return
	}
	_ = address
	username := strings.ToLower(strings.TrimSpace(attempt.Username))
	subjects := []struct {
		kind  string
		value string
	}{
		{kind: BanIP, value: rawAddress},
		{kind: BanUser, value: username},
	}
	now := time.Now().UTC()
	for _, subject := range subjects {
		if subject.value == "" {
			continue
		}
		if err := m.recordFailure(ctx, subject.kind, subject.value, settings, now); err != nil {
			m.logError("持久化登录失败计数失败", err)
		}
	}
}

func (m *Module) onSuccess(ctx context.Context, attempt *auth.LoginAttempt, user *store.User) {
	if attempt == nil {
		return
	}
	_, rawAddress, err := normalizeAddress(attempt.IP)
	if err != nil {
		return
	}
	username := strings.ToLower(strings.TrimSpace(attempt.Username))
	if user != nil && user.Username != "" {
		username = strings.ToLower(strings.TrimSpace(user.Username))
	}
	for _, subject := range []struct {
		kind  string
		value string
	}{
		{kind: BanIP, value: rawAddress},
		{kind: BanUser, value: username},
	} {
		if subject.value == "" {
			continue
		}
		if err := m.clearFailure(ctx, subject.kind, subject.value); err != nil {
			m.logError("清除登录失败计数失败", err)
		}
	}
}

func (m *Module) recordFailure(ctx context.Context, kind, subject string, settings securitySettings, now time.Time) error {
	m.failureMu.Lock()
	defer m.failureMu.Unlock()
	m.stateMu.Lock()
	key := stateKey(kind, subject)
	state := m.states[key]
	if state == nil {
		state = &failureState{Kind: kind, Subject: subject}
		m.states[key] = state
	}
	if state.Permanent {
		m.stateMu.Unlock()
		return nil
	}
	if state.WindowStartedAt == nil || now.Sub(*state.WindowStartedAt) >= settings.FailureWindow {
		state.Failures = 0
		state.WindowStartedAt = &now
	}
	state.Failures++
	state.LastFailureAt = &now
	if kind == BanIP || kind == BanNetwork {
		_, cidr, err := normalizeCIDR(subject)
		if err != nil {
			m.stateMu.Unlock()
			return err
		}
		state.CIDR = cidr
	}
	if state.Failures >= settings.MaxLoginFailures {
		until := now.Add(settings.BanDuration)
		state.Failures = 0
		state.BannedUntil = &until
		state.Reason = "登录失败次数过多"
	}
	snapshot := state.clone()
	m.stateMu.Unlock()
	return m.persistFailure(ctx, snapshot)
}

func (m *Module) persistFailure(ctx context.Context, state failureState) error {
	var existing Ban
	err := m.app.DB.WithContext(ctx).Where("kind = ? AND subject = ?", state.Kind, state.Subject).First(&existing).Error
	if err == nil && existing.Permanent {
		m.replaceState(&failureState{
			Kind:        existing.Kind,
			Subject:     existing.Subject,
			CIDR:        existing.CIDR,
			Reason:      existing.Reason,
			Failures:    existing.Failures,
			BannedUntil: existing.BannedUntil,
			Permanent:   true,
		})
		return nil
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		row := Ban{
			Kind:            state.Kind,
			Subject:         state.Subject,
			CIDR:            state.CIDR,
			Reason:          state.Reason,
			Failures:        state.Failures,
			WindowStartedAt: cloneTime(state.WindowStartedAt),
			LastFailureAt:   cloneTime(state.LastFailureAt),
			BannedUntil:     cloneTime(state.BannedUntil),
			Permanent:       false,
		}
		if err := m.app.DB.WithContext(ctx).Create(&row).Error; err != nil {
			return err
		}
		return nil
	}
	if err != nil {
		return err
	}
	return m.app.DB.WithContext(ctx).Model(&Ban{}).Where("id = ? AND permanent = ?", existing.ID, false).Updates(map[string]any{
		"cidr":              state.CIDR,
		"reason":            state.Reason,
		"failures":          state.Failures,
		"window_started_at": cloneTime(state.WindowStartedAt),
		"last_failure_at":   cloneTime(state.LastFailureAt),
		"banned_until":      cloneTime(state.BannedUntil),
	}).Error
}

func (m *Module) clearFailure(ctx context.Context, kind, subject string) error {
	m.failureMu.Lock()
	defer m.failureMu.Unlock()
	var existing Ban
	err := m.app.DB.WithContext(ctx).Where("kind = ? AND subject = ?", kind, subject).First(&existing).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		m.deleteState(kind, subject)
		return nil
	}
	if err != nil {
		return err
	}
	if existing.Permanent {
		return nil
	}
	if err := m.app.DB.WithContext(ctx).Delete(&Ban{}, existing.ID).Error; err != nil {
		return err
	}
	m.deleteState(kind, subject)
	return nil
}

func (m *Module) activeBan(ctx context.Context, kind, subject string, now time.Time) (bool, error) {
	m.stateMu.Lock()
	if state := m.states[stateKey(kind, subject)]; state != nil && state.active(now) {
		m.stateMu.Unlock()
		return true, nil
	}
	m.stateMu.Unlock()
	var row Ban
	err := m.app.DB.WithContext(ctx).
		Where("kind = ? AND subject = ? AND (permanent = ? OR banned_until > ?)", kind, subject, true, now).
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if row.active(now) {
		m.replaceState(&failureState{
			Kind:        row.Kind,
			Subject:     row.Subject,
			CIDR:        row.CIDR,
			Reason:      row.Reason,
			Failures:    row.Failures,
			BannedUntil: row.BannedUntil,
			Permanent:   row.Permanent,
		})
	}
	return row.active(now), nil
}

func (m *Module) networkBanContains(ctx context.Context, address netip.Addr, now time.Time) (bool, error) {
	m.stateMu.Lock()
	for _, state := range m.states {
		if state.CIDR == "" || !state.active(now) {
			continue
		}
		prefix, _, err := normalizeCIDR(state.CIDR)
		if err != nil {
			m.stateMu.Unlock()
			return false, err
		}
		if addressInPrefix(address, prefix) {
			m.stateMu.Unlock()
			return true, nil
		}
	}
	m.stateMu.Unlock()
	var rows []Ban
	if err := m.app.DB.WithContext(ctx).Where("cidr <> ?", "").Find(&rows).Error; err != nil {
		return false, err
	}
	for _, row := range rows {
		if !row.active(now) {
			continue
		}
		prefix, _, err := normalizeCIDR(row.CIDR)
		if err != nil {
			return false, err
		}
		if addressInPrefix(address, prefix) {
			return true, nil
		}
	}
	return false, nil
}

func (m *Module) loadBans(ctx context.Context) error {
	var rows []Ban
	if err := m.app.DB.WithContext(ctx).Find(&rows).Error; err != nil {
		return err
	}
	m.stateMu.Lock()
	for _, row := range rows {
		state := &failureState{
			Kind:            row.Kind,
			Subject:         row.Subject,
			CIDR:            row.CIDR,
			Reason:          row.Reason,
			Failures:        row.Failures,
			WindowStartedAt: cloneTime(row.WindowStartedAt),
			LastFailureAt:   cloneTime(row.LastFailureAt),
			BannedUntil:     cloneTime(row.BannedUntil),
			Permanent:       row.Permanent,
		}
		m.states[stateKey(row.Kind, row.Subject)] = state
	}
	m.stateMu.Unlock()
	return nil
}

func (m *Module) replaceState(state *failureState) {
	if state == nil {
		return
	}
	m.stateMu.Lock()
	m.states[stateKey(state.Kind, state.Subject)] = state
	m.stateMu.Unlock()
}

func (m *Module) deleteState(kind, subject string) {
	m.stateMu.Lock()
	delete(m.states, stateKey(kind, subject))
	m.stateMu.Unlock()
}

func (m *Module) publishDenied(request *http.Request, reason string) {
	if m.app == nil || m.app.Bus == nil {
		return
	}
	m.app.Bus.Publish(request.Context(), bus.Event{
		Type:     "security.denied",
		Protocol: vfs.ProtoHTTP,
		IP:       httpx.ClientIP(request),
		Status:   bus.StatusFailed,
		Error:    reason,
		Extra: map[string]any{
			"method": request.Method,
			"path":   request.URL.Path,
		},
	})
}

func (m *Module) logError(message string, err error) {
	if m.app != nil && m.app.Log != nil {
		m.app.Log.Error(message, "err", err)
	}
}

func securityUnavailable(err error) error {
	return errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "安全策略暂不可用").Wrap(err)
}

func cloneTime(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	copyValue := *value
	return &copyValue
}
