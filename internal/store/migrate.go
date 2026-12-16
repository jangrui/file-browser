package store

import "gorm.io/gorm"

// Migrate 对 PostgreSQL 的结构迁移串行加锁，避免多副本同时启动抢建表/索引。
// 锁与连接绑定，显式解锁；连接断开时 PostgreSQL 也会自动释放。
func Migrate(db *gorm.DB, models ...any) error {
	if db.Dialector.Name() != "postgres" {
		return db.AutoMigrate(models...)
	}
	const migrationLock int64 = 0x46424d494752
	return db.Connection(func(conn *gorm.DB) error {
		if err := conn.Exec("SELECT pg_advisory_lock(?)", migrationLock).Error; err != nil {
			return err
		}
		defer conn.Exec("SELECT pg_advisory_unlock(?)", migrationLock)
		return conn.AutoMigrate(models...)
	})
}
