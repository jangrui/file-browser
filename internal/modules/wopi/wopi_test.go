package wopi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/coretest"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

type wopiFixture struct {
	app      *core.App
	module   *Module
	user     *store.User
	identity *auth.Identity
	filePath string
	fs       vfs.UserFS
}

func newWOPIFixture(t *testing.T) *wopiFixture {
	t.Helper()
	app := coretest.New(t)
	ctx := context.Background()
	user := &store.User{Username: "hqvnvzjd"}
	if err := app.Auth.CreateLocalUser(ctx, user, "Passw0rd-WOPI-User"); err != nil {
		t.Fatal(err)
	}
	identity, err := app.Auth.LoadIdentity(ctx, user, auth.MethodBearer)
	if err != nil {
		t.Fatal(err)
	}
	module := &Module{}
	if err := module.Init(app); err != nil {
		t.Fatal(err)
	}
	module.setConfigForTest(editorConfig{
		EditorURL: "https://collabora.example.com/browser/123/cool.html",
		HostURL:   "https://files.example.com",
		TTLSecs:   600,
		MaxBytes:  1024,
	})
	fs, err := app.UserFSFor(ctx, user, vfs.ReqMeta{Protocol: vfs.ProtoWOPI})
	if err != nil {
		t.Fatal(err)
	}
	filePath := "/home/hqvnvzjd/document.txt"
	writer, err := fs.Create(ctx, filePath, vfs.CreateOptions{MkdirAll: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(writer, "initial"); err != nil {
		_ = writer.Abort()
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return &wopiFixture{app: app, module: module, user: user, identity: identity, filePath: filePath, fs: fs}
}

func (f *wopiFixture) issueToken(t *testing.T, canWrite bool, expiresAt time.Time) (string, string) {
	t.Helper()
	resolved, fileID, err := resolvePhysicalFileID(context.Background(), f.fs, f.filePath)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := randomToken()
	if err != nil {
		t.Fatal(err)
	}
	row := Token{
		Hash: tokenHash(raw), FileID: fileID, UserID: f.user.ID,
		VirtualPath: resolved.VirtualPath, CanWrite: canWrite,
		ExpiresAt: expiresAt, CreatedAt: time.Now().UTC(),
	}
	if err := f.app.DB.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	return fileID, raw
}

func (f *wopiFixture) request(t *testing.T, method, target string, body io.Reader, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, body)
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	rec := httptest.NewRecorder()
	f.app.Router.ServeHTTP(rec, req)
	return rec
}

func wopiErrorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析错误响应失败: %v (%s)", err, rec.Body.String())
	}
	return body.Error.Code
}

type openResponse struct {
	AccessToken string `json:"access_token"`
	FileID      string `json:"file_id"`
}

func openWOPIForUser(t *testing.T, app *core.App, user *store.User, virtualPath string) (openResponse, *httptest.ResponseRecorder) {
	t.Helper()
	session, err := app.Auth.IssueSession(context.Background(), user, auth.LoginAttempt{Username: user.Username})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/wopi/open?path="+url.QueryEscape(virtualPath), nil)
	req.Header.Set("Authorization", "Bearer "+session.Token)
	rec := httptest.NewRecorder()
	app.Router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return openResponse{}, rec
	}
	var response openResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	return response, rec
}

func createSharedGroup(t *testing.T, app *core.App, users ...*store.User) *store.Group {
	t.Helper()
	ctx := context.Background()
	group := &store.Group{Name: "wopi-group", DisplayName: "WOPI Group", GID: 4101}
	if err := app.Store.CreateGroup(ctx, group); err != nil {
		t.Fatal(err)
	}
	for _, user := range users {
		if err := app.Store.AddUserToGroup(ctx, store.UserGroup{UserID: user.ID, GroupID: group.ID}); err != nil {
			t.Fatal(err)
		}
	}
	return group
}

func createWOPIUser(t *testing.T, app *core.App, username string) *store.User {
	t.Helper()
	user := &store.User{Username: username, Role: store.RoleUser, Permissions: "*"}
	if err := app.Auth.CreateLocalUser(context.Background(), user, "Passw0rd-WOPI-Shared"); err != nil {
		t.Fatal(err)
	}
	return user
}

func TestInvalidAndExpiredTokensAreRejected(t *testing.T) {
	f := newWOPIFixture(t)
	expiredID, expired := f.issueToken(t, false, time.Now().UTC().Add(-time.Minute))
	for _, tt := range []struct {
		name   string
		id     string
		token  string
		status int
	}{
		{name: "invalid", id: expiredID, token: "not-a-token", status: http.StatusUnauthorized},
		{name: "expired", id: expiredID, token: expired, status: http.StatusUnauthorized},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := f.request(t, http.MethodGet, "/wopi/files/"+tt.id+"?access_token="+url.QueryEscape(tt.token), nil, nil)
			if rec.Code != tt.status || wopiErrorCode(t, rec) != "unauthorized" {
				t.Fatalf("无效或过期 token 必须返回 401：status=%d body=%s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestReadOnlyTokenCannotWriteOrLock(t *testing.T) {
	f := newWOPIFixture(t)
	fileID, raw := f.issueToken(t, false, time.Now().UTC().Add(time.Hour))
	contentsURL := "/wopi/files/" + fileID + "/contents?access_token=" + url.QueryEscape(raw)
	rec := f.request(t, http.MethodPost, contentsURL, strings.NewReader("changed"), nil)
	if rec.Code != http.StatusForbidden || wopiErrorCode(t, rec) != "forbidden" {
		t.Fatalf("只读 token 写文件必须拒绝：status=%d body=%s", rec.Code, rec.Body.String())
	}

	lockURL := "/wopi/files/" + fileID + "?access_token=" + url.QueryEscape(raw)
	rec = f.request(t, http.MethodPost, lockURL, nil, map[string]string{
		"X-WOPI-Override": "LOCK", "X-WOPI-Lock": "lock-1",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("只读 token 加锁必须拒绝：status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestWriteRequiresMatchingLockAndPublishesThroughVFS(t *testing.T) {
	f := newWOPIFixture(t)
	fileID, raw := f.issueToken(t, true, time.Now().UTC().Add(time.Hour))
	contentsURL := "/wopi/files/" + fileID + "/contents?access_token=" + url.QueryEscape(raw)
	rec := f.request(t, http.MethodPost, contentsURL, strings.NewReader("changed"), nil)
	if rec.Code != http.StatusConflict || wopiErrorCode(t, rec) != "conflict" {
		t.Fatalf("无锁写文件必须拒绝：status=%d body=%s", rec.Code, rec.Body.String())
	}
	lockURL := "/wopi/files/" + fileID + "?access_token=" + url.QueryEscape(raw)
	rec = f.request(t, http.MethodPost, lockURL, nil, map[string]string{
		"X-WOPI-Override": "LOCK", "X-WOPI-Lock": "expected-lock",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("获取锁失败：status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = f.request(t, http.MethodPost, contentsURL, strings.NewReader("changed"), map[string]string{
		"X-WOPI-Lock": "wrong-lock",
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("不匹配锁必须拒绝：status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = f.request(t, http.MethodPost, contentsURL, strings.NewReader("changed"), map[string]string{
		"X-WOPI-Lock": "expected-lock",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("持锁写入失败：status=%d body=%s", rec.Code, rec.Body.String())
	}
	reader, err := f.fs.Open(context.Background(), f.filePath)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "changed" {
		t.Fatalf("WOPI 写入内容不一致：%q", data)
	}
}

func TestOpenReturnsCollaboraURLAndScopedToken(t *testing.T) {
	f := newWOPIFixture(t)
	session, err := f.app.Auth.IssueSession(context.Background(), f.user, auth.LoginAttempt{Username: f.user.Username})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/wopi/open?path="+url.QueryEscape(f.filePath), nil)
	req.Header.Set("Authorization", "Bearer "+session.Token)
	rec := httptest.NewRecorder()
	f.app.Router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("打开 WOPI 编辑器失败：status=%d body=%s", rec.Code, rec.Body.String())
	}
	var response struct {
		EditorURL   string `json:"editor_url"`
		AccessToken string `json:"access_token"`
		WOPISrc     string `json:"wopi_src"`
	}
	if err := json.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode(&response); err != nil {
		t.Fatal(err)
	}
	if response.AccessToken == "" || response.WOPISrc == "" {
		t.Fatalf("响应缺少 token 或 WOPISrc：%s", rec.Body.String())
	}
	u, err := url.Parse(response.EditorURL)
	if err != nil {
		t.Fatal(err)
	}
	if u.Query().Get("WOPISrc") != response.WOPISrc {
		t.Fatalf("editor URL 未绑定 WOPISrc：%s", response.EditorURL)
	}
	if u.Query().Get("access_token") != "" {
		t.Fatal("编辑器 URL 不应明文嵌入 access_token")
	}
}

func TestSharedGroupFileUsesPhysicalIDAndUnifiedLock(t *testing.T) {
	app := coretest.New(t)
	module := &Module{}
	if err := module.Init(app); err != nil {
		t.Fatal(err)
	}
	module.setConfigForTest(editorConfig{
		EditorURL: "https://collabora.example.com/browser/123/cool.html",
		HostURL:   "https://files.example.com", TTLSecs: 600, MaxBytes: 1024,
	})
	userA := createWOPIUser(t, app, "wopialice")
	userB := createWOPIUser(t, app, "wopibob")
	createSharedGroup(t, app, userA, userB)
	ctx := context.Background()
	fsA, err := app.UserFSFor(ctx, userA, vfs.ReqMeta{Protocol: vfs.ProtoWOPI})
	if err != nil {
		t.Fatal(err)
	}
	virtualPath := "/groups/wopi-group/shared.txt"
	writer, err := fsA.Create(ctx, virtualPath, vfs.CreateOptions{MkdirAll: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(writer, "initial"); err != nil {
		_ = writer.Abort()
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	openA, rec := openWOPIForUser(t, app, userA, virtualPath)
	if rec.Code != http.StatusOK {
		t.Fatalf("用户 A 打开共享文件失败：%s", rec.Body.String())
	}
	openB, rec := openWOPIForUser(t, app, userB, virtualPath)
	if rec.Code != http.StatusOK {
		t.Fatalf("用户 B 打开共享文件失败：%s", rec.Body.String())
	}
	if openA.FileID != openB.FileID {
		t.Fatalf("同一物理共享文件应得到相同 fileID：A=%s B=%s", openA.FileID, openB.FileID)
	}

	lockURL := "/wopi/files/" + openA.FileID + "?access_token=" + url.QueryEscape(openA.AccessToken)
	rec = (&wopiFixture{app: app}).request(t, http.MethodPost, lockURL, nil, map[string]string{
		"X-WOPI-Override": "LOCK", "X-WOPI-Lock": "shared-lock",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("用户 A 锁定共享文件失败：%s", rec.Body.String())
	}
	lockBURL := "/wopi/files/" + openB.FileID + "?access_token=" + url.QueryEscape(openB.AccessToken)
	rec = (&wopiFixture{app: app}).request(t, http.MethodPost, lockBURL, nil, map[string]string{
		"X-WOPI-Override": "LOCK", "X-WOPI-Lock": "other-lock",
	})
	if rec.Code != http.StatusConflict || rec.Header().Get("X-WOPI-Lock") != "shared-lock" {
		t.Fatalf("共享物理文件的不匹配锁必须冲突：status=%d lock=%q body=%s",
			rec.Code, rec.Header().Get("X-WOPI-Lock"), rec.Body.String())
	}
	contentsB := "/wopi/files/" + openB.FileID + "/contents?access_token=" + url.QueryEscape(openB.AccessToken)
	rec = (&wopiFixture{app: app}).request(t, http.MethodPost, contentsB, strings.NewReader("shared"), map[string]string{
		"X-WOPI-Lock": "shared-lock",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("用户 B 应能使用共享文件的统一锁写入：%s", rec.Body.String())
	}
}

func TestReadOnlyGroupMemberCannotWriteOrLock(t *testing.T) {
	app := coretest.New(t)
	module := &Module{}
	if err := module.Init(app); err != nil {
		t.Fatal(err)
	}
	module.setConfigForTest(editorConfig{
		EditorURL: "https://collabora.example.com/browser/123/cool.html",
		HostURL:   "https://files.example.com", TTLSecs: 600, MaxBytes: 1024,
	})
	owner := createWOPIUser(t, app, "wopialice")
	reader := createWOPIUser(t, app, "wopicarol")
	group := createSharedGroup(t, app, owner, reader)
	ctx := context.Background()
	if err := app.Store.AddUserToGroup(ctx, store.UserGroup{UserID: reader.ID, GroupID: group.ID, ReadOnly: true}); err != nil {
		t.Fatal(err)
	}
	fsOwner, err := app.UserFSFor(ctx, owner, vfs.ReqMeta{Protocol: vfs.ProtoWOPI})
	if err != nil {
		t.Fatal(err)
	}
	virtualPath := "/groups/wopi-group/readonly.txt"
	writer, err := fsOwner.Create(ctx, virtualPath, vfs.CreateOptions{MkdirAll: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(writer, "initial"); err != nil {
		_ = writer.Abort()
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	open, rec := openWOPIForUser(t, app, reader, virtualPath)
	if rec.Code != http.StatusOK {
		t.Fatalf("只读成员应能打开文档：%s", rec.Body.String())
	}
	fixture := &wopiFixture{app: app}
	contents := "/wopi/files/" + open.FileID + "/contents?access_token=" + url.QueryEscape(open.AccessToken)
	rec = fixture.request(t, http.MethodPost, contents, strings.NewReader("forbidden"), nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("只读成员 PUT 必须拒绝：status=%d body=%s", rec.Code, rec.Body.String())
	}
	lockURL := "/wopi/files/" + open.FileID + "?access_token=" + url.QueryEscape(open.AccessToken)
	rec = fixture.request(t, http.MethodPost, lockURL, nil, map[string]string{
		"X-WOPI-Override": "LOCK", "X-WOPI-Lock": "reader-lock",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("只读成员 LOCK 必须拒绝：status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestPermissionRevocationAndHomeIsolationAreEnforced(t *testing.T) {
	app := coretest.New(t)
	module := &Module{}
	if err := module.Init(app); err != nil {
		t.Fatal(err)
	}
	module.setConfigForTest(editorConfig{
		EditorURL: "https://collabora.example.com/browser/123/cool.html",
		HostURL:   "https://files.example.com", TTLSecs: 600, MaxBytes: 1024,
	})
	userA := createWOPIUser(t, app, "wopialice")
	userB := createWOPIUser(t, app, "wopibob")
	group := createSharedGroup(t, app, userA, userB)
	ctx := context.Background()
	fsA, err := app.UserFSFor(ctx, userA, vfs.ReqMeta{Protocol: vfs.ProtoWOPI})
	if err != nil {
		t.Fatal(err)
	}
	fsB, err := app.UserFSFor(ctx, userB, vfs.ReqMeta{Protocol: vfs.ProtoWOPI})
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile := func(fs vfs.UserFS, virtualPath, body string) {
		t.Helper()
		writer, err := fs.Create(ctx, virtualPath, vfs.CreateOptions{MkdirAll: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(writer, body); err != nil {
			_ = writer.Abort()
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
	}
	homeA := "/home/" + userA.Username + "/same.txt"
	homeB := "/home/" + userB.Username + "/same.txt"
	writeTestFile(fsA, homeA, "alice")
	writeTestFile(fsB, homeB, "bob")
	writeTestFile(fsA, "/groups/wopi-group/revoked.txt", "before")

	openA, rec := openWOPIForUser(t, app, userA, homeA)
	if rec.Code != http.StatusOK {
		t.Fatalf("A 打开家目录失败：%s", rec.Body.String())
	}
	openB, rec := openWOPIForUser(t, app, userB, homeB)
	if rec.Code != http.StatusOK {
		t.Fatalf("B 打开家目录失败：%s", rec.Body.String())
	}
	if openA.FileID == openB.FileID {
		t.Fatal("不同用户的同名家目录文件不能得到相同物理 fileID")
	}
	fixture := &wopiFixture{app: app}
	target := "/wopi/files/" + openB.FileID + "?access_token=" + url.QueryEscape(openA.AccessToken)
	rec = fixture.request(t, http.MethodGet, target, nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("A 的 token 不能访问 B 家目录：status=%d body=%s", rec.Code, rec.Body.String())
	}
	forged := app.DB.Model(&Token{}).Where("hash = ?", tokenHash(openA.AccessToken)).Update("file_id", openB.FileID)
	if forged.Error != nil {
		t.Fatal(forged.Error)
	}
	rec = fixture.request(t, http.MethodGet, target, nil, nil)
	if rec.Code != http.StatusForbidden || wopiErrorCode(t, rec) != "forbidden" {
		t.Fatalf("伪造 fileID 后必须因物理资源不一致拒绝：status=%d body=%s", rec.Code, rec.Body.String())
	}

	groupOpen, rec := openWOPIForUser(t, app, userB, "/groups/wopi-group/revoked.txt")
	if rec.Code != http.StatusOK {
		t.Fatalf("B 打开共享文件失败：%s", rec.Body.String())
	}
	if err := app.Store.AddUserToGroup(ctx, store.UserGroup{UserID: userB.ID, GroupID: group.ID, ReadOnly: true}); err != nil {
		t.Fatal(err)
	}
	contents := "/wopi/files/" + groupOpen.FileID + "/contents?access_token=" + url.QueryEscape(groupOpen.AccessToken)
	rec = fixture.request(t, http.MethodPost, contents, strings.NewReader("after"), map[string]string{
		"X-WOPI-Lock": "before-lock",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("旧 token 不能越过成员只读撤销：status=%d body=%s", rec.Code, rec.Body.String())
	}
	lockURL := "/wopi/files/" + groupOpen.FileID + "?access_token=" + url.QueryEscape(groupOpen.AccessToken)
	rec = fixture.request(t, http.MethodPost, lockURL, nil, map[string]string{
		"X-WOPI-Override": "LOCK", "X-WOPI-Lock": "after-lock",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("旧 token 不能越过成员锁权限撤销：status=%d body=%s", rec.Code, rec.Body.String())
	}
}
