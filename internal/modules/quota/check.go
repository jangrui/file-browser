package quota

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"filebrowser/internal/core/bus"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

// CheckWrite runs before UserFS opens a writer. It accounts for the size delta
// and file-count delta, reserves capacity, and rejects stale snapshots.
func (m *Module) CheckWrite(ctx context.Context, req vfs.QuotaRequest) (int64, error) {
	if req.Principal == nil || req.Principal.UserID == 0 {
		return 0, errs.Forbidden("配额检查需要已认证用户")
	}
	if req.Size < -1 {
		return 0, errs.BadRequest("预计写入大小无效")
	}
	if req.Size >= 0 {
		if max := m.app.VFS.MaxFileSize(); max > 0 && req.Size > max {
			return 0, errs.TooLarge("文件超过单文件大小上限")
		}
	}
	targets, err := m.targetsForWrite(ctx, req)
	if err != nil {
		return 0, err
	}
	if !hasConfiguredLimit(targets) {
		// An unlimited principal must remain usable without waiting for an
		// initial scan. Active-user and per-file checks have already run.
		return -1, nil
	}
	if err := m.ensureRows(ctx, targets); err != nil {
		return 0, errs.Internal(err)
	}
	lease, ok, err := m.app.Locker.TryLock(ctx, "quota.write", m.leaseTTL())
	if err != nil {
		return 0, errs.Internal(err)
	}
	if !ok {
		return 0, errs.Conflict("配额正在被其他写入或重算占用，请稍后重试")
	}
	opCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		select {
		case <-lease.Lost():
			cancel()
		case <-done:
		}
	}()
	defer func() {
		cancel()
		close(done)
		_ = lease.Unlock(context.WithoutCancel(ctx))
	}()

	if err := m.cleanExpiredLocked(opCtx); err != nil {
		return 0, errs.Internal(err)
	}
	keys := make([]string, len(targets))
	for i := range targets {
		keys[i] = targets[i].Key
	}
	key := reservationKey(req.Principal.UserID, req.VirtualPath, req.Meta.Protocol, req.Meta.IP, req.Meta.SessionID)
	now := time.Now().UTC()

	var limit int64 = -1
	tx := m.app.DB.WithContext(opCtx).Begin()
	if tx.Error != nil {
		return 0, errs.Internal(tx.Error)
	}
	defer tx.Rollback()

	var active int64
	if err := tx.Model(&Reservation{}).
		Where(clause.Eq{Column: clause.Column{Name: "key"}, Value: key}).
		Where(clause.Gt{Column: clause.Column{Name: "expires_at"}, Value: now}).
		Count(&active).Error; err != nil {
		return 0, errs.Internal(err)
	}
	if active != 0 {
		return 0, errs.Conflict("同一路径已有写入正在处理，请稍后重试")
	}
	var rows []Usage
	if err := m.rowLock(tx).
		Where(clause.IN{Column: clause.Column{Name: "key"}, Values: anyValues(keys)}).
		Order(clause.OrderByColumn{Column: clause.Column{Name: "key"}}).
		Find(&rows).Error; err != nil {
		return 0, errs.Internal(err)
	}
	usages := make(map[string]Usage, len(rows))
	for i := range rows {
		usages[rows[i].Key] = rows[i]
	}
	type reserved struct {
		SubjectKey string `gorm:"column:subject_key"`
		Bytes      int64  `gorm:"column:bytes"`
		Files      int64  `gorm:"column:files"`
	}
	var reservedRows []reserved
	if err := tx.Table("quota_reservation_subject AS rs").
		Select(
			"? AS subject_key, SUM(?) AS bytes, SUM(CASE WHEN ? = ? THEN 1 ELSE 0 END) AS files",
			clause.Column{Table: "rs", Name: "subject_key"},
			clause.Column{Table: "rs", Name: "expected_bytes"},
			clause.Column{Table: "rs", Name: "new_file"}, true,
		).
		Joins(
			"JOIN ? AS r ON ? = ?",
			clause.Table{Name: "quota_reservation"},
			clause.Column{Table: "r", Name: "key"},
			clause.Column{Table: "rs", Name: "reservation_key"},
		).
		Where(clause.Gt{Column: clause.Column{Table: "r", Name: "expires_at"}, Value: now}).
		Where(clause.IN{Column: clause.Column{Table: "rs", Name: "subject_key"}, Values: anyValues(keys)}).
		Group("rs.subject_key").Scan(&reservedRows).Error; err != nil {
		return 0, errs.Internal(err)
	}
	reservedMap := make(map[string]reserved, len(reservedRows))
	for i := range reservedRows {
		reservedMap[reservedRows[i].SubjectKey] = reservedRows[i]
	}

	known := req.Size >= 0
	oldSize := req.OldSize
	if oldSize < 0 {
		oldSize = 0
	}
	var delta int64
	if known && req.Size > oldSize {
		delta = req.Size - oldSize
	}
	var fileDelta int64
	if req.NewFile {
		fileDelta = 1
	}
	byteLimited := false
	for _, t := range targets {
		u := usages[t.Key]
		limited := t.LimitBytes > 0 || t.LimitFiles > 0
		if limited && (u.Key == "" || u.Stale) {
			return 0, m.staleError()
		}
		r := reservedMap[t.Key]
		if t.LimitBytes > 0 {
			byteLimited = true
			used := u.Bytes + r.Bytes
			if used < 0 {
				used = 0
			}
			remaining := t.LimitBytes - used
			if remaining < 0 {
				remaining = 0
			}
			if known && delta > remaining {
				return 0, quotaExceeded(t.Kind, t.ID, "字节")
			}
			if !known {
				if remaining == 0 {
					return 0, quotaExceeded(t.Kind, t.ID, "字节")
				}
				if limit < 0 || remaining < limit {
					limit = remaining
				}
			}
		}
		if t.LimitFiles > 0 && u.Files+r.Files+fileDelta > t.LimitFiles {
			return 0, quotaExceeded(t.Kind, t.ID, "文件数")
		}
	}
	if known {
		limit = req.Size
	}
	reserveBytes := delta
	if !known && byteLimited {
		reserveBytes = limit
	}
	if reserveBytes < 0 {
		reserveBytes = 0
	}
	res := Reservation{
		Key: key, UserID: req.Principal.UserID, VirtualPath: req.VirtualPath,
		Protocol: req.Meta.Protocol, IP: req.Meta.IP, SessionID: req.Meta.SessionID,
		OldSize: oldSize, ExpectedBytes: reserveBytes, KnownSize: known, NewFile: req.NewFile,
		ExpiresAt: now.Add(m.reservationTTL()), UpdatedAt: now,
	}
	if err := tx.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "key"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"user_id", "virtual_path", "protocol", "ip", "session_id", "old_size",
			"expected_bytes", "known_size", "new_file", "expires_at", "updated_at",
		}),
	}).Create(&res).Error; err != nil {
		return 0, errs.Internal(err)
	}
	if err := tx.
		Where(clause.Eq{Column: clause.Column{Name: "reservation_key"}, Value: key}).
		Delete(&ReservationSubject{}).Error; err != nil {
		return 0, errs.Internal(err)
	}
	if len(targets) != 0 {
		subjects := make([]ReservationSubject, 0, len(targets))
		for _, t := range targets {
			subjects = append(subjects, ReservationSubject{
				ReservationKey: key, SubjectKey: t.Key, ExpectedBytes: reserveBytes, NewFile: req.NewFile,
			})
		}
		if err := tx.Create(&subjects).Error; err != nil {
			return 0, errs.Internal(err)
		}
	}
	if err := opCtx.Err(); err != nil {
		return 0, errs.As(err)
	}
	leaseLost := false
	select {
	case <-lease.Lost():
		leaseLost = true
	default:
	}
	if leaseLost {
		return 0, errs.Conflict("配额锁已失效，写入未获准")
	}
	if err := tx.Commit().Error; err != nil {
		return 0, errs.Internal(err)
	}
	return limit, nil
}

func hasConfiguredLimit(targets []target) bool {
	for _, t := range targets {
		if t.LimitBytes > 0 || t.LimitFiles > 0 {
			return true
		}
	}
	return false
}

func (m *Module) targetsForWrite(ctx context.Context, req vfs.QuotaRequest) ([]target, error) {
	u, err := m.app.Store.GetUser(ctx, req.Principal.UserID)
	if err != nil {
		return nil, err
	}
	if !u.Active() {
		return nil, errs.Forbidden("账号已被禁用")
	}
	out := []target{{
		Key: userKey(u.ID), Kind: "user", ID: u.ID,
		LimitBytes: u.QuotaBytes, LimitFiles: u.QuotaFiles,
	}}
	if req.Mount == nil || req.Mount.Kind != store.MountGroup {
		return out, nil
	}
	memberships, err := m.app.Store.UserMemberships(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	for _, membership := range memberships {
		g, err := m.app.Store.GetGroup(ctx, membership.GroupID)
		if err != nil {
			return nil, err
		}
		if req.Mount.OwnerGID > 0 && g.GID > 0 &&
			req.Mount.OwnerGID != g.GID && req.Mount.Name != g.Name {
			continue
		}
		if req.Mount.OwnerGID == 0 && req.Mount.Name != "" && req.Mount.Name != g.Name {
			continue
		}
		out = append(out, target{
			Key: groupKey(g.ID), Kind: "group", ID: g.ID,
			LimitBytes: g.QuotaBytes, LimitFiles: g.QuotaFiles,
		})
	}
	return out, nil
}

func (m *Module) cleanExpiredLocked(ctx context.Context) error {
	now := time.Now().UTC()
	var expired []Reservation
	if err := m.app.DB.WithContext(ctx).
		Where(clause.Lte{Column: clause.Column{Name: "expires_at"}, Value: now}).
		Find(&expired).Error; err != nil {
		return err
	}
	if len(expired) == 0 {
		return nil
	}
	keys := make([]string, len(expired))
	for i := range expired {
		keys[i] = expired[i].Key
	}
	var subjects []ReservationSubject
	if err := m.app.DB.WithContext(ctx).
		Where(clause.IN{Column: clause.Column{Name: "reservation_key"}, Values: anyValues(keys)}).
		Find(&subjects).Error; err != nil {
		return err
	}
	subjectKeys := make([]string, 0, len(subjects))
	for i := range subjects {
		subjectKeys = append(subjectKeys, subjects[i].SubjectKey)
	}
	return m.app.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if len(subjectKeys) != 0 {
			if err := tx.Model(&Usage{}).
				Where(clause.IN{Column: clause.Column{Name: "key"}, Values: anyValues(subjectKeys)}).
				Update("stale", true).Error; err != nil {
				return err
			}
		}
		if err := tx.
			Where(clause.IN{Column: clause.Column{Name: "reservation_key"}, Values: anyValues(keys)}).
			Delete(&ReservationSubject{}).Error; err != nil {
			return err
		}
		return tx.
			Where(clause.Lte{Column: clause.Column{Name: "expires_at"}, Value: now}).
			Delete(&Reservation{}).Error
	})
}

func (m *Module) handleUpload(ctx context.Context, ev bus.Event) {
	if ev.UserID == 0 || ev.VirtualPath == "" {
		return
	}
	key := reservationKey(ev.UserID, ev.VirtualPath, ev.Protocol, ev.IP, eventSessionID(ev.Extra))
	lease, ok, err := m.app.Locker.TryLock(ctx, "quota.write", m.leaseTTL())
	if err != nil || !ok {
		// The reservation remains active. Expiration marks its subjects stale,
		// so stale data cannot silently allow over-quota writes.
		return
	}
	opCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		select {
		case <-lease.Lost():
			cancel()
		case <-done:
		}
	}()
	finalizeErr := m.finalizeUpload(opCtx, key, ev)
	cancel()
	close(done)
	leaseLost := false
	select {
	case <-lease.Lost():
		leaseLost = true
	default:
	}
	unlockErr := lease.Unlock(context.WithoutCancel(ctx))
	if leaseLost {
		m.app.Log.Warn("配额写入事件结算时租约丢失，等待过期安全拒绝", "reservation", key)
		return
	}
	if finalizeErr != nil {
		m.app.Log.Warn("配额写入事件结算失败", "reservation", key, "err", finalizeErr)
		return
	}
	if unlockErr != nil {
		m.app.Log.Warn("配额写入事件结算后释放租约失败", "reservation", key, "err", unlockErr)
	}
}

func (m *Module) finalizeUpload(ctx context.Context, key string, ev bus.Event) error {
	tx := m.app.DB.WithContext(ctx).Begin()
	if tx.Error != nil {
		return tx.Error
	}
	defer tx.Rollback()
	var reservation Reservation
	err := m.rowLock(tx).
		Where(clause.Eq{Column: clause.Column{Name: "key"}, Value: key}).
		First(&reservation).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var subjects []ReservationSubject
	if err := tx.
		Where(clause.Eq{Column: clause.Column{Name: "reservation_key"}, Value: key}).
		Find(&subjects).Error; err != nil {
		return err
	}
	if ev.Status == bus.StatusFailed {
		if uncommitted, _ := ev.Extra["uncommitted"].(bool); !uncommitted {
			for _, s := range subjects {
				if err := tx.Model(&Usage{}).
					Where(clause.Eq{Column: clause.Column{Name: "key"}, Value: s.SubjectKey}).
					Update("stale", true).Error; err != nil {
					return err
				}
			}
		}
	} else {
		delta := ev.Size - reservation.OldSize
		for _, s := range subjects {
			var u Usage
			if err := m.rowLock(tx).
				Where(clause.Eq{Column: clause.Column{Name: "key"}, Value: s.SubjectKey}).
				First(&u).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					continue
				}
				return err
			}
			u.Bytes += delta
			if u.Bytes < 0 {
				u.Bytes = 0
			}
			if reservation.NewFile {
				u.Files++
			}
			u.UpdatedAt = time.Now().UTC()
			if err := tx.Save(&u).Error; err != nil {
				return err
			}
		}
	}
	if err := tx.
		Where(clause.Eq{Column: clause.Column{Name: "reservation_key"}, Value: key}).
		Delete(&ReservationSubject{}).Error; err != nil {
		return err
	}
	if err := tx.
		Where(clause.Eq{Column: clause.Column{Name: "key"}, Value: key}).
		Delete(&Reservation{}).Error; err != nil {
		return err
	}
	return tx.Commit().Error
}
