package share_test

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/coretest"
	"filebrowser/internal/modules/share"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

type fixture struct {
	app    *core.App
	admin  *auth.Identity
	member *auth.Identity
	other  *auth.Identity
	group  *store.Group
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	a := coretest.New(t)
	ctx := context.Background()
	adminUser := &store.User{Username: "admin", Role: store.RoleAdmin}
	memberUser := &store.User{Username: "member", Email: "member@example.com"}
	otherUser := &store.User{Username: "other", Email: "other@example.com"}
	for name, u := range map[string]*store.User{
		"admin": adminUser, "member": memberUser, "other": otherUser,
	} {
		if err := a.Auth.CreateLocalUser(ctx, u, "Passw0rd-"+name+"-123"); err != nil {
			t.Fatalf("创建用户 %s: %v", name, err)
		}
	}
	group := &store.Group{Name: "demo"}
	if err := a.Store.CreateGroup(ctx, group); err != nil {
		t.Fatalf("创建组: %v", err)
	}
	if err := a.Store.AddUserToGroup(ctx, store.UserGroup{UserID: memberUser.ID, GroupID: group.ID, IsAdmin: true}); err != nil {
		t.Fatalf("加入组: %v", err)
	}
	if err := a.Store.AddUserToGroup(ctx, store.UserGroup{UserID: otherUser.ID, GroupID: group.ID}); err != nil {
		t.Fatalf("普通成员加入组: %v", err)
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
	if err := share.New().Init(a); err != nil {
		t.Fatalf("初始化分享模块: %v", err)
	}
	return &fixture{app: a, admin: admin, member: member, other: other, group: group}
}

func writeFile(t *testing.T, a *core.App, who *auth.Identity, virtualPath string, content string) {
	t.Helper()
	ufs, err := a.UserFSFor(context.Background(), who.User, vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	if err != nil {
		t.Fatalf("创建 UserFS: %v", err)
	}
	w, err := ufs.Create(context.Background(), virtualPath, vfs.CreateOptions{MkdirAll: true})
	if err != nil {
		t.Fatalf("创建 %s: %v", virtualPath, err)
	}
	if _, err := io.WriteString(w, content); err != nil {
		_ = w.Abort()
		t.Fatalf("写入 %s: %v", virtualPath, err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("关闭 %s: %v", virtualPath, err)
	}
}

func homePath(who *auth.Identity, rel string) string {
	return "/home/" + who.User.Username + "/" + strings.TrimPrefix(rel, "/")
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
	req.RemoteAddr = "127.0.0.1:34567"
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if who != nil {
		token, err := a.Auth.IssueSession(context.Background(), who.User, auth.LoginAttempt{Username: who.User.Username})
		if err != nil {
			t.Fatalf("签发测试会话: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+token.Token)
		req = req.WithContext(auth.WithIdentity(req.Context(), who))
	}
	rec := httptest.NewRecorder()
	a.Router.ServeHTTP(rec, req)
	return rec
}

func createLink(t *testing.T, f *fixture, who *auth.Identity, body map[string]any) (token string, response map[string]any) {
	t.Helper()
	rec := request(t, f.app, who, http.MethodPost, "/api/v1/shares", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建分享失败: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	token, _ = response["token"].(string)
	if token == "" {
		t.Fatalf("响应缺少 token: %s", rec.Body.String())
	}
	return token, response
}

func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析错误响应: %v (%s)", err, rec.Body.String())
	}
	return body.Error.Code
}

func publicRequest(t *testing.T, a *core.App, method, target string, body any, cookie *http.Cookie) *httptest.ResponseRecorder {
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
	req.RemoteAddr = "127.0.0.1:34567"
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	a.Router.ServeHTTP(rec, req)
	return rec
}

func publicUploadRequest(t *testing.T, a *core.App, target, filename, content string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, content); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, target, &body)
	req.RemoteAddr = "127.0.0.1:34567"
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	a.Router.ServeHTTP(rec, req)
	return rec
}

func authCookie(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatalf("认证响应没有 Cookie: %s", rec.Body.String())
	}
	return cookies[0]
}

func TestPublicLinkReadDownloadScopeAndPassword(t *testing.T) {
	f := newFixture(t)
	writeFile(t, f.app, f.member, homePath(f.member, "shared/file.txt"), "shared")
	writeFile(t, f.app, f.member, homePath(f.member, "secret.txt"), "secret")
	writeFile(t, f.app, f.member, homePath(f.member, "shared/more.txt"), "more")

	token, created := createLink(t, f, f.member, map[string]any{
		"path": homePath(f.member, "shared"), "mode": "read_only", "max_downloads": 1,
	})
	if created["url"] == "" {
		t.Fatalf("创建响应缺少 url: %v", created)
	}
	info := publicRequest(t, f.app, http.MethodGet, "/api/v1/s/"+token+"/info", nil, nil)
	if info.Code != http.StatusOK {
		t.Fatalf("info status=%d body=%s", info.Code, info.Body.String())
	}
	list := publicRequest(t, f.app, http.MethodGet, "/api/v1/s/"+token+"/list", nil, nil)
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), "file.txt") {
		t.Fatalf("公开列表失败: status=%d body=%s", list.Code, list.Body.String())
	}
	// 替换 URL 中的占位 token，验证真实 token 路由。
	info = publicRequest(t, f.app, http.MethodGet, "/api/v1/s/"+token+"/info", nil, nil)
	list = publicRequest(t, f.app, http.MethodGet, "/api/v1/s/"+token+"/list", nil, nil)
	if info.Code != http.StatusOK || list.Code != http.StatusOK {
		t.Fatalf("真实 token 路由失败: info=%d/%s list=%d/%s", info.Code, info.Body.String(), list.Code, list.Body.String())
	}
	isolation := publicRequest(t, f.app, http.MethodGet, "/api/v1/s/"+token+"/list?path=/../secret.txt", nil, nil)
	if isolation.Code != http.StatusBadRequest || errorCode(t, isolation) != "invalid_path" {
		t.Fatalf("Scope 越界未被拒绝: status=%d body=%s", isolation.Code, isolation.Body.String())
	}
	download := publicRequest(t, f.app, http.MethodGet, "/api/v1/s/"+token+"/download?path=/file.txt", nil, nil)
	if download.Code != http.StatusOK || download.Body.String() != "shared" {
		t.Fatalf("下载失败: status=%d body=%q", download.Code, download.Body.String())
	}
	limited := publicRequest(t, f.app, http.MethodGet, "/api/v1/s/"+token+"/download?path=/file.txt", nil, nil)
	if limited.Code != http.StatusGone || errorCode(t, limited) != "download_limit_reached" {
		t.Fatalf("下载上限未生效: status=%d body=%s", limited.Code, limited.Body.String())
	}

	writeFile(t, f.app, f.member, homePath(f.member, "shared/private.txt"), "private")
	protectedToken, _ := createLink(t, f, f.member, map[string]any{
		"path": homePath(f.member, "shared"), "mode": "read_only", "password": "Share-Pass-123",
	})
	protectedList := publicRequest(t, f.app, http.MethodGet, "/api/v1/s/"+protectedToken+"/list", nil, nil)
	if protectedList.Code != http.StatusUnauthorized {
		t.Fatalf("无密码访问未被拒绝: status=%d body=%s", protectedList.Code, protectedList.Body.String())
	}
	wrong := publicRequest(t, f.app, http.MethodPost, "/api/v1/s/"+protectedToken+"/auth", map[string]any{"password": "wrong"}, nil)
	if wrong.Code != http.StatusUnauthorized {
		t.Fatalf("错误密码未被拒绝: status=%d body=%s", wrong.Code, wrong.Body.String())
	}
	correct := publicRequest(t, f.app, http.MethodPost, "/api/v1/s/"+protectedToken+"/auth", map[string]any{"password": "Share-Pass-123"}, nil)
	if correct.Code != http.StatusOK {
		t.Fatalf("正确密码认证失败: status=%d body=%s", correct.Code, correct.Body.String())
	}
	protectedList = publicRequest(t, f.app, http.MethodGet, "/api/v1/s/"+protectedToken+"/list", nil, authCookie(t, correct))
	if protectedList.Code != http.StatusOK {
		t.Fatalf("认证后列表失败: status=%d body=%s", protectedList.Code, protectedList.Body.String())
	}
}

func TestPublicLinkIPAndAtomicDownloadLimit(t *testing.T) {
	f := newFixture(t)
	writeFile(t, f.app, f.member, homePath(f.member, "file.txt"), "0123456789")
	token, _ := createLink(t, f, f.member, map[string]any{
		"path": homePath(f.member, "file.txt"), "mode": "read_only", "ip_rules": "10.0.0.0/8", "max_downloads": 3,
	})
	denied := publicRequest(t, f.app, http.MethodGet, "/api/v1/s/"+token+"/info", nil, nil)
	if denied.Code != http.StatusForbidden {
		t.Fatalf("IP 限制未生效: status=%d body=%s", denied.Code, denied.Body.String())
	}

	// 改用本地 IP 创建另一个链接，并发请求验证 SQL 条件更新不会突破上限。
	token2, _ := createLink(t, f, f.member, map[string]any{
		"path": homePath(f.member, "file.txt"), "mode": "read_only", "max_downloads": 3,
	})
	var wg sync.WaitGroup
	statuses := make(chan int, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := publicRequest(t, f.app, http.MethodGet, "/api/v1/s/"+token2+"/download?path=/", nil, nil)
			statuses <- rec.Code
		}()
	}
	wg.Wait()
	close(statuses)
	ok := 0
	for status := range statuses {
		if status == http.StatusOK {
			ok++
		}
	}
	if ok != 3 {
		t.Fatalf("并发下载成功次数=%d，期望 3", ok)
	}
}

func TestEmailOTPRequiresSMTPAndVerifiesCode(t *testing.T) {
	f := newFixture(t)
	writeFile(t, f.app, f.member, homePath(f.member, "file.txt"), "otp")
	noSMTP := request(t, f.app, f.member, http.MethodPost, "/api/v1/shares", map[string]any{
		"path": homePath(f.member, "file.txt"), "mode": "read_only",
		"require_otp": true, "emails": []string{"member@example.com"},
	})
	if noSMTP.Code != http.StatusServiceUnavailable || errorCode(t, noSMTP) != "unavailable" {
		t.Fatalf("无 SMTP 配置未拒绝: status=%d body=%s", noSMTP.Code, noSMTP.Body.String())
	}

	server := startSMTP(t)
	defer server.Close()
	if err := f.app.Settings.Set(context.Background(), "events.smtp", map[string]any{
		"host": "127.0.0.1", "port": server.port, "from": "noreply@example.com",
		"allow_insecure": true, "timeout_seconds": 5,
	}); err != nil {
		t.Fatal(err)
	}
	token, _ := createLink(t, f, f.member, map[string]any{
		"path": homePath(f.member, "file.txt"), "mode": "read_only",
		"require_otp": true, "emails": []string{"member@example.com"},
	})
	sent := publicRequest(t, f.app, http.MethodPost, "/api/v1/s/"+token+"/otp", map[string]any{"email": "member@example.com"}, nil)
	if sent.Code != http.StatusOK {
		t.Fatalf("发送验证码失败: status=%d body=%s", sent.Code, sent.Body.String())
	}
	message := <-server.messages
	body := message
	if i := strings.Index(message, "\n\n"); i >= 0 {
		decoded, _ := io.ReadAll(quotedprintable.NewReader(strings.NewReader(message[i+2:])))
		body = string(decoded)
	}
	code := regexp.MustCompile(`验证码：([0-9]{6})`).FindStringSubmatch(body)
	if len(code) != 2 {
		t.Fatalf("邮件中没有验证码: %s", body)
	}
	cookie := authCookie(t, sent)
	verified := publicRequest(t, f.app, http.MethodPost, "/api/v1/s/"+token+"/auth",
		map[string]any{"email": "member@example.com", "code": code[1]}, cookie)
	if verified.Code != http.StatusOK {
		t.Fatalf("邮箱验证失败: status=%d body=%s", verified.Code, verified.Body.String())
	}
	verifyCookie := authCookie(t, verified)
	list := publicRequest(t, f.app, http.MethodGet, "/api/v1/s/"+token+"/list", nil, verifyCookie)
	if list.Code != http.StatusOK {
		t.Fatalf("验证后列表失败: status=%d body=%s", list.Code, list.Body.String())
	}
}

func TestPublicUploadHonorsModeAndOwnerPermissions(t *testing.T) {
	f := newFixture(t)
	dir := homePath(f.member, "writable")
	writeFile(t, f.app, f.member, dir+"/existing.txt", "existing")

	uploadToken, _ := createLink(t, f, f.member, map[string]any{
		"path": dir, "mode": "upload",
	})
	uploaded := publicUploadRequest(t, f.app, "/api/v1/s/"+uploadToken+"/upload?path=/", "new.txt", "uploaded")
	if uploaded.Code != http.StatusCreated || readPublicFile(t, f.app, f.member, dir+"/new.txt") != "uploaded" {
		t.Fatalf("上传链接写入失败: status=%d body=%s", uploaded.Code, uploaded.Body.String())
	}

	readOnlyToken, _ := createLink(t, f, f.member, map[string]any{
		"path": dir, "mode": "read_only",
	})
	denied := publicUploadRequest(t, f.app, "/api/v1/s/"+readOnlyToken+"/upload?path=/", "denied.txt", "denied")
	if denied.Code != http.StatusForbidden || errorCode(t, denied) != "forbidden" {
		t.Fatalf("只读链接允许上传: status=%d body=%s", denied.Code, denied.Body.String())
	}

	if err := f.app.Store.UpdateUserFields(context.Background(), f.member.User.ID, map[string]any{
		"permissions": "list,download,share",
	}); err != nil {
		t.Fatal(err)
	}
	restrictedUser, err := f.app.Store.GetUser(context.Background(), f.member.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	restricted, err := f.app.Auth.LoadIdentity(context.Background(), restrictedUser, auth.MethodBearer)
	if err != nil {
		t.Fatal(err)
	}
	notExpanded := request(t, f.app, restricted, http.MethodPost, "/api/v1/shares", map[string]any{
		"path": dir, "mode": "read_write",
	})
	if notExpanded.Code != http.StatusForbidden || errorCode(t, notExpanded) != "permission_denied" {
		t.Fatalf("公开链接扩张了 owner 写权限: status=%d body=%s", notExpanded.Code, notExpanded.Body.String())
	}
}

func readPublicFile(t *testing.T, a *core.App, who *auth.Identity, target string) string {
	t.Helper()
	ufs, err := a.UserFSFor(context.Background(), who.User, vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	if err != nil {
		t.Fatal(err)
	}
	reader, err := ufs.Open(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestPublicLinkExpiryUpdateAndRevocation(t *testing.T) {
	f := newFixture(t)
	target := homePath(f.member, "expiring.txt")
	writeFile(t, f.app, f.member, target, "expiring")
	past := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	rejected := request(t, f.app, f.member, http.MethodPost, "/api/v1/shares", map[string]any{
		"path": target, "mode": "read_only", "expires_at": past,
	})
	if rejected.Code != http.StatusBadRequest {
		t.Fatalf("过去时间未被拒绝: status=%d body=%s", rejected.Code, rejected.Body.String())
	}

	token, created := createLink(t, f, f.member, map[string]any{
		"path": target, "mode": "read_only",
		"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	})
	linkID, _ := created["id"].(string)
	clear := request(t, f.app, f.member, http.MethodPut, "/api/v1/shares/"+linkID, map[string]any{
		"clear_expires": true,
	})
	if clear.Code != http.StatusOK {
		t.Fatalf("清除过期时间失败: status=%d body=%s", clear.Code, clear.Body.String())
	}
	var saved share.Link
	if err := f.app.DB.First(&saved, "id = ?", linkID).Error; err != nil || saved.ExpiresAt != nil {
		t.Fatalf("清除过期时间未落库: expires=%v err=%v", saved.ExpiresAt, err)
	}
	if err := f.app.DB.Model(&share.Link{}).Where("id = ?", linkID).
		Update("expires_at", time.Now().Add(-time.Minute).UTC()).Error; err != nil {
		t.Fatal(err)
	}
	expired := publicRequest(t, f.app, http.MethodGet, "/api/v1/s/"+token+"/info", nil, nil)
	if expired.Code != http.StatusGone || errorCode(t, expired) != "link_expired" {
		t.Fatalf("过期链接未拒绝: status=%d body=%s", expired.Code, expired.Body.String())
	}

	if err := f.app.Store.UpdateUserFields(context.Background(), f.member.User.ID, map[string]any{
		"permissions": "none",
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.app.DB.Model(&share.Link{}).Where("id = ?", linkID).Update("expires_at", nil).Error; err != nil {
		t.Fatal(err)
	}
	revoked := publicRequest(t, f.app, http.MethodGet, "/api/v1/s/"+token+"/info", nil, nil)
	if revoked.Code != http.StatusForbidden || errorCode(t, revoked) != "permission_denied" {
		t.Fatalf("owner 权限撤销后链接仍可用: status=%d body=%s", revoked.Code, revoked.Body.String())
	}
}

func TestPublicDirectoryZipAndSymlinkEscape(t *testing.T) {
	f := newFixture(t)
	dir := homePath(f.member, "archive")
	writeFile(t, f.app, f.member, dir+"/nested/file.txt.txt", "zip-content")
	writeFile(t, f.app, f.member, homePath(f.member, "outside.txt"), "outside")
	physicalDir := filepath.Join(f.app.Cfg.Storage.Root, "home", f.member.User.Username, "archive")
	if err := os.Symlink("../outside.txt", filepath.Join(physicalDir, "leak")); err != nil {
		t.Fatal(err)
	}
	token, _ := createLink(t, f, f.member, map[string]any{"path": dir, "mode": "read_only"})
	archive := publicRequest(t, f.app, http.MethodGet, "/api/v1/s/"+token+"/download?path=/", nil, nil)
	if archive.Code != http.StatusOK || !strings.HasPrefix(archive.Header().Get("Content-Type"), "application/zip") {
		t.Fatalf("目录 ZIP 下载失败: status=%d type=%q body=%s", archive.Code, archive.Header().Get("Content-Type"), archive.Body.String())
	}
	info := publicRequest(t, f.app, http.MethodGet, "/api/v1/s/"+token+"/info", nil, nil)
	if info.Code != http.StatusOK || strings.Contains(info.Body.String(), "allowed_emails") {
		t.Fatalf("公开 info 泄露邮箱白名单或不可用: status=%d body=%s", info.Code, info.Body.String())
	}
	zr, err := zip.NewReader(bytes.NewReader(archive.Body.Bytes()), int64(archive.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, file := range zr.File {
		if strings.HasSuffix(file.Name, "nested/file.txt.txt") {
			found = true
		}
		if strings.HasSuffix(file.Name, "leak") {
			t.Fatalf("ZIP 包含越界符号链接: %s", file.Name)
		}
	}
	if !found {
		t.Fatalf("ZIP 缺少目录内文件: %+v", zr.File)
	}
	leak := publicRequest(t, f.app, http.MethodGet, "/api/v1/s/"+token+"/download?path=/leak", nil, nil)
	if leak.Code == http.StatusOK || strings.Contains(leak.Body.String(), "outside") {
		t.Fatalf("公开 Scope 经符号链接逃逸: status=%d body=%q", leak.Code, leak.Body.String())
	}
}

type smtpServer struct {
	ln       net.Listener
	port     int
	messages chan string
	done     chan struct{}
}

func startSMTP(t *testing.T) *smtpServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	s := &smtpServer{ln: ln, port: port, messages: make(chan string, 1), done: make(chan struct{})}
	go func() {
		defer close(s.done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.handle(conn)
		}
	}()
	return s
}

func (s *smtpServer) Close() {
	_ = s.ln.Close()
	<-s.done
}

func (s *smtpServer) handle(conn net.Conn) {
	defer conn.Close()
	_, _ = io.WriteString(conn, "220 localhost ESMTP\r\n")
	reader := bufio.NewReader(conn)
	var data strings.Builder
	inData := false
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if inData {
			if trimmed == "." {
				inData = false
				select {
				case s.messages <- data.String():
				default:
				}
				_, _ = io.WriteString(conn, "250 queued\r\n")
			} else {
				data.WriteString(strings.TrimPrefix(trimmed, ".."))
				data.WriteByte('\n')
			}
			continue
		}
		upper := strings.ToUpper(trimmed)
		switch {
		case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
			_, _ = io.WriteString(conn, "250-localhost\r\n250 PIPELINING\r\n")
		case strings.HasPrefix(upper, "MAIL FROM"), strings.HasPrefix(upper, "RCPT TO"):
			_, _ = io.WriteString(conn, "250 ok\r\n")
		case upper == "DATA":
			inData = true
			data.Reset()
			_, _ = io.WriteString(conn, "354 send data\r\n")
		case upper == "QUIT":
			_, _ = io.WriteString(conn, "221 bye\r\n")
			return
		default:
			_, _ = io.WriteString(conn, "250 ok\r\n")
		}
	}
}

func TestInternalShareToUserAndGroup(t *testing.T) {
	f := newFixture(t)
	writeFile(t, f.app, f.member, homePath(f.member, "source.txt"), "internal")

	rec := request(t, f.app, f.member, http.MethodPost, "/api/v1/shares/internal", map[string]any{
		"paths": []string{homePath(f.member, "source.txt")}, "target": "user", "target_id": f.other.User.ID,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("用户共享失败: status=%d body=%s", rec.Code, rec.Body.String())
	}
	otherFS, err := f.app.UserFSFor(context.Background(), f.other.User, vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	if err != nil {
		t.Fatal(err)
	}
	rc, err := otherFS.Open(context.Background(), homePath(f.other, "source.txt"))
	if err != nil {
		t.Fatalf("目标用户读取共享文件: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "internal" {
		t.Fatalf("共享内容=%q", got)
	}
	var listed struct {
		Items []struct {
			ID uint `json:"id"`
		} `json:"items"`
	}
	list := request(t, f.app, f.other, http.MethodGet, "/api/v1/shares/internal", nil)
	if list.Code != http.StatusOK || json.Unmarshal(list.Body.Bytes(), &listed) != nil || len(listed.Items) != 1 {
		t.Fatalf("目标用户看不到内部共享: status=%d body=%s", list.Code, list.Body.String())
	}
	remove := request(t, f.app, f.other, http.MethodDelete, "/api/v1/shares/internal/"+strconvU(listed.Items[0].ID), nil)
	if remove.Code != http.StatusNoContent {
		t.Fatalf("目标用户取消共享失败: status=%d body=%s", remove.Code, remove.Body.String())
	}
	if _, err := otherFS.Stat(context.Background(), homePath(f.other, "source.txt")); !errsIsNotFound(err) {
		t.Fatalf("取消共享后目标文件仍存在: %v", err)
	}

	groupDestination := request(t, f.app, f.member, http.MethodPost, "/api/v1/shares/internal", map[string]any{
		"paths": []string{homePath(f.member, "source.txt")}, "target": "group", "target_id": f.group.ID,
	})
	if groupDestination.Code != http.StatusCreated {
		t.Fatalf("组共享失败: status=%d body=%s", groupDestination.Code, groupDestination.Body.String())
	}
	memberFS, err := f.app.UserFSFor(context.Background(), f.member.User, vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := memberFS.Stat(context.Background(), "/groups/demo/source.txt"); err != nil {
		t.Fatalf("组共享副本不存在: %v", err)
	}
}

func TestInternalShareByTargetUsername(t *testing.T) {
	f := newFixture(t)
	source := homePath(f.member, "by-username.txt")
	writeFile(t, f.app, f.member, source, "by-username")

	mismatch := request(t, f.app, f.member, http.MethodPost, "/api/v1/shares/internal", map[string]any{
		"paths": []string{source}, "target": "user",
		"target_username": f.other.User.Username, "target_id": f.admin.User.ID,
	})
	if mismatch.Code != http.StatusBadRequest {
		t.Fatalf("账号与 ID 不一致未被拒绝: status=%d body=%s", mismatch.Code, mismatch.Body.String())
	}

	created := request(t, f.app, f.member, http.MethodPost, "/api/v1/shares/internal", map[string]any{
		"paths": []string{source}, "target": "user", "target_username": f.other.User.Username,
	})
	if created.Code != http.StatusCreated {
		t.Fatalf("按账号共享失败: status=%d body=%s", created.Code, created.Body.String())
	}
	otherFS, err := f.app.UserFSFor(context.Background(), f.other.User, vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	if err != nil {
		t.Fatal(err)
	}
	reader, err := otherFS.Open(context.Background(), homePath(f.other, "by-username.txt"))
	if err != nil {
		t.Fatalf("目标账号读取共享文件: %v", err)
	}
	contents, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil || string(contents) != "by-username" {
		t.Fatalf("共享内容=%q err=%v", contents, err)
	}
	var record share.InternalShare
	if err := f.app.DB.First(&record, "source_path = ?", source).Error; err != nil {
		t.Fatal(err)
	}
	if record.TargetID != f.other.User.ID {
		t.Fatalf("target_username 未转换为 TargetID: got=%d want=%d", record.TargetID, f.other.User.ID)
	}
}

func TestAdminInternalShareToNonMemberGroup(t *testing.T) {
	f := newFixture(t)
	source := homePath(f.admin, "admin-group-share.txt")
	writeFile(t, f.app, f.admin, source, "admin-group-share")

	created := request(t, f.app, f.admin, http.MethodPost, "/api/v1/shares/internal", map[string]any{
		"paths": []string{source}, "target": "group", "target_id": f.group.ID,
	})
	if created.Code != http.StatusCreated {
		t.Fatalf("管理员共享到非成员组失败: status=%d body=%s", created.Code, created.Body.String())
	}
	memberFS, err := f.app.UserFSFor(context.Background(), f.member.User, vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	if err != nil {
		t.Fatal(err)
	}
	reader, err := memberFS.Open(context.Background(), "/groups/demo/admin-group-share.txt")
	if err != nil {
		t.Fatalf("组共享副本无法读取: %v", err)
	}
	contents, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil || string(contents) != "admin-group-share" {
		t.Fatalf("组共享内容=%q err=%v", contents, err)
	}

	outsiderGroup := &store.Group{Name: "outsiders"}
	if err := f.app.Store.CreateGroup(context.Background(), outsiderGroup); err != nil {
		t.Fatal(err)
	}
	otherSource := homePath(f.other, "ordinary-group-share.txt")
	writeFile(t, f.app, f.other, otherSource, "denied")
	denied := request(t, f.app, f.other, http.MethodPost, "/api/v1/shares/internal", map[string]any{
		"paths": []string{otherSource}, "target": "group", "target_id": outsiderGroup.ID,
	})
	if denied.Code != http.StatusForbidden {
		t.Fatalf("普通用户共享到非成员组未被拒绝: status=%d body=%s", denied.Code, denied.Body.String())
	}
}

func strconvU(v uint) string { return fmt.Sprintf("%d", v) }

func errsIsNotFound(err error) bool {
	return err != nil && strings.Contains(err.Error(), "not_found")
}

func TestShareListContract(t *testing.T) {
	f := newFixture(t)
	writeFile(t, f.app, f.member, homePath(f.member, "file.txt"), "x")
	_, _ = createLink(t, f, f.member, map[string]any{"path": homePath(f.member, "file.txt"), "mode": "read_only"})
	rec := request(t, f.app, f.member, http.MethodGet, "/api/v1/shares", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("分享列表失败: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Items []map[string]any `json:"items"`
		Total int              `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Total != 1 || len(body.Items) != 1 || body.Items[0]["url"] == "" {
		t.Fatalf("分享列表契约不符: %s", rec.Body.String())
	}
	token, _ := body.Items[0]["token"].(string)
	if token == "" {
		t.Fatalf("分享列表缺少 token: %s", rec.Body.String())
	}
}

func TestGroupDelegateCanManageGroupLink(t *testing.T) {
	f := newFixture(t)
	writeFile(t, f.app, f.member, "/groups/demo/group.txt", "group")
	token, created := createLink(t, f, f.other, map[string]any{
		"path": "/groups/demo/group.txt", "mode": "read_only",
	})
	rec := publicRequest(t, f.app, http.MethodGet, "/api/v1/s/"+token+"/info", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("组分享公开访问失败: status=%d body=%s", rec.Code, rec.Body.String())
	}
	linkID, _ := created["id"].(string)
	if linkID == "" {
		t.Fatal("创建响应缺少 id")
	}
	get := request(t, f.app, f.member, http.MethodGet, "/api/v1/shares/"+linkID, nil)
	if get.Code != http.StatusOK {
		t.Fatalf("组管理员无法查看组内链接: status=%d body=%s", get.Code, get.Body.String())
	}
	update := request(t, f.app, f.member, http.MethodPut, "/api/v1/shares/"+linkID, map[string]any{"max_downloads": 2})
	if update.Code != http.StatusOK {
		t.Fatalf("组管理员无法更新组内链接: status=%d body=%s", update.Code, update.Body.String())
	}
	remove := request(t, f.app, f.member, http.MethodDelete, "/api/v1/shares/"+linkID, nil)
	if remove.Code != http.StatusNoContent {
		t.Fatalf("组管理员无法删除组内链接: status=%d body=%s", remove.Code, remove.Body.String())
	}
	after := publicRequest(t, f.app, http.MethodGet, "/api/v1/s/"+token+"/info", nil, nil)
	if after.Code != http.StatusNotFound {
		t.Fatalf("删除后公开链接仍可访问: status=%d body=%s", after.Code, after.Body.String())
	}
}

var _ = time.Second

func TestUpdateLinkExplicitlyDisablesEmailOTP(t *testing.T) {
	f := newFixture(t)
	if err := f.app.Settings.Set(context.Background(), "events.smtp", map[string]any{
		"host": "127.0.0.1", "port": 2525, "from": "noreply@example.com",
	}); err != nil {
		t.Fatal(err)
	}
	file := homePath(f.member, "otp.txt")
	writeFile(t, f.app, f.member, file, "otp")
	token, link := createLink(t, f, f.member, map[string]any{
		"path": file, "mode": "read_only", "require_otp": true, "emails": []string{"member@example.com"},
	})
	endpoint := "/api/v1/shares/" + link["id"].(string)
	for _, tc := range []struct {
		body map[string]any
		want bool
	}{
		{map[string]any{"max_downloads": 5}, true},
		{map[string]any{"require_otp": false}, false},
	} {
		rec := request(t, f.app, f.member, http.MethodPut, endpoint, tc.body)
		if rec.Code != http.StatusOK {
			t.Fatalf("update status = %d", rec.Code)
		}
		var updated share.Link
		if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
			t.Fatal(err)
		}
		if updated.RequireOTP != tc.want || updated.Emails != "member@example.com" {
			t.Fatalf("require_otp = %v, want %v with email retained", updated.RequireOTP, tc.want)
		}
	}
	download := publicRequest(t, f.app, http.MethodGet, "/api/v1/s/"+token+"/download", nil, nil)
	if download.Code != http.StatusOK || download.Body.String() != "otp" {
		t.Fatalf("download after disabling OTP: status = %d", download.Code)
	}
}

func TestPublicDirectoryDownloadRefundsArchiveFailure(t *testing.T) {
	f := newFixture(t)
	f.app.Cfg.Upload.MaxZipFiles = 1
	dir := homePath(f.member, "refund")
	writeFile(t, f.app, f.member, dir+"/first.txt", "first")
	writeFile(t, f.app, f.member, dir+"/second.txt", "second")
	token, link := createLink(t, f, f.member, map[string]any{
		"path": dir, "mode": "read_only", "max_downloads": 1,
	})
	endpoint := "/api/v1/s/" + token + "/download"
	publicRequest(t, f.app, http.MethodGet, endpoint, nil, nil)
	var stored share.Link
	if err := f.app.DB.First(&stored, "id = ?", link["id"]).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Downloads != 0 {
		t.Fatalf("failed archive used %d downloads", stored.Downloads)
	}
	f.app.Cfg.Upload.MaxZipFiles = 2
	retry := publicRequest(t, f.app, http.MethodGet, endpoint, nil, nil)
	if retry.Code != http.StatusOK {
		t.Fatalf("retry status = %d", retry.Code)
	}
	archive, err := zip.NewReader(bytes.NewReader(retry.Body.Bytes()), int64(retry.Body.Len()))
	if err != nil || len(archive.File) != 3 {
		t.Fatalf("retry did not return the complete archive: %v", err)
	}
	exhausted := publicRequest(t, f.app, http.MethodGet, endpoint, nil, nil)
	if exhausted.Code != http.StatusGone {
		t.Fatalf("success should consume the allowance, got %d", exhausted.Code)
	}
}
