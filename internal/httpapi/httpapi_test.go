package httpapi_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/coretest"
	"filebrowser/internal/httpapi"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

const apiTestPassword = "Httpapi-test-2026"

type apiHarness struct {
	app    *core.App
	router http.Handler
}

func newHarness(t *testing.T) (*apiHarness, *store.User, *store.User) {
	t.Helper()
	app := coretest.New(t)
	ctx := context.Background()
	admin := &store.User{Username: "root", Role: store.RoleAdmin}
	member := &store.User{Username: "member", Role: store.RoleUser}
	for _, u := range []*store.User{admin, member} {
		if err := app.Auth.CreateLocalUser(ctx, u, apiTestPassword); err != nil {
			t.Fatal(err)
		}
	}
	if err := httpapi.New().Init(app); err != nil {
		t.Fatal(err)
	}
	return &apiHarness{app: app, router: app.Router}, admin, member
}

func (h *apiHarness) send(t *testing.T, method, endpoint, token, body string, headers map[string]string) *http.Response {
	t.Helper()
	req := httptest.NewRequest(method, endpoint, strings.NewReader(body))
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	if strings.HasPrefix(strings.TrimSpace(body), "{") {
		req.Header.Set("Content-Type", "application/json")
	} else if body != "" {
		req.Header.Set("Content-Type", "text/plain")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return httptest.NewRecorder().Result()
}

func (h *apiHarness) request(t *testing.T, method, endpoint, token, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, endpoint, strings.NewReader(body))
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	if strings.HasPrefix(strings.TrimSpace(body), "{") {
		req.Header.Set("Content-Type", "application/json")
	} else if body != "" {
		req.Header.Set("Content-Type", "text/plain")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	return rec
}

func (h *apiHarness) login(t *testing.T, username string) string {
	t.Helper()
	payload, err := json.Marshal(map[string]string{"username": username, "password": apiTestPassword})
	if err != nil {
		t.Fatal(err)
	}
	rec := h.request(t, http.MethodPost, "/api/v1/auth/login", "", string(payload), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("登录失败 %d: %s", rec.Code, rec.Body.String())
	}
	var result auth.LoginResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result.Token
}

func (h *apiHarness) makeDir(t *testing.T, token, path string) {
	t.Helper()
	body, err := json.Marshal(map[string]string{"path": path})
	if err != nil {
		t.Fatal(err)
	}
	rec := h.request(t, http.MethodPost, "/api/v1/fs/mkdir", token, string(body), nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建目录失败 %d: %s", rec.Code, rec.Body.String())
	}
}

func (h *apiHarness) homePath(t *testing.T, token string) string {
	t.Helper()
	rec := h.request(t, http.MethodGet, "/api/v1/fs/mounts", token, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("读取挂载失败 %d: %s", rec.Code, rec.Body.String())
	}
	var response struct {
		Items []struct {
			Path string `json:"path"`
			Kind string `json:"kind"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	for _, mount := range response.Items {
		if mount.Kind == "home" {
			return mount.Path
		}
	}
	t.Fatal("未找到 home 挂载")
	return ""
}

func TestAuthAndSessionRevocation(t *testing.T) {
	h, _, member := newHarness(t)
	token := h.login(t, member.Username)
	rec := h.request(t, http.MethodGet, "/api/v1/auth/me", token, "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"username":"member"`) {
		t.Fatalf("me 响应异常 %d: %s", rec.Code, rec.Body.String())
	}
	rec = h.request(t, http.MethodGet, "/api/v1/admin/users", token, "", nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("普通用户访问管理端应 403，实际 %d", rec.Code)
	}
	rec = h.request(t, http.MethodGet, "/api/v1/fs/list?path=/home", "", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("匿名访问应 401，实际 %d", rec.Code)
	}
	change, err := json.Marshal(map[string]string{"old_password": apiTestPassword, "new_password": "Changed-Httpapi-2026"})
	if err != nil {
		t.Fatal(err)
	}
	rec = h.request(t, http.MethodPut, "/api/v1/auth/password", token, string(change), nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("自助改密失败 %d: %s", rec.Code, rec.Body.String())
	}
	rec = h.request(t, http.MethodGet, "/api/v1/auth/me", token, "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("改密后旧 token 应失效，实际 %d", rec.Code)
	}
}

func TestAnonymousDiscoveryAndCookieCSRF(t *testing.T) {
	h, _, _ := newHarness(t)
	for _, endpoint := range []string{"/api/v1/auth/providers", "/api/v1/system/info"} {
		rec := h.request(t, http.MethodGet, endpoint, "", "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("匿名访问 %s 应 200，实际 %d: %s", endpoint, rec.Code, rec.Body.String())
		}
	}
	token := h.login(t, "root")
	cookieRequest := func(header string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
		req.AddCookie(&http.Cookie{Name: "fb_token", Value: token})
		if header != "" {
			req.Header.Set("X-Requested-With", header)
		}
		rec := httptest.NewRecorder()
		h.router.ServeHTTP(rec, req)
		return rec
	}
	if rec := cookieRequest(""); rec.Code != http.StatusForbidden {
		t.Fatalf("Cookie 登出缺少 CSRF 头应 403，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if rec := cookieRequest("XMLHttpRequest"); rec.Code != http.StatusNoContent {
		t.Fatalf("Cookie 登出携带 CSRF 头应 204，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if rec := h.request(t, http.MethodPost, "/api/v1/auth/logout", "", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("匿名登出应 401，实际 %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAdminRejectsPasswordHashAndRevokesDisabledSession(t *testing.T) {
	h, _, member := newHarness(t)
	adminToken := h.login(t, "root")
	memberToken := h.login(t, member.Username)
	payload := map[string]any{"username": "evil", "password": apiTestPassword, "password_hash": "$argon2id$v=19$..."}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	rec := h.request(t, http.MethodPost, "/api/v1/admin/users", adminToken, string(body), nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("任意密码哈希必须拒绝，实际 %d: %s", rec.Code, rec.Body.String())
	}
	update := `{"status":"disabled"}`
	rec = h.request(t, http.MethodPatch, "/api/v1/admin/users/2", adminToken, update, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("禁用用户失败 %d: %s", rec.Code, rec.Body.String())
	}
	rec = h.request(t, http.MethodGet, "/api/v1/auth/me", memberToken, "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("禁用后旧 token 应失效，实际 %d", rec.Code)
	}
	secret := `{"key":"auth.jwt_secret","value":"forged"}`
	rec = h.request(t, http.MethodPut, "/api/v1/admin/settings", adminToken, secret, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("敏感设置必须禁止修改，实际 %d", rec.Code)
	}
	secretValue := "smtp-test-password"
	settingPayload, err := json.Marshal(map[string]any{
		"key": "smtp.password", "value": secretValue, "secret": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	rec = h.request(t, http.MethodPut, "/api/v1/admin/settings", adminToken, string(settingPayload), nil)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), secretValue) {
		t.Fatalf("密文设置不应回显明文，实际 %d: %s", rec.Code, rec.Body.String())
	}
	rec = h.request(t, http.MethodGet, "/api/v1/admin/settings/smtp.password", adminToken, "", nil)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), secretValue) || !strings.Contains(rec.Body.String(), sensitivePlaceholderForTest) {
		t.Fatalf("密文设置读取应掩码，实际 %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAdminCanClearUserAndGroupQuotas(t *testing.T) {
	h, _, member := newHarness(t)
	token := h.login(t, "root")
	userPath := "/api/v1/admin/users/" + strconv.FormatUint(uint64(member.ID), 10)
	rec := h.request(t, http.MethodPatch, userPath, token,
		`{"quota_bytes":1048576,"quota_files":8}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("设置用户配额失败 %d: %s", rec.Code, rec.Body.String())
	}
	var user store.User
	if err := json.Unmarshal(rec.Body.Bytes(), &user); err != nil {
		t.Fatal(err)
	}
	if user.QuotaBytes != 1048576 || user.QuotaFiles != 8 {
		t.Fatalf("用户配额未保存: %+v", user)
	}
	rec = h.request(t, http.MethodPatch, userPath, token,
		`{"quota_bytes":0,"quota_files":0}`, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"quota_bytes":0`) ||
		!strings.Contains(rec.Body.String(), `"quota_files":0`) {
		t.Fatalf("用户配额未清零 %d: %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &user); err != nil {
		t.Fatal(err)
	}
	if user.QuotaBytes != 0 || user.QuotaFiles != 0 {
		t.Fatalf("用户配额清零失败: %+v", user)
	}

	rec = h.request(t, http.MethodPost, "/api/v1/admin/groups", token,
		`{"name":"quota-group","gid":4321,"quota_bytes":4096,"quota_files":3}`, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建组配额失败 %d: %s", rec.Code, rec.Body.String())
	}
	var group store.Group
	if err := json.Unmarshal(rec.Body.Bytes(), &group); err != nil {
		t.Fatal(err)
	}
	if group.QuotaBytes != 4096 || group.QuotaFiles != 3 {
		t.Fatalf("组配额未保存: %+v", group)
	}
	groupPath := "/api/v1/admin/groups/" + strconv.FormatUint(uint64(group.ID), 10)
	rec = h.request(t, http.MethodPatch, groupPath, token,
		`{"quota_bytes":0,"quota_files":0}`, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"quota_bytes":0`) ||
		!strings.Contains(rec.Body.String(), `"quota_files":0`) {
		t.Fatalf("组配额未清零 %d: %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &group); err != nil {
		t.Fatal(err)
	}
	if group.QuotaBytes != 0 || group.QuotaFiles != 0 {
		t.Fatalf("组配额清零失败: %+v", group)
	}

	if rec := h.request(t, http.MethodPatch, userPath, token, `{"quota_bytes":-1}`, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("用户负配额应拒绝，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if rec := h.request(t, http.MethodPatch, groupPath, token, `{"quota_files":-1}`, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("组负配额应拒绝，实际 %d: %s", rec.Code, rec.Body.String())
	}
}

const sensitivePlaceholderForTest = "******"

func TestFileOperationsRespectPermissionsAndPreconditions(t *testing.T) {
	h, _, member := newHarness(t)
	token := h.login(t, member.Username)
	home := h.homePath(t, token)
	h.makeDir(t, token, home+"/member")
	fsys := h.app.VFS.For(context.Background(), vfs.NewPrincipal(member, nil), vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	writer, err := fsys.Create(context.Background(), home+"/member/report.txt", vfs.CreateOptions{Size: 12})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte("0123456789AB")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	query := url.Values{"path": {home + "/member/report.txt"}}
	rec := h.request(t, http.MethodGet, "/api/v1/fs/download?"+query.Encode(), token, "", map[string]string{"Range": "bytes=2-5"})
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "2345" {
		t.Fatalf("Range 下载失败 %d: %q", rec.Code, rec.Body.String())
	}
	rec = h.request(t, http.MethodGet, "/api/v1/fs/download?"+query.Encode(), token, "", map[string]string{"Range": "bytes=100-200"})
	if rec.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("越界 Range 应 416，实际 %d", rec.Code)
	}
	rec = h.request(t, http.MethodGet, "/api/v1/fs/content?"+query.Encode(), token, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("读取文本失败 %d: %s", rec.Code, rec.Body.String())
	}
	var content struct {
		ETag string `json:"etag"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &content); err != nil {
		t.Fatal(err)
	}
	edit := `{"content":"new body"}`
	rec = h.request(t, http.MethodPut, "/api/v1/fs/content?"+query.Encode(), token, edit, map[string]string{"If-Match": content.ETag})
	if rec.Code != http.StatusOK {
		t.Fatalf("If-Match 编辑失败 %d: %s", rec.Code, rec.Body.String())
	}
	rec = h.request(t, http.MethodPut, "/api/v1/fs/content?"+query.Encode(), token, edit, map[string]string{"If-Match": content.ETag})
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("旧 ETag 应 412，实际 %d", rec.Code)
	}
	resolved, err := fsys.Resolve(context.Background(), home+"/member/report.txt")
	if err != nil || resolved.Mount == nil {
		t.Fatalf("解析锁路径失败: %v", err)
	}
	lockSum := sha256.Sum256([]byte(strconv.FormatUint(uint64(resolved.Mount.StorageID), 10) + "\x00" + resolved.BackendPath))
	lease, ok, err := h.app.Locker.TryLock(context.Background(),
		"httpapi.content."+hex.EncodeToString(lockSum[:]), 10*time.Second)
	if err != nil || !ok {
		t.Fatalf("占用文件锁失败: ok=%v err=%v", ok, err)
	}
	rec = h.request(t, http.MethodPut, "/api/v1/fs/content?"+query.Encode(), token, edit, map[string]string{"If-Match": "*"})
	if rec.Code != http.StatusLocked {
		t.Fatalf("文件锁冲突应 423，实际 %d: %s", rec.Code, rec.Body.String())
	}
	setPerms := func(perms string) {
		if err := h.app.DB.Model(member).Update("permissions", perms).Error; err != nil {
			t.Fatal(err)
		}
	}
	before := member.Permissions
	setPerms("download")
	rec = h.request(t, http.MethodPut, "/api/v1/fs/content?"+query.Encode(), token, edit, map[string]string{"If-Match": "*"})
	setPerms(before)
	_ = lease.Unlock(context.Background())
	if rec.Code != http.StatusForbidden {
		t.Fatalf("无写权限时锁被占用应仍为 403，实际 %d: %s", rec.Code, rec.Body.String())
	}
	rec = h.request(t, http.MethodPut, "/api/v1/fs/content?path="+url.QueryEscape("/public/injected.txt"), token, edit, map[string]string{"If-Match": "*"})
	if rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound {
		t.Fatalf("只读空间写入应被拒绝，实际 %d", rec.Code)
	}
	rec = h.request(t, http.MethodGet, "/api/v1/fs/download?path="+url.QueryEscape(home+"/member"), token, "", nil)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/zip") {
		t.Fatalf("目录打包失败 %d", rec.Code)
	}
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	if len(zr.File) == 0 {
		t.Fatal("zip 中没有文件")
	}
}

func TestSmallUploadAndSensitiveStorageConfig(t *testing.T) {
	h, _, member := newHarness(t)
	adminToken := h.login(t, "root")
	memberToken := h.login(t, member.Username)
	home := h.homePath(t, memberToken)
	h.makeDir(t, memberToken, home+"/member")
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("file", "notes.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, "uploaded content"); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/fs/upload?path="+url.QueryEscape(home+"/member"), strings.NewReader(body.String()))
	req.Header.Set("Authorization", "Bearer "+memberToken)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("上传失败 %d: %s", rec.Code, rec.Body.String())
	}
	rec = h.request(t, http.MethodGet, "/api/v1/fs/content?path="+url.QueryEscape(home+"/member/notes.txt"), memberToken, "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "uploaded content") {
		t.Fatalf("上传内容不可读 %d: %s", rec.Code, rec.Body.String())
	}
	rec = h.request(t, http.MethodGet, "/api/v1/fs/hash?path="+url.QueryEscape(home+"/member/notes.txt"), memberToken, "", nil)
	sum := sha256.Sum256([]byte("uploaded content"))
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(rec.Body.String(), hex.EncodeToString(sum[:])) {
		t.Fatalf("文件摘要响应异常 %d: %s", rec.Code, rec.Body.String())
	}
	const accessKey = "AKIAEXAMPLE"
	const secretKey = "top-secret-value"
	const sessionToken = "temporary-value"
	createPayload, err := json.Marshal(map[string]any{
		"name": "s3", "type": "s3",
		"config": map[string]any{
			"endpoint": "s3.example.com", "bucket": "files",
			"access_key": accessKey, "secret_key": secretKey, "session_token": sessionToken,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	create := string(createPayload)
	rec = h.request(t, http.MethodPost, "/api/v1/admin/storages", adminToken, create, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建 S3 存储失败 %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), secretKey) || strings.Contains(rec.Body.String(), sessionToken) ||
		strings.Contains(rec.Body.String(), accessKey) || strings.Contains(rec.Body.String(), "storage.2.") ||
		strings.Contains(rec.Body.String(), "_ref") {
		t.Fatalf("敏感配置明文或设置键被回显: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"access_key_configured":true`) ||
		!strings.Contains(rec.Body.String(), `"secret_key_configured":true`) ||
		!strings.Contains(rec.Body.String(), `"session_token_configured":true`) {
		t.Fatalf("未返回敏感配置状态: %s", rec.Body.String())
	}
	stored, err := h.app.Store.GetStorage(context.Background(), 2)
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := stored.Config.Decode(&cfg); err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg["secret_key"]; ok {
		t.Fatal("secret_key 明文落库")
	}
	ref, ok := cfg["secret_key_ref"].(string)
	if !ok || ref != "storage.2.secret_key" {
		t.Fatalf("未保存 secret_key_ref: %v", cfg)
	}
	accessRef, ok := cfg["access_key_ref"].(string)
	if !ok || accessRef != "storage.2.access_key" {
		t.Fatalf("未保存 access_key_ref: %v", cfg)
	}
	sessionRef, ok := cfg["session_token_ref"].(string)
	if !ok || sessionRef != "storage.2.session_token" {
		t.Fatalf("未保存 session_token_ref: %v", cfg)
	}
	secret, ok, err := h.app.Settings.Secret(ref)
	if err != nil || !ok || secret != secretKey {
		t.Fatalf("密文引用不可读: ok=%v err=%v", ok, err)
	}
	if access, ok, err := h.app.Settings.Secret(accessRef); err != nil || !ok || access != accessKey {
		t.Fatalf("access_key 密文引用不可读: ok=%v err=%v", ok, err)
	}
	if token, ok, err := h.app.Settings.Secret(sessionRef); err != nil || !ok || token != sessionToken {
		t.Fatalf("session_token 密文引用不可读: ok=%v err=%v", ok, err)
	}
	maskedUpdate, err := json.Marshal(map[string]any{
		"config": map[string]any{"secret_key": sensitivePlaceholderForTest},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec = h.request(t, http.MethodPatch, "/api/v1/admin/storages/2", adminToken, string(maskedUpdate), nil)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "storage.2.") {
		t.Fatalf("掩码更新应保留 ref 且不回显，实际 %d: %s", rec.Code, rec.Body.String())
	}
	stored, err = h.app.Store.GetStorage(context.Background(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := stored.Config.Decode(&cfg); err != nil {
		t.Fatal(err)
	}
	if cfg["secret_key_ref"] != "storage.2.secret_key" || cfg["access_key_ref"] != "storage.2.access_key" {
		t.Fatalf("掩码更新破坏了已有引用: %v", cfg)
	}
}
