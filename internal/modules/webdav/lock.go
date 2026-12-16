package webdav

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"golang.org/x/net/webdav"
	"gorm.io/gorm"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

const (
	lockLeaseTTL      = 10 * time.Second
	mutationLeaseTTL  = 10 * time.Second
	mutationRetryWait = 10 * time.Millisecond
)

type lockRecord struct {
	Token         string     `gorm:"primaryKey;size:191"`
	Namespace     string     `gorm:"size:191;not null;index"`
	Root          string     `gorm:"type:text;not null"`
	StorageID     uint       `gorm:"not null;default:0;index"`
	CanonicalRoot string     `gorm:"type:text;not null;default:''"`
	OwnerXML      string     `gorm:"type:text"`
	ZeroDepth     bool       `gorm:"not null"`
	Temporary     bool       `gorm:"not null;default:false;index"`
	ExpiresAt     *time.Time `gorm:"index"`
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

func (lockRecord) TableName() string { return "webdav_locks" }

func (r lockRecord) details() webdav.LockDetails {
	duration := time.Duration(-1)
	if r.ExpiresAt != nil {
		duration = time.Until(*r.ExpiresAt)
	}
	return webdav.LockDetails{
		Root:      r.Root,
		Duration:  duration,
		OwnerXML:  r.OwnerXML,
		ZeroDepth: r.ZeroDepth,
	}
}

type dbLockSystem struct {
	app       *core.App
	fs        vfs.UserFS
	namespace string
	method    string
	ctx       context.Context
	cancel    context.CancelFunc
	lost      atomic.Bool
	tempMu    sync.Mutex
	temporary map[string]*leaseGroup
}

type lockTarget struct {
	StorageID uint
	Root      string
}

func newDBLockSystem(app *core.App, fs vfs.UserFS, namespace, method string, ctx context.Context, cancel context.CancelFunc) *dbLockSystem {
	return &dbLockSystem{
		app: app, fs: fs, namespace: namespace, method: method, ctx: ctx, cancel: cancel,
		temporary: make(map[string]*leaseGroup),
	}
}

func (s *dbLockSystem) close() {
	s.tempMu.Lock()
	groups := make([]*leaseGroup, 0, len(s.temporary))
	for _, group := range s.temporary {
		groups = append(groups, group)
	}
	s.temporary = make(map[string]*leaseGroup)
	s.tempMu.Unlock()
	for _, group := range groups {
		group.release()
	}
}

func lockNamespace(id *auth.Identity) string {
	if id == nil || id.User == nil {
		return "anonymous"
	}
	return "user:" + strconv.FormatUint(uint64(id.User.ID), 10)
}

func normalizeLockPath(name string) string {
	if name == "" {
		return ""
	}
	return path.Clean("/" + strings.TrimPrefix(name, "/"))
}

func (s *dbLockSystem) resolveTarget(ctx context.Context, name string) (lockTarget, string, error) {
	displayRoot := normalizeLockPath(name)
	if displayRoot == "" {
		return lockTarget{}, "", errors.New("WebDAV 锁路径为空")
	}
	resolved, err := s.fs.Resolve(ctx, displayRoot)
	if err != nil {
		return lockTarget{}, "", err
	}
	if resolved.Mount == nil {
		return lockTarget{}, "", errors.New("WebDAV 虚拟目录不支持加锁")
	}
	return lockTarget{
		StorageID: resolved.Mount.StorageID,
		Root:      normalizeLockPath(resolved.BackendPath),
	}, displayRoot, nil
}

func pathWithin(name, root string) bool {
	if name == root {
		return true
	}
	if root == "/" {
		return strings.HasPrefix(name, "/")
	}
	return strings.HasPrefix(name, root+"/")
}

func targetWithin(target, root lockTarget) bool {
	return target.StorageID == root.StorageID && pathWithin(target.Root, root.Root)
}

func lockStorageIDs(targets []lockTarget) []uint {
	seen := make(map[uint]struct{}, len(targets))
	ids := make([]uint, 0, len(targets))
	for _, target := range targets {
		if _, ok := seen[target.StorageID]; ok {
			continue
		}
		seen[target.StorageID] = struct{}{}
		ids = append(ids, target.StorageID)
	}
	return ids
}

func (s *dbLockSystem) Create(now time.Time, details webdav.LockDetails) (string, error) {
	now = now.UTC()
	token := "urn:uuid:" + uuid.NewString()
	err := s.withMutation(s.ctx, func(ctx context.Context) error {
		target, displayRoot, err := s.resolveTarget(ctx, details.Root)
		if err != nil {
			return err
		}
		details.Root = displayRoot
		locks, err := s.activeLocks(ctx, now, []lockTarget{target})
		if err != nil {
			return err
		}
		for _, existing := range locks {
			if locksOverlap(details, target, existing) {
				return webdav.ErrLocked
			}
		}
		record := lockRecord{
			Token: token, Namespace: s.namespace, Root: details.Root,
			StorageID: target.StorageID, CanonicalRoot: target.Root,
			OwnerXML: details.OwnerXML, ZeroDepth: details.ZeroDepth,
			Temporary: details.Duration < 0 && s.method != "LOCK",
		}
		if details.Duration >= 0 {
			expires := now.Add(details.Duration).UTC()
			record.ExpiresAt = &expires
		}
		if record.Temporary {
			lease, ok, err := s.app.Locker.TryLock(ctx, s.confirmLeaseName(token), lockLeaseTTL)
			if err != nil {
				return err
			}
			if !ok {
				return webdav.ErrLocked
			}
			if err := s.app.DB.WithContext(ctx).Create(&record).Error; err != nil {
				_ = lease.Unlock(context.Background())
				return err
			}
			group := &leaseGroup{system: s, leases: []store.Lease{lease}, stop: make(chan struct{})}
			group.start()
			s.tempMu.Lock()
			s.temporary[token] = group
			s.tempMu.Unlock()
			return nil
		}
		return s.app.DB.WithContext(ctx).Create(&record).Error
	})
	if err != nil {
		return "", err
	}
	return token, nil
}

func locksOverlap(created webdav.LockDetails, createdTarget lockTarget, existing lockRecord) bool {
	if createdTarget.StorageID != existing.StorageID {
		return false
	}
	existingTarget := lockTarget{StorageID: existing.StorageID, Root: existing.CanonicalRoot}
	if createdTarget.Root == existingTarget.Root {
		return true
	}
	if !existing.ZeroDepth && targetWithin(createdTarget, existingTarget) {
		return true
	}
	return !created.ZeroDepth && targetWithin(existingTarget, createdTarget)
}

func (s *dbLockSystem) Confirm(now time.Time, name0, name1 string, conditions ...webdav.Condition) (func(), error) {
	now = now.UTC()
	targets := make([]lockTarget, 0, 2)
	for _, name := range []string{name0, name1} {
		if normalizeLockPath(name) == "" {
			continue
		}
		target, _, err := s.resolveTarget(s.ctx, name)
		if err != nil {
			return nil, err
		}
		targets = append(targets, target)
	}
	locks, err := s.snapshot(now, targets)
	if err != nil {
		return nil, err
	}
	selected := make(map[string]lockRecord)
	for _, target := range targets {
		lock, ok := coveringLock(locks, target)
		if !ok {
			if !conditionsAllowUnlocked(conditions) {
				return nil, webdav.ErrConfirmationFailed
			}
			continue
		}
		if lock.Namespace != s.namespace {
			return nil, webdav.ErrConfirmationFailed
		}
		if !conditionsMatchLock(lock.Token, conditions) {
			return nil, webdav.ErrConfirmationFailed
		}
		selected[lock.Token] = lock
	}

	tokens := make([]string, 0, len(selected))
	for token := range selected {
		tokens = append(tokens, token)
	}
	sortStrings(tokens)
	leases := make([]store.Lease, 0, len(tokens))
	for _, token := range tokens {
		lease, ok, err := s.app.Locker.TryLock(s.ctx, s.confirmLeaseName(token), lockLeaseTTL)
		if err != nil {
			unlockLeases(context.Background(), leases)
			return nil, err
		}
		if !ok {
			unlockLeases(context.Background(), leases)
			return nil, webdav.ErrConfirmationFailed
		}
		leases = append(leases, lease)
	}

	current, err := s.snapshot(now, targets)
	if err != nil {
		unlockLeases(context.Background(), leases)
		return nil, err
	}
	for _, target := range targets {
		lock, ok := coveringLock(current, target)
		if !ok || lock.Namespace != s.namespace || selected[lock.Token].Token == "" || !conditionsMatchLock(lock.Token, conditions) {
			unlockLeases(context.Background(), leases)
			return nil, webdav.ErrConfirmationFailed
		}
	}

	var expiresAt time.Time
	for _, lock := range selected {
		if lock.ExpiresAt != nil && (expiresAt.IsZero() || lock.ExpiresAt.Before(expiresAt)) {
			expiresAt = *lock.ExpiresAt
		}
	}
	group := &leaseGroup{system: s, leases: leases, stop: make(chan struct{}), expiresAt: expiresAt}
	group.start()
	return group.release, nil
}

func conditionsAllowUnlocked(conditions []webdav.Condition) bool {
	for _, condition := range conditions {
		if condition.ETag != "" {
			return false
		}
		if !condition.Not {
			return false
		}
	}
	return true
}

func conditionsMatchLock(token string, conditions []webdav.Condition) bool {
	matched := false
	for _, condition := range conditions {
		if condition.ETag != "" {
			return false
		}
		if condition.Token == "" {
			return false
		}
		if condition.Not {
			if condition.Token == token {
				return false
			}
			continue
		}
		if condition.Token == token {
			matched = true
		}
	}
	return matched
}

func validLockToken(token string) bool {
	u, err := url.Parse(token)
	return err == nil && u.IsAbs()
}

func coveringLock(locks []lockRecord, target lockTarget) (lockRecord, bool) {
	for _, lock := range locks {
		root := lockTarget{StorageID: lock.StorageID, Root: lock.CanonicalRoot}
		if targetWithin(target, root) && (target.Root == root.Root || !lock.ZeroDepth) {
			return lock, true
		}
	}
	return lockRecord{}, false
}

func (s *dbLockSystem) Refresh(now time.Time, token string, duration time.Duration) (webdav.LockDetails, error) {
	now = now.UTC()
	lock, ok, err := s.lockByToken(s.ctx, now, token)
	if err != nil {
		return webdav.LockDetails{}, err
	}
	if !ok {
		return webdav.LockDetails{}, webdav.ErrNoSuchLock
	}
	lease, ok, err := s.app.Locker.TryLock(s.ctx, s.confirmLeaseName(token), lockLeaseTTL)
	if err != nil {
		return webdav.LockDetails{}, err
	}
	if !ok {
		return webdav.LockDetails{}, webdav.ErrLocked
	}
	defer unlockLeases(context.Background(), []store.Lease{lease})

	updates := map[string]any{"expires_at": nil}
	details := lock.details()
	details.Duration = duration
	if duration >= 0 {
		expires := now.Add(duration).UTC()
		updates["expires_at"] = expires
		lock.ExpiresAt = &expires
	} else {
		lock.ExpiresAt = nil
	}
	result := s.app.DB.WithContext(s.ctx).Model(&lockRecord{}).
		Where("namespace = ? AND token = ? AND (expires_at IS NULL OR expires_at > ?)", s.namespace, token, now).
		Updates(updates)
	if result.Error != nil {
		return webdav.LockDetails{}, result.Error
	}
	if result.RowsAffected == 0 {
		return webdav.LockDetails{}, webdav.ErrNoSuchLock
	}
	return details, nil
}

func (s *dbLockSystem) Unlock(now time.Time, token string) error {
	now = now.UTC()
	ctx := context.WithoutCancel(s.ctx)
	lock, ok, err := s.lockByToken(ctx, now, token)
	if err != nil {
		return err
	}
	if !ok {
		return webdav.ErrNoSuchLock
	}
	s.tempMu.Lock()
	temporary := s.temporary[token]
	s.tempMu.Unlock()
	if temporary != nil {
		defer temporary.release()
	}
	if lock.Temporary && temporary == nil {
		return webdav.ErrLocked
	}
	if temporary != nil {
		var result *gorm.DB
		if err := s.withMutation(ctx, func(ctx context.Context) error {
			result = s.app.DB.WithContext(ctx).
				Where("namespace = ? AND token = ? AND temporary = ?", s.namespace, token, true).
				Delete(&lockRecord{})
			return result.Error
		}); err != nil {
			return err
		}
		if result.RowsAffected == 0 {
			return webdav.ErrNoSuchLock
		}
		s.tempMu.Lock()
		delete(s.temporary, token)
		s.tempMu.Unlock()
		return nil
	}
	lease, ok, err := s.app.Locker.TryLock(ctx, s.confirmLeaseName(token), lockLeaseTTL)
	if err != nil {
		return err
	}
	if !ok {
		return webdav.ErrLocked
	}
	defer unlockLeases(context.Background(), []store.Lease{lease})

	result := s.app.DB.WithContext(ctx).
		Where("namespace = ? AND token = ? AND (expires_at IS NULL OR expires_at > ?)", s.namespace, token, now).
		Delete(&lockRecord{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return webdav.ErrNoSuchLock
	}
	return nil
}

func (s *dbLockSystem) lockByToken(ctx context.Context, now time.Time, token string) (lockRecord, bool, error) {
	if !validLockToken(token) {
		return lockRecord{}, false, nil
	}
	var lock lockRecord
	err := s.withMutation(ctx, func(ctx context.Context) error {
		if err := s.pruneInvalid(ctx, now); err != nil {
			return err
		}
		err := s.app.DB.WithContext(ctx).
			Where("namespace = ? AND token = ? AND (expires_at IS NULL OR expires_at > ?)", s.namespace, token, now).
			First(&lock).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	})
	return lock, lock.Token != "", err
}

func (s *dbLockSystem) snapshot(now time.Time, targets []lockTarget) ([]lockRecord, error) {
	storages := lockStorageIDs(targets)
	if len(storages) == 0 {
		return nil, nil
	}
	var locks []lockRecord
	err := s.withMutation(s.ctx, func(ctx context.Context) error {
		if err := s.pruneInvalid(ctx, now); err != nil {
			return err
		}
		return s.app.DB.WithContext(ctx).
			Where("storage_id IN ? AND (expires_at IS NULL OR expires_at > ?)", storages, now).
			Order("token").Find(&locks).Error
	})
	return locks, err
}

func (s *dbLockSystem) activeLocks(ctx context.Context, now time.Time, targets []lockTarget) ([]lockRecord, error) {
	storages := lockStorageIDs(targets)
	if len(storages) == 0 {
		return nil, nil
	}
	if err := s.pruneInvalid(ctx, now); err != nil {
		return nil, err
	}
	var locks []lockRecord
	err := s.app.DB.WithContext(ctx).
		Where("storage_id IN ? AND (expires_at IS NULL OR expires_at > ?)", storages, now).
		Order("token").Find(&locks).Error
	return locks, err
}

func (s *dbLockSystem) pruneExpired(ctx context.Context, now time.Time) error {
	return s.app.DB.WithContext(ctx).
		Where("expires_at IS NOT NULL AND expires_at <= ?", now).
		Delete(&lockRecord{}).Error
}

func (s *dbLockSystem) pruneInvalid(ctx context.Context, now time.Time) error {
	if err := s.pruneExpired(ctx, now); err != nil {
		return err
	}
	if err := s.app.DB.WithContext(ctx).
		Where("storage_id = ? OR canonical_root = ? OR canonical_root IS NULL", 0, "").
		Delete(&lockRecord{}).Error; err != nil {
		return err
	}
	var temporary []lockRecord
	if err := s.app.DB.WithContext(ctx).
		Where("temporary = ?", true).
		Find(&temporary).Error; err != nil {
		return err
	}
	for _, record := range temporary {
		lease, ok, err := s.app.Locker.TryLock(ctx, s.confirmLeaseName(record.Token), lockLeaseTTL)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		_ = lease.Unlock(context.Background())
		if err := s.app.DB.WithContext(ctx).
			Where("token = ? AND temporary = ?", record.Token, true).
			Delete(&lockRecord{}).Error; err != nil {
			return err
		}
	}
	return nil
}

func (s *dbLockSystem) confirmLeaseName(token string) string {
	return fmt.Sprintf("webdav.confirm.%s.%s", s.namespace, token)
}

func (s *dbLockSystem) mutationLeaseName() string {
	return "webdav.mutation"
}

func (s *dbLockSystem) withMutation(ctx context.Context, fn func(context.Context) error) error {
	name := s.mutationLeaseName()
	for {
		lease, ok, err := s.app.Locker.TryLock(ctx, name, mutationLeaseTTL)
		if err != nil {
			return err
		}
		if ok {
			opCtx, cancel := context.WithCancel(ctx)
			watcherDone := make(chan struct{})
			go func() {
				select {
				case <-lease.Lost():
					cancel()
				case <-watcherDone:
				}
			}()
			err = fn(opCtx)
			leaseErr := opCtx.Err()
			close(watcherDone)
			cancel()
			unlockErr := lease.Unlock(context.Background())
			if err != nil {
				return err
			}
			if leaseErr != nil {
				return leaseErr
			}
			return unlockErr
		}
		timer := time.NewTimer(mutationRetryWait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func unlockLeases(ctx context.Context, leases []store.Lease) {
	for i := len(leases) - 1; i >= 0; i-- {
		_ = leases[i].Unlock(ctx)
	}
}

type leaseGroup struct {
	system    *dbLockSystem
	leases    []store.Lease
	stop      chan struct{}
	expiresAt time.Time
	once      sync.Once
	released  atomic.Bool
	wg        sync.WaitGroup
}

func (g *leaseGroup) start() {
	for _, lease := range g.leases {
		g.wg.Add(1)
		go func(lease store.Lease) {
			defer g.wg.Done()
			select {
			case <-lease.Lost():
				if !g.released.Load() {
					g.system.lost.Store(true)
					g.system.cancel()
				}
			case <-g.stop:
			}
		}(lease)
	}
	if !g.expiresAt.IsZero() {
		g.wg.Add(1)
		go func() {
			defer g.wg.Done()
			timer := time.NewTimer(time.Until(g.expiresAt))
			defer timer.Stop()
			select {
			case <-timer.C:
				if !g.released.Load() {
					g.system.lost.Store(true)
					g.system.cancel()
				}
			case <-g.stop:
			}
		}()
	}
}

func (g *leaseGroup) release() {
	g.once.Do(func() {
		g.released.Store(true)
		close(g.stop)
		g.wg.Wait()
		unlockLeases(context.Background(), g.leases)
	})
}

func sortStrings(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}
