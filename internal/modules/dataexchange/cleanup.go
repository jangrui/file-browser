package dataexchange

import (
	"context"
	"fmt"
	"strings"
	"time"

	"filebrowser/internal/core/errs"
	"filebrowser/internal/vfs"
)

func (m *Module) cleanupAfterVerify(ctx context.Context, ufs vfs.UserFS, job *Job, item *Item) error {
	if !job.CleanupEnabled || !item.Verified || item.Status != StatusVerified {
		return nil
	}
	if !item.RemoteStatus || item.SHA256 == "" || !strings.EqualFold(item.RemoteSHA256, item.SHA256) {
		return errs.PreconditionFailed("归档回执不完整，已保留源文件")
	}
	// 归集可能持续数小时；回收前按当前用户状态与成员关系重新构造权限。
	owner, err := m.sourceUser(ctx, job.SourceUserID)
	if err != nil {
		return err
	}
	ufs, err = sourceFSFromApp(m.app, ctx, owner)
	if err != nil {
		return err
	}
	info, err := ufs.Stat(ctx, item.SourcePath)
	if err != nil {
		return fmt.Errorf("清理前源文件不可访问: %w", err)
	}
	if info.Size != item.Size || !sameModTime(info.ModTime, item.ModTime) {
		return errs.Conflict("清理前源文件指纹变化")
	}
	if job.RetentionDays > 0 && m.now().Sub(info.ModTime) < time.Duration(job.RetentionDays)*24*time.Hour {
		item.Status = StatusSkipped
		item.Error = "未满足保留期"
		return m.saveItem(ctx, item)
	}
	key := ""
	if job.HasKey {
		value, ok, err := m.app.Settings.Secret(job.KeyRef)
		if err != nil || !ok {
			return errs.PreconditionFailed("归档访问凭据不可用，已保留源文件")
		}
		key = value
	}
	// TUS 回执是上传时的校验结果，回收前须验证远端当前内容。
	remoteHash, err := (&tusClient{module: m}).verifyByDownload(ctx, job, key, item)
	if err != nil || !strings.EqualFold(remoteHash, item.SHA256) {
		return errs.PreconditionFailed("归档副本当前无法通过校验，已保留源文件")
	}
	sourceSum, _, _, err := m.hashSourceStable(ctx, ufs, item.SourcePath)
	if err != nil {
		return err
	}
	if !strings.EqualFold(sourceSum, item.SHA256) {
		return errs.PreconditionFailed("清理前源 SHA256 变化")
	}
	if !mustMatchSource(ctx, ufs, item) {
		return errs.Conflict("回收前源文件再次发生变化")
	}
	if err := ufs.Check(ctx, item.SourcePath, vfs.PermDelete, true); err != nil {
		return err
	}
	if m.app.Features()["trash"] != true {
		return errs.NotSupported("未启用可恢复回收站，已保留源文件")
	}
	if err := ufs.Remove(ctx, item.SourcePath); err != nil {
		return err
	}
	item.Status = StatusDeleted
	return m.saveItem(ctx, item)
}
