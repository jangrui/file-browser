// Package tasks 实现复制、移动、删除、压缩与解压等按用户隔离的后台任务。
package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

// 支持的任务类型。
const (
	TypeCopy      = "copy"
	TypeMove      = "move"
	TypeDelete    = "delete"
	TypeCompress  = "compress"
	TypeExtract   = "extract"
	TypeShareCopy = "share_copy"
	TypeUnshare   = "unshare"
)

// CreateRequest 是创建任务的契约。
type CreateRequest struct {
	Type    string         `json:"type"`
	Sources []string       `json:"sources"`
	Dest    string         `json:"dest,omitempty"`
	Options map[string]any `json:"options,omitempty"`
}

type taskOptions struct {
	CopyToDirectory bool    `json:"copy_to_directory,omitempty"`
	RequireTrash    bool    `json:"require_trash,omitempty"`
	Overwrite       bool    `json:"overwrite,omitempty"`
	DeleteSource    bool    `json:"delete_source,omitempty"`
	ArchiveFormat   string  `json:"archive_format,omitempty"`
	MaxExtractBytes int64   `json:"max_extract_bytes,omitempty"`
	MaxFiles        int     `json:"max_files,omitempty"`
	MaxRatio        float64 `json:"max_ratio,omitempty"`
}

const (
	taskLeaseTTL         = 30 * time.Second
	taskPollInterval     = time.Second
	taskRecoveryInterval = 15 * time.Second
)

// Module 是后台任务模块。
type Module struct {
	app *core.App

	mu           sync.RWMutex
	watch        map[uint]map[chan TaskView]struct{}
	cancels      map[string]context.CancelFunc
	started      bool
	extractSlots chan struct{}
}

// New 返回任务模块。
func New() core.Module {
	return &Module{watch: map[uint]map[chan TaskView]struct{}{}, cancels: map[string]context.CancelFunc{}, extractSlots: make(chan struct{}, 2)}
}

// Name 实现 core.Module。
func (*Module) Name() string { return "tasks" }

// Init 迁移任务模型、注册路由并准备恢复与 SSE。
func (m *Module) Init(app *core.App) error {
	if app == nil || app.DB == nil || app.API == nil || app.VFS == nil || app.Locker == nil {
		return errors.New("tasks 初始化参数无效")
	}
	m.app = app
	if err := app.Migrate(&Task{}); err != nil {
		return err
	}
	app.API.Route("/tasks", func(r chi.Router) {
		r.Post("/", m.create)
		r.Get("/", m.list)
		r.Get("/stream", m.stream)
		r.Get("/{id}", m.get)
		r.Delete("/{id}", m.cancelOrRemove)
	})
	app.SetFeature("tasks", true)
	app.OnStart(func(ctx context.Context) error {
		m.mu.Lock()
		if m.started {
			m.mu.Unlock()
			return nil
		}
		m.started = true
		m.mu.Unlock()
		if err := m.recoverTasks(ctx); err != nil {
			return err
		}
		app.Go("tasks-recovery", m.recoverLoop)
		return nil
	})
	app.OnStop(func(context.Context) error {
		m.cancelAll()
		return nil
	})
	return nil
}

func (m *Module) identity(r *http.Request) (*auth.Identity, error) {
	id := core.CurrentUser(r)
	if id == nil || id.User == nil || !id.User.Active() {
		return nil, errs.Unauthorized("请先登录")
	}
	return id, nil
}

func (m *Module) create(w http.ResponseWriter, r *http.Request) {
	id, err := m.identity(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var req CreateRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if len(req.Sources) == 0 {
		httpx.Error(w, r, errs.BadRequest("缺少 sources"))
		return
	}
	if len(req.Sources) > 10000 {
		httpx.Error(w, r, errs.TooLarge("单次任务 sources 数量超过上限"))
		return
	}
	for i := range req.Sources {
		p, err := vfs.CleanPath(req.Sources[i])
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		req.Sources[i] = p
		if p == "/" {
			httpx.Error(w, r, errs.Forbidden("不能对虚拟根目录执行任务"))
			return
		}
	}
	if req.Dest != "" {
		p, err := vfs.CleanPath(req.Dest)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		req.Dest = p
		if p == "/" {
			httpx.Error(w, r, errs.Forbidden("任务目标不能是虚拟根目录"))
			return
		}
	}
	switch req.Type {
	case TypeCopy, TypeMove, TypeDelete, TypeCompress, TypeExtract:
	default:
		httpx.Error(w, r, errs.NotSupported("任务类型 %s 不受支持", req.Type))
		return
	}
	opts, err := decodeOptions(req.Options)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	switch req.Type {
	case TypeCopy, TypeMove:
		if req.Dest == "" {
			httpx.Error(w, r, errs.BadRequest("%s 任务缺少 dest", req.Type))
			return
		}
	case TypeCompress:
		if req.Dest == "" {
			req.Dest, err = defaultArchiveDest(req.Sources, opts.ArchiveFormat)
			if err != nil {
				httpx.Error(w, r, err)
				return
			}
		}
	}
	payload, err := json.Marshal(req)
	if err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	task := Task{ID: uuid.NewString(), UserID: id.User.ID, Type: req.Type, Status: StatusPending, Result: string(payload)}
	if err := m.app.DB.WithContext(r.Context()).Create(&task).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.Created(w, m.view(&task))
	m.app.Go("task-"+task.ID, func(ctx context.Context) {
		m.startTask(ctx, task)
	})
}

func (m *Module) list(w http.ResponseWriter, r *http.Request) {
	id, err := m.identity(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	page := httpx.ParsePage(r)
	tx := m.app.DB.WithContext(r.Context()).Model(&Task{}).
		Where("user_id = ?", id.User.ID).Order("created_at desc, id desc")
	var total int64
	if err := tx.Count(&total).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	var items []Task
	if err := tx.Limit(page.Limit()).Offset(page.Offset()).Find(&items).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	views := make([]TaskView, 0, len(items))
	for i := range items {
		views = append(views, m.view(&items[i]))
	}
	httpx.OK(w, httpx.NewList(views, total))
}

func (m *Module) get(w http.ResponseWriter, r *http.Request) {
	task, err := m.owned(r, chi.URLParam(r, "id"))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.OK(w, m.view(task))
}

func (m *Module) cancelOrRemove(w http.ResponseWriter, r *http.Request) {
	id, err := m.identity(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	taskID := chi.URLParam(r, "id")
	task, err := m.owned(r, taskID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if !terminal(task.Status) {
		res := m.app.DB.WithContext(r.Context()).Model(&Task{}).
			Where("id = ? AND user_id = ? AND status IN ?", task.ID, id.User.ID, []string{StatusPending, StatusRunning}).
			Updates(map[string]any{"status": StatusCanceled, "error": "用户取消任务"})
		if res.Error != nil {
			httpx.Error(w, r, res.Error)
			return
		}
		if res.RowsAffected == 0 {
			httpx.Error(w, r, errs.Conflict("任务状态已变化"))
			return
		}
		m.cancel(task.ID)
		task.Status = StatusCanceled
		m.publish(m.view(task))
		httpx.NoContent(w)
		return
	}
	if err := m.app.DB.WithContext(r.Context()).Delete(&Task{}, "id = ? AND user_id = ?", task.ID, id.User.ID).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.NoContent(w)
}

func (m *Module) owned(r *http.Request, id string) (*Task, error) {
	identity, err := m.identity(r)
	if err != nil {
		return nil, err
	}
	var task Task
	if err := m.app.DB.WithContext(r.Context()).First(&task, "id = ? AND user_id = ?", id, identity.User.ID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errs.NotFound("任务不存在")
		}
		return nil, err
	}
	return &task, nil
}

func decodeOptions(raw map[string]any) (taskOptions, error) {
	var opts taskOptions
	if len(raw) == 0 {
		return opts, nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return opts, errs.BadRequest("options 无效")
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&opts); err != nil {
		return opts, errs.BadRequest("options 无效：%v", err)
	}
	if opts.MaxExtractBytes < 0 || opts.MaxFiles < 0 || opts.MaxRatio < 0 {
		return opts, errs.BadRequest("解压限制不能为负数")
	}
	switch opts.ArchiveFormat {
	case "", "zip", "tar", "tar.gz":
	default:
		return opts, errs.BadRequest("archive_format 只能是 zip、tar 或 tar.gz")
	}
	return opts, nil
}

func defaultArchiveDest(sources []string, format string) (string, error) {
	if len(sources) == 0 {
		return "", errs.BadRequest("缺少 sources")
	}
	name := strings.TrimSuffix(path.Base(sources[0]), path.Ext(sources[0])) + archiveExtension(format)
	if name == archiveExtension(format) {
		return "", errs.BadRequest("压缩目标名称无效")
	}
	return path.Join(path.Dir(sources[0]), name), nil
}

func archiveExtension(format string) string {
	switch format {
	case "tar":
		return ".tar"
	case "tar.gz":
		return ".tar.gz"
	default:
		return ".zip"
	}
}

func (m *Module) recoverTasks(ctx context.Context) error {
	var tasks []Task
	active := m.app.DB.Model(&store.Lock{}).Select("1").
		Where("locks.name = 'task:' || tasks.id AND locks.expires_at > ?", time.Now().UTC())
	if err := m.app.DB.WithContext(ctx).
		Where("status = ? AND NOT EXISTS (?)", StatusRunning, active).Find(&tasks).Error; err != nil {
		return err
	}
	for _, task := range tasks {
		_, err := m.app.Locker.WithLock(ctx, "task:"+task.ID, taskLeaseTTL, func(ctx context.Context) error {
			res := m.runningTask(ctx, task.ID).
				Updates(map[string]any{"status": StatusFailed, "error": "任务执行租约已失效，任务已中断"})
			if res.Error == nil && res.RowsAffected == 1 {
				task.Status, task.Error = StatusFailed, "任务执行租约已失效，任务已中断"
				m.publish(m.view(&task))
			}
			return res.Error
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (m *Module) recoverLoop(ctx context.Context) {
	ticker := time.NewTicker(taskRecoveryInterval)
	defer ticker.Stop()
	for {
		m.restartPending(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := m.recoverTasks(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("恢复中断的任务失败", "err", err)
			}
		}
	}
}

func (m *Module) restartPending(ctx context.Context) {
	var tasks []Task
	if err := m.app.DB.WithContext(ctx).Where("status = ?", StatusPending).Find(&tasks).Error; err != nil {
		return
	}
	for _, task := range tasks {
		m.app.Go("task-"+task.ID, func(ctx context.Context) {
			m.startTask(ctx, task)
		})
	}
}

func (m *Module) startTask(parent context.Context, task Task) {
	ctx, cancel := context.WithCancel(parent)
	m.mu.Lock()
	if _, exists := m.cancels[task.ID]; exists {
		m.mu.Unlock()
		cancel()
		return
	}
	m.cancels[task.ID] = cancel
	m.mu.Unlock()
	defer func() {
		cancel()
		m.mu.Lock()
		delete(m.cancels, task.ID)
		m.mu.Unlock()
	}()

	if task.Type == TypeExtract {
		select {
		case m.extractSlots <- struct{}{}:
			defer func() { <-m.extractSlots }()
		case <-ctx.Done():
			return
		}
	}
	_, err := m.app.Locker.WithLock(ctx, "task:"+task.ID, taskLeaseTTL, func(ctx context.Context) error {
		if err := m.setRunning(ctx, &task); err != nil {
			return err
		}
		m.publish(m.view(&task))
		runCtx, stop := context.WithCancel(ctx)
		defer stop()
		go m.watchCancellation(runCtx, task.ID, stop)
		m.run(runCtx, &task)
		return nil
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		slog.Warn("启动任务失败", "task_id", task.ID, "err", err)
	}
}

// 取消请求可落在任一副本。运行节点轮询持久化状态，即使 SSE 或本地取消信号不可用也会停止。
func (m *Module) watchCancellation(ctx context.Context, id string, cancel context.CancelFunc) {
	ticker := time.NewTicker(taskPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			var task Task
			queryCtx, stop := context.WithTimeout(ctx, taskPollInterval)
			err := m.runningTask(queryCtx, id).Select("id").Take(&task).Error
			stop()
			if errors.Is(err, gorm.ErrRecordNotFound) {
				cancel()
				return
			}
		}
	}
}

func (m *Module) cancel(id string) {
	m.mu.RLock()
	cancel := m.cancels[id]
	m.mu.RUnlock()
	if cancel != nil {
		cancel()
	}
}

func (m *Module) cancelAll() {
	m.mu.RLock()
	cancels := make([]context.CancelFunc, 0, len(m.cancels))
	for _, cancel := range m.cancels {
		cancels = append(cancels, cancel)
	}
	m.mu.RUnlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (m *Module) run(ctx context.Context, task *Task) {
	var req CreateRequest
	if err := json.Unmarshal([]byte(task.Result), &req); err != nil {
		m.fail(task, errs.Internal(err))
		return
	}
	opts, err := decodeOptions(req.Options)
	if err != nil {
		m.fail(task, err)
		return
	}
	user, err := m.app.Store.GetUser(ctx, task.UserID)
	if err != nil {
		m.fail(task, err)
		return
	}
	if !user.Active() {
		m.fail(task, errs.Forbidden("任务所属账号已停用"))
		return
	}
	ufs, err := m.app.UserFSFor(ctx, user, vfs.ReqMeta{Protocol: vfs.ProtoTask, UserAgent: "filebrowser/tasks"})
	if err != nil {
		m.fail(task, err)
		return
	}
	var runErr error
	switch req.Type {
	case TypeCopy, TypeMove:
		runErr = m.runCopyMove(ctx, ufs, &req, opts, task, req.Type == TypeMove)
	case TypeDelete:
		if opts.RequireTrash {
			ctx = vfs.WithRequiredTrash(ctx)
		}
		runErr = m.runDelete(ctx, ufs, &req, task)
	case TypeCompress:
		runErr = m.runCompress(ctx, ufs, &req, opts, task)
	case TypeExtract:
		runErr = m.runExtract(ctx, ufs, &req, opts, task)
	default:
		runErr = errs.NotSupported("任务类型不受支持")
	}
	if runErr != nil {
		m.fail(task, runErr)
		return
	}
	result := map[string]any{}
	if req.Type == TypeCopy && opts.CopyToDirectory {
		result["target_directory"] = req.Dest
	}
	m.complete(ctx, task, result)
}

func (m *Module) runningTask(ctx context.Context, id string) *gorm.DB {
	return m.app.DB.WithContext(ctx).Model(&Task{}).Where("id = ? AND status = ?", id, StatusRunning)
}

func (m *Module) setRunning(ctx context.Context, task *Task) error {
	res := m.app.DB.WithContext(ctx).Model(&Task{}).
		Where("id = ? AND status = ?", task.ID, StatusPending).
		Updates(map[string]any{"status": StatusRunning, "error": ""})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return context.Canceled
	}
	m.mu.Lock()
	task.Status, task.Error = StatusRunning, ""
	m.mu.Unlock()
	return nil
}

func (m *Module) setTotal(ctx context.Context, task *Task, total int64) {
	m.mu.Lock()
	task.Total = total
	m.mu.Unlock()
	_ = m.runningTask(ctx, task.ID).Update("total", total).Error
	m.publish(m.view(task))
}

func (m *Module) advance(ctx context.Context, task *Task) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	task.Progress++
	progress := task.Progress
	m.mu.Unlock()
	res := m.runningTask(ctx, task.ID).Update("progress", progress)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return context.Canceled
	}
	m.publish(m.view(task))
	return nil
}

// complete 把任务置为成功；result 是类型专有字段，通用字段在此补齐。
func (m *Module) complete(ctx context.Context, task *Task, result map[string]any) {
	result["type"], result["progress"], result["total"] = task.Type, task.Progress, task.Total
	b, _ := json.Marshal(result)
	res := m.runningTask(ctx, task.ID).
		Updates(map[string]any{"status": StatusCompleted, "result": string(b), "error": ""})
	if res.Error != nil {
		m.fail(task, res.Error)
		return
	}
	if res.RowsAffected == 1 {
		task.Status, task.Result, task.Error = StatusCompleted, string(b), ""
		m.publish(m.view(task))
	}
}

func (m *Module) fail(task *Task, err error) {
	if err == nil {
		err = errors.New("任务失败")
	}
	status := StatusFailed
	if errors.Is(err, context.Canceled) || errs.IsCode(err, "canceled") {
		status = StatusCanceled
	}
	ctx, cancel := context.WithTimeout(context.Background(), taskPollInterval)
	defer cancel()
	res := m.runningTask(ctx, task.ID).
		Updates(map[string]any{"status": status, "error": err.Error()})
	if res.Error == nil && res.RowsAffected == 1 {
		task.Status, task.Error = status, err.Error()
		m.publish(m.view(task))
	}
}

func (m *Module) view(task *Task) TaskView {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := TaskView{
		ID: task.ID, UserID: task.UserID, Type: task.Type, Status: task.Status,
		Progress: task.Progress, Total: task.Total, Error: task.Error,
		CreatedAt: task.CreatedAt, UpdatedAt: task.UpdatedAt,
	}
	if task.Result != "" {
		var result map[string]any
		_ = json.Unmarshal([]byte(task.Result), &result)
		out.Result = result
	}
	return out
}

func (m *Module) publish(view TaskView) {
	m.mu.RLock()
	subscribers := make([]chan TaskView, 0, len(m.watch[view.UserID]))
	for ch := range m.watch[view.UserID] {
		subscribers = append(subscribers, ch)
	}
	m.mu.RUnlock()
	for _, ch := range subscribers {
		select {
		case ch <- view:
		default:
		}
	}
}

func (m *Module) stream(w http.ResponseWriter, r *http.Request) {
	id, err := m.identity(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		httpx.Error(w, r, errs.NotSupported("当前连接不支持 SSE"))
		return
	}
	ch := make(chan TaskView, 64)
	m.mu.Lock()
	if m.watch[id.User.ID] == nil {
		m.watch[id.User.ID] = map[chan TaskView]struct{}{}
	}
	m.watch[id.User.ID][ch] = struct{}{}
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.watch[id.User.ID], ch)
		if len(m.watch[id.User.ID]) == 0 {
			delete(m.watch, id.User.ID)
		}
		m.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()
	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case view := <-ch:
			b, _ := json.Marshal(view)
			fmt.Fprintf(w, "event: task\ndata: %s\n\n", b)
			flusher.Flush()
		case <-keepalive.C:
			fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
		}
	}
}
