package dataexchange

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/robfig/cron/v3"
	"gorm.io/gorm"

	"filebrowser/internal/core"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

const (
	serviceName = "dataexchange.run"
	cleanupName = "dataexchange.cleanup"
	pollEvery   = 15 * time.Second
	lockTTL     = 5 * time.Minute
)

// Module 是数据归集模块。
type Module struct {
	app    *core.App
	now    func() time.Time
	client *http.Client
	slots  chan struct{}
}

// New 返回数据归集模块。
func New() core.Module { return &Module{now: func() time.Time { return time.Now().UTC() }} }

// Name 实现 core.Module。
func (*Module) Name() string { return "dataexchange" }

// Init 迁移模型、注册管理员 API，并启动调度轮询。
func (m *Module) Init(app *core.App) error {
	if app == nil || app.DB == nil || app.Admin == nil || app.Settings == nil ||
		app.Locker == nil || app.VFS == nil || app.Store == nil {
		return errors.New("dataexchange 初始化参数无效")
	}
	m.app = app
	m.slots = make(chan struct{}, 2)
	transport := &safeTransport{module: m}
	m.client = &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errs.Forbidden("远端重定向次数过多")
			}
			if len(via) == 0 || !originEqual(req.URL, via[0].URL) {
				return errs.Forbidden("远端重定向 origin 不一致")
			}
			if req.URL.User != nil || req.URL.Fragment != "" {
				return errs.Forbidden("重定向包含危险组件")
			}
			if req.URL.RawQuery != "" {
				return errs.Forbidden("重定向不能携带 query")
			}
			return nil
		},
	}
	if err := app.Migrate(&Job{}, &Run{}, &Item{}); err != nil {
		return err
	}

	app.Admin.Route("/data-exchange", func(r chi.Router) {
		r.Route("/jobs", func(jr chi.Router) {
			jr.Get("/", m.listJobs)
			jr.Post("/", m.createJob)
			jr.Route("/{id}", func(ir chi.Router) {
				ir.Get("/", m.getJob)
				ir.Put("/", m.updateJob)
				ir.Delete("/", m.deleteJob)
				ir.Post("/run", m.runJob)
				ir.Get("/runs", m.listRuns)
				ir.Get("/status", m.jobStatus)
			})
		})
		r.Get("/runs", m.listAllRuns)
		r.Get("/runs/{id}", m.getRun)
		r.Get("/runs/{id}/items", m.listItems)
		r.Post("/runs/{id}/cancel", m.cancelRun)
		r.Post("/runs/{id}/retry", m.retryRun)
	})
	app.SetFeature("dataexchange", true)
	app.Provide(serviceName, m)
	app.OnStart(func(ctx context.Context) error {
		if err := m.refreshCron(ctx); err != nil {
			return err
		}
		if err := m.recoverRuns(ctx); err != nil {
			return err
		}
		app.Go("dataexchange-scheduler", m.scheduler)
		return nil
	})
	app.OnStop(func(context.Context) error {
		if transport, ok := m.client.Transport.(*safeTransport); ok {
			transport.CloseIdleConnections()
		}
		return nil
	})
	return nil
}

func (m *Module) refreshCron(ctx context.Context) error {
	var jobs []Job
	if err := m.app.DB.WithContext(ctx).Find(&jobs).Error; err != nil {
		return err
	}
	for _, job := range jobs {
		if job.Cron == "" || job.NextRunAt != nil {
			continue
		}
		schedule, err := cron.ParseStandard(job.Cron)
		if err != nil {
			continue
		}
		next := schedule.Next(m.now().UTC())
		if err := m.app.DB.WithContext(ctx).Model(&Job{}).Where("id = ?", job.ID).Update("next_run_at", next).Error; err != nil {
			return err
		}
	}
	return nil
}

func (m *Module) scheduler(ctx context.Context) {
	ticker := time.NewTicker(pollEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = m.recoverRuns(ctx)
			if err := m.startDueRuns(ctx); err != nil && !errors.Is(err, context.Canceled) {
				m.app.Log.Warn("dataexchange 调度失败", "err", err)
			}
		}
	}
}

func (m *Module) startDueRuns(ctx context.Context) error {
	now := m.now()
	var jobs []Job
	if err := m.app.DB.WithContext(ctx).
		Where("enabled = ? AND next_run_at IS NOT NULL AND next_run_at <= ?", true, now).
		Order("next_run_at").Limit(16).Find(&jobs).Error; err != nil {
		return err
	}
	for _, job := range jobs {
		if _, err := m.CreateRun(ctx, job.ID, true); err != nil {
			if !errors.Is(err, errRunAlreadyQueued) {
				return err
			}
		}
	}
	return nil
}

func (m *Module) validateTargetURL(raw string) (*url.URL, error) {
	return validateTargetURLCurrent(raw, m)
}

func (m *Module) sourceUser(ctx context.Context, id uint) (*store.User, error) {
	var user store.User
	if err := m.app.DB.WithContext(ctx).First(&user, id).Error; err != nil {
		return nil, err
	}
	if !user.Active() {
		return nil, errs.Forbidden("源用户当前不可用")
	}
	return &user, nil
}

func sourceFSFromApp(app *core.App, ctx context.Context, user *store.User) (vfs.UserFS, error) {
	return app.UserFSFor(ctx, user, vfs.ReqMeta{Protocol: vfs.ProtoTask})
}

func (m *Module) allowHTTP() bool {
	return m.app != nil && m.app.Settings.Bool("dataexchange.allow_http", false)
}

func (m *Module) allowCIDRs() []*net.IPNet {
	if m.app == nil {
		return nil
	}
	var raw []string
	if ok, err := m.app.Settings.JSON("dataexchange.allowed_cidrs", &raw); err != nil || !ok {
		return nil
	}
	out := make([]*net.IPNet, 0, len(raw))
	for _, value := range raw {
		if _, network, err := net.ParseCIDR(strings.TrimSpace(value)); err == nil {
			out = append(out, network)
		}
	}
	return out
}

func (m *Module) allowedHosts() []string {
	if m.app == nil {
		return nil
	}
	var hosts []string
	if ok, _ := m.app.Settings.JSON("dataexchange.allowed_hosts", &hosts); !ok {
		return nil
	}
	return hosts
}

func (m *Module) listJobs(w http.ResponseWriter, r *http.Request) {
	var jobs []Job
	var total int64
	q := m.app.DB.WithContext(r.Context()).Model(&Job{})
	if err := q.Count(&total).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := q.Order("id").Find(&jobs).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.OK(w, httpx.NewList(jobs, total))
}

func (m *Module) getJob(w http.ResponseWriter, r *http.Request) {
	job, err := m.job(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.OK(w, job)
}

func (m *Module) job(r *http.Request) (*Job, error) {
	id, err := requestRecordID(r)
	if err != nil {
		return nil, err
	}
	return m.getJobByID(r.Context(), id)
}

func (m *Module) listRuns(w http.ResponseWriter, r *http.Request) {
	job, err := m.job(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	m.writeRuns(w, r, m.app.DB.WithContext(r.Context()).Where("job_id = ?", job.ID))
}

func (m *Module) listAllRuns(w http.ResponseWriter, r *http.Request) {
	m.writeRuns(w, r, m.app.DB.WithContext(r.Context()))
}

func (m *Module) writeRuns(w http.ResponseWriter, r *http.Request, q *gorm.DB) {
	var runs []Run
	var total int64
	if err := q.Model(&Run{}).Count(&total).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := q.Order("id DESC").Limit(100).Find(&runs).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.OK(w, httpx.NewList(runs, total))
}

func (m *Module) getRun(w http.ResponseWriter, r *http.Request) {
	run, err := m.requestRun(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.OK(w, run)
}

func (m *Module) listItems(w http.ResponseWriter, r *http.Request) {
	run, err := m.requestRun(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var items []Item
	var total int64
	q := m.app.DB.WithContext(r.Context()).Model(&Item{}).Where("run_id = ?", run.ID)
	if err := q.Count(&total).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := q.Order("id").Find(&items).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.OK(w, httpx.NewList(items, total))
}
