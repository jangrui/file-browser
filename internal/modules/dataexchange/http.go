package dataexchange

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/robfig/cron/v3"
	"gorm.io/gorm"

	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
	"filebrowser/internal/vfs"
)

type jobRequest struct {
	Name           string  `json:"name"`
	Enabled        *bool   `json:"enabled"`
	SourceUserID   uint    `json:"source_user_id"`
	SourceRoot     string  `json:"source_root"`
	TargetBaseURL  string  `json:"target_base_url"`
	TargetRoot     string  `json:"target_root"`
	VersionPrefix  string  `json:"version_prefix,omitempty"`
	Cron           *string `json:"cron,omitempty"`
	ChunkSize      *int64  `json:"chunk_size,omitempty"`
	RateLimit      *int64  `json:"rate_limit,omitempty"`
	CleanupEnabled bool    `json:"cleanup_enabled"`
	RetentionDays  *int    `json:"retention_days,omitempty"`
	APIKey         *string `json:"api_key,omitempty"`
}

func (m *Module) createJob(w http.ResponseWriter, r *http.Request) {
	var req jobRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, r, err)
		return
	}
	job := Job{Enabled: true, ChunkSize: 4 << 20, VersionPrefix: "dx"}
	created, err := m.applyJob(r.Context(), &job, req, true)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.Created(w, created)
}

func (m *Module) updateJob(w http.ResponseWriter, r *http.Request) {
	job, err := m.job(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var req jobRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, r, err)
		return
	}
	var updated *Job
	err = m.withIdleJob(r.Context(), job.ID, func(ctx context.Context) error {
		current, err := m.getJobByID(ctx, job.ID)
		if err != nil {
			return err
		}
		updated, err = m.applyJob(ctx, current, req, false)
		return err
	})
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.OK(w, updated)
}

func (m *Module) applyJob(ctx context.Context, job *Job, req jobRequest, create bool) (*Job, error) {
	if create {
		if req.Name == "" || req.SourceUserID == 0 || req.SourceRoot == "" ||
			req.TargetBaseURL == "" || req.TargetRoot == "" {
			return nil, errs.BadRequest("name、source_user_id、source_root、target_base_url、target_root 均必填")
		}
		job.Name = req.Name
		job.SourceUserID = req.SourceUserID
		job.SourceRoot = req.SourceRoot
		job.TargetBaseURL = req.TargetBaseURL
		job.TargetRoot = req.TargetRoot
		if req.VersionPrefix != "" {
			job.VersionPrefix = req.VersionPrefix
		}
	}
	if !create {
		if req.Name != "" {
			job.Name = req.Name
		}
		if req.SourceUserID != 0 {
			job.SourceUserID = req.SourceUserID
		}
		if req.SourceRoot != "" {
			job.SourceRoot = req.SourceRoot
		}
		if req.TargetBaseURL != "" {
			job.TargetBaseURL = req.TargetBaseURL
		}
		if req.TargetRoot != "" {
			job.TargetRoot = req.TargetRoot
		}
		if req.VersionPrefix != "" {
			job.VersionPrefix = req.VersionPrefix
		}
	}
	if req.Enabled != nil {
		job.Enabled = *req.Enabled
	}
	job.CleanupEnabled = req.CleanupEnabled
	cleanSource, err := vfs.CleanPath(job.SourceRoot)
	if err != nil {
		return nil, err
	}
	job.SourceRoot = cleanSource
	source, err := m.sourceUser(ctx, job.SourceUserID)
	if err != nil {
		return nil, err
	}
	ufs, err := sourceFSFromApp(m.app, ctx, source)
	if err != nil {
		return nil, err
	}
	if err := ufs.Check(ctx, job.SourceRoot, vfs.PermRead, false); err != nil {
		return nil, err
	}
	if job.CleanupEnabled {
		if err := ufs.Check(ctx, job.SourceRoot, vfs.PermDelete, false); err != nil {
			return nil, err
		}
	}
	target, err := m.validateTargetURL(job.TargetBaseURL)
	if err != nil {
		return nil, err
	}
	if target.Path != "" && target.Path != "/" {
		return nil, errs.BadRequest("target_base_url 不能包含路径、query 或 fragment")
	}
	cleanTarget, err := vfs.CleanPath(job.TargetRoot)
	if err != nil {
		return nil, err
	}
	job.TargetRoot = cleanTarget
	if job.TargetRoot == "/" {
		return nil, errs.Forbidden("target_root 不能是虚拟根目录")
	}
	if req.ChunkSize != nil {
		job.ChunkSize = *req.ChunkSize
	}
	if job.ChunkSize < 64*1024 {
		job.ChunkSize = 64 * 1024
	}
	if job.ChunkSize > 16<<20 {
		job.ChunkSize = 16 << 20
	}
	if req.RateLimit != nil {
		if *req.RateLimit < 0 {
			return nil, errs.BadRequest("rate_limit 不能为负数")
		}
		job.RateLimit = *req.RateLimit
	}
	if req.Cron != nil {
		if *req.Cron == "" {
			job.Cron = ""
			job.NextRunAt = nil
		} else {
			schedule, err := cron.ParseStandard(*req.Cron)
			if err != nil {
				return nil, errs.BadRequest("cron 无效：%v", err)
			}
			job.Cron = *req.Cron
			next := schedule.Next(m.now().UTC())
			job.NextRunAt = &next
		}
	}
	job.CleanupEnabled = req.CleanupEnabled
	if req.RetentionDays != nil {
		if *req.RetentionDays < 0 {
			return nil, errs.BadRequest("retention_days 不能为负数")
		}
		job.RetentionDays = *req.RetentionDays
	}
	if job.CleanupEnabled && job.RetentionDays < 0 {
		return nil, errs.BadRequest("retention_days 不能为负数")
	}
	if req.APIKey != nil {
		if job.KeyRef == "" {
			job.KeyRef = fmt.Sprintf("dataexchange.apikey.%d.%s", job.ID, uuid.NewString())
		}
		if *req.APIKey == "" {
			if err := m.app.Settings.Delete(ctx, job.KeyRef); err != nil {
				return nil, err
			}
			job.HasKey = false
		} else if err := m.app.Settings.SetSecret(ctx, job.KeyRef, *req.APIKey); err != nil {
			return nil, err
		} else {
			job.HasKey = true
		}
	}
	job.VersionPrefix = sanitizeVersionPrefix(job.VersionPrefix)
	if job.VersionPrefix == "" {
		job.VersionPrefix = "dx"
	}
	var existing Job
	err = m.app.DB.WithContext(ctx).Where("name = ? AND id <> ?", job.Name, job.ID).First(&existing).Error
	if err == nil {
		return nil, errs.AlreadyExists("任务名称已存在")
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	if create {
		enabled, cleanup := job.Enabled, job.CleanupEnabled
		err = m.app.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Create(job).Error; err != nil {
				return err
			}
			return tx.Model(job).Updates(map[string]any{"enabled": enabled, "cleanup_enabled": cleanup}).Error
		})
		job.Enabled, job.CleanupEnabled = enabled, cleanup
	} else {
		job.Revision++
		err = m.app.DB.WithContext(ctx).Save(job).Error
	}
	if err != nil {
		return nil, err
	}
	return job, nil
}

func (m *Module) deleteJob(w http.ResponseWriter, r *http.Request) {
	job, err := m.job(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	err = m.withIdleJob(r.Context(), job.ID, func(ctx context.Context) error {
		return m.app.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Where("job_id = ?", job.ID).Delete(&Item{}).Error; err != nil {
				return err
			}
			if err := tx.Where("job_id = ?", job.ID).Delete(&Run{}).Error; err != nil {
				return err
			}
			return tx.Delete(job).Error
		})
	})
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if job.KeyRef != "" {
		_ = m.app.Settings.Delete(r.Context(), job.KeyRef)
	}
	httpx.NoContent(w)
}

func (m *Module) runJob(w http.ResponseWriter, r *http.Request) {
	job, err := m.job(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	run, err := m.CreateRun(r.Context(), job.ID, false)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.Created(w, run)
}

func (m *Module) retryRun(w http.ResponseWriter, r *http.Request) {
	run, err := m.requestRun(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	err = m.withIdleJob(r.Context(), run.JobID, func(ctx context.Context) error {
		job, err := m.getJobByID(ctx, run.JobID)
		if err != nil {
			return err
		}
		if !job.Enabled || run.JobRevision != job.Revision {
			return errs.Conflict("任务配置已变化或已停用，请创建新执行")
		}
		result := m.app.DB.WithContext(ctx).Model(&Run{}).
			Where("id = ? AND status IN ?", run.ID, []string{StatusFailed, StatusPartial}).
			Updates(map[string]any{"status": StatusPending, "execution_id": "", "message": "", "finished_at": nil})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errs.Conflict("仅失败或部分失败的执行可以重试")
		}
		return nil
	})
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	m.launchRun(run.ID)
	run.Status = StatusPending
	httpx.OK(w, run)
}

func (m *Module) jobStatus(w http.ResponseWriter, r *http.Request) {
	job, err := m.job(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var run Run
	err = m.app.DB.WithContext(r.Context()).Where("job_id = ?", job.ID).Order("id DESC").First(&run).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		httpx.Error(w, r, err)
		return
	}
	items := []Item{}
	total := int64(0)
	if run.ID != 0 {
		q := m.app.DB.WithContext(r.Context()).Model(&Item{}).Where("run_id = ?", run.ID)
		if err := q.Count(&total).Error; err != nil {
			httpx.Error(w, r, err)
			return
		}
		if err := q.Order("id").Find(&items).Error; err != nil {
			httpx.Error(w, r, err)
			return
		}
	}
	httpx.OK(w, map[string]any{"job": job, "last_run": runOrNil(run), "last_run_items": items})
}

func runOrNil(run Run) *Run {
	if run.ID == 0 {
		return nil
	}
	return &run
}

func (m *Module) cancelRun(w http.ResponseWriter, r *http.Request) {
	run, err := m.requestRun(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	result := m.app.DB.WithContext(r.Context()).Model(&Run{}).
		Where("id = ? AND status IN ?", run.ID, []string{StatusPending, StatusRunning}).
		Updates(map[string]any{"status": StatusCanceled, "message": "已请求取消", "finished_at": m.now()})
	if result.Error != nil {
		httpx.Error(w, r, result.Error)
		return
	}
	if result.RowsAffected != 1 {
		httpx.Error(w, r, errs.Conflict("执行已结束"))
		return
	}
	_ = m.app.DB.WithContext(r.Context()).Model(&Job{}).Where("id = ?", run.JobID).
		Updates(map[string]any{"last_status": StatusCanceled, "last_run_at": m.now()}).Error
	run.Status = StatusCanceled
	httpx.OK(w, run)
}

func requestRecordID(r *http.Request) (uint, error) {
	id, err := strconv.ParseUint(chi.URLParam(r, "id"), 10, 32)
	if err != nil || id == 0 {
		return 0, errs.BadRequest("记录编号无效")
	}
	return uint(id), nil
}

func (m *Module) requestRun(r *http.Request) (*Run, error) {
	id, err := requestRecordID(r)
	if err != nil {
		return nil, err
	}
	var run Run
	if err := m.app.DB.WithContext(r.Context()).First(&run, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errs.NotFound("归集执行不存在")
		}
		return nil, err
	}
	return &run, nil
}

func parseLimitOffset(r *http.Request) (int, int) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}
