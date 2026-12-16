// Package coretest 为模块测试提供独立数据库和临时存储。
package coretest

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"filebrowser/internal/core"
	"filebrowser/internal/core/config"
)

// New 不预设账号、不初始化功能模块，也不监听端口。
func New(t testing.TB) *core.App {
	t.Helper()
	cfg := config.Default()
	cfg.DataDir = filepath.Join(t.TempDir(), "state")
	cfg.Storage.Root = filepath.Join(t.TempDir(), "storage")
	cfg.Server.HTTP.Listen = "127.0.0.1:0"
	cfg.FS.Chown = "off"
	cfg.SFTP.Enabled = false
	cfg.WebDAV.Enabled = false
	cfg.DB.MaxOpenConns = 1
	a, err := core.New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("创建测试应用: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := a.Stop(ctx); err != nil {
			t.Errorf("关闭测试应用: %v", err)
		}
	})
	return a
}
