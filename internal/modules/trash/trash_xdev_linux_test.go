//go:build linux

package trash_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"filebrowser/internal/core/errs"
	"filebrowser/internal/modules/trash"
	"filebrowser/internal/vfs"
)

// 家目录所在子目录单独挂载（使用 NFS 时）时，回收站须建在同一文件系统内，否则 rename 跨设备失败。
func TestTrashStaysOnSourceFilesystemWhenSubdirIsSeparateMount(t *testing.T) {
	f := newFixture(t)
	homes := filepath.Join(f.app.Cfg.Storage.Root, "home")
	if err := os.MkdirAll(homes, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mount("tmpfs", homes, "tmpfs", 0, "size=16m"); err != nil {
		t.Skipf("需要挂载权限（docker --privileged）才能模拟独立文件系统: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Unmount(homes, syscall.MNT_DETACH) })
	if err := os.MkdirAll(filepath.Join(homes, f.member.User.Username), 0o755); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	path := homePath(f.member, "report.txt")
	writeFile(t, f.app, f.member, path, "report")
	memberFS := userFS(t, f.app, f.member)
	if err := memberFS.Remove(ctx, path); err != nil {
		t.Fatalf("跨文件系统挂载下软删除失败: %v", err)
	}
	var entry trash.Entry
	if err := f.app.DB.First(&entry).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(entry.TrashPath, "home/.fb-trash/") {
		t.Fatalf("回收站应建在挂载点内: %s", entry.TrashPath)
	}

	// 隐藏目录不可经文件接口访问或列出
	if _, err := memberFS.Stat(ctx, "/home/"+f.member.User.Username+"/.fb-trash"); !errs.IsCode(err, errs.CodeForbidden) {
		t.Fatalf("访问 .fb-trash 应被拒绝: %v", err)
	}
	list, err := memberFS.ReadDir(ctx, "/home/"+f.member.User.Username)
	if err != nil {
		t.Fatal(err)
	}
	for _, info := range list {
		if info.Name == vfs.TrashDirName {
			t.Fatalf("目录列表不应包含回收站隐藏目录")
		}
	}

	rec := request(t, f.app, f.member, http.MethodGet, "/api/v1/trash", nil)
	var listed struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil || len(listed.Items) != 1 {
		t.Fatalf("回收站列表异常: %d %s", rec.Code, rec.Body.String())
	}
	restore := request(t, f.app, f.member, http.MethodPost, "/api/v1/trash/restore", map[string]any{"ids": []string{listed.Items[0].ID}})
	if restore.Code != http.StatusOK || readFile(t, f.app, f.member, path) != "report" {
		t.Fatalf("恢复失败: %d %s", restore.Code, restore.Body.String())
	}
	if err := memberFS.Remove(ctx, path); err != nil {
		t.Fatal(err)
	}
	var again trash.Entry
	if err := f.app.DB.Order("deleted_at desc").First(&again).Error; err != nil {
		t.Fatal(err)
	}
	permanent := request(t, f.app, f.member, http.MethodDelete, "/api/v1/trash", map[string]any{"ids": []string{again.ID}})
	if permanent.Code != http.StatusNoContent {
		t.Fatalf("永久删除失败: %d %s", permanent.Code, permanent.Body.String())
	}
}
