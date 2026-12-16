// Package store 负责数据库打开、基础模型、仓储方法、分布式锁与首次启动引导。
package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"filebrowser/internal/core/config"
	"filebrowser/internal/core/errs"
)

// Open 按配置打开数据库（sqlite 自动启用 WAL 与 busy_timeout）。
func Open(cfg config.DBConfig) (*gorm.DB, error) {
	gcfg := &gorm.Config{Logger: logger.Discard, TranslateError: true}
	if cfg.LogSQL {
		gcfg.Logger = logger.Default.LogMode(logger.Info)
	}
	var dial gorm.Dialector
	switch cfg.Driver {
	case "", "sqlite":
		dsn := cfg.DSN
		if dsn == "" {
			return nil, errors.New("sqlite DSN 为空")
		}
		if dsn != ":memory:" && !strings.HasPrefix(dsn, "file:") {
			if err := os.MkdirAll(filepath.Dir(dsn), 0o750); err != nil {
				return nil, err
			}
		}
		sep := "?"
		if strings.Contains(dsn, "?") {
			sep = "&"
		}
		dsn += sep + "_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)"
		dial = sqlite.Open(dsn)
	case "postgres":
		dial = postgres.Open(cfg.DSN)
	default:
		return nil, fmt.Errorf("不支持的数据库驱动: %s", cfg.Driver)
	}
	db, err := gorm.Open(dial, gcfg)
	if err != nil {
		return nil, fmt.Errorf("打开数据库失败: %w", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, err
	}
	if cfg.Driver == "" || cfg.Driver == "sqlite" {
		// SQLite 单写者：限制连接数避免 database is locked
		sqlDB.SetMaxOpenConns(1)
	} else {
		if cfg.MaxOpenConns > 0 {
			sqlDB.SetMaxOpenConns(cfg.MaxOpenConns)
		}
		if cfg.MaxIdleConns > 0 {
			sqlDB.SetMaxIdleConns(cfg.MaxIdleConns)
		}
		sqlDB.SetConnMaxLifetime(30 * time.Minute)
	}
	return db, nil
}

// AutoMigrate 迁移基础模型。功能模块在 Init 中调用 app.Migrate(...) 迁移自己的模型。
func AutoMigrate(db *gorm.DB) error {
	return Migrate(db, AllModels()...)
}

// Store 基础模型仓储。
type Store struct {
	DB *gorm.DB
}

// New 创建仓储。
func New(db *gorm.DB) *Store { return &Store{DB: db} }

func (s *Store) db(ctx context.Context) *gorm.DB { return s.DB.WithContext(ctx) }

// NotFoundAs 把 gorm.ErrRecordNotFound 映射为 404 错误。
func NotFoundAs(err error, msg string) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return errs.NotFound("%s", msg)
	}
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return errs.AlreadyExists("记录已存在").Wrap(err)
	}
	return err
}

// ---------- 用户 ----------

// UserQuery 用户列表筛选。
type UserQuery struct {
	Q       string // 用户名/显示名/邮箱模糊匹配
	Role    string
	Status  string
	GroupID uint
	Offset  int
	Limit   int
	OrderBy string // 默认 id
}

// GetUser 按 ID 获取用户。
func (s *Store) GetUser(ctx context.Context, id uint) (*User, error) {
	var u User
	if err := s.db(ctx).First(&u, id).Error; err != nil {
		return nil, NotFoundAs(err, "用户不存在")
	}
	return &u, nil
}

// GetUserByUsername 按用户名获取用户。
func (s *Store) GetUserByUsername(ctx context.Context, username string) (*User, error) {
	var u User
	if err := s.db(ctx).Where("username = ?", username).First(&u).Error; err != nil {
		return nil, NotFoundAs(err, "用户不存在")
	}
	return &u, nil
}

// GetUserByExternalID 按外部身份获取用户。
func (s *Store) GetUserByExternalID(ctx context.Context, source, externalID string) (*User, error) {
	var u User
	if err := s.db(ctx).Where("source = ? AND external_id = ?", source, externalID).First(&u).Error; err != nil {
		return nil, NotFoundAs(err, "用户不存在")
	}
	return &u, nil
}

// ListUsers 列出用户。
func (s *Store) ListUsers(ctx context.Context, q UserQuery) ([]User, int64, error) {
	tx := s.db(ctx).Model(&User{})
	if q.Q != "" {
		like := "%" + q.Q + "%"
		tx = tx.Where("username LIKE ? OR display_name LIKE ? OR email LIKE ?", like, like, like)
	}
	if q.Role != "" {
		tx = tx.Where("role = ?", q.Role)
	}
	if q.Status != "" {
		tx = tx.Where("status = ?", q.Status)
	}
	if q.GroupID != 0 {
		tx = tx.Where("id IN (?)", s.DB.Model(&UserGroup{}).Select("user_id").Where("group_id = ?", q.GroupID))
	}
	var total int64
	if err := tx.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	order := "id"
	switch q.OrderBy {
	case "username", "created_at", "last_login_at":
		order = q.OrderBy
	}
	if q.Limit > 0 {
		tx = tx.Limit(q.Limit).Offset(q.Offset)
	}
	var users []User
	err := tx.Order(order).Find(&users).Error
	return users, total, err
}

// CreateUser 创建用户。
func (s *Store) CreateUser(ctx context.Context, u *User) error {
	if u.Role == "" {
		u.Role = RoleUser
	}
	if u.Status == "" {
		u.Status = StatusActive
	}
	if u.Source == "" {
		u.Source = SourceLocal
	}
	if u.Permissions == "" {
		u.Permissions = "*"
	}
	return NotFoundAs(s.db(ctx).Create(u).Error, "")
}

// SaveUser 保存用户全部字段。
func (s *Store) SaveUser(ctx context.Context, u *User) error {
	return NotFoundAs(s.db(ctx).Save(u).Error, "")
}

// UpdateUserFields 更新部分字段。
func (s *Store) UpdateUserFields(ctx context.Context, id uint, fields map[string]any) error {
	return s.db(ctx).Model(&User{}).Where("id = ?", id).Updates(fields).Error
}

// DeleteUser 删除用户及其组关系、SSH 公钥。
func (s *Store) DeleteUser(ctx context.Context, id uint) error {
	return s.db(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("user_id = ?", id).Delete(&UserGroup{}).Error; err != nil {
			return err
		}
		if err := tx.Where("user_id = ?", id).Delete(&SSHKey{}).Error; err != nil {
			return err
		}
		res := tx.Delete(&User{}, id)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return errs.NotFound("用户不存在")
		}
		return nil
	})
}

// CountUsers 统计用户数。
func (s *Store) CountUsers(ctx context.Context) (int64, error) {
	var n int64
	err := s.db(ctx).Model(&User{}).Count(&n).Error
	return n, err
}

// ---------- 组 ----------

// GetGroup 按 ID 获取组。
func (s *Store) GetGroup(ctx context.Context, id uint) (*Group, error) {
	var g Group
	if err := s.db(ctx).First(&g, id).Error; err != nil {
		return nil, NotFoundAs(err, "组不存在")
	}
	return &g, nil
}

// GetGroupByName 按名称获取组。
func (s *Store) GetGroupByName(ctx context.Context, name string) (*Group, error) {
	var g Group
	if err := s.db(ctx).Where("name = ?", name).First(&g).Error; err != nil {
		return nil, NotFoundAs(err, "组不存在")
	}
	return &g, nil
}

// ListGroups 列出组（q 模糊匹配名称）。
func (s *Store) ListGroups(ctx context.Context, q string, offset, limit int) ([]Group, int64, error) {
	tx := s.db(ctx).Model(&Group{})
	if q != "" {
		like := "%" + q + "%"
		tx = tx.Where("name LIKE ? OR display_name LIKE ?", like, like)
	}
	var total int64
	if err := tx.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	if limit > 0 {
		tx = tx.Limit(limit).Offset(offset)
	}
	var gs []Group
	err := tx.Order("name").Find(&gs).Error
	return gs, total, err
}

// CreateGroup 创建组。
func (s *Store) CreateGroup(ctx context.Context, g *Group) error {
	if g.Source == "" {
		g.Source = SourceLocal
	}
	return NotFoundAs(s.db(ctx).Create(g).Error, "")
}

// SaveGroup 保存组。
func (s *Store) SaveGroup(ctx context.Context, g *Group) error {
	return NotFoundAs(s.db(ctx).Save(g).Error, "")
}

// DeleteGroup 删除组及成员关系。
func (s *Store) DeleteGroup(ctx context.Context, id uint) error {
	return s.db(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("group_id = ?", id).Delete(&UserGroup{}).Error; err != nil {
			return err
		}
		if err := tx.Model(&User{}).Where("primary_group_id = ?", id).Update("primary_group_id", nil).Error; err != nil {
			return err
		}
		res := tx.Delete(&Group{}, id)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return errs.NotFound("组不存在")
		}
		return nil
	})
}

// UserMemberships 返回用户所在的组。
func (s *Store) UserMemberships(ctx context.Context, userID uint) ([]Membership, error) {
	var out []Membership
	err := s.db(ctx).Table("user_groups").
		Select(`"groups".id AS group_id, "groups".name AS name, "groups".display_name AS display_name, "groups".gid AS gid, user_groups.read_only AS read_only, user_groups.is_admin AS is_admin`).
		Joins(`JOIN "groups" ON "groups".id = user_groups.group_id`).
		Where("user_groups.user_id = ?", userID).Order(`"groups".name`).Scan(&out).Error
	return out, err
}

// MembershipsOf 批量返回成员关系：byGroup 为 true 时按 group_id 过滤，否则按 user_id 过滤。
func (s *Store) MembershipsOf(ctx context.Context, ids []uint, byGroup bool) ([]UserGroup, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	col := "user_id"
	if byGroup {
		col = "group_id"
	}
	var out []UserGroup
	err := s.db(ctx).Where(col+" IN ?", ids).Order("group_id, user_id").Find(&out).Error
	return out, err
}

// GroupMembers 返回组成员关系。
func (s *Store) GroupMembers(ctx context.Context, groupID uint) ([]UserGroup, error) {
	var out []UserGroup
	err := s.db(ctx).Where("group_id = ?", groupID).Order("user_id").Find(&out).Error
	return out, err
}

// SetUserGroups 以给定列表替换用户的组成员关系（GroupID 必填）。
func (s *Store) SetUserGroups(ctx context.Context, userID uint, ms []UserGroup) error {
	return s.db(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("user_id = ?", userID).Delete(&UserGroup{}).Error; err != nil {
			return err
		}
		for i := range ms {
			ms[i].UserID = userID
			if err := tx.Create(&ms[i]).Error; err != nil {
				return NotFoundAs(err, "")
			}
		}
		return nil
	})
}

// SetGroupMembers 以给定列表替换组成员（UserID 必填）。
func (s *Store) SetGroupMembers(ctx context.Context, groupID uint, ms []UserGroup) error {
	return s.db(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("group_id = ?", groupID).Delete(&UserGroup{}).Error; err != nil {
			return err
		}
		for i := range ms {
			ms[i].GroupID = groupID
			if err := tx.Create(&ms[i]).Error; err != nil {
				return NotFoundAs(err, "")
			}
		}
		return nil
	})
}

// AddUserToGroup 添加（或更新）成员关系。
func (s *Store) AddUserToGroup(ctx context.Context, m UserGroup) error {
	return s.db(ctx).Save(&m).Error
}

// RemoveUserFromGroup 移除成员关系。
func (s *Store) RemoveUserFromGroup(ctx context.Context, userID, groupID uint) error {
	return s.db(ctx).Where("user_id = ? AND group_id = ?", userID, groupID).Delete(&UserGroup{}).Error
}

// ---------- 存储 ----------

// GetStorage 获取存储。
func (s *Store) GetStorage(ctx context.Context, id uint) (*Storage, error) {
	var st Storage
	if err := s.db(ctx).First(&st, id).Error; err != nil {
		return nil, NotFoundAs(err, "存储不存在")
	}
	return &st, nil
}

// ListStorages 列出存储。
func (s *Store) ListStorages(ctx context.Context) ([]Storage, error) {
	var out []Storage
	err := s.db(ctx).Order("id").Find(&out).Error
	return out, err
}

// PrimaryStorage 返回主存储。
func (s *Store) PrimaryStorage(ctx context.Context) (*Storage, error) {
	var st Storage
	if err := s.db(ctx).Where("is_primary = ?", true).Order("id").First(&st).Error; err != nil {
		return nil, NotFoundAs(err, "主存储不存在")
	}
	return &st, nil
}

// CreateStorage 创建存储；IsPrimary=true 时清除其他存储的主标记。
func (s *Store) CreateStorage(ctx context.Context, st *Storage) error {
	return s.db(ctx).Transaction(func(tx *gorm.DB) error {
		if st.IsPrimary {
			if err := tx.Model(&Storage{}).Where("is_primary = ?", true).Update("is_primary", false).Error; err != nil {
				return err
			}
		}
		return NotFoundAs(tx.Create(st).Error, "")
	})
}

// SaveStorage 保存存储。
func (s *Store) SaveStorage(ctx context.Context, st *Storage) error {
	return s.db(ctx).Transaction(func(tx *gorm.DB) error {
		if st.IsPrimary {
			if err := tx.Model(&Storage{}).Where("is_primary = ? AND id <> ?", true, st.ID).Update("is_primary", false).Error; err != nil {
				return err
			}
		}
		return NotFoundAs(tx.Save(st).Error, "")
	})
}

// DeleteStorage 删除存储（仍被挂载引用时拒绝）。
func (s *Store) DeleteStorage(ctx context.Context, id uint) error {
	var n int64
	if err := s.db(ctx).Model(&Mount{}).Where("storage_id = ?", id).Count(&n).Error; err != nil {
		return err
	}
	if n > 0 {
		return errs.Conflict("存储仍被 %d 个挂载引用，无法删除", n)
	}
	res := s.db(ctx).Delete(&Storage{}, id)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return errs.NotFound("存储不存在")
	}
	return nil
}

// ---------- 挂载 ----------

// GetMount 获取挂载。
func (s *Store) GetMount(ctx context.Context, id uint) (*Mount, error) {
	var m Mount
	if err := s.db(ctx).First(&m, id).Error; err != nil {
		return nil, NotFoundAs(err, "挂载不存在")
	}
	return &m, nil
}

// ListMounts 列出挂载（按 sort_order, id）。
func (s *Store) ListMounts(ctx context.Context) ([]Mount, error) {
	var out []Mount
	err := s.db(ctx).Order("sort_order, id").Find(&out).Error
	return out, err
}

// CreateMount 创建挂载。
func (s *Store) CreateMount(ctx context.Context, m *Mount) error {
	return NotFoundAs(s.db(ctx).Create(m).Error, "")
}

// SaveMount 保存挂载。
func (s *Store) SaveMount(ctx context.Context, m *Mount) error {
	return NotFoundAs(s.db(ctx).Save(m).Error, "")
}

// DeleteMount 删除挂载。
func (s *Store) DeleteMount(ctx context.Context, id uint) error {
	res := s.db(ctx).Delete(&Mount{}, id)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return errs.NotFound("挂载不存在")
	}
	return nil
}

// ---------- SSH 公钥 ----------

// ListSSHKeys 列出用户公钥。
func (s *Store) ListSSHKeys(ctx context.Context, userID uint) ([]SSHKey, error) {
	var out []SSHKey
	err := s.db(ctx).Where("user_id = ?", userID).Order("id").Find(&out).Error
	return out, err
}

// AddSSHKey 添加公钥（指纹全局唯一）。
func (s *Store) AddSSHKey(ctx context.Context, k *SSHKey) error {
	if err := s.db(ctx).Create(k).Error; err != nil {
		if errors.Is(err, gorm.ErrDuplicatedKey) {
			return errs.AlreadyExists("该公钥已被添加")
		}
		return err
	}
	return nil
}

// DeleteSSHKey 删除公钥（限定属主）。
func (s *Store) DeleteSSHKey(ctx context.Context, userID, id uint) error {
	res := s.db(ctx).Where("user_id = ?", userID).Delete(&SSHKey{}, id)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return errs.NotFound("公钥不存在")
	}
	return nil
}

// FindSSHKey 按指纹查找公钥（SFTP 公钥登录使用）。
func (s *Store) FindSSHKey(ctx context.Context, fingerprint string) (*SSHKey, error) {
	var k SSHKey
	if err := s.db(ctx).Where("fingerprint = ?", fingerprint).First(&k).Error; err != nil {
		return nil, NotFoundAs(err, "公钥不存在")
	}
	return &k, nil
}

// TouchSSHKey 记录公钥最近使用时间。
func (s *Store) TouchSSHKey(ctx context.Context, id uint) error {
	return s.db(ctx).Model(&SSHKey{}).Where("id = ?", id).Update("last_used_at", time.Now().UTC()).Error
}

// ---------- 引导 ----------

// BootstrapOptions 首次启动引导参数。
type BootstrapOptions struct {
	StorageName   string
	Root          string
	HomeTemplate  string
	GroupTemplate string
	PublicPath    string
	DatasetPath   string
}

// Bootstrap 若尚无任何存储，则创建主存储（local）与默认挂载 home/groups/public/datasets。
// 返回是否执行了引导。
func Bootstrap(ctx context.Context, db *gorm.DB, o BootstrapOptions) (bool, error) {
	lockCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	locker := NewLocker(db, "")
	for {
		lease, ok, err := locker.TryLock(lockCtx, "storage.bootstrap", 10*time.Second)
		if err != nil {
			return false, err
		}
		if ok {
			defer lease.Unlock(context.WithoutCancel(ctx))
			return bootstrapUnlocked(lockCtx, db, o)
		}
		select {
		case <-lockCtx.Done():
			return false, lockCtx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func bootstrapUnlocked(ctx context.Context, db *gorm.DB, o BootstrapOptions) (bool, error) {
	var n int64
	if err := db.WithContext(ctx).Model(&Storage{}).Count(&n).Error; err != nil {
		return false, err
	}
	if n > 0 {
		return false, nil
	}
	def := func(v, d string) string {
		if v == "" {
			return d
		}
		return v
	}
	root, err := filepath.Abs(def(o.Root, "/data"))
	if err != nil {
		return false, err
	}
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		st := &Storage{
			Name: def(o.StorageName, "primary"), Type: StorageLocal, IsPrimary: true, Enabled: true,
			Config: MustJSON(map[string]any{"root": root}),
		}
		if err := tx.Create(st).Error; err != nil {
			return err
		}
		mounts := []Mount{
			{Key: "home", Kind: MountHome, Name: "我的文件", PathTemplate: def(o.HomeTemplate, "home/{username}"), AutoCreate: true, SortOrder: 10},
			{Key: "groups", Kind: MountGroup, Name: "组共享", PathTemplate: def(o.GroupTemplate, "groups/{group}"), AutoCreate: true, SortOrder: 20},
			{Key: "public", Kind: MountPublic, Name: "全局共享", PathTemplate: def(o.PublicPath, "public"), ReadOnly: true, AutoCreate: true, SortOrder: 30},
			{Key: "datasets", Kind: MountDataset, Name: "样本数据", PathTemplate: def(o.DatasetPath, "datasets"), ReadOnly: true, AutoCreate: true, SortOrder: 40},
		}
		for i := range mounts {
			mounts[i].StorageID = st.ID
			mounts[i].Enabled = true
			if err := tx.Create(&mounts[i]).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	slog.Info("已创建主存储与默认挂载", "root", root)
	return true, nil
}
