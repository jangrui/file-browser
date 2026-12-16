package dataexchange

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"filebrowser/internal/core/errs"
	"filebrowser/internal/vfs"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type uploadState struct {
	ID                string `json:"id"`
	Offset            int64  `json:"offset"`
	Complete          bool   `json:"complete"`
	Published         bool   `json:"published"`
	PublicationStatus string `json:"publication_status"`
	PublicationError  string `json:"publication_error"`
	ContentSHA256     string `json:"content_sha256"`
}

type rateLimiter struct {
	limit int64
	last  time.Time
}

func (r *rateLimiter) wait(ctx context.Context, n int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.limit <= 0 || n <= 0 {
		return nil
	}
	wait := time.Duration(float64(n) / float64(r.limit) * float64(time.Second))
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		r.last = time.Now()
		return nil
	}
}

func (m *Module) jobKey(ctx context.Context, job *Job) (string, error) {
	// 创建任务与执行可能落在不同副本。执行前刷新设置，确保加密 Key 已同步。
	if err := m.app.Settings.Reload(ctx); err != nil {
		return "", errs.Internal(err)
	}
	if !job.HasKey || job.KeyRef == "" {
		return "", errs.Forbidden("未配置目标访问凭据")
	}
	value, ok, err := m.app.Settings.Secret(job.KeyRef)
	if err != nil || !ok || value == "" {
		return "", errs.Forbidden("目标访问凭据不可用")
	}
	return value, nil
}

func (m *Module) processItem(ctx context.Context, _ vfs.UserFS, job *Job, run *Run, item *Item) error {
	if item.Status == StatusDeleted {
		return nil
	}
	source, err := m.sourceUser(ctx, job.SourceUserID)
	if err != nil {
		return err
	}
	ufs, err := sourceFSFromApp(m.app, ctx, source)
	if err != nil {
		return err
	}
	if err := ufs.Check(ctx, item.SourcePath, vfs.PermRead, false); err != nil {
		return err
	}
	key, err := m.jobKey(ctx, job)
	if err != nil {
		return err
	}
	client := &tusClient{module: m}
	if item.Verified {
		item.Status = StatusVerified
		return m.cleanupAfterVerify(ctx, ufs, job, item)
	}

	sum, size, info, err := m.hashSourceStable(ctx, ufs, item.SourcePath)
	if err != nil {
		return err
	}
	item.SHA256 = sum
	item.Size = size
	item.ModTime = normalizedModTime(info.ModTime)

	if item.UploadID == "" {
		var previous Item
		priorRuns := m.app.DB.Model(&Run{}).Select("id").Where("job_id = ? AND job_revision = ?", job.ID, run.JobRevision)
		err = m.app.DB.WithContext(ctx).Where(
			"job_id = ? AND run_id <> ? AND run_id IN (?) AND source_path = ? AND size = ? AND sha256 = ? AND verified = ? AND status IN ?",
			job.ID, run.ID, priorRuns, item.SourcePath, item.Size, item.SHA256, true, []string{StatusVerified, StatusSkipped},
		).Order("id DESC").First(&previous).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if err == nil && previous.RemoteStatus && strings.EqualFold(previous.RemoteSHA256, item.SHA256) {
			remote, statErr := client.stat(ctx, job, key, previous.TargetPath)
			verified := false
			if statErr == nil && !remote.IsDir && remote.Size == item.Size {
				remoteSum, remoteSize, hashErr := client.hashPath(ctx, job, key, previous.TargetPath)
				if hashErr == nil {
					verified = remoteSize == item.Size && strings.EqualFold(remoteSum, item.SHA256)
				} else {
					probe := previous
					probe.Size = item.Size
					sum, verifyErr := client.verifyByDownload(ctx, job, key, &probe)
					verified = verifyErr == nil && strings.EqualFold(sum, item.SHA256)
				}
			}
			if verified {
				item.TargetPath = previous.TargetPath
				item.TargetDir = previous.TargetDir
				item.RemoteSHA256 = previous.RemoteSHA256
				item.UploadID = previous.UploadID
				item.UploadOffset = previous.UploadOffset
				item.UploadSHA256 = previous.UploadSHA256
				item.UploadSize = previous.UploadSize
				item.RemoteStatus = true
				item.Verified = true
				item.Status = StatusVerified
				item.Error = ""
				if err := m.saveItem(ctx, item); err != nil {
					return err
				}
				return m.cleanupAfterVerify(ctx, ufs, job, item)
			}
			if statErr != nil && !errs.IsCode(statErr, errs.CodeNotFound) {
				return statErr
			}
		}
	}

	item.Status = StatusUploading
	item.Error = ""
	if err := m.saveItem(ctx, item); err != nil {
		return err
	}
	if err := client.ensureDirectory(ctx, job, key, item.TargetDir); err != nil {
		return err
	}
	state, err := client.ensureUpload(ctx, job, key, item, ufs)
	if err != nil {
		return err
	}
	if !state.Published {
		state, err = client.uploadRemaining(ctx, job, key, item, ufs)
		if err != nil {
			return err
		}
	}
	if !state.Published {
		return errs.PreconditionFailed("远端文件尚未发布")
	}
	remoteHash := state.ContentSHA256
	if remoteHash == "" {
		remoteHash, err = client.verifyByDownload(ctx, job, key, item)
		if err != nil {
			return err
		}
	}
	item.RemoteSHA256 = remoteHash
	item.RemoteStatus = true
	if !strings.EqualFold(remoteHash, item.SHA256) {
		item.Verified = false
		if err := m.saveItem(ctx, item); err != nil {
			return err
		}
		return errs.PreconditionFailed("远端 SHA-256 校验失败")
	}
	item.Verified = true
	item.Status = StatusVerified
	item.Error = ""
	if err := m.saveItem(ctx, item); err != nil {
		return err
	}
	return m.cleanupAfterVerify(ctx, ufs, job, item)
}

func mustMatchSource(ctx context.Context, ufs vfs.UserFS, item *Item) bool {
	info, err := ufs.Stat(ctx, item.SourcePath)
	return err == nil && info.Size == item.Size && sameModTime(info.ModTime, item.ModTime)
}
func (m *Module) hashSourceStable(ctx context.Context, ufs vfs.UserFS, sourcePath string) (string, int64, vfs.FileInfo, error) {
	before, err := ufs.Stat(ctx, sourcePath)
	if err != nil {
		return "", 0, vfs.FileInfo{}, err
	}
	reader, err := ufs.Open(ctx, sourcePath)
	if err != nil {
		return "", 0, before, err
	}
	opened := reader.Info()
	hash := sha256.New()
	size, err := vfs.CopyStream(ctx, hash, reader, nil)
	_ = reader.Close()
	if err != nil {
		return "", size, before, err
	}
	after, err := ufs.Stat(ctx, sourcePath)
	if err != nil {
		return "", size, before, err
	}
	if before.IsDir || size != before.Size || size != opened.Size || !sameFileVersion(before, opened) || !sameFileVersion(before, after) {
		return "", size, before, errs.Conflict("源文件在计算 SHA-256 时发生变化")
	}
	return hex.EncodeToString(hash.Sum(nil)), size, before, nil
}
func (m *Module) saveItem(ctx context.Context, item *Item) error {
	return m.app.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		query := tx.Model(item)
		if token, ok := ctx.Value(executionKey{}).(string); ok {
			var active Run
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id", "execution_id", "status").First(&active, item.RunID).Error; err != nil {
				return err
			}
			if active.ExecutionID != token || active.Status != StatusRunning {
				return context.Canceled
			}
			query = query.Where("run_id = ? AND id = ?", item.RunID, item.ID)
		}
		result := query.Select("status", "upload_id", "upload_offset", "upload_sha256", "upload_size", "sha256", "remote_sha256", "remote_status", "verified", "error", "updated_at", "target_path", "target_dir", "size", "mod_time").Updates(item)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return context.Canceled
		}
		return nil
	})
}

func normalizedModTime(value time.Time) time.Time {
	return value.UTC().Truncate(time.Millisecond)
}

func sameModTime(a, b time.Time) bool {
	return normalizedModTime(a).Equal(normalizedModTime(b))
}

func sameFileVersion(a, b vfs.FileInfo) bool {
	return a.Size == b.Size && a.ModTime.Equal(b.ModTime) && a.CTime.Equal(b.CTime)
}
