package tus

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
	"filebrowser/internal/vfs"
)

func (m *Module) create(w http.ResponseWriter, r *http.Request) {
	if err := m.checkVersion(w, r); err != nil {
		httpx.Error(w, r, err)
		return
	}
	idn, err := m.identity(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	ufs, err := m.app.UserFS(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	md, err := parseMetadata(r.Header.Get("Upload-Metadata"))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	target, err := m.targetPath(r.Context(), ufs, md)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	noReplace := false
	if raw, ok := md["no_replace"]; ok {
		if raw != "true" && raw != "false" {
			httpx.Error(w, r, errs.BadRequest("metadata.no_replace 只能为 true 或 false"))
			return
		}
		noReplace = raw == "true"
	}
	if err := ufs.Check(r.Context(), target, vfs.PermUpload, true); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if _, err := ufs.Stat(r.Context(), target); err == nil {
		if noReplace {
			httpx.Error(w, r, errs.AlreadyExists("无覆盖上传的目标已存在"))
			return
		}
		if err := ufs.Check(r.Context(), target, vfs.PermOverwrite, true); err != nil {
			httpx.Error(w, r, err)
			return
		}
	} else if !errs.IsCode(err, errs.CodeNotFound) {
		httpx.Error(w, r, err)
		return
	}
	if v := strings.TrimSpace(r.Header.Get("Upload-Offset")); v != "" && v != "0" {
		httpx.Error(w, r, errs.BadRequest("创建上传时 Upload-Offset 必须为 0"))
		return
	}
	length, deferred, err := parseLength(r.Header.Get("Upload-Length"), r.Header.Get("Upload-Defer-Length"))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if max := m.maxSize(); max > 0 && length > max {
		httpx.Error(w, r, errs.TooLarge("文件超过单文件大小上限"))
		return
	}
	if err := m.checkCapacity(r.Context(), length); err != nil {
		httpx.Error(w, r, err)
		return
	}
	expiresAt, err := m.expiry(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	hasBody := r.Body != nil && r.ContentLength != 0
	contentType := strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0])
	if hasBody && contentType != "application/offset+octet-stream" {
		httpx.Error(w, r, errs.BadRequest("creation-with-upload 需要 application/offset+octet-stream"))
		return
	}
	checksumRaw := strings.TrimSpace(r.Header.Get("Upload-Checksum"))
	checksumAlg, checksum := "", ""
	if checksumRaw != "" && !hasBody {
		checksumAlg, checksum, err = parseChecksum(checksumRaw)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
	}
	id, err := randomID(24)
	if err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	tempName, err := randomID(24)
	if err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	f, err := m.temp.create(tempName)
	if err != nil {
		httpx.Error(w, r, errs.Internal(fmt.Errorf("创建上传临时文件失败: %w", err)))
		return
	}
	if err := f.Close(); err != nil {
		_ = m.temp.remove(tempName)
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	up := &Upload{
		ID: id, UserID: idn.User.ID, Username: idn.User.Username,
		VirtualPath: target, Filename: path.Base(target), TempName: tempName,
		Length: length, Offset: 0, Metadata: r.Header.Get("Upload-Metadata"),
		NoReplace:   noReplace,
		ChecksumAlg: checksumAlg, Checksum: checksum, ExpiresAt: expiresAt,
		PublicationStatus: publicationUploading,
	}
	if err := m.app.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(up).Error; err != nil {
			return err
		}
		if length > 0 {
			return tx.Create(&capacityReservation{UploadID: up.ID, Bytes: length}).Error
		}
		return nil
	}); err != nil {
		_ = m.temp.remove(tempName)
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	w.Header().Set("Location", m.location(r, id))
	if noReplace {
		w.Header().Set("Upload-No-Replace", "true")
	}
	w.Header().Set("Upload-Expires", expiresAt.Format(time.RFC3339))
	if deferred || length < 0 {
		w.Header().Set("Upload-Defer-Length", "1")
	} else {
		w.Header().Set("Upload-Length", strconv.FormatInt(length, 10))
	}

	if hasBody || length == 0 {
		body := r.Body
		if body == nil {
			body = http.NoBody
		}
		offset, complete, err := m.appendUpload(r, id, body, 0, nil, checksumRaw)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		w.Header().Set("Upload-Offset", strconv.FormatInt(offset, 10))
		if complete {
			w.Header().Set("Upload-Complete", "true")
		}
	} else {
		w.Header().Set("Upload-Offset", "0")
	}
	w.WriteHeader(http.StatusCreated)
}

func (m *Module) head(w http.ResponseWriter, r *http.Request) {
	if err := m.checkVersion(w, r); err != nil {
		httpx.Error(w, r, err)
		return
	}
	up, err := m.authorizedUpload(r, chi.URLParam(r, "id"))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	m.writeState(w, up)
}

func (m *Module) status(w http.ResponseWriter, r *http.Request) {
	m.setTusHeaders(w)
	up, err := m.authorizedUpload(r, chi.URLParam(r, "id"))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.OK(w, up)
}

func (m *Module) publicationRetry(w http.ResponseWriter, r *http.Request) {
	if err := m.checkVersion(w, r); err != nil {
		httpx.Error(w, r, err)
		return
	}
	id := chi.URLParam(r, "id")
	err := m.withUploadLease(r.Context(), id, func(ctx context.Context) error {
		req := r.WithContext(ctx)
		up, err := m.authorizedUpload(req, id)
		if err != nil {
			return err
		}
		switch up.PublicationStatus {
		case publicationPublished:
			return nil
		case publicationPending, publicationFailed, publicationUploading:
		default:
			return errs.Conflict("上传发布状态无效")
		}
		if up.Length >= 0 && up.Offset != up.Length {
			return errs.Conflict("上传尚未达到文件长度")
		}
		if err := m.checkCapacity(ctx, up.Offset); err != nil {
			return err
		}
		return m.markPending(ctx, up)
	})
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (m *Module) writeState(w http.ResponseWriter, up *Upload) {
	w.Header().Set("Upload-Offset", strconv.FormatInt(up.Offset, 10))
	if up.Length >= 0 {
		w.Header().Set("Upload-Length", strconv.FormatInt(up.Length, 10))
	} else {
		w.Header().Set("Upload-Defer-Length", "1")
	}
	w.Header().Set("Upload-Expires", up.ExpiresAt.Format(time.RFC3339))
	if up.Metadata != "" {
		w.Header().Set("Upload-Metadata", up.Metadata)
	}
	w.Header().Set("Upload-Complete", strconv.FormatBool(up.Published))
	w.WriteHeader(http.StatusOK)
}

func (m *Module) patch(w http.ResponseWriter, r *http.Request) {
	if err := m.checkVersion(w, r); err != nil {
		httpx.Error(w, r, err)
		return
	}
	contentType := strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0])
	if contentType == "" || contentType != "application/offset+octet-stream" {
		httpx.Error(w, r, errs.BadRequest("PATCH 需要 application/offset+octet-stream"))
		return
	}
	offset, err := strconv.ParseInt(strings.TrimSpace(r.Header.Get("Upload-Offset")), 10, 64)
	if err != nil || offset < 0 {
		httpx.Error(w, r, errs.BadRequest("Upload-Offset 无效"))
		return
	}
	var finalLength *int64
	if raw := strings.TrimSpace(r.Header.Get("Upload-Length")); raw != "" {
		n, _, err := parseLength(raw, "")
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		finalLength = &n
	} else if r.Header.Get("Upload-Defer-Length") == "1" {
		// Upload-Defer-Length is a response extension; a PATCH without a length
		// simply leaves the upload deferred.
	} else if r.Header.Get("Upload-Defer-Length") != "" {
		httpx.Error(w, r, errs.BadRequest("Upload-Defer-Length 只能为 1"))
		return
	}
	newOffset, complete, err := m.appendUpload(r, chi.URLParam(r, "id"), r.Body, offset, finalLength, r.Header.Get("Upload-Checksum"))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	w.Header().Set("Upload-Offset", strconv.FormatInt(newOffset, 10))
	if complete {
		w.Header().Set("Upload-Complete", "true")
	}
	w.WriteHeader(http.StatusNoContent)
}

func (m *Module) terminate(w http.ResponseWriter, r *http.Request) {
	if err := m.checkVersion(w, r); err != nil {
		httpx.Error(w, r, err)
		return
	}
	id := chi.URLParam(r, "id")
	err := m.withUploadLease(r.Context(), id, func(ctx context.Context) error {
		req := r.WithContext(ctx)
		up, err := m.authorizedUpload(req, id)
		if err != nil {
			return err
		}
		if up.Published {
			return errs.Conflict("已完成的上传不能终止")
		}
		if err := m.app.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Where("upload_id = ?", id).Delete(&capacityReservation{}).Error; err != nil {
				return err
			}
			return tx.Where(clause.Eq{Column: clause.Column{Name: "id"}, Value: id}).Delete(&Upload{}).Error
		}); err != nil {
			return errs.Internal(err)
		}
		if err := m.temp.remove(up.TempName); err != nil {
			return errs.Internal(err)
		}
		return nil
	})
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// appendUpload acquires the upload lease, validates the current offset, and
// only then writes bytes. It deliberately owns the read/write/publish sequence.
func (m *Module) appendUpload(r *http.Request, id string, body io.Reader, offset int64, finalLength *int64, checksumRaw string) (int64, bool, error) {
	var newOffset int64
	var complete bool
	err := m.withUploadLease(r.Context(), id, func(ctx context.Context) error {
		req := r.WithContext(ctx)
		up, err := m.authorizedUpload(req, id)
		if err != nil {
			return err
		}
		if up.Published {
			return errs.Conflict("上传已完成")
		}
		if offset != up.Offset {
			return errs.Conflict("上传偏移不匹配，当前偏移为 %d", up.Offset)
		}
		if finalLength != nil {
			n := *finalLength
			if up.Length >= 0 && up.Length != n {
				return errs.Conflict("已确定的文件长度不能修改")
			}
			if n < up.Offset {
				return errs.Conflict("文件长度小于当前偏移")
			}
			if max := m.maxSize(); max > 0 && n > max {
				return errs.TooLarge("文件超过单文件大小上限")
			}
			up.Length = n
		}
		if up.Length >= 0 && up.Offset > up.Length {
			return errs.Conflict("上传偏移超出文件长度")
		}
		if up.Length >= 0 && up.Offset == up.Length && body == nil {
			if err := m.publishOrQueue(ctx, up); err != nil {
				return err
			}
			newOffset = up.Offset
			complete = up.Published
			return nil
		}
		if body == nil {
			newOffset = up.Offset
			return nil
		}
		n, done, err := m.writeAndCommit(ctx, req, up, body, checksumRaw)
		if err != nil {
			return err
		}
		newOffset, complete = n, done
		return nil
	})
	return newOffset, complete, err
}

func (m *Module) writeAndCommit(ctx context.Context, r *http.Request, up *Upload, body io.Reader, checksumRaw string) (int64, bool, error) {
	f, err := m.temp.openWrite(up.TempName)
	if err != nil {
		return 0, false, errs.Internal(fmt.Errorf("打开上传临时文件失败: %w", err))
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return 0, false, errs.Internal(err)
	}
	if fi.Size() < up.Offset {
		return 0, false, errs.Conflict("临时分片长度小于记录偏移")
	}
	if fi.Size() > up.Offset {
		if err := f.Truncate(up.Offset); err != nil {
			return 0, false, errs.Internal(err)
		}
	}
	if _, err := f.Seek(up.Offset, io.SeekStart); err != nil {
		return 0, false, errs.Internal(err)
	}
	expected := int64(-1)
	if up.Length >= 0 {
		expected = up.Length - up.Offset
		if expected < 0 {
			return 0, false, errs.Conflict("上传偏移超出文件长度")
		}
	}
	if r.ContentLength >= 0 && expected >= 0 && r.ContentLength > expected {
		return 0, false, errs.TooLarge("分片数据超过声明的文件长度")
	}
	max := m.maxSize()
	if r.ContentLength >= 0 && max > 0 && up.Offset+r.ContentLength > max {
		return 0, false, errs.TooLarge("文件超过单文件大小上限")
	}
	limit := int64(-1)
	if expected >= 0 {
		limit = expected + 1
	}
	if max > 0 {
		remaining := max - up.Offset
		if remaining < 0 {
			return 0, false, errs.TooLarge("文件超过单文件大小上限")
		}
		if remaining != int64(^uint64(0)>>1) {
			remaining++
			if limit < 0 || remaining < limit {
				limit = remaining
			}
		}
	}
	var src io.Reader = contextReader{ctx: ctx, r: body}
	if limit >= 0 {
		src = io.LimitReader(src, limit)
	}
	n, copyErr := io.Copy(f, src)
	if copyErr != nil {
		m.rollbackTemp(ctx, f, up.Offset)
		return 0, false, errs.As(copyErr)
	}
	if expected >= 0 && n > expected {
		m.rollbackTemp(ctx, f, up.Offset)
		return 0, false, errs.TooLarge("分片数据超过声明的文件长度")
	}
	if max > 0 && up.Offset+n > max {
		m.rollbackTemp(ctx, f, up.Offset)
		return 0, false, errs.TooLarge("文件超过单文件大小上限")
	}
	newOffset := up.Offset + n
	alg, digest, final, err := m.verifyChunk(ctx, up, up.Offset, n, checksumRaw)
	if err != nil {
		m.rollbackTemp(ctx, f, up.Offset)
		return 0, false, err
	}
	if err := f.Truncate(newOffset); err != nil {
		m.rollbackTemp(ctx, f, up.Offset)
		return 0, false, errs.Internal(err)
	}
	if err := f.Sync(); err != nil {
		m.rollbackTemp(ctx, f, up.Offset)
		return 0, false, errs.Internal(err)
	}
	if err := ctx.Err(); err != nil {
		// Lease loss can already have handed the temporary file to another
		// replica. Never truncate after cancellation; the next holder truncates
		// back to the durable offset before writing.
		return 0, false, errs.As(err)
	}
	fields := map[string]any{"offset": newOffset, "updated_at": time.Now().UTC()}
	if up.Length >= 0 {
		fields["length"] = up.Length
	}
	if final {
		fields["publication_status"] = publicationUploading
		fields["publication_error"] = ""
	}
	if final && up.Checksum == "" {
		fields["checksum_alg"] = alg
		fields["checksum"] = digest
	}
	tx := m.app.DB.WithContext(ctx).Begin()
	if tx.Error != nil {
		return 0, false, errs.Internal(tx.Error)
	}
	res := tx.Model(&Upload{}).
		Where(clause.Eq{Column: clause.Column{Name: "id"}, Value: up.ID}).
		Where(clause.Eq{Column: clause.Column{Name: "offset"}, Value: up.Offset}).
		Where(clause.Eq{Column: clause.Column{Name: "published"}, Value: false}).
		Updates(fields)
	if res.Error != nil {
		tx.Rollback()
		m.rollbackTemp(ctx, f, up.Offset)
		return 0, false, errs.Internal(res.Error)
	}
	if res.RowsAffected != 1 {
		tx.Rollback()
		m.rollbackTemp(ctx, f, up.Offset)
		return 0, false, errs.Conflict("上传状态已变化，请重新查询偏移")
	}
	if err := tx.Commit().Error; err != nil {
		return 0, false, errs.Internal(err)
	}
	up.Offset = newOffset
	if final && up.Checksum == "" {
		up.ChecksumAlg, up.Checksum = alg, digest
	}
	if final {
		up.PublicationStatus = publicationUploading
		up.PublicationError = ""
	}
	if up.Length >= 0 && newOffset == up.Length {
		if err := m.publishOrQueue(ctx, up); err != nil {
			return newOffset, false, err
		}
		return newOffset, up.Published, nil
	}
	return newOffset, false, nil
}

func (m *Module) rollbackTemp(ctx context.Context, f *os.File, offset int64) {
	if ctx.Err() != nil {
		return
	}
	_ = f.Truncate(offset)
}

func (m *Module) publishOrQueue(ctx context.Context, up *Upload) error {
	if up.Published || up.PublicationStatus == publicationPublished {
		return nil
	}
	if up.Length >= 0 && up.Offset != up.Length {
		return errs.Conflict("上传尚未达到文件长度")
	}
	if threshold := m.asyncPublishThreshold(); threshold > 0 && up.Offset >= threshold {
		return m.markPending(ctx, up)
	}
	if err := m.markPublishing(ctx, up); err != nil {
		return err
	}
	if err := m.publish(ctx, up); err != nil {
		_ = m.recordPublicationFailure(context.WithoutCancel(ctx), up, err)
		return nil
	}
	return nil
}

func (m *Module) publish(ctx context.Context, up *Upload) error {
	if up.Published {
		return nil
	}
	if up.Length >= 0 && up.Offset != up.Length {
		return errs.Conflict("上传尚未达到文件长度")
	}
	user, _, err := m.ownerForPublish(ctx, up)
	if err != nil {
		return err
	}
	ufs, err := m.app.UserFSFor(ctx, user, vfs.ReqMeta{
		Protocol:  vfs.ProtoTUS,
		UserAgent: "filebrowser-tus-publisher",
	})
	if err != nil {
		return err
	}
	if up.PublicationReceipt != "" {
		recovered, err := vfs.VerifyPublication(ctx, ufs, up.VirtualPath, up.PublicationReceipt, up.PublicationSHA256, up.Offset)
		if err != nil {
			return err
		}
		if recovered {
			return m.commitPublication(ctx, up, up.PublicationSHA256)
		}
	}
	if err := m.verifyFinalChecksum(ctx, up); err != nil {
		return err
	}
	src, err := m.temp.openRead(up.TempName)
	if err != nil {
		return errs.Internal(fmt.Errorf("打开上传临时文件失败: %w", err))
	}
	defer src.Close()
	hash := sha256.New()
	teeSrc := io.TeeReader(src, hash)
	fi, err := src.Stat()
	if err != nil {
		return errs.Internal(err)
	}
	if fi.Size() != up.Offset {
		return errs.Conflict("临时分片长度与上传偏移不一致")
	}
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return errs.Internal(err)
	}
	token := uuid.NewString()
	var digest string
	saveReceipt := func(ctx context.Context, receipt string) error {
		return m.savePublicationReceipt(ctx, up, receipt, digest)
	}
	ctx = vfs.WithPublicationReceipt(ctx, token, saveReceipt)
	w, err := ufs.Create(ctx, up.VirtualPath, vfs.CreateOptions{Overwrite: !up.NoReplace, Size: up.Offset})
	if err != nil {
		return err
	}
	written, err := vfs.CopyStream(ctx, w, teeSrc, nil)
	if err == nil && written != up.Offset {
		err = fmt.Errorf("发布字节数不完整: %d/%d", written, up.Offset)
	}
	if err != nil {
		_ = w.Abort()
		return errs.Internal(err)
	}
	digest = hex.EncodeToString(hash.Sum(nil))
	if err := saveReceipt(ctx, token); err != nil {
		_ = w.Abort()
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return m.commitPublication(ctx, up, digest)
}

func (m *Module) savePublicationReceipt(ctx context.Context, up *Upload, receipt, digest string) error {
	res := m.app.DB.WithContext(ctx).Model(&Upload{}).
		Where("id = ? AND published = ? AND publication_status = ?", up.ID, false, publicationPublishing).
		Updates(map[string]any{"publication_receipt": receipt, "publication_sha256": digest})
	if res.Error != nil {
		return errs.Internal(res.Error)
	}
	if res.RowsAffected != 1 {
		return errs.Conflict("上传状态已变化，请刷新后重试")
	}
	return nil
}

type publicationCommitError struct{ error }

func (m *Module) commitPublication(ctx context.Context, up *Upload, digest string) error {
	err := m.app.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&Upload{}).
			Where(clause.Eq{Column: clause.Column{Name: "id"}, Value: up.ID}).
			Where(clause.Eq{Column: clause.Column{Name: "offset"}, Value: up.Offset}).
			Where(clause.Eq{Column: clause.Column{Name: "published"}, Value: false}).
			Updates(map[string]any{
				"published":           true,
				"publication_status":  publicationPublished,
				"publication_error":   "",
				"content_sha256":      digest,
				"publication_receipt": "",
				"publication_sha256":  "",
				"updated_at":          time.Now().UTC(),
			})
		if res.Error != nil {
			return errs.Internal(res.Error)
		}
		if res.RowsAffected != 1 {
			return errs.Conflict("上传状态已变化，请刷新后重试")
		}
		return tx.Where("upload_id = ?", up.ID).Delete(&capacityReservation{}).Error
	})
	if err != nil {
		return publicationCommitError{err}
	}
	up.ContentSHA256 = digest
	up.Published = true
	up.PublicationStatus = publicationPublished
	up.PublicationError = ""
	if err := m.temp.remove(up.TempName); err != nil {
		return errs.Internal(err)
	}
	return nil
}
