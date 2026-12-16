package quota

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"gorm.io/gorm/clause"

	"filebrowser/internal/core/errs"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

// Rescan performs a complete, point-in-time scan. It refuses to run while a
// write reservation is active because partial files cannot be distinguished
// from completed writes without racing the asynchronous upload event.
func (m *Module) Rescan(ctx context.Context) error {
	ran, err := m.app.Locker.WithLock(ctx, "quota.write", m.leaseTTL(), func(lockCtx context.Context) error {
		if err := m.cleanExpiredLocked(lockCtx); err != nil {
			return err
		}
		var active int64
		if err := m.app.DB.WithContext(lockCtx).Model(&Reservation{}).
			Where(clause.Gt{Column: clause.Column{Name: "expires_at"}, Value: time.Now().UTC()}).
			Count(&active).Error; err != nil {
			return err
		}
		if active != 0 {
			return errs.Conflict("存在进行中的写入，无法生成一致的配额快照")
		}
		snapshot, err := m.scanSnapshot(lockCtx)
		if err != nil {
			return err
		}
		return m.applySnapshot(lockCtx, snapshot)
	})
	if err != nil {
		return err
	}
	if !ran {
		return errs.Conflict("配额重算或写入正在进行，请稍后重试")
	}
	return nil
}

func (m *Module) scanSnapshot(ctx context.Context) (map[string]*Usage, error) {
	users, _, err := m.app.Store.ListUsers(ctx, store.UserQuery{})
	if err != nil {
		return nil, err
	}
	groups, _, err := m.app.Store.ListGroups(ctx, "", 0, 0)
	if err != nil {
		return nil, err
	}
	usersByUID := make(map[int]uint)
	for i := range users {
		if users[i].UID > 0 {
			if _, exists := usersByUID[users[i].UID]; exists {
				return nil, fmt.Errorf("用户 UID %d 重复，无法安全归属配额", users[i].UID)
			}
			usersByUID[users[i].UID] = users[i].ID
		}
	}
	groupsByGID := make(map[int]uint)
	for i := range groups {
		if groups[i].GID > 0 {
			if _, exists := groupsByGID[groups[i].GID]; exists {
				return nil, fmt.Errorf("组 GID %d 重复，无法安全归属配额", groups[i].GID)
			}
			groupsByGID[groups[i].GID] = groups[i].ID
		}
	}
	snapshot := make(map[string]*Usage, len(users)+len(groups))
	for i := range users {
		snapshot[userKey(users[i].ID)] = &Usage{
			Key: userKey(users[i].ID), Kind: "user", SubjectID: users[i].ID, UpdatedAt: time.Now().UTC(),
		}
	}
	for i := range groups {
		snapshot[groupKey(groups[i].ID)] = &Usage{
			Key: groupKey(groups[i].ID), Kind: "group", SubjectID: groups[i].ID, UpdatedAt: time.Now().UTC(),
		}
	}
	mounts, err := m.app.Store.ListMounts(ctx)
	if err != nil {
		return nil, err
	}
	seenPublic := map[string]bool{}
	seenHome := map[string]bool{}
	seenGroup := map[string]bool{}
	for i := range mounts {
		mt := &mounts[i]
		if !mt.Enabled {
			continue
		}
		st, err := m.app.Store.GetStorage(ctx, mt.StorageID)
		if err != nil {
			return nil, err
		}
		if !st.Enabled {
			continue
		}
		backend, err := m.app.VFS.Backend(ctx, mt.StorageID)
		if err != nil {
			return nil, fmt.Errorf("配额扫描无法打开存储 %s: %w", st.Name, err)
		}
		switch mt.Kind {
		case store.MountHome:
			for j := range users {
				p := vfs.NewPrincipal(&users[j], nil)
				root, err := vfs.ExpandTemplate(mt.PathTemplate, p, "", 0)
				if err != nil {
					return nil, err
				}
				rootKey := fmt.Sprintf("%d:%s", mt.StorageID, root)
				if seenHome[rootKey] {
					return nil, fmt.Errorf("主页路径 %s 被多个用户共享，无法安全统计", root)
				}
				seenHome[rootKey] = true
				u := snapshot[userKey(users[j].ID)]
				if err := walkRoot(ctx, backend, root, func(info vfs.FileInfo) {
					if info.IsDir {
						u.Dirs++
						return
					}
					u.Files++
					if info.Size > 0 {
						u.Bytes += info.Size
					}
				}); err != nil {
					return nil, err
				}
			}
		case store.MountGroup:
			for j := range groups {
				p := &vfs.Principal{
					Username: groups[j].Name, GID: groups[j].GID,
					Groups: []store.Membership{{
						GroupID: groups[j].ID, Name: groups[j].Name, GID: groups[j].GID,
					}},
				}
				root, err := vfs.ExpandTemplate(mt.PathTemplate, p, groups[j].Name, groups[j].GID)
				if err != nil {
					return nil, err
				}
				rootKey := fmt.Sprintf("%d:%s", mt.StorageID, root)
				if seenGroup[rootKey] {
					return nil, fmt.Errorf("组路径 %s 被多个组共享，无法安全统计", root)
				}
				seenGroup[rootKey] = true
				u := snapshot[groupKey(groups[j].ID)]
				if err := walkRoot(ctx, backend, root, func(info vfs.FileInfo) {
					if info.IsDir {
						u.Dirs++
					} else {
						u.Files++
						if info.Size > 0 {
							u.Bytes += info.Size
						}
						if ownerID := usersByUID[info.UID]; ownerID != 0 {
							addFile(snapshot[userKey(ownerID)], info.Size, false)
						}
					}
				}); err != nil {
					return nil, err
				}
			}
		default:
			p := &vfs.Principal{
				Username: "quota-rescan", Role: store.RoleAdmin,
				UID: m.app.Cfg.FS.DefaultUID, GID: m.app.Cfg.FS.DefaultGID, Perms: vfs.PermAll,
			}
			root, err := vfs.ExpandTemplate(mt.PathTemplate, p, "", 0)
			if err != nil {
				return nil, err
			}
			rootKey := fmt.Sprintf("%d:%s", mt.StorageID, root)
			if seenPublic[rootKey] {
				continue
			}
			seenPublic[rootKey] = true
			if err := walkRoot(ctx, backend, root, func(info vfs.FileInfo) {
				if info.IsDir {
					return
				}
				if ownerID := usersByUID[info.UID]; ownerID != 0 {
					addFile(snapshot[userKey(ownerID)], info.Size, false)
				}
				if groupID := groupsByGID[info.GID]; groupID != 0 {
					addFile(snapshot[groupKey(groupID)], info.Size, false)
				}
			}); err != nil {
				return nil, err
			}
		}
	}
	return snapshot, nil
}

func addFile(u *Usage, size int64, dir bool) {
	if u == nil {
		return
	}
	if dir {
		u.Dirs++
		return
	}
	u.Files++
	if size > 0 {
		u.Bytes += size
	}
}

func walkRoot(ctx context.Context, backend vfs.Backend, root string, visit func(vfs.FileInfo)) error {
	err := vfs.WalkBackend(ctx, backend, root, func(_ string, info vfs.FileInfo, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrNotExist) || errs.IsCode(walkErr, errs.CodeNotFound) {
				return fs.SkipDir
			}
			return walkErr
		}
		visit(info)
		return nil
	})
	if errors.Is(err, fs.SkipDir) {
		return nil
	}
	return err
}

func (m *Module) applySnapshot(ctx context.Context, snapshot map[string]*Usage) error {
	keys := make([]string, 0, len(snapshot))
	targets := make([]target, 0, len(snapshot))
	for key, row := range snapshot {
		keys = append(keys, key)
		targets = append(targets, targetFromUsage(*row))
	}
	if err := m.ensureRows(ctx, targets); err != nil {
		return err
	}
	tx := m.app.DB.WithContext(ctx).Begin()
	if tx.Error != nil {
		return tx.Error
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	if len(keys) != 0 {
		if err := tx.Model(&Usage{}).
			Where(clause.IN{Column: clause.Column{Name: "key"}, Values: anyValues(keys)}).
			Updates(map[string]any{
				"bytes": 0, "files": 0, "dirs": 0, "stale": false, "updated_at": now,
			}).Error; err != nil {
			return err
		}
	}
	for _, key := range keys {
		row := snapshot[key]
		if err := tx.Model(&Usage{}).
			Where(clause.Eq{Column: clause.Column{Name: "key"}, Value: key}).
			Updates(map[string]any{
				"kind": row.Kind, "subject_id": row.SubjectID,
				"bytes": row.Bytes, "files": row.Files, "dirs": row.Dirs,
				"stale": false, "updated_at": now,
			}).Error; err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return tx.Commit().Error
}
