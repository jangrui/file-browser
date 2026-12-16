package security

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
	"filebrowser/internal/store"
)

type ipRuleRequest struct {
	Type    string  `json:"type"`
	CIDR    string  `json:"cidr"`
	Enabled *bool   `json:"enabled"`
	Note    *string `json:"note"`
}

type ipRulePatch struct {
	Type    *string `json:"type"`
	CIDR    *string `json:"cidr"`
	Enabled *bool   `json:"enabled"`
	Note    *string `json:"note"`
}

type banRequest struct {
	Kind      string  `json:"kind"`
	Subject   string  `json:"subject"`
	CIDR      *string `json:"cidr"`
	Duration  *string `json:"duration"`
	Permanent *bool   `json:"permanent"`
	Reason    string  `json:"reason"`
}

func (m *Module) registerRoutes() {
	m.app.Admin.Get("/security/ip-lists", m.handle(m.listIPRules))
	m.app.Admin.Post("/security/ip-lists", m.handle(m.createIPRule))
	m.app.Admin.Get("/security/ip-lists/{id}", m.handle(m.getIPRule))
	m.app.Admin.Put("/security/ip-lists/{id}", m.handle(m.updateIPRule))
	m.app.Admin.Patch("/security/ip-lists/{id}", m.handle(m.updateIPRule))
	m.app.Admin.Delete("/security/ip-lists/{id}", m.handle(m.deleteIPRule))

	m.app.Admin.Get("/security/bans", m.handle(m.listBans))
	m.app.Admin.Post("/security/bans", m.handle(m.createBan))
	m.app.Admin.Get("/security/bans/{id}", m.handle(m.getBan))
	m.app.Admin.Post("/security/bans/{id}/unban", m.handle(m.deleteBan))
	m.app.Admin.Delete("/security/bans/{id}", m.handle(m.deleteBan))

	m.app.Admin.Get("/security/settings", m.handle(m.getSettings))
	m.app.Admin.Put("/security/settings", m.handle(m.updateSettings))
	m.app.Admin.Patch("/security/settings", m.handle(m.updateSettings))
	m.app.Admin.Post("/security/settings", m.handle(m.updateSettings))
}

func (m *Module) handle(next func(http.ResponseWriter, *http.Request) error) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		if err := next(writer, request); err != nil {
			httpx.Error(writer, request, err)
		}
	}
}

func (m *Module) listIPRules(writer http.ResponseWriter, request *http.Request) error {
	page := httpx.ParsePage(request)
	query := m.app.DB.WithContext(request.Context()).Model(&IPRule{})
	if kind := strings.ToLower(strings.TrimSpace(request.URL.Query().Get("type"))); kind != "" {
		if !validRuleType(kind) {
			return errs.BadRequest("type 只能是 allow 或 deny")
		}
		query = query.Where("rule_type = ?", kind)
	}
	if value := strings.TrimSpace(request.URL.Query().Get("enabled")); value != "" {
		enabled, err := strconv.ParseBool(value)
		if err != nil {
			return errs.BadRequest("enabled 必须是布尔值")
		}
		query = query.Where("enabled = ?", enabled)
	}
	if q := strings.TrimSpace(request.URL.Query().Get("q")); q != "" {
		pattern := "%" + q + "%"
		query = query.Where("cidr LIKE ? OR note LIKE ?", pattern, pattern)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return securityUnavailable(err)
	}
	var rules []IPRule
	if err := query.Order("id DESC").Offset(page.Offset()).Limit(page.Limit()).Find(&rules).Error; err != nil {
		return securityUnavailable(err)
	}
	httpx.OK(writer, httpx.NewList(rules, total))
	return nil
}

func (m *Module) createIPRule(writer http.ResponseWriter, request *http.Request) error {
	var input ipRuleRequest
	if err := decodeJSONBody(request, &input); err != nil {
		return err
	}
	ruleType := strings.ToLower(strings.TrimSpace(input.Type))
	if !validRuleType(ruleType) {
		return errs.BadRequest("type 只能是 allow 或 deny")
	}
	_, cidr, err := normalizeCIDR(input.CIDR)
	if err != nil {
		return errs.BadRequest("CIDR 格式无效：%v", err)
	}
	note, err := normalizeNote("")
	if err != nil {
		return err
	}
	if input.Note != nil {
		note, err = normalizeNote(*input.Note)
		if err != nil {
			return err
		}
	}
	enabled := true
	if input.Enabled != nil {
		enabled = *input.Enabled
	}
	rule := IPRule{Type: ruleType, CIDR: cidr, Enabled: enabled, Note: note}
	if err := m.app.DB.WithContext(request.Context()).Create(&rule).Error; err != nil {
		if errors.Is(err, gorm.ErrDuplicatedKey) {
			return errs.AlreadyExists("相同类型和 CIDR 的规则已存在")
		}
		return securityUnavailable(err)
	}
	httpx.Created(writer, rule)
	return nil
}

func (m *Module) getIPRule(writer http.ResponseWriter, request *http.Request) error {
	rule, err := m.findIPRule(request)
	if err != nil {
		return err
	}
	httpx.OK(writer, rule)
	return nil
}

func (m *Module) updateIPRule(writer http.ResponseWriter, request *http.Request) error {
	rule, err := m.findIPRule(request)
	if err != nil {
		return err
	}
	var input ipRulePatch
	if err := decodeJSONBody(request, &input); err != nil {
		return err
	}
	updates := map[string]any{}
	if input.Type != nil {
		ruleType := strings.ToLower(strings.TrimSpace(*input.Type))
		if !validRuleType(ruleType) {
			return errs.BadRequest("type 只能是 allow 或 deny")
		}
		updates["rule_type"] = ruleType
	}
	if input.CIDR != nil {
		_, cidr, err := normalizeCIDR(*input.CIDR)
		if err != nil {
			return errs.BadRequest("CIDR 格式无效：%v", err)
		}
		updates["cidr"] = cidr
	}
	if input.Enabled != nil {
		updates["enabled"] = *input.Enabled
	}
	if input.Note != nil {
		note, err := normalizeNote(*input.Note)
		if err != nil {
			return err
		}
		updates["note"] = note
	}
	if len(updates) == 0 {
		return errs.BadRequest("没有可更新的字段")
	}
	if err := m.app.DB.WithContext(request.Context()).Model(&IPRule{}).Where("id = ?", rule.ID).Updates(updates).Error; err != nil {
		if errors.Is(err, gorm.ErrDuplicatedKey) {
			return errs.AlreadyExists("相同类型和 CIDR 的规则已存在")
		}
		return securityUnavailable(err)
	}
	updated, err := m.findIPRule(request)
	if err != nil {
		return err
	}
	httpx.OK(writer, updated)
	return nil
}

func (m *Module) deleteIPRule(writer http.ResponseWriter, request *http.Request) error {
	rule, err := m.findIPRule(request)
	if err != nil {
		return err
	}
	if err := m.app.DB.WithContext(request.Context()).Delete(&IPRule{}, rule.ID).Error; err != nil {
		return securityUnavailable(err)
	}
	httpx.NoContent(writer)
	return nil
}

func (m *Module) findIPRule(request *http.Request) (*IPRule, error) {
	id, err := parseResourceID(request)
	if err != nil {
		return nil, err
	}
	var rule IPRule
	if err := m.app.DB.WithContext(request.Context()).First(&rule, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errs.NotFound("IP 名单规则不存在")
		}
		return nil, securityUnavailable(err)
	}
	return &rule, nil
}

func (m *Module) getSettings(writer http.ResponseWriter, request *http.Request) error {
	settings, err := m.loadSettings()
	if err != nil {
		return securityUnavailable(err)
	}
	httpx.OK(writer, settings.view())
	return nil
}

func (m *Module) updateSettings(writer http.ResponseWriter, request *http.Request) error {
	current, err := m.loadSettings()
	if err != nil {
		return securityUnavailable(err)
	}
	var patch settingsPatch
	if err := decodeJSONBody(request, &patch); err != nil {
		return err
	}
	updates := map[string]any{}
	maxFailures, hasMaxFailures, err := mergeIntPatch(patch.MaxLoginFailures, patch.MaxFailures, "max_login_failures")
	if err != nil {
		return err
	}
	if hasMaxFailures {
		if maxFailures < 1 || maxFailures > maxLoginFailureLimit {
			return errs.BadRequest("max_login_failures 必须在 1 到 %d 之间", maxLoginFailureLimit)
		}
		current.MaxLoginFailures = maxFailures
		updates[settingMaxLoginFailures] = maxFailures
	}
	failureWindow, hasFailureWindow, err := durationPatch(patch.FailureWindow, patch.FailureWindowSeconds, "failure_window")
	if err != nil {
		return err
	}
	if hasFailureWindow {
		if failureWindow <= 0 || failureWindow > maxFailureWindow {
			return errs.BadRequest("failure_window 必须在 1 秒到 24 小时之间")
		}
		current.FailureWindow = failureWindow
		updates[settingFailureWindow] = failureWindow.String()
	}
	banDuration, hasBanDuration, err := durationPatch(patch.BanDuration, patch.BanDurationSeconds, "ban_duration")
	if err != nil {
		return err
	}
	if hasBanDuration {
		if banDuration <= 0 || banDuration > maxBanDuration {
			return errs.BadRequest("ban_duration 必须在 1 秒到 365 天之间")
		}
		current.BanDuration = banDuration
		updates[settingBanDuration] = banDuration.String()
	}
	if patch.RateLimitEnabled != nil {
		current.RateLimitEnabled = *patch.RateLimitEnabled
		updates[settingRateLimitEnabled] = current.RateLimitEnabled
	}
	if patch.RateLimitRequests != nil {
		if *patch.RateLimitRequests < 1 || *patch.RateLimitRequests > maxRateLimitRequests {
			return errs.BadRequest("rate_limit_requests 必须在 1 到 %d 之间", maxRateLimitRequests)
		}
		current.RateLimitRequests = *patch.RateLimitRequests
		updates[settingRateLimitRequests] = current.RateLimitRequests
	}
	rateWindow, hasRateWindow, err := durationPatch(patch.RateLimitWindow, patch.RateLimitWindowSeconds, "rate_limit_window")
	if err != nil {
		return err
	}
	if hasRateWindow {
		if rateWindow <= 0 || rateWindow > maxRateLimitWindow {
			return errs.BadRequest("rate_limit_window 必须在 1 秒到 24 小时之间")
		}
		current.RateLimitWindow = rateWindow
		updates[settingRateLimitWindow] = rateWindow.String()
	}
	if patch.LoginProtectionEnabled != nil {
		current.LoginProtectionEnabled = *patch.LoginProtectionEnabled
		updates[settingLoginProtection] = current.LoginProtectionEnabled
	}
	if len(updates) == 0 {
		return errs.BadRequest("没有可更新的设置")
	}
	if err := m.saveSettings(request.Context(), updates); err != nil {
		return securityUnavailable(err)
	}
	httpx.OK(writer, current.view())
	return nil
}

func (m *Module) saveSettings(ctx context.Context, updates map[string]any) error {
	err := m.app.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := time.Now().UTC()
		for key, value := range updates {
			encoded, err := json.Marshal(value)
			if err != nil {
				return err
			}
			row := store.Setting{Key: key, Value: string(encoded), UpdatedAt: now}
			if err := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "key"}},
				DoUpdates: clause.AssignmentColumns([]string{"value", "secret", "updated_at"}),
			}).Create(&row).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return m.app.Settings.Reload(ctx)
}

func (m *Module) listBans(writer http.ResponseWriter, request *http.Request) error {
	page := httpx.ParsePage(request)
	now := time.Now().UTC()
	query := m.app.DB.WithContext(request.Context()).Model(&Ban{})
	if kind := strings.ToLower(strings.TrimSpace(request.URL.Query().Get("kind"))); kind != "" {
		if !validBanKind(kind) {
			return errs.BadRequest("kind 只能是 ip、user 或 network")
		}
		query = query.Where("kind = ?", kind)
	}
	if q := strings.TrimSpace(request.URL.Query().Get("q")); q != "" {
		query = query.Where("subject LIKE ?", "%"+q+"%")
	}
	if !httpx.QueryBool(request, "include_expired") {
		query = query.Where("permanent = ? OR banned_until > ?", true, now)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return securityUnavailable(err)
	}
	var rows []Ban
	if err := query.Order("id DESC").Offset(page.Offset()).Limit(page.Limit()).Find(&rows).Error; err != nil {
		return securityUnavailable(err)
	}
	views := make([]banView, 0, len(rows))
	for _, row := range rows {
		views = append(views, banView{Ban: row, Active: row.active(now)})
	}
	httpx.OK(writer, httpx.NewList(views, total))
	return nil
}

func (m *Module) createBan(writer http.ResponseWriter, request *http.Request) error {
	var input banRequest
	if err := decodeJSONBody(request, &input); err != nil {
		return err
	}
	row, err := m.manualBan(input)
	if err != nil {
		return err
	}
	if err := m.app.DB.WithContext(request.Context()).Create(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrDuplicatedKey) {
			return errs.AlreadyExists("该封禁目标已存在")
		}
		return securityUnavailable(err)
	}
	m.replaceState(&failureState{
		Kind:        row.Kind,
		Subject:     row.Subject,
		CIDR:        row.CIDR,
		Reason:      row.Reason,
		BannedUntil: cloneTime(row.BannedUntil),
		Permanent:   row.Permanent,
	})
	httpx.Created(writer, banView{Ban: row, Active: row.active(time.Now().UTC())})
	return nil
}

func (m *Module) getBan(writer http.ResponseWriter, request *http.Request) error {
	row, err := m.findBan(request)
	if err != nil {
		return err
	}
	httpx.OK(writer, banView{Ban: *row, Active: row.active(time.Now().UTC())})
	return nil
}

func (m *Module) deleteBan(writer http.ResponseWriter, request *http.Request) error {
	row, err := m.findBan(request)
	if err != nil {
		return err
	}
	if err := m.app.DB.WithContext(request.Context()).Delete(&Ban{}, row.ID).Error; err != nil {
		return securityUnavailable(err)
	}
	m.deleteState(row.Kind, row.Subject)
	httpx.NoContent(writer)
	return nil
}

func (m *Module) findBan(request *http.Request) (*Ban, error) {
	id, err := parseResourceID(request)
	if err != nil {
		return nil, err
	}
	var row Ban
	if err := m.app.DB.WithContext(request.Context()).First(&row, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errs.NotFound("封禁记录不存在")
		}
		return nil, securityUnavailable(err)
	}
	return &row, nil
}

func (m *Module) manualBan(input banRequest) (Ban, error) {
	kind := strings.ToLower(strings.TrimSpace(input.Kind))
	subject := strings.TrimSpace(input.Subject)
	if input.CIDR != nil {
		subject = strings.TrimSpace(*input.CIDR)
		kind = BanNetwork
	}
	if kind == "" {
		if _, _, err := normalizeAddress(subject); err == nil || strings.Contains(subject, "/") {
			kind = BanNetwork
		} else {
			kind = BanUser
		}
	}
	if !validBanKind(kind) {
		return Ban{}, errs.BadRequest("kind 只能是 ip、user 或 network")
	}
	reason, err := normalizeNote(input.Reason)
	if err != nil {
		return Ban{}, err
	}
	if reason == "" {
		reason = "管理员封禁"
	}
	permanent := input.Duration == nil
	if input.Permanent != nil {
		permanent = *input.Permanent
	}
	if input.Duration != nil && permanent {
		return Ban{}, errs.BadRequest("duration 和 permanent=true 只能提供一个")
	}
	var until *time.Time
	if !permanent {
		duration := time.Hour
		if input.Duration != nil {
			parsed, err := time.ParseDuration(strings.TrimSpace(*input.Duration))
			if err != nil || parsed <= 0 || parsed > maxBanDuration {
				return Ban{}, errs.BadRequest("duration 必须是有效的正时间长度")
			}
			duration = parsed
		}
		value := time.Now().UTC().Add(duration)
		until = &value
	}
	switch kind {
	case BanUser:
		subject = strings.ToLower(subject)
		if subject == "" || utf8.RuneCountInString(subject) > 255 {
			return Ban{}, errs.BadRequest("封禁用户名无效")
		}
	case BanIP, BanNetwork:
		_, cidr, err := normalizeCIDR(subject)
		if err != nil {
			return Ban{}, errs.BadRequest("封禁 IP/CIDR 无效：%v", err)
		}
		subject = cidr
		kind = BanNetwork
	}
	cidr := ""
	if kind == BanNetwork {
		cidr = subject
	}
	return Ban{
		Kind:        kind,
		Subject:     subject,
		CIDR:        cidr,
		Reason:      reason,
		BannedUntil: until,
		Permanent:   permanent,
	}, nil
}

func (s securitySettings) view() settingsResponse {
	return settingsResponse{
		MaxLoginFailures:       s.MaxLoginFailures,
		FailureWindow:          s.FailureWindow.String(),
		BanDuration:            s.BanDuration.String(),
		RateLimitEnabled:       s.RateLimitEnabled,
		RateLimitRequests:      s.RateLimitRequests,
		RateLimitWindow:        s.RateLimitWindow.String(),
		LoginProtectionEnabled: s.LoginProtectionEnabled,
	}
}

func durationPatch(text *string, seconds *int, name string) (time.Duration, bool, error) {
	if text != nil && seconds != nil {
		return 0, true, errs.BadRequest("%s 和 %s_seconds 只能提供一个", name, name)
	}
	if text != nil {
		value, err := time.ParseDuration(strings.TrimSpace(*text))
		if err != nil || value <= 0 {
			return 0, true, errs.BadRequest("%s 必须是有效的正时间长度", name)
		}
		return value, true, nil
	}
	if seconds != nil {
		if *seconds <= 0 {
			return 0, true, errs.BadRequest("%s_seconds 必须大于 0", name)
		}
		return time.Duration(*seconds) * time.Second, true, nil
	}
	return 0, false, nil
}

func mergeIntPatch(primary, alias *int, name string) (int, bool, error) {
	if primary == nil && alias == nil {
		return 0, false, nil
	}
	if primary != nil && alias != nil && *primary != *alias {
		return 0, true, errs.BadRequest("%s 的两个字段值不一致", name)
	}
	if primary != nil {
		return *primary, true, nil
	}
	return *alias, true, nil
}

func normalizeNote(value string) (string, error) {
	value = strings.TrimSpace(value)
	if utf8.RuneCountInString(value) > 512 {
		return "", errs.BadRequest("说明最多 512 个字符")
	}
	for _, char := range value {
		if char == 0 || unicode.IsControl(char) {
			return "", errs.BadRequest("说明包含非法字符")
		}
	}
	return value, nil
}

func parseResourceID(request *http.Request) (uint, error) {
	value := chi.URLParam(request, "id")
	parsed, err := strconv.ParseUint(value, 10, 64)
	if err != nil || parsed == 0 {
		return 0, errs.BadRequest("资源 ID 无效")
	}
	return uint(parsed), nil
}

func decodeJSONBody(request *http.Request, destination any) error {
	if request.Body == nil {
		return errs.BadRequest("请求体不能为空")
	}
	body, err := io.ReadAll(io.LimitReader(request.Body, httpx.MaxJSONBody+1))
	if err != nil {
		return errs.BadRequest("读取请求体失败：%v", err)
	}
	if len(body) > httpx.MaxJSONBody {
		return errs.TooLarge("请求体超过 4MB")
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		return errs.BadRequest("请求体不能为空")
	}
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return errs.BadRequest("请求体 JSON 格式错误：%v", err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return errs.BadRequest("请求体只能包含一个 JSON 值")
	}
	return nil
}
