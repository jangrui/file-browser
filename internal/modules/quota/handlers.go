package quota

import (
	"context"
	"net/http"
	"strings"
	"time"

	"gorm.io/gorm/clause"

	"filebrowser/internal/core"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
)

type quotaEntry struct {
	Key         string    `json:"key"`
	Kind        string    `json:"kind"`
	SubjectID   uint      `json:"subject_id"`
	Name        string    `json:"name"`
	DisplayName string    `json:"display_name,omitempty"`
	Bytes       int64     `json:"bytes"`
	Files       int64     `json:"files"`
	Dirs        int64     `json:"dirs"`
	QuotaBytes  int64     `json:"quota_bytes"`
	QuotaFiles  int64     `json:"quota_files"`
	Stale       bool      `json:"stale"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type selfQuotaResponse struct {
	User        quotaEntry   `json:"user"`
	Groups      []quotaEntry `json:"groups"`
	Stale       bool         `json:"stale"`
	Limitations []string     `json:"limitations"`
}

type adminQuotaResponse struct {
	Items       []quotaEntry `json:"items"`
	Total       int64        `json:"total"`
	Limitations []string     `json:"limitations"`
}

func (m *Module) handleSelf(w http.ResponseWriter, r *http.Request) {
	id := core.CurrentUser(r)
	if id == nil || id.User == nil {
		httpx.Error(w, r, errs.Unauthorized("请先登录"))
		return
	}
	user, err := m.app.Store.GetUser(r.Context(), id.User.ID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	memberships, err := m.app.Store.UserMemberships(r.Context(), user.ID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	targets := []target{{Key: userKey(user.ID), Kind: "user", ID: user.ID}}
	for _, membership := range memberships {
		targets = append(targets, target{Key: groupKey(membership.GroupID), Kind: "group", ID: membership.GroupID})
	}
	if err := m.ensureRows(r.Context(), targets); err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	rows, err := m.rowsByKey(r.Context(), targets)
	if err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	resp := selfQuotaResponse{Groups: []quotaEntry{}, Limitations: limitations}
	userEntry := entryForUsage(user.ID, "user", rows[userKey(user.ID)])
	userEntry.Name, userEntry.DisplayName = user.Username, strings.TrimSpace(user.DisplayName)
	userEntry.QuotaBytes, userEntry.QuotaFiles = user.QuotaBytes, user.QuotaFiles
	resp.User = userEntry
	resp.Stale = userEntry.Stale
	for _, membership := range memberships {
		g, err := m.app.Store.GetGroup(r.Context(), membership.GroupID)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		e := entryForUsage(g.ID, "group", rows[groupKey(g.ID)])
		e.Name, e.DisplayName, e.QuotaBytes, e.QuotaFiles = g.Name, strings.TrimSpace(g.DisplayName), g.QuotaBytes, g.QuotaFiles
		resp.Groups = append(resp.Groups, e)
		resp.Stale = resp.Stale || e.Stale
	}
	httpx.OK(w, resp)
}

func (m *Module) handleAdmin(w http.ResponseWriter, r *http.Request) {
	page := httpx.ParsePage(r)
	query := m.app.DB.WithContext(r.Context()).Model(&Usage{})
	var total int64
	if err := query.Count(&total).Error; err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	var rows []Usage
	if err := query.
		Order(clause.OrderByColumn{Column: clause.Column{Name: "kind"}}).
		Order(clause.OrderByColumn{Column: clause.Column{Name: "subject_id"}}).
		Offset(page.Offset()).Limit(page.Limit()).Find(&rows).Error; err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	items := make([]quotaEntry, 0, len(rows))
	for _, row := range rows {
		e := entryForUsage(row.SubjectID, row.Kind, row)
		switch row.Kind {
		case "user":
			if u, err := m.app.Store.GetUser(r.Context(), row.SubjectID); err == nil {
				e.Name, e.DisplayName, e.QuotaBytes, e.QuotaFiles = u.Username, strings.TrimSpace(u.DisplayName), u.QuotaBytes, u.QuotaFiles
			}
		case "group":
			if g, err := m.app.Store.GetGroup(r.Context(), row.SubjectID); err == nil {
				e.Name, e.DisplayName, e.QuotaBytes, e.QuotaFiles = g.Name, strings.TrimSpace(g.DisplayName), g.QuotaBytes, g.QuotaFiles
			}
		}
		items = append(items, e)
	}
	httpx.OK(w, adminQuotaResponse{Items: items, Total: total, Limitations: limitations})
}

func (m *Module) handleRescan(w http.ResponseWriter, r *http.Request) {
	if err := m.Rescan(r.Context()); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.OK(w, map[string]any{"status": "ok", "rescan_at": time.Now().UTC()})
}

type settingsRequest struct {
	ReservationTTL string `json:"reservation_ttl"`
}

func (m *Module) handleSettings(w http.ResponseWriter, r *http.Request) {
	var req settingsRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if req.ReservationTTL == "" {
		httpx.Error(w, r, errs.BadRequest("reservation_ttl 不能为空"))
		return
	}
	if ttl, err := time.ParseDuration(req.ReservationTTL); err != nil || ttl < time.Second {
		httpx.Error(w, r, errs.BadRequest("reservation_ttl 必须是至少 1 秒的 Go duration"))
		return
	}
	if err := m.app.Settings.Set(r.Context(), "quota.reservation_ttl", req.ReservationTTL); err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	httpx.OK(w, map[string]any{"reservation_ttl": req.ReservationTTL})
}

func (m *Module) rowsByKey(ctx context.Context, targets []target) (map[string]Usage, error) {
	keys := make([]string, len(targets))
	for i := range targets {
		keys[i] = targets[i].Key
	}
	var rows []Usage
	if err := m.app.DB.WithContext(ctx).
		Where(clause.IN{Column: clause.Column{Name: "key"}, Values: anyValues(keys)}).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[string]Usage, len(rows))
	for _, row := range rows {
		out[row.Key] = row
	}
	return out, nil
}

func entryForUsage(id uint, kind string, row Usage) quotaEntry {
	if row.Key == "" {
		row = Usage{Key: userKey(id), Kind: kind, SubjectID: id, Stale: true}
		if kind == "group" {
			row.Key = groupKey(id)
		}
	}
	return quotaEntry{
		Key: row.Key, Kind: kind, SubjectID: id, Bytes: row.Bytes, Files: row.Files,
		Dirs: row.Dirs, Stale: row.Stale, UpdatedAt: row.UpdatedAt,
	}
}
