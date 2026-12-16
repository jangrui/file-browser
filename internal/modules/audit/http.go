package audit

import (
	"bytes"
	"encoding/csv"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
)

const maxExportRows = 100000

func (m *Module) registerRoutes() {
	m.app.Admin.Get("/audit", m.handle(m.listEntries))
	m.app.Admin.Get("/audit/export", m.handle(m.exportEntries))
	m.app.Admin.Get("/audit/export.csv", m.handle(m.exportEntries))
	m.app.Admin.Get("/audit/export/csv", m.handle(m.exportEntries))

	for _, route := range []string{"/audit", "/audit/{id}", "/audit/export", "/audit/export.csv", "/audit/export/csv"} {
		m.app.Admin.Post(route, m.handle(m.denyMutation))
		m.app.Admin.Put(route, m.handle(m.denyMutation))
		m.app.Admin.Patch(route, m.handle(m.denyMutation))
		m.app.Admin.Delete(route, m.handle(m.denyMutation))
	}
}

func (m *Module) handle(next func(http.ResponseWriter, *http.Request) error) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		if err := next(writer, request); err != nil {
			httpx.Error(writer, request, err)
		}
	}
}

func (m *Module) denyMutation(http.ResponseWriter, *http.Request) error {
	return errs.New(http.StatusMethodNotAllowed, "method_not_allowed", "审计日志不允许通过管理 API 修改或删除")
}

func (m *Module) listEntries(writer http.ResponseWriter, request *http.Request) error {
	filter, err := parseFilter(request)
	if err != nil {
		return err
	}
	page := httpx.ParsePage(request)
	base := filter.apply(m.app.DB.WithContext(request.Context()))
	var total int64
	if err := base.Count(&total).Error; err != nil {
		return errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "审计日志暂不可用").Wrap(err)
	}
	var entries []Entry
	if err := filter.apply(m.app.DB.WithContext(request.Context())).
		Order("time DESC, id DESC").Offset(page.Offset()).Limit(page.Limit()).Find(&entries).Error; err != nil {
		return errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "审计日志暂不可用").Wrap(err)
	}
	items := make([]auditView, 0, len(entries))
	for _, entry := range entries {
		view, err := viewFromEntry(entry)
		if err != nil {
			return errs.Internal(err)
		}
		items = append(items, view)
	}
	httpx.OK(writer, httpx.NewList(items, total))
	return nil
}

func (m *Module) exportEntries(writer http.ResponseWriter, request *http.Request) error {
	if format := strings.TrimSpace(request.URL.Query().Get("format")); format != "" && !strings.EqualFold(format, "csv") {
		return errs.BadRequest("当前仅支持 CSV 格式")
	}
	filter, err := parseFilter(request)
	if err != nil {
		return err
	}
	var total int64
	if err := filter.apply(m.app.DB.WithContext(request.Context())).Count(&total).Error; err != nil {
		return errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "审计日志暂不可用").Wrap(err)
	}
	if total > maxExportRows {
		return errs.TooLarge("导出结果超过 %d 条，请缩小筛选范围", maxExportRows)
	}
	var entries []Entry
	if err := filter.apply(m.app.DB.WithContext(request.Context())).
		Order("time ASC, id ASC").Find(&entries).Error; err != nil {
		return errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "审计日志暂不可用").Wrap(err)
	}
	var buffer bytes.Buffer
	csvWriter := csv.NewWriter(&buffer)
	if err := csvWriter.Write([]string{
		"time", "event_id", "type", "username", "user_id", "protocol", "ip",
		"virtual_path", "target_path", "size", "status", "error", "extra",
		"request_path", "request_method", "request_status", "created_at",
	}); err != nil {
		return errs.Internal(err)
	}
	for _, entry := range entries {
		row := []string{
			entry.Time.UTC().Format(time.RFC3339Nano),
			entry.EventID,
			entry.Type,
			entry.Username,
			strconv.FormatUint(uint64(entry.UserID), 10),
			entry.Protocol,
			entry.IP,
			entry.VirtualPath,
			entry.TargetPath,
			strconv.FormatInt(entry.Size, 10),
			entry.Status,
			entry.Error,
			entry.ExtraJSON,
			entry.RequestPath,
			entry.RequestMethod,
			strconv.Itoa(entry.RequestStatus),
			entry.CreatedAt.UTC().Format(time.RFC3339Nano),
		}
		for index := range row {
			row[index] = sanitizeCSV(row[index])
		}
		if err := csvWriter.Write(row); err != nil {
			return errs.Internal(err)
		}
	}
	csvWriter.Flush()
	if err := csvWriter.Error(); err != nil {
		return errs.Internal(err)
	}
	header := writer.Header()
	header.Set("Content-Type", "text/csv; charset=utf-8")
	header.Set("Content-Disposition", httpx.ContentDisposition("attachment", "audit.csv"))
	header.Set("Cache-Control", "private, no-store")
	header.Set("X-Content-Type-Options", "nosniff")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write(buffer.Bytes())
	return nil
}

func parseFilter(request *http.Request) (auditFilter, error) {
	query := request.URL.Query()
	filter := auditFilter{
		User:     strings.TrimSpace(query.Get("user")),
		Type:     strings.TrimSpace(query.Get("type")),
		Protocol: strings.TrimSpace(query.Get("protocol")),
		Path:     strings.TrimSpace(query.Get("path")),
		IP:       strings.TrimSpace(query.Get("ip")),
		Status:   strings.TrimSpace(query.Get("status")),
	}
	from, err := parseAuditTime(query.Get("from"), false)
	if err != nil {
		return auditFilter{}, errs.BadRequest("from 必须是 RFC3339 或 YYYY-MM-DD 时间")
	}
	to, err := parseAuditTime(query.Get("to"), true)
	if err != nil {
		return auditFilter{}, errs.BadRequest("to 必须是 RFC3339 或 YYYY-MM-DD 时间")
	}
	filter.From = from
	filter.To = to
	if from != nil && to != nil && from.After(*to) {
		return auditFilter{}, errs.BadRequest("from 不能晚于 to")
	}
	return filter, nil
}

func parseAuditTime(value string, endOfDay bool) (*time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
		parsed = parsed.UTC()
		return &parsed, nil
	}
	if parsed, err := time.Parse("2006-01-02", value); err == nil {
		parsed = time.Date(parsed.Year(), parsed.Month(), parsed.Day(), 0, 0, 0, 0, time.UTC)
		if endOfDay {
			parsed = parsed.Add(24*time.Hour - time.Nanosecond)
		}
		return &parsed, nil
	}
	return nil, errors.New("无效时间")
}
