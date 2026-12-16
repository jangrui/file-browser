package integration_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/bus"
	"filebrowser/internal/core/config"
	"filebrowser/internal/httpapi"
	"filebrowser/internal/modules/quota"
	"filebrowser/internal/modules/tasks"
	"filebrowser/internal/modules/tus"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
	"github.com/google/uuid"
)

// 使用隔离 schema 验证 PostgreSQL 上跨实例续传；未配置测试数据库时跳过。
// 两实例共享本地测试目录，此测试不替代真实 NFS 或实例崩溃场景。
func postgresAppFactory(t *testing.T) func() *core.App {
	t.Helper()
	dsn := os.Getenv("FB_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("未配置本地 PostgreSQL 测试实例")
	}
	ctx := context.Background()
	db, err := store.Open(config.DBConfig{Driver: "postgres", DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	schema := "fbtest_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if err := db.Exec("CREATE SCHEMA " + schema).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Exec("DROP SCHEMA " + schema + " CASCADE").Error; err != nil {
			t.Error(err)
		}
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	u, err := url.Parse(dsn)
	if err != nil || u.Host == "" {
		t.Fatal("测试 DSN 必须为 PostgreSQL URL")
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	root := t.TempDir()
	newApp := func() *core.App {
		cfg := config.Default()
		cfg.DB.Driver = "postgres"
		cfg.DB.DSN = u.String()
		cfg.DataDir = filepath.Join(root, "state")
		cfg.Storage.Root = filepath.Join(root, "files")
		cfg.Upload.TempDir = filepath.Join(root, "uploads")
		cfg.FS.Chown = "off"
		a, err := core.New(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if err := a.Stop(cctx); err != nil {
				t.Error(err)
			}
		})
		a.Register(httpapi.New(), quota.New(), tus.New(), tasks.New())
		if err := a.Init(); err != nil {
			t.Fatal(err)
		}
		return a
	}
	return newApp
}

func TestPostgresUploadContinuesOnAnotherInstance(t *testing.T) {
	ctx := context.Background()
	newApp := postgresAppFactory(t)
	a, b := newApp(), newApp()
	owner := &store.User{Username: "member"}
	if err := a.Store.CreateUser(ctx, owner); err != nil {
		t.Fatal(err)
	}
	targetPath := "/home/" + owner.Username + "/dataset.bin"
	if service, ok := a.Service("quota.rescan"); ok {
		if err := service.(interface{ Rescan(context.Context) error }).Rescan(ctx); err != nil {
			t.Fatal(err)
		}
	}
	login, err := a.Auth.IssueSession(ctx, owner, auth.LoginAttempt{})
	if err != nil {
		t.Fatal(err)
	}
	sa, sb := httptest.NewServer(a.Router), httptest.NewServer(b.Router)
	defer sa.Close()
	defer sb.Close()
	headers := map[string]string{"Tus-Resumable": "1.0.0", "Upload-Length": "8", "Upload-Metadata": "path " + base64.StdEncoding.EncodeToString([]byte(targetPath)) + ",filename " + base64.StdEncoding.EncodeToString([]byte("dataset.bin"))}
	response := send(t, sa.URL, "POST", "/api/v1/tus", login.Token, "", headers)
	location := response.Header.Get("Location")
	assertStatus(t, response, 201)
	loc, err := url.Parse(location)
	if err != nil || location == "" {
		t.Fatal("续传地址缺失或无效")
	}
	endpoint := loc.RequestURI()
	patchHeaders := map[string]string{"Tus-Resumable": "1.0.0", "Upload-Offset": "0", "Content-Type": "application/offset+octet-stream"}
	response = send(t, sa.URL, "PATCH", endpoint, login.Token, "ABCD", patchHeaders)
	assertStatus(t, response, 204)
	response = send(t, sb.URL, "HEAD", endpoint, login.Token, "", map[string]string{"Tus-Resumable": "1.0.0"})
	if response.Header.Get("Upload-Offset") != "4" {
		t.Fatalf("另一实例未读取到持久化偏移: %q", response.Header.Get("Upload-Offset"))
	}
	assertStatus(t, response, 200, 204)
	response = send(t, sb.URL, "PATCH", endpoint, login.Token, "xxxx", patchHeaders)
	assertStatus(t, response, 409)
	patchHeaders["Upload-Offset"] = "4"
	response = send(t, sb.URL, "PATCH", endpoint, login.Token, "EFGH", patchHeaders)
	assertStatus(t, response, 204)
	response = send(t, sb.URL, "GET", "/api/v1/fs/download?path="+url.QueryEscape(targetPath), login.Token, "")
	defer response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatalf("下载失败: %d", response.StatusCode)
	}
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "ABCDEFGH" {
		t.Fatalf("续传数据不一致: %q", data)
	}
}

func TestPostgresTaskSurvivesAnotherInstanceStartup(t *testing.T) {
	ctx := context.Background()
	newApp := postgresAppFactory(t)
	a := newApp()
	if err := a.Start(ctx); err != nil {
		t.Fatal(err)
	}
	user := &store.User{Username: "task-owner"}
	if err := a.Store.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	ufs, err := a.UserFSFor(ctx, user, vfs.ReqMeta{})
	if err != nil {
		t.Fatal(err)
	}
	src := "/home/" + user.Username + "/source.txt"
	dest := "/home/" + user.Username + "/destination"
	target := dest + "/source.txt"
	if err := ufs.MkdirAll(ctx, dest); err != nil {
		t.Fatal(err)
	}
	w, err := ufs.Create(ctx, src, vfs.CreateOptions{Size: 4})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, "data"); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	stopped := make(chan error, 1)
	defer a.Bus.OnPre(bus.PreUpload, func(ctx context.Context, ev *bus.Event) error {
		if ev.VirtualPath != target {
			return nil
		}
		close(entered)
		<-ctx.Done()
		stopped <- ctx.Err()
		return ctx.Err()
	})()

	login, err := a.Auth.IssueSession(ctx, user, auth.LoginAttempt{})
	if err != nil {
		t.Fatal(err)
	}
	sa := httptest.NewServer(a.Router)
	defer sa.Close()
	resp := send(t, sa.URL, http.MethodPost, "/api/v1/tasks", login.Token,
		`{"type":"copy","sources":["`+src+`"],"dest":"`+dest+`"}`)
	if resp.StatusCode != http.StatusCreated {
		assertStatus(t, resp, http.StatusCreated)
	}
	var task tasks.TaskView
	err = json.NewDecoder(resp.Body).Decode(&task)
	resp.Body.Close()
	if err != nil || task.ID == "" {
		t.Fatalf("读取任务失败: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		var current tasks.Task
		_ = a.DB.First(&current, "id = ?", task.ID).Error
		t.Fatalf("复制任务未进入上传钩子: %s %s", current.Status, current.Error)
	}

	// 与仍在执行的副本共享 PostgreSQL，但拥有独立的任务模块和应用上下文。
	b := newApp()
	stale := tasks.Task{ID: uuid.NewString(), UserID: user.ID, Type: tasks.TypeCopy, Status: tasks.StatusRunning}
	if err := b.DB.Create(&stale).Error; err != nil {
		t.Fatal(err)
	}
	if err := b.DB.Create(&store.Lock{Name: "task:" + stale.ID, Owner: "stopped-instance", ExpiresAt: time.Now().Add(-time.Minute)}).Error; err != nil {
		t.Fatal(err)
	}
	if err := b.Start(ctx); err != nil {
		t.Fatal(err)
	}
	var current tasks.Task
	if err := b.DB.First(&current, "id = ?", task.ID).Error; err != nil || current.Status != tasks.StatusRunning {
		t.Fatalf("有效租约的任务状态为 %s: %v", current.Status, err)
	}
	var recovered tasks.Task
	if err := b.DB.First(&recovered, "id = ?", stale.ID).Error; err != nil || recovered.Status != tasks.StatusFailed {
		t.Fatalf("过期任务状态为 %s: %v", recovered.Status, err)
	}
	sb := httptest.NewServer(b.Router)
	defer sb.Close()
	endpoint := "/api/v1/tasks/" + task.ID
	assertStatus(t, send(t, sb.URL, http.MethodDelete, endpoint, login.Token, ""), http.StatusNoContent)
	select {
	case err := <-stopped:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("运行副本收到意外结果: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("运行副本未收到跨副本取消")
	}
	if _, err := ufs.Stat(ctx, target); err == nil {
		t.Fatal("取消后的目标不应发布")
	}
}
