package store

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Locker 基于数据库的分布式锁，用于多副本下定时任务单实例执行等场景。
type Locker interface {
	// TryLock 尝试获取锁；ok=false 表示锁被其他持有者占用。获取成功后自动按 ttl/3 续期，直到 Unlock 或续期失败。
	TryLock(ctx context.Context, name string, ttl time.Duration) (lease Lease, ok bool, err error)
	// WithLock 获取锁后执行 fn；未获取到锁时直接返回 (false, nil)。租约丢失时 fn 的 ctx 会被取消。
	WithLock(ctx context.Context, name string, ttl time.Duration, fn func(ctx context.Context) error) (ran bool, err error)
	// Owner 返回本实例的持有者标识。
	Owner() string
}

// Lease 已获得的锁租约。
type Lease interface {
	// Lost 在租约丢失（续期失败或被他人抢占）时关闭。
	Lost() <-chan struct{}
	// Unlock 释放锁并停止续期。
	Unlock(ctx context.Context) error
}

// DBLocker 是 Locker 的数据库实现（locks 表）。
type DBLocker struct {
	db    *gorm.DB
	owner string
}

// NewLocker 创建分布式锁；owner 为空时使用 hostname+随机串。
func NewLocker(db *gorm.DB, owner string) *DBLocker {
	if owner == "" {
		h, _ := os.Hostname()
		owner = h + "-" + uuid.NewString()[:8]
	}
	return &DBLocker{db: db, owner: owner}
}

// Owner 返回本实例的持有者标识。
func (l *DBLocker) Owner() string { return l.owner }

// acquire 以 token（每次加锁唯一，前缀为实例标识）尝试加锁；同一进程内的并发加锁同样互斥。
func (l *DBLocker) acquire(ctx context.Context, name, token string, ttl time.Duration) (bool, error) {
	now := time.Now().UTC()
	exp := now.Add(ttl)
	// 1) 抢占已过期的锁
	res := l.db.WithContext(ctx).Model(&Lock{}).
		Where("name = ? AND expires_at < ?", name, now).
		Updates(map[string]any{"owner": token, "expires_at": exp})
	if res.Error != nil {
		return false, res.Error
	}
	if res.RowsAffected > 0 {
		return true, nil
	}
	// 2) 不存在则插入；主键冲突说明被他人持有
	err := l.db.WithContext(ctx).Create(&Lock{Name: name, Owner: token, ExpiresAt: exp}).Error
	if err == nil {
		return true, nil
	}
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return false, nil
	}
	// 某些驱动未翻译错误：再检查一次是否存在
	var n int64
	if e2 := l.db.WithContext(ctx).Model(&Lock{}).Where("name = ?", name).Count(&n).Error; e2 == nil && n > 0 {
		return false, nil
	}
	return false, err
}

func (l *DBLocker) renew(ctx context.Context, name, token string, ttl time.Duration) (bool, error) {
	res := l.db.WithContext(ctx).Model(&Lock{}).
		Where("name = ? AND owner = ?", name, token).
		Update("expires_at", time.Now().UTC().Add(ttl))
	return res.RowsAffected > 0, res.Error
}

// TryLock 实现 Locker。
func (l *DBLocker) TryLock(ctx context.Context, name string, ttl time.Duration) (Lease, bool, error) {
	if ttl < time.Second {
		ttl = time.Second
	}
	token := l.owner + "/" + uuid.NewString()[:12]
	ok, err := l.acquire(ctx, name, token, ttl)
	if err != nil || !ok {
		return nil, false, err
	}
	ls := &dbLease{l: l, name: name, token: token, ttl: ttl, lost: make(chan struct{}), stop: make(chan struct{})}
	ls.wg.Add(1)
	go ls.keepAlive()
	return ls, true, nil
}

// WithLock 实现 Locker。
func (l *DBLocker) WithLock(ctx context.Context, name string, ttl time.Duration, fn func(ctx context.Context) error) (bool, error) {
	lease, ok, err := l.TryLock(ctx, name, ttl)
	if err != nil || !ok {
		return false, err
	}
	defer func() { _ = lease.Unlock(context.WithoutCancel(ctx)) }()
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-lease.Lost():
			cancel()
		case <-cctx.Done():
		}
	}()
	return true, fn(cctx)
}

type dbLease struct {
	l        *DBLocker
	name     string
	token    string
	ttl      time.Duration
	lost     chan struct{}
	stop     chan struct{}
	stopOnce sync.Once
	lostOnce sync.Once
	wg       sync.WaitGroup
}

func (ls *dbLease) Lost() <-chan struct{} { return ls.lost }

func (ls *dbLease) markLost() { ls.lostOnce.Do(func() { close(ls.lost) }) }

func (ls *dbLease) keepAlive() {
	defer ls.wg.Done()
	t := time.NewTicker(ls.ttl / 3)
	defer t.Stop()
	for {
		select {
		case <-ls.stop:
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(context.Background(), ls.ttl/3)
			ok, err := ls.l.renew(ctx, ls.name, ls.token, ls.ttl)
			cancel()
			if err != nil || !ok {
				slog.Warn("分布式锁续期失败，租约丢失", "lock", ls.name, "err", err)
				ls.markLost()
				return
			}
		}
	}
}

func (ls *dbLease) Unlock(ctx context.Context) error {
	ls.stopOnce.Do(func() { close(ls.stop) })
	ls.wg.Wait()
	ls.markLost()
	return ls.l.db.WithContext(ctx).Where("name = ? AND owner = ?", ls.name, ls.token).Delete(&Lock{}).Error
}
