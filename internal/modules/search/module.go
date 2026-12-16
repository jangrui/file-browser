// Package search implements bounded recursive filename search and recent path history.
package search

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	"filebrowser/internal/core"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
	"filebrowser/internal/vfs"
)

const (
	defaultSearchLimit = 100
	maxSearchLimit     = 500
	maxSearchDirs      = 100000
	maxSearchFiles     = 500000
	maxSearchDepth     = 128
	maxHistoryPerMount = 15
	searchTimeout      = 30 * time.Second
)

// Module 实现文件名搜索与最近路径 API。
type Module struct {
	app *core.App
}

// New 创建搜索模块。
func New() core.Module { return &Module{} }

// Name 实现 core.Module。
func (*Module) Name() string { return "search" }

// Init 迁移搜索模型并注册 API 路由。
func (m *Module) Init(app *core.App) error {
	if app == nil || app.API == nil || app.DB == nil || app.VFS == nil || app.Store == nil || app.Locker == nil {
		return errors.New("search 初始化参数无效")
	}
	m.app = app
	if err := app.Migrate(&PathHistory{}); err != nil {
		return err
	}
	app.API.Get("/search", m.handleSearch)
	app.API.Get("/path-history", m.getHistory)
	app.API.Post("/path-history", m.postHistory)
	app.API.Delete("/path-history", m.deleteHistory)
	app.SetFeature("search", true)
	return nil
}

func (m *Module) identity(r *http.Request) error {
	id := core.CurrentUser(r)
	if id == nil || id.User == nil {
		return errs.Unauthorized("请先登录")
	}
	return nil
}

func parseSearchLimit(raw string) (int, error) {
	if strings.TrimSpace(raw) == "" {
		return defaultSearchLimit, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 || n > maxSearchLimit {
		return 0, errs.BadRequest("limit 必须为 1 到 %d 之间的整数", maxSearchLimit)
	}
	return n, nil
}

type searchResponse struct {
	Items     []vfs.FileInfo `json:"items"`
	Total     int64          `json:"total"`
	Truncated bool           `json:"truncated"`
}

func (m *Module) handleSearch(w http.ResponseWriter, r *http.Request) {
	if err := m.identity(r); err != nil {
		httpx.Error(w, r, err)
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if query == "" {
		httpx.Error(w, r, errs.BadRequest("缺少 q 参数"))
		return
	}
	limit, err := parseSearchLimit(r.URL.Query().Get("limit"))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	rawPath := r.URL.Query().Get("path")
	if rawPath == "" {
		rawPath = "/"
	}
	root, err := vfs.CleanPath(rawPath)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	fsys, err := m.app.UserFS(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := fsys.Check(r.Context(), root, vfs.PermList, false); err != nil {
		httpx.Error(w, r, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), searchTimeout)
	defer cancel()
	result := searchResponse{Items: []vfs.FileInfo{}}
	needle := strings.ToLower(query)
	showHidden := httpx.ShowHidden(r)
	var scannedDirs, scannedFiles int64
	walkErr := vfs.Walk(ctx, fsys, root, func(p string, info vfs.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		// 未开启“显示隐藏文件”时跳过以 "." 开头的条目，隐藏目录整棵不扫描
		if !showHidden && p != root && strings.HasPrefix(path.Base(p), ".") {
			if info.IsDir {
				return fs.SkipDir
			}
			return nil
		}
		depth := pathDepth(root, p)
		if info.IsDir {
			scannedDirs++
			if depth >= maxSearchDepth {
				result.Truncated = true
				return fs.SkipDir
			}
			if scannedDirs > maxSearchDirs {
				result.Truncated = true
				return fs.SkipAll
			}
		} else {
			scannedFiles++
			if scannedFiles > maxSearchFiles {
				result.Truncated = true
				return fs.SkipAll
			}
		}
		if p != root && strings.Contains(strings.ToLower(info.Name), needle) {
			if len(result.Items) >= limit {
				result.Truncated = true
				return fs.SkipAll
			}
			result.Items = append(result.Items, info)
		}
		return nil
	})
	if walkErr != nil {
		httpx.Error(w, r, walkErr)
		return
	}
	sort.Slice(result.Items, func(i, j int) bool {
		if strings.EqualFold(result.Items[i].Name, result.Items[j].Name) {
			return result.Items[i].Path < result.Items[j].Path
		}
		return strings.ToLower(result.Items[i].Name) < strings.ToLower(result.Items[j].Name)
	})
	result.Total = int64(len(result.Items))
	httpx.OK(w, result)
}

func normalizeMount(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errs.BadRequest("缺少 mount 参数")
	}
	clean, err := vfs.CleanPath(raw)
	if err != nil {
		return "", err
	}
	key := strings.TrimPrefix(clean, "/")
	if key == "" || key == "." {
		return "", errs.BadRequest("mount 参数无效")
	}
	return key, nil
}

func (m *Module) visibleMount(ctx context.Context, fsys vfs.UserFS, mount string) error {
	mounts, err := fsys.Mounts(ctx)
	if err != nil {
		return err
	}
	for _, item := range mounts {
		if item.Key == mount {
			return nil
		}
	}
	return errs.NotFound("空间不存在或无权访问")
}

type historyRequest struct {
	Path string `json:"path"`
}

func (m *Module) getHistory(w http.ResponseWriter, r *http.Request) {
	if err := m.identity(r); err != nil {
		httpx.Error(w, r, err)
		return
	}
	mount, err := normalizeMount(r.URL.Query().Get("mount"))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	fsys, err := m.app.UserFS(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := m.visibleMount(r.Context(), fsys, mount); err != nil {
		httpx.Error(w, r, err)
		return
	}
	id := core.CurrentUser(r)
	var rows []PathHistory
	if err := m.app.DB.WithContext(r.Context()).
		Where("user_id = ? AND mount = ?", id.User.ID, mount).
		Order("used_at DESC, id DESC").Limit(maxHistoryPerMount).Find(&rows).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	items := make([]historyView, 0, len(rows))
	for _, row := range rows {
		if err := fsys.Check(r.Context(), row.Path, vfs.PermList, false); err != nil {
			continue
		}
		if _, err := fsys.Stat(r.Context(), row.Path); err != nil {
			continue
		}
		items = append(items, historyView{ID: row.ID, Mount: row.Mount, Path: row.Path, UsedAt: row.UsedAt})
	}
	httpx.OK(w, httpx.NewList(items, int64(len(items))))
}

func (m *Module) postHistory(w http.ResponseWriter, r *http.Request) {
	if err := m.identity(r); err != nil {
		httpx.Error(w, r, err)
		return
	}
	mount, err := normalizeMount(r.URL.Query().Get("mount"))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var req historyRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, r, err)
		return
	}
	view, err := m.recordHistory(r.Context(), core.CurrentUser(r).User.ID, mount, req.Path)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.OK(w, view)
}

func (m *Module) recordHistory(ctx context.Context, userID uint, mount, rawPath string) (historyView, error) {
	clean, err := vfs.CleanPath(rawPath)
	if err != nil {
		return historyView{}, err
	}
	if clean == "/" {
		return historyView{}, errs.BadRequest("不能记录虚拟根目录")
	}
	user, err := m.app.Store.GetUser(ctx, userID)
	if err != nil {
		return historyView{}, err
	}
	fsys, err := m.app.UserFSFor(ctx, user, vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	if err != nil {
		return historyView{}, err
	}
	if err := m.visibleMount(ctx, fsys, mount); err != nil {
		return historyView{}, err
	}
	if err := fsys.Check(ctx, clean, vfs.PermList, false); err != nil {
		return historyView{}, err
	}
	info, err := fsys.Stat(ctx, clean)
	if err != nil {
		return historyView{}, err
	}
	if !info.IsDir {
		return historyView{}, errs.BadRequest("最近路径只能记录目录")
	}
	resolved, err := fsys.Resolve(ctx, clean)
	if err != nil {
		return historyView{}, err
	}
	if resolved.Mount == nil || resolved.Mount.Key != mount {
		return historyView{}, errs.BadRequest("路径不属于指定空间")
	}
	now := time.Now().UTC()
	hash := pathHash(userID, mount, clean)
	ran, err := m.app.Locker.WithLock(ctx, historyLockName(userID, mount), 15*time.Second, func(ctx context.Context) error {
		return m.app.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var row PathHistory
			err := tx.Where("user_id = ? AND mount = ? AND path_hash = ?", userID, mount, hash).First(&row).Error
			switch {
			case errors.Is(err, gorm.ErrRecordNotFound):
				row = PathHistory{UserID: userID, Mount: mount, PathHash: hash, Path: clean, UsedAt: now}
				if err := tx.Create(&row).Error; err != nil {
					return err
				}
			case err != nil:
				return err
			default:
				if err := tx.Model(&PathHistory{}).Where("id = ?", row.ID).
					Updates(map[string]any{"path": clean, "used_at": now, "updated_at": now}).Error; err != nil {
					return err
				}
			}
			keep := tx.Model(&PathHistory{}).Select("id").
				Where("user_id = ? AND mount = ?", userID, mount).
				Order("used_at DESC, id DESC").Limit(maxHistoryPerMount)
			return tx.Where("user_id = ? AND mount = ? AND id NOT IN (?)", userID, mount, keep).
				Delete(&PathHistory{}).Error
		})
	})
	if !ran {
		return historyView{}, errs.New(http.StatusLocked, "history_locked", "路径历史正在更新，请稍后重试")
	}
	if err != nil {
		return historyView{}, err
	}
	var result PathHistory
	if err := m.app.DB.WithContext(ctx).
		Where("user_id = ? AND mount = ? AND path_hash = ?", userID, mount, hash).
		First(&result).Error; err != nil {
		return historyView{}, err
	}
	return historyView{ID: result.ID, Mount: result.Mount, Path: result.Path, UsedAt: result.UsedAt}, nil
}

func (m *Module) deleteHistory(w http.ResponseWriter, r *http.Request) {
	if err := m.identity(r); err != nil {
		httpx.Error(w, r, err)
		return
	}
	mount, err := normalizeMount(r.URL.Query().Get("mount"))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	fsys, err := m.app.UserFS(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := m.visibleMount(r.Context(), fsys, mount); err != nil {
		httpx.Error(w, r, err)
		return
	}
	id := core.CurrentUser(r)
	if err := m.app.DB.WithContext(r.Context()).
		Where("user_id = ? AND mount = ?", id.User.ID, mount).Delete(&PathHistory{}).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.NoContent(w)
}

func pathHash(userID uint, mount, p string) string {
	sum := sha256.Sum256([]byte(strconv.FormatUint(uint64(userID), 10) + "\x00" + mount + "\x00" + p))
	return hex.EncodeToString(sum[:])
}

func historyLockName(userID uint, mount string) string {
	sum := sha256.Sum256([]byte(strconv.FormatUint(uint64(userID), 10) + "\x00" + mount))
	return "search.history." + hex.EncodeToString(sum[:])
}

func pathDepth(root, p string) int {
	if p == root {
		return 0
	}
	rel := strings.TrimPrefix(p, strings.TrimSuffix(root, "/"))
	rel = strings.Trim(rel, "/")
	if rel == "" {
		return 0
	}
	return strings.Count(rel, "/") + 1
}
