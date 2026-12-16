package dataexchange

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/robfig/cron/v3"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"filebrowser/internal/core/errs"
	"filebrowser/internal/vfs"
)

var errRunAlreadyQueued = errs.Conflict("任务已有等待或执行中的记录")

type executionKey struct{}

type sourceFile struct {
	path     string
	relative string
	info     vfs.FileInfo
}

func queueKey(id uint) string   { return fmt.Sprintf("dataexchange.queue.%d", id) }
func executeKey(id uint) string { return fmt.Sprintf("dataexchange.execute.%d", id) }

func (m *Module) launchRun(id uint) {
	select {
	case m.slots <- struct{}{}:
	default:
		return
	}
	m.app.Go(fmt.Sprintf("dataexchange-run-%d", id), func(ctx context.Context) {
		defer func() { <-m.slots }()
		if err := m.executeRun(ctx, id); err != nil && !errors.Is(err, context.Canceled) {
			m.app.Log.Warn("数据归集执行中断", "run_id", id)
		}
	})
}

// CreateRun 为指定归集任务创建并排队一次运行。
func (m *Module) CreateRun(ctx context.Context, jobID uint, scheduled bool) (*Run, error) {
	var run Run
	ran, err := m.app.Locker.WithLock(ctx, queueKey(jobID), lockTTL, func(lockCtx context.Context) error {
		job, err := m.getJobByID(lockCtx, jobID)
		if err != nil {
			return err
		}
		if !job.Enabled {
			return errs.Conflict("任务已停用")
		}
		var active int64
		if err := m.app.DB.WithContext(lockCtx).Model(&Run{}).
			Where("job_id = ? AND status IN ?", jobID, []string{StatusPending, StatusRunning}).Count(&active).Error; err != nil {
			return err
		}
		if active > 0 {
			return errRunAlreadyQueued
		}
		run = Run{JobID: jobID, JobRevision: job.Revision, Status: StatusPending, Scheduled: scheduled}
		versionDir, err := vfs.CleanPath(job.TargetRoot + "/" + versionName(job.VersionPrefix, m.now().UTC(), jobID))
		if err != nil {
			return err
		}
		run.VersionDir = versionDir
		return m.app.DB.WithContext(lockCtx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Create(&run).Error; err != nil {
				return err
			}
			if scheduled && job.Cron != "" {
				schedule, err := cron.ParseStandard(job.Cron)
				if err != nil {
					return err
				}
				next := schedule.Next(m.now().UTC())
				return tx.Model(&Job{}).Where("id = ?", job.ID).Update("next_run_at", next).Error
			}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	if !ran {
		return nil, errRunAlreadyQueued
	}
	m.launchRun(run.ID)
	return &run, nil
}

func (m *Module) withIdleJob(ctx context.Context, jobID uint, fn func(context.Context) error) error {
	ran, err := m.app.Locker.WithLock(ctx, queueKey(jobID), lockTTL, func(lockCtx context.Context) error {
		executed, err := m.app.Locker.WithLock(lockCtx, executeKey(jobID), lockTTL, func(idleCtx context.Context) error {
			var active int64
			if err := m.app.DB.WithContext(idleCtx).Model(&Run{}).
				Where("job_id = ? AND status IN ?", jobID, []string{StatusPending, StatusRunning}).Count(&active).Error; err != nil {
				return err
			}
			if active > 0 {
				return errRunAlreadyQueued
			}
			return fn(idleCtx)
		})
		if err != nil {
			return err
		}
		if !executed {
			return errRunAlreadyQueued
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !ran {
		return errRunAlreadyQueued
	}
	return nil
}

func (m *Module) getJobByID(ctx context.Context, id uint) (*Job, error) {
	var job Job
	if err := m.app.DB.WithContext(ctx).First(&job, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errs.NotFound("归集任务不存在")
		}
		return nil, err
	}
	return &job, nil
}

func versionName(prefix string, now time.Time, id uint) string {
	prefix = sanitizeVersionPrefix(prefix)
	if prefix == "" {
		prefix = "dx"
	}
	return fmt.Sprintf("%s-%d-%s-%s", prefix, id, now.Format("20060102T150405"), uuid.NewString())
}

func sanitizeVersionPrefix(prefix string) string {
	prefix = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, strings.TrimSpace(prefix))
	return strings.Trim(prefix, "-")
}

func targetDir(targetPath string) string {
	index := strings.LastIndex(targetPath, "/")
	if index <= 0 {
		return "/"
	}
	return targetPath[:index]
}

func (m *Module) snapshotSource(ctx context.Context, ufs vfs.UserFS, root string) ([]sourceFile, error) {
	if _, err := ufs.Stat(ctx, root); err != nil {
		return nil, err
	}
	var files []sourceFile
	err := vfs.Walk(ctx, ufs, root, func(p string, info vfs.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir || info.Virtual {
			return nil
		}
		relative := strings.TrimPrefix(strings.TrimPrefix(p, strings.TrimSuffix(root, "/")), "/")
		if relative == "" {
			relative = info.Name
		}
		files = append(files, sourceFile{path: p, relative: relative, info: info})
		return nil
	})
	sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })
	return files, err
}

func (m *Module) recoverRuns(ctx context.Context) error {
	var runs []Run
	if err := m.app.DB.WithContext(ctx).Where("status IN ?", []string{StatusPending, StatusRunning}).
		Order("id").Limit(32).Find(&runs).Error; err != nil {
		return err
	}
	for _, run := range runs {
		m.launchRun(run.ID)
	}
	return nil
}

func (m *Module) executeRun(ctx context.Context, runID uint) error {
	var run Run
	if err := m.app.DB.WithContext(ctx).First(&run, runID).Error; err != nil {
		return err
	}
	_, err := m.app.Locker.WithLock(ctx, executeKey(run.JobID), lockTTL, m.runLocked(runID))
	return err
}

func (m *Module) runLocked(runID uint) func(context.Context) error {
	return func(parent context.Context) error {
		var run Run
		if err := m.app.DB.WithContext(parent).First(&run, runID).Error; err != nil {
			return err
		}
		if run.Status != StatusPending && run.Status != StatusRunning {
			return nil
		}
		job, err := m.getJobByID(parent, run.JobID)
		if err != nil {
			return err
		}
		if run.JobRevision != job.Revision {
			return m.failRun(parent, runID, "任务配置已变化，不能复用旧执行")
		}
		execution := uuid.NewString()
		now := m.now()
		result := m.app.DB.WithContext(parent).Model(&Run{}).
			Where("id = ? AND status IN ?", runID, []string{StatusPending, StatusRunning}).
			Updates(map[string]any{"status": StatusRunning, "execution_id": execution, "started_at": now, "finished_at": nil, "message": ""})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return nil
		}
		ctx, cancel := context.WithCancel(context.WithValue(parent, executionKey{}, execution))
		defer cancel()
		// 每次执行独立的 fencing ID；旧持有者不能覆盖新持有者的终态。
		go func() {
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if m.ensureRunActive(ctx, runID) != nil {
						cancel()
						return
					}
				}
			}
		}()
		source, err := m.sourceUser(ctx, job.SourceUserID)
		if err != nil {
			return m.failRun(ctx, runID, "源用户当前不可用")
		}
		ufs, err := sourceFSFromApp(m.app, ctx, source)
		if err != nil {
			return m.failRun(ctx, runID, "无法解析源目录权限")
		}
		if !run.ManifestReady {
			files, err := m.snapshotSource(ctx, ufs, job.SourceRoot)
			if err != nil {
				return m.failRun(ctx, runID, "无法读取来源目录")
			}
			err = m.app.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
				// 老版本遗留清单未提交完成时，重新构建而不叠加重复项。
				if err := tx.Where("run_id = ?", runID).Delete(&Item{}).Error; err != nil {
					return err
				}
				for _, file := range files {
					rel, err := vfs.CleanPath("/" + file.relative)
					if err != nil {
						return err
					}
					target := run.VersionDir + rel
					item := Item{RunID: runID, JobID: job.ID, SourcePath: file.path, RelativePath: file.relative,
						TargetDir: targetDir(target), TargetPath: target, Size: file.info.Size, ModTime: normalizedModTime(file.info.ModTime), Status: StatusPending}
					if err := tx.Create(&item).Error; err != nil {
						return err
					}
				}
				result := tx.Model(&Run{}).Where("id = ? AND execution_id = ?", runID, execution).
					Updates(map[string]any{"manifest_ready": true, "total_items": len(files)})
				if result.Error != nil {
					return result.Error
				}
				if result.RowsAffected != 1 {
					return context.Canceled
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
		var items []Item
		if err := m.app.DB.WithContext(ctx).Where("run_id = ?", runID).Order("id").Find(&items).Error; err != nil {
			return err
		}
		for i := range items {
			if err := m.ensureRunActive(ctx, runID); err != nil {
				return err
			}
			item := &items[i]
			if err := m.processItem(ctx, ufs, job, &run, item); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				m.app.Log.Warn("数据归集文件处理失败", "run_id", run.ID, "item_id", item.ID, "code", errs.CodeOf(err), "err", err)
				if err := m.setItemFailure(ctx, item.ID, "文件传输、校验或回收失败，源文件已保留"); err != nil {
					return err
				}
			}
		}
		return m.finishRun(ctx, runID)
	}
}

func (m *Module) ensureRunActive(ctx context.Context, id uint) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var row Run
	if err := m.app.DB.WithContext(ctx).Select("status", "execution_id").First(&row, id).Error; err != nil {
		return err
	}
	if row.Status != StatusRunning {
		return context.Canceled
	}
	if expected, ok := ctx.Value(executionKey{}).(string); ok && row.ExecutionID != expected {
		return context.Canceled
	}
	return nil
}

func (m *Module) executionQuery(ctx context.Context, runID uint) *gorm.DB {
	q := m.app.DB.WithContext(ctx).Model(&Run{}).Where("id = ?", runID)
	if token, ok := ctx.Value(executionKey{}).(string); ok {
		q = q.Where("execution_id = ?", token)
	}
	return q
}

func (m *Module) cancelRunIfPending(ctx context.Context, runID uint) error {
	return m.executionQuery(ctx, runID).Where("status IN ?", []string{StatusPending, StatusRunning}).
		Updates(map[string]any{"status": StatusCanceled, "finished_at": m.now()}).Error
}

func (m *Module) setItemFailure(ctx context.Context, id uint, message string) error {
	return m.app.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var item Item
		if err := tx.Select("id", "run_id").First(&item, id).Error; err != nil {
			return err
		}
		query := tx.Model(&Item{}).Where("id = ? AND run_id = ?", item.ID, item.RunID)
		if token, ok := ctx.Value(executionKey{}).(string); ok {
			var active Run
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id", "execution_id", "status").First(&active, item.RunID).Error; err != nil {
				return err
			}
			if active.ExecutionID != token || active.Status != StatusRunning {
				return context.Canceled
			}
		}
		result := query.Updates(map[string]any{"status": StatusFailed, "error": message})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return context.Canceled
		}
		return nil
	})
}

func (m *Module) failRun(ctx context.Context, runID uint, message string) error {
	return m.app.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var run Run
		if err := tx.First(&run, runID).Error; err != nil {
			return err
		}
		query := tx.Model(&Run{}).Where("id = ? AND status IN ?", runID, []string{StatusPending, StatusRunning})
		if token, ok := ctx.Value(executionKey{}).(string); ok {
			query = query.Where("execution_id = ?", token)
		}
		result := query.Updates(map[string]any{"status": StatusFailed, "message": message, "finished_at": m.now()})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return nil
		}
		return tx.Model(&Job{}).Where("id = ?", run.JobID).Updates(map[string]any{"last_status": StatusFailed, "last_run_at": m.now()}).Error
	})
}

func (m *Module) finishRun(ctx context.Context, runID uint) error {
	if err := m.ensureRunActive(ctx, runID); err != nil {
		return err
	}
	var verified, failed, deleted, total int64
	q := m.app.DB.WithContext(ctx).Model(&Item{}).Where("run_id = ?", runID)
	if err := q.Count(&total).Error; err != nil {
		return err
	}
	if err := q.Where("verified = ?", true).Count(&verified).Error; err != nil {
		return err
	}
	if err := m.app.DB.WithContext(ctx).Model(&Item{}).Where("run_id = ? AND status = ?", runID, StatusFailed).Count(&failed).Error; err != nil {
		return err
	}
	if err := m.app.DB.WithContext(ctx).Model(&Item{}).Where("run_id = ? AND status = ?", runID, StatusDeleted).Count(&deleted).Error; err != nil {
		return err
	}
	status, message := StatusSucceeded, ""
	if failed > 0 || verified < total {
		status = StatusPartial
		if verified == 0 {
			status = StatusFailed
		}
		message = "部分文件未能完成传输、校验或回收"
	}
	var run Run
	if err := m.app.DB.WithContext(ctx).First(&run, runID).Error; err != nil {
		return err
	}
	now := m.now()
	return m.app.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		query := tx.Model(&Run{}).Where("id = ? AND status = ?", runID, StatusRunning)
		if token, ok := ctx.Value(executionKey{}).(string); ok {
			query = query.Where("execution_id = ?", token)
		}
		result := query.Updates(map[string]any{"status": status, "verified_items": verified, "failed_items": failed,
			"deleted_items": deleted, "message": message, "finished_at": now})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return nil
		}
		return tx.Model(&Job{}).Where("id = ?", run.JobID).
			Updates(map[string]any{"last_status": status, "last_run_at": now}).Error
	})
}
