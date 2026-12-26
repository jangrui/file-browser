package trash_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	stdpath "path"
	"strings"
	"testing"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/coretest"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/modules/trash"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

type fixture struct {
	app    *core.App
	admin  *auth.Identity
	member *auth.Identity
	other  *auth.Identity
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	a := coretest.New(t)
	ctx := context.Background()
	adminUser := &store.User{Username: "admin", Role: store.RoleAdmin}
	memberUser := &store.User{Username: "member"}
	otherUser := &store.User{Username: "other"}
	for _, user := range []*store.User{adminUser, memberUser, otherUser} {
		if err := a.Auth.CreateLocalUser(ctx, user, "Passw0rd-"+user.Username+"-123"); err != nil {
			t.Fatalf("创建用户 %s: %v", user.Username, err)
		}
	}
	admin, err := a.Auth.LoadIdentity(ctx, adminUser, auth.MethodBearer)
	if err != nil {
		t.Fatal(err)
	}
	member, err := a.Auth.LoadIdentity(ctx, memberUser, auth.MethodBearer)
	if err != nil {
		t.Fatal(err)
	}
	other, err := a.Auth.LoadIdentity(ctx, otherUser, auth.MethodBearer)
	if err != nil {
		t.Fatal(err)
	}
	if err := trash.New().Init(a); err != nil {
		t.Fatalf("初始化回收站: %v", err)
	}
	return &fixture{app: a, admin: admin, member: member, other: other}
}

func writeFile(t *testing.T, a *core.App, who *auth.Identity, virtualPath, content string) {
	t.Helper()
	ufs, err := a.UserFSFor(context.Background(), who.User, vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	if err != nil {
		t.Fatal(err)
	}
	w, err := ufs.Create(context.Background(), virtualPath, vfs.CreateOptions{MkdirAll: true})
	if err != nil {
		t.Fatalf("创建 %s: %v", virtualPath, err)
	}
	if _, err := io.WriteString(w, content); err != nil {
		_ = w.Abort()
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

func homePath(who *auth.Identity, rel string) string {
	return "/home/" + who.User.Username + "/" + strings.TrimPrefix(rel, "/")
}

func readFile(t *testing.T, a *core.App, who *auth.Identity, virtualPath string) string {
	t.Helper()
	ufs, err := a.UserFSFor(context.Background(), who.User, vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	if err != nil {
		t.Fatal(err)
	}
	r, err := ufs.Open(context.Background(), virtualPath)
	if err != nil {
		t.Fatalf("读取 %s: %v", virtualPath, err)
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func request(t *testing.T, a *core.App, who *auth.Identity, method, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = strings.NewReader(string(b))
	}
	req := httptest.NewRequest(method, target, reader)
	req.RemoteAddr = "127.0.0.1:23456"
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	token, err := a.Auth.IssueSession(context.Background(), who.User, auth.LoginAttempt{Username: who.User.Username})
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token.Token)
	rec := httptest.NewRecorder()
	a.Router.ServeHTTP(rec, req)
	return rec
}

func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析错误: %v (%s)", err, rec.Body.String())
	}
	return body.Error.Code
}

func userFS(t *testing.T, a *core.App, who *auth.Identity) vfs.UserFS {
	t.Helper()
	ufs, err := a.UserFSFor(context.Background(), who.User, vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	if err != nil {
		t.Fatal(err)
	}
	return ufs
}

func TestTrashMovesSameBackendRestoresAndDeletesPermanently(t *testing.T) {
	f := newFixture(t)
	path := homePath(f.member, "report.txt")
	writeFile(t, f.app, f.member, path, "report")
	memberFS := userFS(t, f.app, f.member)
	if err := memberFS.Remove(context.Background(), path); err != nil {
		t.Fatalf("软删除失败: %v", err)
	}

	var entry trash.Entry
	if err := f.app.DB.First(&entry).Error; err != nil {
		t.Fatalf("读取回收站记录: %v", err)
	}
	if entry.OwnerID != f.member.User.ID || !strings.HasPrefix(entry.TrashPath, ".fb-trash/") ||
		strings.HasPrefix(entry.BackendPath, "/") || strings.HasPrefix(entry.MountRoot, "/") {
		t.Fatalf("回收站路径契约不符: %+v", entry)
	}
	if _, err := memberFS.Stat(context.Background(), path); !errs.IsCode(err, errs.CodeNotFound) {
		t.Fatalf("软删除后原文件仍存在: %v", err)
	}
	backend, err := f.app.VFS.Backend(context.Background(), entry.StorageID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Stat(context.Background(), entry.TrashPath); err != nil {
		t.Fatalf("隐藏目录中没有文件: %v", err)
	}

	list := request(t, f.app, f.member, http.MethodGet, "/api/v1/trash", nil)
	if list.Code != http.StatusOK || strings.Contains(list.Body.String(), "backend_path") ||
		strings.Contains(list.Body.String(), entry.TrashPath) || !strings.Contains(list.Body.String(), path) {
		t.Fatalf("回收站列表泄露或内容错误: status=%d body=%s", list.Code, list.Body.String())
	}
	var listed struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
		Total int `json:"total"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &listed); err != nil || listed.Total != 1 || len(listed.Items) != 1 {
		t.Fatalf("回收站列表格式错误: %s (%v)", list.Body.String(), err)
	}
	restore := request(t, f.app, f.member, http.MethodPost, "/api/v1/trash/restore", map[string]any{"ids": []string{listed.Items[0].ID}})
	if restore.Code != http.StatusOK || readFile(t, f.app, f.member, path) != "report" {
		t.Fatalf("恢复失败: status=%d body=%s", restore.Code, restore.Body.String())
	}
	if _, err := backend.Stat(context.Background(), stdpath.Dir(entry.TrashPath)); !errs.IsCode(err, errs.CodeNotFound) {
		t.Fatalf("恢复后空条目目录未清理: %v", err)
	}

	if err := memberFS.Remove(context.Background(), path); err != nil {
		t.Fatalf("再次软删除失败: %v", err)
	}
	var deleted trash.Entry
	if err := f.app.DB.First(&deleted).Error; err != nil {
		t.Fatal(err)
	}
	permanent := request(t, f.app, f.member, http.MethodDelete, "/api/v1/trash", map[string]any{"ids": []string{deleted.ID}})
	if permanent.Code != http.StatusNoContent {
		t.Fatalf("永久删除失败: status=%d body=%s", permanent.Code, permanent.Body.String())
	}
	if _, err := backend.Stat(context.Background(), deleted.TrashPath); !errs.IsCode(err, errs.CodeNotFound) {
		t.Fatalf("永久删除后隐藏文件仍存在: %v", err)
	}
	if _, err := backend.Stat(context.Background(), stdpath.Dir(deleted.TrashPath)); !errs.IsCode(err, errs.CodeNotFound) {
		t.Fatalf("永久删除后空条目目录未清理: %v", err)
	}
	if _, err := memberFS.Stat(context.Background(), path); !errs.IsCode(err, errs.CodeNotFound) {
		t.Fatalf("永久删除后用户文件仍存在: %v", err)
	}
}

func TestTrashRejectsCrossOwnerAndSupportsRestoreDestination(t *testing.T) {
	f := newFixture(t)
	memberPath := homePath(f.member, "member.txt")
	adminPath := homePath(f.admin, "admin.txt")
	writeFile(t, f.app, f.member, memberPath, "member")
	writeFile(t, f.app, f.admin, adminPath, "admin")
	memberFS := userFS(t, f.app, f.member)
	adminFS := userFS(t, f.app, f.admin)
	if err := memberFS.Remove(context.Background(), memberPath); err != nil {
		t.Fatal(err)
	}
	if err := adminFS.Remove(context.Background(), adminPath); err != nil {
		t.Fatal(err)
	}
	list := request(t, f.app, f.member, http.MethodGet, "/api/v1/trash", nil)
	if list.Code != http.StatusOK || strings.Contains(list.Body.String(), adminPath) {
		t.Fatalf("普通用户看到他人回收站: status=%d body=%s", list.Code, list.Body.String())
	}
	var memberEntries struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &memberEntries); err != nil || len(memberEntries.Items) != 1 {
		t.Fatalf("本人回收站条目错误: %s", list.Body.String())
	}
	var adminEntry trash.Entry
	if err := f.app.DB.Where("owner_id = ?", f.admin.User.ID).First(&adminEntry).Error; err != nil {
		t.Fatal(err)
	}
	denied := request(t, f.app, f.member, http.MethodPost, "/api/v1/trash/restore", map[string]any{"ids": []string{adminEntry.ID}})
	if denied.Code != http.StatusForbidden || errorCode(t, denied) != "forbidden" {
		t.Fatalf("越权恢复未拒绝: status=%d body=%s", denied.Code, denied.Body.String())
	}

	destDir := homePath(f.member, "restored")
	if err := memberFS.Mkdir(context.Background(), destDir); err != nil {
		t.Fatal(err)
	}
	restore := request(t, f.app, f.member, http.MethodPost, "/api/v1/trash/restore", map[string]any{
		"ids": []string{memberEntries.Items[0].ID}, "dest": destDir,
	})
	if restore.Code != http.StatusOK {
		t.Fatalf("指定目标恢复失败: status=%d body=%s", restore.Code, restore.Body.String())
	}
	if got := readFile(t, f.app, f.member, homePath(f.member, "restored/member.txt")); got != "member" {
		t.Fatalf("指定目标恢复内容=%q", got)
	}
	if _, err := memberFS.Stat(context.Background(), memberPath); !errs.IsCode(err, errs.CodeNotFound) {
		t.Fatalf("指定目标恢复仍占用原路径: %v", err)
	}
}

func TestTrashDirectoryRestoreAndClearAll(t *testing.T) {
	f := newFixture(t)
	dir := homePath(f.member, "bundle")
	writeFile(t, f.app, f.member, dir+"/nested/file.txt", "nested")
	memberFS := userFS(t, f.app, f.member)
	if err := memberFS.RemoveAll(context.Background(), dir); err != nil {
		t.Fatalf("目录软删除失败: %v", err)
	}
	list := request(t, f.app, f.member, http.MethodGet, "/api/v1/trash", nil)
	var listed struct {
		Items []struct {
			ID   string `json:"id"`
			Path string `json:"path"`
		} `json:"items"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &listed); err != nil || len(listed.Items) != 1 {
		t.Fatalf("目录回收站列表错误: %s", list.Body.String())
	}
	restore := request(t, f.app, f.member, http.MethodPost, "/api/v1/trash/restore", map[string]any{
		"ids": []string{listed.Items[0].ID},
	})
	if restore.Code != http.StatusOK || readFile(t, f.app, f.member, dir+"/nested/file.txt") != "nested" {
		t.Fatalf("目录恢复失败: status=%d body=%s", restore.Code, restore.Body.String())
	}
	if err := memberFS.RemoveAll(context.Background(), dir); err != nil {
		t.Fatalf("再次软删除目录失败: %v", err)
	}
	all := request(t, f.app, f.member, http.MethodDelete, "/api/v1/trash/all", nil)
	if all.Code != http.StatusNoContent {
		t.Fatalf("清空回收站失败: status=%d body=%s", all.Code, all.Body.String())
	}
	if _, err := memberFS.Stat(context.Background(), dir); !errs.IsCode(err, errs.CodeNotFound) {
		t.Fatalf("清空后目录仍存在: %v", err)
	}
}

func TestTrashRestoreFailsClosedWhenStorageDoesNotSupportSafeRename(t *testing.T) {
	f := newFixture(t)
	source := homePath(f.member, "keep.txt")
	writeFile(t, f.app, f.member, source, "keep")
	memberFS := userFS(t, f.app, f.member)
	if err := memberFS.Remove(context.Background(), source); err != nil {
		t.Fatalf("软删除失败: %v", err)
	}
	var entry trash.Entry
	if err := f.app.DB.First(&entry).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.app.DB.Model(&trash.Entry{}).Where("id = ?", entry.ID).
		Update("storage_id", 0).Error; err != nil {
		t.Fatal(err)
	}
	restore := request(t, f.app, f.member, http.MethodPost, "/api/v1/trash/restore",
		map[string]any{"ids": []string{entry.ID}})
	if restore.Code == http.StatusOK {
		t.Fatalf("不安全存储配置被静默恢复: %s", restore.Body.String())
	}
	var count int64
	if err := f.app.DB.WithContext(context.Background()).Model(&trash.Entry{}).
		Where("id = ?", entry.ID).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("失败关闭后回收站记录丢失: count=%d err=%v", count, err)
	}
}

func TestTrashAdminRestoreUsesOwnerBoundary(t *testing.T) {
	f := newFixture(t)
	source := homePath(f.member, "admin-restore.txt")
	writeFile(t, f.app, f.member, source, "admin-restore")
	if err := userFS(t, f.app, f.member).Remove(context.Background(), source); err != nil {
		t.Fatal(err)
	}
	var entry trash.Entry
	if err := f.app.DB.First(&entry).Error; err != nil {
		t.Fatal(err)
	}
	restore := request(t, f.app, f.admin, http.MethodPost, "/api/v1/trash/restore", map[string]any{
		"ids": []string{entry.ID},
	})
	if restore.Code != http.StatusOK {
		t.Fatalf("管理员恢复失败: status=%d body=%s", restore.Code, restore.Body.String())
	}
	if got := readFile(t, f.app, f.member, source); got != "admin-restore" {
		t.Fatalf("管理员恢复内容=%q", got)
	}
}

func TestTrashGroupAdminRestoreKeepsGroupBoundary(t *testing.T) {
	f := newFixture(t)
	group := &store.Group{Name: "team", GID: 4200}
	if err := f.app.Store.CreateGroup(context.Background(), group); err != nil {
		t.Fatal(err)
	}
	if err := f.app.Store.AddUserToGroup(context.Background(), store.UserGroup{
		UserID: f.member.User.ID, GroupID: group.ID, IsAdmin: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.app.Store.AddUserToGroup(context.Background(), store.UserGroup{
		UserID: f.other.User.ID, GroupID: group.ID,
	}); err != nil {
		t.Fatal(err)
	}
	member, err := f.app.Auth.LoadIdentity(context.Background(), f.member.User, auth.MethodBearer)
	if err != nil {
		t.Fatal(err)
	}
	other, err := f.app.Auth.LoadIdentity(context.Background(), f.other.User, auth.MethodBearer)
	if err != nil {
		t.Fatal(err)
	}
	target := "/groups/team/group-admin.txt"
	writeFile(t, f.app, other, target, "group")
	if err := userFS(t, f.app, other).Remove(context.Background(), target); err != nil {
		t.Fatal(err)
	}
	var entry trash.Entry
	if err := f.app.DB.Where("owner_id = ?", other.User.ID).First(&entry).Error; err != nil {
		t.Fatal(err)
	}
	restore := request(t, f.app, member, http.MethodPost, "/api/v1/trash/restore",
		map[string]any{"ids": []string{entry.ID}})
	if restore.Code != http.StatusOK {
		t.Fatalf("组管理员恢复失败: status=%d body=%s", restore.Code, restore.Body.String())
	}
	if got := readFile(t, f.app, other, target); got != "group" {
		t.Fatalf("组管理员恢复内容=%q", got)
	}
}
