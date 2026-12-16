package search

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/coretest"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

const searchTestPassword = "Search-Pass-7391"

type searchFixture struct {
	app *core.App
}

func newSearchFixture(t *testing.T) *searchFixture {
	t.Helper()
	app := coretest.New(t)
	if err := New().Init(app); err != nil {
		t.Fatalf("初始化 search: %v", err)
	}
	return &searchFixture{app: app}
}

func (f *searchFixture) user(t *testing.T, name, role, perms string) (*store.User, string) {
	t.Helper()
	u := &store.User{Username: name, Role: role, Permissions: perms}
	if u.Role == "" {
		u.Role = store.RoleUser
	}
	if u.Permissions == "" {
		u.Permissions = "*"
	}
	if err := f.app.Auth.CreateLocalUser(context.Background(), u, searchTestPassword); err != nil {
		t.Fatalf("创建用户 %s: %v", name, err)
	}
	login, err := f.app.Auth.Login(context.Background(), auth.LoginAttempt{
		Username: name, Password: searchTestPassword, Method: "password", Protocol: vfs.ProtoHTTP,
	})
	if err != nil {
		t.Fatalf("登录 %s: %v", name, err)
	}
	return u, login.Token
}

func (f *searchFixture) request(t *testing.T, token, method, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var payload []byte
	var err error
	if body != nil {
		payload, err = json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, target, bytes.NewReader(payload))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	f.app.Router.ServeHTTP(rec, req)
	return rec
}

func (f *searchFixture) mountPath(t *testing.T, u *store.User, kind string) string {
	t.Helper()
	fsys, err := f.app.UserFSFor(context.Background(), u, vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	if err != nil {
		t.Fatal(err)
	}
	mounts, err := fsys.Mounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, mount := range mounts {
		if mount.Kind == kind {
			return mount.Path
		}
	}
	t.Fatalf("找不到挂载类型 %s", kind)
	return ""
}

func (f *searchFixture) write(t *testing.T, u *store.User, virtualPath, body string) {
	t.Helper()
	fsys, err := f.app.UserFSFor(context.Background(), u, vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := fsys.Create(context.Background(), virtualPath, vfs.CreateOptions{
		Overwrite: true, Size: int64(len(body)), MkdirAll: true,
	})
	if err != nil {
		t.Fatalf("创建 %s: %v", virtualPath, err)
	}
	if _, err := writer.Write([]byte(body)); err != nil {
		_ = writer.Abort()
		t.Fatalf("写入 %s: %v", virtualPath, err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("关闭 %s: %v", virtualPath, err)
	}
}

func (f *searchFixture) mkdir(t *testing.T, u *store.User, virtualPath string) {
	t.Helper()
	fsys, err := f.app.UserFSFor(context.Background(), u, vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	if err != nil {
		t.Fatal(err)
	}
	if err := fsys.MkdirAll(context.Background(), virtualPath); err != nil {
		t.Fatalf("创建目录 %s: %v", virtualPath, err)
	}
}

func decodeItems[T any](t *testing.T, rec *httptest.ResponseRecorder) []T {
	t.Helper()
	var response struct {
		Items []T   `json:"items"`
		Total int64 `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("解析列表响应: %v: %s", err, rec.Body.String())
	}
	if response.Total != int64(len(response.Items)) {
		t.Fatalf("total=%d, items=%d", response.Total, len(response.Items))
	}
	return response.Items
}

func TestSearchHonorsPermissionsAndReadOnlyMount(t *testing.T) {
	f := newSearchFixture(t)
	admin, adminToken := f.user(t, "root", store.RoleAdmin, "*")
	member, memberToken := f.user(t, "member", store.RoleUser, "*")
	noList, noListToken := f.user(t, "no-list", store.RoleUser, "download")
	_ = adminToken

	home := f.mountPath(t, member, store.MountHome)
	f.write(t, member, home+"/needle.txt", "member")
	f.write(t, admin, f.mountPath(t, admin, store.MountPublic)+"/needle.txt", "public")

	rec := f.request(t, memberToken, http.MethodGet, "/api/v1/search?path="+url.QueryEscape(home)+"&q=needle&limit=10", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("home 搜索失败 %d: %s", rec.Code, rec.Body.String())
	}
	if len(decodeItems[map[string]any](t, rec)) != 1 {
		t.Fatalf("home 搜索结果数量错误: %s", rec.Body.String())
	}
	rec = f.request(t, memberToken, http.MethodGet, "/api/v1/search?path="+url.QueryEscape("/public")+"&q=needle", nil)
	if rec.Code != http.StatusOK || len(decodeItems[map[string]any](t, rec)) != 1 {
		t.Fatalf("只读 public 搜索失败 %d: %s", rec.Code, rec.Body.String())
	}
	rec = f.request(t, noListToken, http.MethodGet, "/api/v1/search?path="+url.QueryEscape(f.mountPath(t, noList, store.MountHome))+"&q=needle", nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("缺少 list 权限应 403，实际 %d: %s", rec.Code, rec.Body.String())
	}
	rec = f.request(t, memberToken, http.MethodGet, "/api/v1/search?path="+url.QueryEscape("/public/../home")+"&q=needle", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("路径穿越应 400，实际 %d: %s", rec.Code, rec.Body.String())
	}
}

func TestPathHistoryLimitDedupAndUserIsolation(t *testing.T) {
	f := newSearchFixture(t)
	admin, _ := f.user(t, "root", store.RoleAdmin, "*")
	member, memberToken := f.user(t, "member", store.RoleUser, "*")
	other, otherToken := f.user(t, "other", store.RoleUser, "*")
	public := f.mountPath(t, admin, store.MountPublic)
	for i := 0; i < 17; i++ {
		f.mkdir(t, admin, public+"/history-"+strconv.Itoa(i))
	}
	for i := 0; i < 17; i++ {
		rec := f.request(t, memberToken, http.MethodPost, "/api/v1/path-history?mount=public",
			map[string]string{"path": public + "/history-" + strconv.Itoa(i)})
		if rec.Code != http.StatusOK {
			t.Fatalf("记录历史 %d: %d: %s", i, rec.Code, rec.Body.String())
		}
	}
	// 再次记录旧路径应去重并把该路径移回最近位置。
	rec := f.request(t, memberToken, http.MethodPost, "/api/v1/path-history?mount=public",
		map[string]string{"path": public + "/history-0"})
	if rec.Code != http.StatusOK {
		t.Fatalf("重复记录历史失败 %d: %s", rec.Code, rec.Body.String())
	}
	rec = f.request(t, memberToken, http.MethodGet, "/api/v1/path-history?mount=public", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("读取历史失败 %d: %s", rec.Code, rec.Body.String())
	}
	items := decodeItems[historyView](t, rec)
	if len(items) != maxHistoryPerMount {
		t.Fatalf("历史数量 %d，期望 %d", len(items), maxHistoryPerMount)
	}
	if items[0].Path != public+"/history-0" {
		t.Fatalf("重复路径未移到最近位置: %+v", items[0])
	}
	var memberCount int64
	if err := f.app.DB.Model(&PathHistory{}).Where("user_id = ? AND mount = ?", member.ID, "public").Count(&memberCount).Error; err != nil {
		t.Fatal(err)
	}
	if memberCount != maxHistoryPerMount {
		t.Fatalf("数据库历史数量 %d，期望 %d", memberCount, maxHistoryPerMount)
	}
	rec = f.request(t, otherToken, http.MethodPost, "/api/v1/path-history?mount=public",
		map[string]string{"path": public + "/history-1"})
	if rec.Code != http.StatusOK {
		t.Fatalf("其他用户记录历史失败 %d: %s", rec.Code, rec.Body.String())
	}
	rec = f.request(t, otherToken, http.MethodGet, "/api/v1/path-history?mount=public", nil)
	if len(decodeItems[historyView](t, rec)) != 1 {
		t.Fatalf("用户历史发生串扰: %s", rec.Body.String())
	}
	rec = f.request(t, memberToken, http.MethodDelete, "/api/v1/path-history?mount=public", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("清空历史失败 %d: %s", rec.Code, rec.Body.String())
	}
	rec = f.request(t, memberToken, http.MethodGet, "/api/v1/path-history?mount=public", nil)
	if len(decodeItems[historyView](t, rec)) != 0 {
		t.Fatalf("清空后仍有历史: %s", rec.Body.String())
	}
	rec = f.request(t, otherToken, http.MethodGet, "/api/v1/path-history?mount=public", nil)
	if len(decodeItems[historyView](t, rec)) != 1 {
		t.Fatalf("清空用户 A 影响用户 B: %s", rec.Body.String())
	}
	_ = other
}

var _ = searchTestPassword

func TestSearchSkipsHiddenEntriesUnlessRequested(t *testing.T) {
	f := newSearchFixture(t)
	member, token := f.user(t, "hidden-member", store.RoleUser, "*")
	home := f.mountPath(t, member, store.MountHome)
	f.mkdir(t, member, home+"/.cache")
	f.write(t, member, home+"/.cache/needle-cache.txt", "x")
	f.write(t, member, home+"/.needle-dot.txt", "x")
	f.write(t, member, home+"/needle-visible.txt", "x")

	count := func(query string) int {
		t.Helper()
		rec := f.request(t, token, http.MethodGet, "/api/v1/search?path="+url.QueryEscape(home)+"&q=needle"+query, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("搜索失败 %d: %s", rec.Code, rec.Body.String())
		}
		return len(decodeItems[map[string]any](t, rec))
	}
	if got := count(""); got != 1 {
		t.Fatalf("默认应只搜到非隐藏文件，实际 %d", got)
	}
	if got := count("&show_hidden=1"); got != 3 {
		t.Fatalf("开启显示隐藏文件后应搜到 3 个，实际 %d", got)
	}
}
