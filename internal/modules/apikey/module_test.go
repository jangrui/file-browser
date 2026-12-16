package apikey

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/coretest"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

type keyFixture struct {
	app         *core.App
	module      *Module
	adminToken  string
	memberToken string
	adminUser   *store.User
	memberUser  *store.User
}

func newKeyFixture(t *testing.T) *keyFixture {
	t.Helper()
	app := coretest.New(t)
	ctx := context.Background()
	adminUser := &store.User{Username: "admin", Role: store.RoleAdmin}
	memberUser := &store.User{Username: "member", Role: store.RoleUser}
	if err := app.Auth.CreateLocalUser(ctx, adminUser, "Passw0rd-Admin-123!"); err != nil {
		t.Fatalf("创建管理员失败: %v", err)
	}
	if err := app.Auth.CreateLocalUser(ctx, memberUser, "Passw0rd-Member-123!"); err != nil {
		t.Fatalf("创建普通用户失败: %v", err)
	}
	moduleValue := New()
	module, ok := moduleValue.(*Module)
	if !ok {
		t.Fatalf("New 返回类型错误: %T", moduleValue)
	}
	if err := module.Init(app); err != nil {
		t.Fatalf("初始化 API Key 模块失败: %v", err)
	}
	app.API.Get("/fs/list", func(writer http.ResponseWriter, request *http.Request) {
		userFS, err := app.UserFS(request)
		if err != nil {
			httpx.Error(writer, request, err)
			return
		}
		items, err := userFS.ReadDir(request.Context(), request.URL.Query().Get("path"))
		if err != nil {
			httpx.Error(writer, request, err)
			return
		}
		httpx.OK(writer, map[string]any{"items": items})
	})
	app.API.Get("/fs/download", func(writer http.ResponseWriter, request *http.Request) {
		userFS, err := app.UserFS(request)
		if err != nil {
			httpx.Error(writer, request, err)
			return
		}
		reader, err := userFS.Open(request.Context(), request.URL.Query().Get("path"))
		if err != nil {
			httpx.Error(writer, request, err)
			return
		}
		defer reader.Close()
		_, _ = io.Copy(writer, reader)
	})
	app.API.Get("/fs/scope-probe", func(writer http.ResponseWriter, request *http.Request) {
		httpx.OK(writer, map[string]any{"scope": "read"})
	})
	app.API.Post("/fs/scope-probe", func(writer http.ResponseWriter, request *http.Request) {
		userFS, err := app.UserFS(request)
		if err != nil {
			httpx.Error(writer, request, err)
			return
		}
		input, err := io.ReadAll(http.MaxBytesReader(writer, request.Body, 4096))
		if err != nil {
			httpx.Error(writer, request, errs.BadRequest("读取请求体失败"))
			return
		}
		fileWriter, err := userFS.Create(request.Context(), "/home/member/probe.txt", vfs.CreateOptions{Overwrite: true})
		if err != nil {
			httpx.Error(writer, request, err)
			return
		}
		if _, err := fileWriter.Write(input); err != nil {
			_ = fileWriter.Abort()
			httpx.Error(writer, request, err)
			return
		}
		if err := fileWriter.Close(); err != nil {
			httpx.Error(writer, request, err)
			return
		}
		httpx.OK(writer, map[string]any{"written": len(input)})
	})
	app.Admin.Get("/scope-probe", func(writer http.ResponseWriter, request *http.Request) {
		httpx.OK(writer, map[string]any{"admin": true})
	})
	app.Public.Post("/auth/login", func(writer http.ResponseWriter, request *http.Request) {
		httpx.OK(writer, map[string]any{"session": "created"})
	})
	app.API.Post("/shares", func(writer http.ResponseWriter, request *http.Request) {
		httpx.OK(writer, map[string]any{"share": "created"})
	})
	return &keyFixture{
		app:         app,
		module:      module,
		adminToken:  loginToken(t, app, "admin", "Passw0rd-Admin-123!"),
		memberToken: loginToken(t, app, "member", "Passw0rd-Member-123!"),
		adminUser:   adminUser,
		memberUser:  memberUser,
	}
}

func loginToken(t *testing.T, app *core.App, username, password string) string {
	t.Helper()
	result, err := app.Auth.Login(context.Background(), auth.LoginAttempt{
		Username: username,
		Password: password,
		IP:       "127.0.0.1",
		Protocol: vfs.ProtoHTTP,
		Method:   "password",
	})
	if err != nil {
		t.Fatalf("登录 %s 失败: %v", username, err)
	}
	return result.Token
}

func performKeyRequest(t *testing.T, fixture *keyFixture, method, target, token, apiKey, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	request := httptest.NewRequest(method, target, reader)
	request.RemoteAddr = "127.0.0.1:45678"
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if apiKey != "" {
		request.Header.Set("X-API-Key", apiKey)
	}
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	response := httptest.NewRecorder()
	fixture.app.Router.ServeHTTP(response, request)
	return response
}

func createKey(t *testing.T, fixture *keyFixture, token, name, scope string) createdKeyView {
	t.Helper()
	body := `{"name":"` + name + `","scope":"` + scope + `"}`
	response := performKeyRequest(t, fixture, http.MethodPost, "/api/v1/apikeys", token, "", body)
	if response.Code != http.StatusCreated {
		t.Fatalf("创建 API Key 状态码 %d，响应 %s", response.Code, response.Body.String())
	}
	var created createdKeyView
	if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil {
		t.Fatalf("解析创建响应失败: %v；响应 %s", err, response.Body.String())
	}
	if created.Token == "" || created.ID == 0 {
		t.Fatalf("创建响应缺少 token 或 id: %s", response.Body.String())
	}
	return created
}

func assertKeyError(t *testing.T, response *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if response.Code != status {
		t.Fatalf("状态码 %d，期望 %d；响应 %s", response.Code, status, response.Body.String())
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析错误响应失败: %v；响应 %s", err, response.Body.String())
	}
	if body.Error.Code != code {
		t.Fatalf("错误码 %q，期望 %q；响应 %s", body.Error.Code, code, response.Body.String())
	}
}

func TestKeyHashScopeAndSecondaryCredentialRestrictions(t *testing.T) {
	fixture := newKeyFixture(t)
	readKey := createKey(t, fixture, fixture.memberToken, "read key", ScopeRead)

	var stored Key
	if err := fixture.app.DB.First(&stored, readKey.ID).Error; err != nil {
		t.Fatalf("读取 API Key 记录失败: %v", err)
	}
	if stored.Hash == readKey.Token {
		t.Fatal("数据库保存了明文 token")
	}
	if stored.Hash != hashToken(readKey.Token) || len(stored.Hash) != 64 {
		t.Fatalf("API Key 未保存为 SHA256: %q", stored.Hash)
	}

	response := performKeyRequest(t, fixture, http.MethodGet, "/api/v1/fs/scope-probe", "", readKey.Token, "")
	if response.Code != http.StatusOK {
		t.Fatalf("只读 Key 读取失败: %d %s", response.Code, response.Body.String())
	}
	assertKeyError(t, performKeyRequest(t, fixture, http.MethodPost, "/api/v1/fs/scope-probe", "", readKey.Token, "data"), http.StatusForbidden, errs.CodeForbidden)

	adminWriteKey := createKey(t, fixture, fixture.adminToken, "admin write", ScopeWrite)
	assertKeyError(t, performKeyRequest(t, fixture, http.MethodGet, "/api/v1/admin/apikeys", "", adminWriteKey.Token, ""), http.StatusForbidden, errs.CodeForbidden)
	assertKeyError(t, performKeyRequest(t, fixture, http.MethodPost, "/api/v1/apikeys", "", adminWriteKey.Token, `{"name":"second","scope":"write"}`), http.StatusForbidden, errs.CodeForbidden)
	assertKeyError(t, performKeyRequest(t, fixture, http.MethodPost, "/api/v1/auth/login", "", adminWriteKey.Token, `{}`), http.StatusForbidden, errs.CodeForbidden)
	assertKeyError(t, performKeyRequest(t, fixture, http.MethodPost, "/api/v1/shares", "", adminWriteKey.Token, `{}`), http.StatusForbidden, errs.CodeForbidden)
	assertKeyError(t, performKeyRequest(t, fixture, http.MethodPost, "/api/v1/apikeys", fixture.adminToken, "", `{"name":"unsupported admin","scope":"admin"}`), http.StatusBadRequest, errs.CodeBadRequest)

	memberWriteKey := createKey(t, fixture, fixture.memberToken, "member write", ScopeWrite)
	response = performKeyRequest(t, fixture, http.MethodPost, "/api/v1/fs/scope-probe", "", memberWriteKey.Token, "hello")
	if response.Code != http.StatusOK {
		t.Fatalf("读写 Key 写入失败: %d %s", response.Code, response.Body.String())
	}
	userFS, err := fixture.app.UserFSFor(context.Background(), fixture.memberUser, vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	if err != nil {
		t.Fatalf("创建 UserFS 失败: %v", err)
	}
	info, err := userFS.Stat(context.Background(), "/home/member/probe.txt")
	if err != nil {
		t.Fatalf("通过 VFS 读取写入文件失败: %v", err)
	}
	if info.Size != int64(len("hello")) {
		t.Fatalf("写入大小 %d，期望 %d", info.Size, len("hello"))
	}
}

func TestReadKeyCannotExpandListOnlyUserToDownload(t *testing.T) {
	fixture := newKeyFixture(t)
	fixture.memberUser.Permissions = vfs.PermList.String()
	if err := fixture.app.DB.Model(&store.User{}).Where("id = ?", fixture.memberUser.ID).Update("permissions", fixture.memberUser.Permissions).Error; err != nil {
		t.Fatalf("限制普通用户权限失败: %v", err)
	}
	if err := fixture.app.DB.Model(&store.Mount{}).Where("kind = ?", store.MountHome).Update("require_grant", false).Error; err != nil {
		t.Fatalf("开放测试 home 挂载失败: %v", err)
	}
	if err := fixture.app.VFS.Reload(context.Background()); err != nil {
		t.Fatalf("重新加载挂载失败: %v", err)
	}
	memberFS, err := fixture.app.UserFSFor(context.Background(), fixture.memberUser, vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	if err != nil {
		t.Fatalf("创建普通用户 UserFS 失败: %v", err)
	}
	if err := memberFS.MkdirAll(context.Background(), "/home/member"); err != nil {
		t.Fatalf("创建普通用户 home 目录失败: %v", err)
	}
	if err := fixture.app.DB.Model(&store.User{}).Where("id = ?", fixture.memberUser.ID).Update("permissions", "*").Error; err != nil {
		t.Fatalf("临时恢复普通用户权限失败: %v", err)
	}
	fixture.memberUser.Permissions = "*"
	memberFS, err = fixture.app.UserFSFor(context.Background(), fixture.memberUser, vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	if err != nil {
		t.Fatalf("恢复后创建普通用户 UserFS 失败: %v", err)
	}
	writer, err := memberFS.Create(context.Background(), "/home/member/list-only.txt", vfs.CreateOptions{Overwrite: true})
	if err != nil {
		t.Fatalf("创建测试文件失败: %v", err)
	}
	if _, err := writer.Write([]byte("secret")); err != nil {
		_ = writer.Abort()
		t.Fatalf("写入测试文件失败: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("关闭测试文件失败: %v", err)
	}
	fixture.memberUser.Permissions = vfs.PermList.String()
	if err := fixture.app.DB.Model(&store.User{}).Where("id = ?", fixture.memberUser.ID).Update("permissions", fixture.memberUser.Permissions).Error; err != nil {
		t.Fatalf("再次限制普通用户权限失败: %v", err)
	}

	readKey := createKey(t, fixture, fixture.memberToken, "list only read", ScopeRead)
	response := performKeyRequest(t, fixture, http.MethodGet, "/api/v1/fs/list?path=/home/member", "", readKey.Token, "")
	if response.Code != http.StatusOK {
		t.Fatalf("list-only 用户的 read key 无法列目录: %d %s", response.Code, response.Body.String())
	}
	assertKeyError(t, performKeyRequest(t, fixture, http.MethodGet, "/api/v1/fs/download?path=/home/member/list-only.txt", "", readKey.Token, ""), http.StatusForbidden, errs.CodePermissionDenied)

	identity, err := fixture.module.authenticate(httptest.NewRequest(http.MethodGet, "/api/v1/fs/download", nil))
	if err != nil {
		t.Fatalf("无 Key 请求不应认证: %v", err)
	}
	if identity != nil {
		t.Fatalf("无 Key 请求返回了身份: %+v", identity)
	}
	request := httptest.NewRequest(http.MethodGet, "/api/v1/fs/download", nil)
	request.Header.Set("X-API-Key", readKey.Token)
	identity, err = fixture.module.authenticate(request)
	if err != nil {
		t.Fatalf("API Key 认证失败: %v", err)
	}
	if got := vfs.ParsePerms(identity.User.Permissions); got.Has(vfs.PermDownload) || !got.Has(vfs.PermList) {
		t.Fatalf("read key 扩张了原用户权限: %s", got.String())
	}
}

func TestKeyCRUDRevokeAndOwnership(t *testing.T) {
	fixture := newKeyFixture(t)
	created := createKey(t, fixture, fixture.memberToken, "before", ScopeRead)

	listResponse := performKeyRequest(t, fixture, http.MethodGet, "/api/v1/apikeys", fixture.memberToken, "", "")
	if listResponse.Code != http.StatusOK {
		t.Fatalf("列出 API Key 失败: %d %s", listResponse.Code, listResponse.Body.String())
	}
	var list httpx.List[keyView]
	if err := json.Unmarshal(listResponse.Body.Bytes(), &list); err != nil {
		t.Fatalf("解析列表失败: %v", err)
	}
	if list.Total != 1 || len(list.Items) != 1 {
		t.Fatalf("列表数量错误: %+v", list)
	}

	updateResponse := performKeyRequest(t, fixture, http.MethodPatch, "/api/v1/apikeys/"+strconvUint(created.ID), fixture.memberToken, "", `{"name":"after","scope":"write"}`)
	if updateResponse.Code != http.StatusOK {
		t.Fatalf("更新 API Key 失败: %d %s", updateResponse.Code, updateResponse.Body.String())
	}
	var updated keyView
	if err := json.Unmarshal(updateResponse.Body.Bytes(), &updated); err != nil {
		t.Fatalf("解析更新响应失败: %v", err)
	}
	if updated.Name != "after" || updated.Scope != ScopeWrite {
		t.Fatalf("更新结果错误: %+v", updated)
	}

	adminKey := createKey(t, fixture, fixture.adminToken, "admin", ScopeRead)
	assertKeyError(t, performKeyRequest(t, fixture, http.MethodGet, "/api/v1/apikeys/"+strconvUint(adminKey.ID), fixture.memberToken, "", ""), http.StatusNotFound, errs.CodeNotFound)

	revokeResponse := performKeyRequest(t, fixture, http.MethodPost, "/api/v1/apikeys/"+strconvUint(created.ID)+"/revoke", fixture.memberToken, "", "")
	if revokeResponse.Code != http.StatusNoContent {
		t.Fatalf("撤销 API Key 失败: %d %s", revokeResponse.Code, revokeResponse.Body.String())
	}
	assertKeyError(t, performKeyRequest(t, fixture, http.MethodGet, "/api/v1/fs/scope-probe", "", created.Token, ""), http.StatusUnauthorized, errs.CodeUnauthorized)

	deleteResponse := performKeyRequest(t, fixture, http.MethodDelete, "/api/v1/apikeys/"+strconvUint(created.ID), fixture.memberToken, "", "")
	if deleteResponse.Code != http.StatusNoContent {
		t.Fatalf("删除 API Key 失败: %d %s", deleteResponse.Code, deleteResponse.Body.String())
	}
}

func strconvUint(value uint) string {
	return strconv.FormatUint(uint64(value), 10)
}
