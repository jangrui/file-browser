// Package tus implements TUS 1.0 resumable uploads. Chunks are persisted in a
// shared temporary directory and published only through vfs.UserFS.
package tus

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

const (
	tusVersion                   = "1.0.0"
	tusResumable                 = "Tus-Resumable"
	defaultExpiry                = 24 * time.Hour
	defaultLockTTL               = 5 * time.Minute
	defaultChunkSize             = 16 << 20
	defaultAsyncPublishThreshold = int64(256 << 20)
	maxMetadataSize              = 64 << 10
	checksumAlgs                 = "sha1,sha256,crc32"
	cleanupScanInterval          = 2 * time.Second
)

const (
	publicationUploading  = "uploading"
	publicationPending    = "pending"
	publicationPublishing = "publishing"
	publicationPublished  = "published"
	publicationFailed     = "failed"
)

// Module is the TUS HTTP module.
type Module struct {
	app  *core.App
	temp *tempStore
}

// New returns the module instance.
func New() core.Module { return &Module{} }

// Name implements core.Module.
func (*Module) Name() string { return "tus" }

// Init migrates upload state, registers the complete advertised TUS surface,
// and starts expiration cleanup.
func (m *Module) Init(app *core.App) error {
	if app == nil || app.DB == nil || app.API == nil || app.VFS == nil ||
		app.Cfg == nil || app.Locker == nil {
		return errors.New("TUS 初始化参数无效")
	}
	if err := app.Migrate(&Upload{}, &capacityReservation{}); err != nil {
		return err
	}
	dir := app.Cfg.Upload.TempDir
	if dir == "" {
		dir = path.Join(app.Cfg.DataDir, "uploads")
	}
	if !path.IsAbs(dir) {
		wd, err := os.Getwd()
		if err != nil {
			return err
		}
		dir = path.Join(wd, dir)
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("创建 TUS 共享临时目录失败: %w", err)
	}
	temp, err := openTempStore(dir)
	if err != nil {
		return fmt.Errorf("打开 TUS 共享临时目录失败: %w", err)
	}
	m.app, m.temp = app, temp

	app.API.Post("/tus", m.create)
	app.API.Post("/tus/", m.create)
	app.API.Options("/tus", m.options)
	app.API.Options("/tus/", m.options)
	app.API.Route("/tus", func(r chi.Router) {
		r.Post("/", m.create)
		r.Options("/", m.options)
		r.Head("/{id}", m.head)
		r.Patch("/{id}", m.patch)
		r.Delete("/{id}", m.terminate)
		r.Get("/{id}", m.status)
		r.Post("/{id}/publish", m.publicationRetry)
		r.Options("/{id}", m.options)
	})
	app.SetFeature("tus", true)
	app.Provide("tus", m)
	app.OnStart(func(context.Context) error {
		app.Go("tus-expiration", m.cleanupLoop)
		app.Go("tus-publication", m.publishLoop)
		return nil
	})
	app.OnStop(func(context.Context) error {
		if m.temp != nil {
			return m.temp.close()
		}
		return nil
	})
	return nil
}

func (m *Module) cleanupLoop(ctx context.Context) {
	interval := m.app.Settings.Duration("tus.cleanup_interval", time.Hour)
	if interval <= 0 {
		interval = time.Hour
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	scan := time.NewTicker(cleanupScanInterval)
	defer scan.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = m.Rescan(ctx)
		case <-scan.C:
			_, _, _ = m.extendExpiring(ctx, time.Now().UTC())
		}
	}
}

func (m *Module) publishLoop(ctx context.Context) {
	ticker := time.NewTicker(cleanupScanInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = m.publishReady(ctx)
		}
	}
}

// Rescan removes expired upload state. It is useful to event actions and
// background maintenance; it never reports success when cleanup fails.
func (m *Module) Rescan(ctx context.Context) error {
	_, _, err := m.cleanExpired(ctx, time.Now().UTC())
	return err
}

func (m *Module) cleanExpired(ctx context.Context, now time.Time) (int64, []Upload, error) {
	var stale []Upload
	if err := m.app.DB.WithContext(ctx).
		Where(clause.Lte{Column: clause.Column{Name: "expires_at"}, Value: now}).
		Where(clause.Eq{Column: clause.Column{Name: "published"}, Value: false}).
		Where("publication_status NOT IN ?", []string{
			publicationPending, publicationPublishing, publicationPublished,
		}).
		Find(&stale).Error; err != nil {
		return 0, nil, err
	}
	var firstErr error
	var removed int64
	for i := range stale {
		up := stale[i]
		err := m.withUploadLease(ctx, up.ID, func(lockCtx context.Context) error {
			var current Upload
			err := m.app.DB.WithContext(lockCtx).
				Where(clause.Eq{Column: clause.Column{Name: "id"}, Value: up.ID}).
				Where(clause.Lte{Column: clause.Column{Name: "expires_at"}, Value: now}).
				Where(clause.Eq{Column: clause.Column{Name: "published"}, Value: false}).
				First(&current).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			if err := m.temp.remove(current.TempName); err != nil {
				return err
			}
			var affected int64
			err = m.app.DB.WithContext(lockCtx).Transaction(func(tx *gorm.DB) error {
				if err := tx.Where("upload_id = ?", current.ID).Delete(&capacityReservation{}).Error; err != nil {
					return err
				}
				res := tx.Where(clause.Eq{Column: clause.Column{Name: "id"}, Value: current.ID}).
					Where(clause.Lte{Column: clause.Column{Name: "expires_at"}, Value: now}).
					Delete(&Upload{})
				affected = res.RowsAffected
				return res.Error
			})
			if err != nil {
				return err
			}
			if affected == 1 {
				removed++
			}
			return nil
		})
		if errs.IsCode(err, errs.CodeConflict) {
			// An active request owns this upload. Leave it for the next sweep.
			continue
		}
		if err != nil {
			firstErr = errors.Join(firstErr, err)
		}
	}
	return removed, stale, firstErr
}

func (m *Module) extendExpiring(ctx context.Context, now time.Time) (int64, []Upload, error) {
	var expiring []Upload
	if err := m.app.DB.WithContext(ctx).
		Where(clause.Lte{Column: clause.Column{Name: "expires_at"}, Value: now.Add(defaultExpiry / 4)}).
		Where("publication_status IN ?", []string{publicationPending, publicationPublishing}).
		Find(&expiring).Error; err != nil {
		return 0, nil, err
	}
	var firstErr error
	var extended int64
	for i := range expiring {
		up := expiring[i]
		err := m.withUploadLease(ctx, up.ID, func(lockCtx context.Context) error {
			var current Upload
			err := m.app.DB.WithContext(lockCtx).
				Where(clause.Eq{Column: clause.Column{Name: "id"}, Value: up.ID}).
				Where("publication_status IN ?", []string{publicationPending, publicationPublishing}).
				First(&current).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			expiresAt := time.Now().UTC().Add(defaultExpiry)
			res := m.app.DB.WithContext(lockCtx).Model(&Upload{}).
				Where(clause.Eq{Column: clause.Column{Name: "id"}, Value: current.ID}).
				Where("publication_status IN ?", []string{publicationPending, publicationPublishing}).
				Updates(map[string]any{"expires_at": expiresAt, "updated_at": time.Now().UTC()})
			if res.Error != nil {
				return errs.Internal(res.Error)
			}
			if res.RowsAffected == 1 {
				extended++
				current.ExpiresAt = expiresAt
			}
			return nil
		})
		if errs.IsCode(err, errs.CodeConflict) {
			continue
		}
		if err != nil {
			firstErr = errors.Join(firstErr, err)
		}
	}
	return extended, expiring, firstErr
}

func (m *Module) asyncPublishThreshold() int64 {
	threshold := m.app.Settings.Int64("tus.async_publish_threshold", defaultAsyncPublishThreshold)
	if threshold < 0 {
		return 0
	}
	return threshold
}

func (m *Module) reservedBytes(ctx context.Context) int64 {
	var reserved int64
	if err := m.app.DB.WithContext(ctx).Model(&capacityReservation{}).
		Select("COALESCE(SUM(bytes), 0)").Scan(&reserved).Error; err != nil {
		m.app.Log.Warn("读取 TUS 容量预留失败，按未知容量安全拒绝", "err", err)
		return int64(^uint64(0) >> 2)
	}
	return reserved
}

func (m *Module) checkCapacity(ctx context.Context, declaredLength int64) error {
	if declaredLength <= 0 {
		return nil
	}
	reserve := m.app.Settings.Int64("tus.capacity_reserve_bytes", 512<<20)
	if reserve < 0 {
		return errs.TooLarge("上传容量保留配置无效")
	}
	if declaredLength > int64(^uint64(0)>>1)/2 {
		return errs.TooLarge("声明的文件长度超出容量检查范围")
	}
	required := declaredLength*2 + m.reservedBytes(ctx)
	if required > int64(^uint64(0)>>1)-reserve {
		return errs.TooLarge("上传所需空间超出可用容量")
	}
	required += reserve
	maxCapacity := m.app.Settings.Int64("tus.max_capacity_bytes", 0)
	if maxCapacity > 0 && required > maxCapacity {
		return errs.TooLarge("上传所需空间超过配置容量上限，请减小文件或调整 tus.max_capacity_bytes")
	}
	available, err := m.temp.availableSpace()
	if err == nil {
		if required > available {
			return errs.TooLarge("上传所需临时与发布空间不足，请清理空间或调整容量保留")
		}
		return nil
	}
	if !errors.Is(err, errCapacityStatUnsupported) {
		return errs.Internal(fmt.Errorf("检测上传临时目录容量失败: %w", err))
	}
	if maxCapacity == 0 {
		return errs.New(http.StatusServiceUnavailable, "capacity_unknown", "无法检测上传临时目录可用空间，请配置 tus.max_capacity_bytes 后再上传")
	}
	return nil
}

func (m *Module) ownerForPublish(ctx context.Context, up *Upload) (*store.User, []store.Membership, error) {
	var user store.User
	if err := m.app.DB.WithContext(ctx).
		Where(clause.Eq{Column: clause.Column{Name: "id"}, Value: up.UserID}).
		First(&user).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, errs.Forbidden("上传所有者不存在")
		}
		return nil, nil, errs.Internal(err)
	}
	if !user.Active() {
		return nil, nil, errs.Forbidden("账号已被禁用，不能发布上传")
	}
	memberships, err := m.app.Store.UserMemberships(ctx, user.ID)
	if err != nil {
		return nil, nil, errs.Internal(err)
	}
	return &user, memberships, nil
}

func publicationError(err error) string {
	switch {
	case err == nil:
		return ""
	case errs.IsCode(err, errs.CodeQuotaExceeded):
		return "目标空间配额不足"
	case errs.IsCode(err, errs.CodeForbidden), errs.IsCode(err, errs.CodePermissionDenied), errs.IsCode(err, errs.CodeReadOnly):
		return "当前账号或目标权限不允许发布"
	case errs.IsCode(err, errs.CodeNotFound):
		return "目标位置不存在或上传临时文件缺失"
	case errs.IsCode(err, errs.CodeConflict):
		return "目标冲突或上传状态已变化"
	case errs.IsCode(err, errs.CodeTooLarge):
		return "文件超过大小或容量限制"
	case errs.IsCode(err, errs.CodePreconditionFailed):
		return "文件校验失败，请重新上传"
	default:
		return "后台发布失败，请稍后重试"
	}
}

func (m *Module) markPending(ctx context.Context, up *Upload) error {
	res := m.app.DB.WithContext(ctx).Model(&Upload{}).
		Where(clause.Eq{Column: clause.Column{Name: "id"}, Value: up.ID}).
		Where(clause.Eq{Column: clause.Column{Name: "publication_status"}, Value: up.PublicationStatus}).
		Where(clause.Eq{Column: clause.Column{Name: "published"}, Value: false}).
		Updates(map[string]any{
			"publication_status": publicationPending,
			"publication_error":  "",
			"updated_at":         time.Now().UTC(),
		})
	if res.Error != nil {
		return errs.Internal(res.Error)
	}
	if res.RowsAffected != 1 {
		return errs.Conflict("上传状态已变化，请刷新后重试")
	}
	up.PublicationStatus = publicationPending
	up.PublicationError = ""
	return nil
}

func (m *Module) markPublishing(ctx context.Context, up *Upload) error {
	res := m.app.DB.WithContext(ctx).Model(&Upload{}).
		Where(clause.Eq{Column: clause.Column{Name: "id"}, Value: up.ID}).
		Where(clause.Eq{Column: clause.Column{Name: "publication_status"}, Value: up.PublicationStatus}).
		Where(clause.Eq{Column: clause.Column{Name: "published"}, Value: false}).
		Updates(map[string]any{
			"publication_status": publicationPublishing,
			"publication_error":  "",
			"updated_at":         time.Now().UTC(),
		})
	if res.Error != nil {
		return errs.Internal(res.Error)
	}
	if res.RowsAffected != 1 {
		return errs.Conflict("上传状态已变化，请刷新后重试")
	}
	up.PublicationStatus = publicationPublishing
	up.PublicationError = ""
	return nil
}

func (m *Module) recordPublicationFailure(ctx context.Context, up *Upload, err error) error {
	var commitErr publicationCommitError
	if errors.As(err, &commitErr) {
		// 文件已发布，保留 publishing 状态供后台用持久化凭证重试数据库提交。
		return err
	}
	ctx = context.WithoutCancel(ctx)
	status := publicationFailed
	message := publicationError(err)
	if errors.Is(err, context.Canceled) {
		status = publicationPending
		message = ""
	}
	res := m.app.DB.WithContext(ctx).Model(&Upload{}).
		Where(clause.Eq{Column: clause.Column{Name: "id"}, Value: up.ID}).
		Where(clause.Eq{Column: clause.Column{Name: "publication_status"}, Value: publicationPublishing}).
		Updates(map[string]any{
			"publication_status": status,
			"publication_error":  message,
			"updated_at":         time.Now().UTC(),
		})
	if res.Error != nil {
		return errors.Join(err, res.Error)
	}
	if res.RowsAffected == 1 {
		up.PublicationStatus = status
		up.PublicationError = message
	}
	return err
}

func (m *Module) publishWithLease(ctx context.Context, id string) error {
	return m.withUploadLease(ctx, id, func(lockCtx context.Context) error {
		var up Upload
		if err := m.app.DB.WithContext(lockCtx).
			Where(clause.Eq{Column: clause.Column{Name: "id"}, Value: id}).
			First(&up).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return errs.Internal(err)
		}
		if up.Published || up.PublicationStatus == publicationPublished {
			return nil
		}
		if up.PublicationStatus != publicationPending && up.PublicationStatus != publicationPublishing {
			return nil
		}
		if up.Length >= 0 && up.Offset != up.Length {
			return m.recordPublicationFailure(lockCtx, &up, errs.Conflict("上传尚未达到文件长度"))
		}
		if err := m.markPublishing(lockCtx, &up); err != nil {
			return err
		}
		if err := m.publish(lockCtx, &up); err != nil {
			return m.recordPublicationFailure(lockCtx, &up, err)
		}
		return nil
	})
}

func (m *Module) publishReady(ctx context.Context) error {
	var ready []Upload
	if err := m.app.DB.WithContext(ctx).
		Where("publication_status IN ?", []string{publicationPending, publicationPublishing}).
		Order("updated_at ASC").Limit(16).Find(&ready).Error; err != nil {
		return err
	}
	var firstErr error
	for i := range ready {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := m.publishWithLease(ctx, ready[i].ID); err != nil && !errs.IsCode(err, errs.CodeConflict) {
			firstErr = errors.Join(firstErr, err)
		}
	}
	return firstErr
}

func (m *Module) identity(r *http.Request) (*auth.Identity, error) {
	id := core.CurrentUser(r)
	if id == nil || id.User == nil {
		return nil, errs.Unauthorized("请先登录")
	}
	if !id.User.Active() {
		return nil, errs.Forbidden("账号已被禁用")
	}
	return id, nil
}

func (m *Module) load(ctx context.Context, id string) (*Upload, error) {
	id = strings.TrimSpace(id)
	if id == "" || len(id) > 64 {
		return nil, errs.NotFound("上传记录不存在")
	}
	var up Upload
	if err := m.app.DB.WithContext(ctx).
		Where(clause.Eq{Column: clause.Column{Name: "id"}, Value: id}).
		First(&up).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errs.NotFound("上传记录不存在或已过期")
		}
		return nil, err
	}
	if up.Published || up.PublicationStatus == publicationPublished {
		up.PublicationStatus = publicationPublished
		return &up, nil
	}
	if !time.Now().UTC().Before(up.ExpiresAt) {
		return nil, errs.NotFound("上传记录已过期")
	}
	if up.PublicationStatus == "" {
		up.PublicationStatus = legacyPublicationStatus(&up)
	}
	return &up, nil
}

func legacyPublicationStatus(up *Upload) string {
	if up.Published {
		return publicationPublished
	}
	return publicationUploading
}

func (m *Module) authorizedUpload(r *http.Request, id string) (*Upload, error) {
	idn, err := m.identity(r)
	if err != nil {
		return nil, err
	}
	up, err := m.load(r.Context(), id)
	if err != nil {
		return nil, err
	}
	if idn.User.ID != up.UserID {
		// 不泄露其他用户的上传是否存在。
		return nil, errs.NotFound("上传记录不存在")
	}
	return up, nil
}

// withAuthorizedLease 先鉴权再取锁：否则他人在上传被占用时得到 409 而不是 404，
// 能探知上传存在，还能抢占锁干扰属主。锁内重新读取，回调拿到的是最新记录。
func (m *Module) withAuthorizedLease(r *http.Request, id string, fn func(context.Context, *Upload) error) error {
	if _, err := m.authorizedUpload(r, id); err != nil {
		return err
	}
	return m.withUploadLease(r.Context(), id, func(ctx context.Context) error {
		up, err := m.authorizedUpload(r.WithContext(ctx), id)
		if err != nil {
			return err
		}
		return fn(ctx, up)
	})
}

// withUploadLease serializes offset reads, temporary writes, and DB updates for
// one upload across replicas. The operation context is canceled when the lease
// is lost, so a stale writer cannot damage bytes owned by the next holder.
func (m *Module) withNamedLease(parent context.Context, name string, fn func(context.Context) error) error {
	ttl := m.app.Settings.Duration("tus.lock_ttl", defaultLockTTL)
	if ttl < time.Second {
		ttl = defaultLockTTL
	}
	lease, ok, err := m.app.Locker.TryLock(parent, name, ttl)
	if err != nil {
		return errs.Internal(err)
	}
	if !ok {
		return errs.Conflict("上传正在由另一请求处理，请稍后重试")
	}
	opCtx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		select {
		case <-lease.Lost():
			cancel()
		case <-done:
		}
	}()
	runErr := fn(opCtx)
	cancel()
	close(done)
	leaseLost := false
	select {
	case <-lease.Lost():
		leaseLost = true
	default:
	}
	unlockErr := lease.Unlock(context.WithoutCancel(parent))
	if leaseLost {
		return errs.Conflict("上传锁已失效，操作结果未知")
	}
	if runErr != nil {
		return runErr
	}
	if unlockErr != nil {
		return errs.Internal(unlockErr)
	}
	return nil
}

func (m *Module) withUploadLease(parent context.Context, id string, fn func(context.Context) error) error {
	return m.withNamedLease(parent, "tus:upload:"+id, fn)
}

func (m *Module) maxSize() int64 {
	if m.app == nil {
		return 0
	}
	if m.app.Cfg != nil {
		return int64(m.app.Cfg.Upload.MaxFileSize)
	}
	if m.app.VFS == nil {
		return 0
	}
	return m.app.VFS.MaxFileSize()
}

func (m *Module) chunkSize() int64 {
	n := m.app.Settings.Int64("tus.chunk_size", int64(m.app.Cfg.Upload.ChunkSize))
	if n == 0 {
		n = defaultChunkSize
	}
	return n
}

// setTusHeaders advertises only implemented extensions. Tus-Max-Size is
// omitted when the installation explicitly configures no file-size limit.
func (m *Module) setTusHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set(tusResumable, tusVersion)
	h.Set("Tus-Version", tusVersion)
	h.Set("Tus-Extension", "creation,creation-with-upload,creation-defer-length,termination,checksum,expiration")
	h.Set("Tus-Checksum-Algorithm", checksumAlgs)
	if max := m.maxSize(); max > 0 {
		h.Set("Tus-Max-Size", strconv.FormatInt(max, 10))
	}
	if chunk := m.chunkSize(); chunk > 0 {
		h.Set("Tus-Suggested-Chunk-Size", strconv.FormatInt(chunk, 10))
	}
	h.Set("Cache-Control", "no-store")
}

func (m *Module) checkVersion(w http.ResponseWriter, r *http.Request) error {
	m.setTusHeaders(w)
	if r.Method != http.MethodOptions && r.Header.Get(tusResumable) != tusVersion {
		return errs.New(http.StatusPreconditionFailed, "precondition_failed", "需要 TUS 1.0 请求头")
	}
	return nil
}

func (m *Module) options(w http.ResponseWriter, _ *http.Request) {
	m.setTusHeaders(w)
	w.Header().Set("Allow", "OPTIONS, POST, HEAD, PATCH, DELETE")
	w.WriteHeader(http.StatusNoContent)
}

func (m *Module) location(r *http.Request, id string) string {
	base := strings.TrimSpace(m.app.Cfg.Server.HTTP.BaseURL)
	if base != "" {
		return strings.TrimSuffix(base, "/") + "/api/v1/tus/" + id
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	p := strings.TrimSuffix(r.URL.Path, "/")
	return scheme + "://" + r.Host + p + "/" + id
}

func (m *Module) expiry(r *http.Request) (time.Time, error) {
	ttl := m.app.Settings.Duration("tus.expiration", defaultExpiry)
	if ttl <= 0 {
		ttl = defaultExpiry
	}
	now := time.Now().UTC()
	raw := strings.TrimSpace(r.Header.Get("Upload-Expires"))
	if raw == "" {
		return now.Add(ttl), nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil || !t.After(now) || t.After(now.Add(ttl)) {
		return time.Time{}, errs.BadRequest("Upload-Expires 无效或超出允许范围")
	}
	return t.UTC(), nil
}

func parseMetadata(raw string) (map[string]string, error) {
	out := map[string]string{}
	if strings.TrimSpace(raw) == "" {
		return out, nil
	}
	if len(raw) > maxMetadataSize {
		return nil, errs.BadRequest("上传元数据过长")
	}
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			return nil, errs.BadRequest("上传元数据格式错误")
		}
		key, encoded, hasValue := strings.Cut(item, " ")
		if key == "" || strings.ContainsAny(key, " \t\r\n") {
			return nil, errs.BadRequest("上传元数据键无效")
		}
		if _, exists := out[key]; exists {
			return nil, errs.BadRequest("上传元数据键重复")
		}
		if !hasValue {
			out[key] = ""
			continue
		}
		b, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return nil, errs.BadRequest("上传元数据值必须是 base64")
		}
		out[key] = string(b)
	}
	return out, nil
}

// targetPath follows the frontend contract: metadata.path is the complete
// virtual file path and metadata.filename is the original filename. A directory
// path is accepted only when it already exists as a directory or ends in "/".
func (m *Module) targetPath(ctx context.Context, ufs vfs.UserFS, md map[string]string) (string, error) {
	raw := strings.TrimSpace(md["path"])
	if raw == "" {
		return "", errs.BadRequest("缺少 metadata.path")
	}
	p, err := vfs.CleanPath(raw)
	if err != nil {
		return "", err
	}
	name := path.Base(p)
	if name == "." || name == "/" || name == "" {
		return "", errs.BadRequest("metadata.path 必须包含文件名")
	}
	filename := strings.TrimSpace(md["filename"])
	if filename == "" {
		filename = name
	}
	if err := vfs.ValidateName(filename); err != nil {
		return "", err
	}
	if name == filename {
		return p, nil
	}
	isDir := strings.HasSuffix(raw, "/")
	if !isDir {
		info, err := ufs.Stat(ctx, p)
		if err != nil {
			if errs.IsCode(err, errs.CodeNotFound) {
				return "", errs.BadRequest("metadata.path 必须是完整目标文件路径，或已存在的目录")
			}
			return "", err
		}
		isDir = info.IsDir
	}
	if !isDir {
		return "", errs.BadRequest("metadata.path 的文件名与 metadata.filename 不一致")
	}
	return vfs.Join(p, filename)
}

func parseLength(raw, deferHeader string) (length int64, deferred bool, err error) {
	raw = strings.TrimSpace(raw)
	if deferHeader == "1" {
		if raw != "" {
			return 0, false, errs.BadRequest("Upload-Length 与 Upload-Defer-Length 不能同时出现")
		}
		return -1, true, nil
	}
	if deferHeader != "" && deferHeader != "0" {
		return 0, false, errs.BadRequest("Upload-Defer-Length 只能为 0 或 1")
	}
	if raw == "" {
		return 0, false, errs.BadRequest("缺少 Upload-Length")
	}
	n, parseErr := strconv.ParseInt(raw, 10, 64)
	if parseErr != nil || n < 0 {
		return 0, false, errs.BadRequest("Upload-Length 无效")
	}
	return n, false, nil
}

func parseChecksum(raw string) (alg, digest string, err error) {
	alg, encoded, ok := strings.Cut(strings.TrimSpace(raw), " ")
	if !ok || alg == "" || encoded == "" {
		return "", "", errs.BadRequest("Upload-Checksum 格式应为『算法 摘要』")
	}
	alg = strings.ToLower(alg)
	h, err := hashFor(alg)
	if err != nil {
		return "", "", errs.BadRequest("不支持的校验和算法")
	}
	b, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(b) != h.Size() {
		return "", "", errs.BadRequest("校验和摘要长度无效")
	}
	return alg, hex.EncodeToString(b), nil
}

// verifyChunk validates the digest for the just-written byte range. A checksum
// is persisted as the final checksum only when that range covers the whole file.
func (m *Module) verifyChunk(_ context.Context, up *Upload, offset, count int64, raw string) (alg, digest string, final bool, err error) {
	if strings.TrimSpace(raw) == "" {
		return "", "", false, nil
	}
	alg, want, err := parseChecksum(raw)
	if err != nil {
		return "", "", false, err
	}
	if up.ChecksumAlg != "" && up.ChecksumAlg != alg {
		return "", "", false, errs.BadRequest("同一上传的校验和算法必须保持一致")
	}
	got, err := m.temp.digest(up.TempName, alg, offset, count)
	if err != nil {
		return "", "", false, errs.Internal(err)
	}
	if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
		return "", "", false, errs.New(http.StatusPreconditionFailed, "checksum_mismatch", "分片校验和不匹配")
	}
	return alg, want, up.Length >= 0 && offset == 0 && count == up.Length, nil
}

func (m *Module) verifyFinalChecksum(ctx context.Context, up *Upload) error {
	if up.Checksum == "" {
		return nil
	}
	got, err := m.temp.digest(up.TempName, up.ChecksumAlg, 0, up.Offset)
	if err != nil {
		return errs.Internal(err)
	}
	if subtle.ConstantTimeCompare([]byte(got), []byte(up.Checksum)) != 1 {
		return errs.New(http.StatusPreconditionFailed, "checksum_mismatch", "完整文件校验和不匹配")
	}
	return nil
}

var _ core.Module = (*Module)(nil)
var _ interface{ Rescan(context.Context) error } = (*Module)(nil)
