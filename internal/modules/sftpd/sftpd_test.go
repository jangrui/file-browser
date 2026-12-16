package sftpd

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/coretest"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

const testPassword = "correct-horse-battery-staple"

func TestSFTPRoundTripPublicKeysAndReadOnlyRejection(t *testing.T) {
	app := coretest.New(t)
	app.Cfg.SFTP.Enabled = true
	app.Cfg.SFTP.Listen = "127.0.0.1:0"
	app.Cfg.SFTP.HostKeys = nil

	admin := createTestUser(t, app, "admin-test", store.RoleAdmin)
	_ = createTestUser(t, app, "member-test", store.RoleUser)

	mod := New().(*Module)
	app.Register(mod)
	if err := app.Init(); err != nil {
		t.Fatalf("初始化 SFTP 模块: %v", err)
	}
	if err := app.Start(context.Background()); err != nil {
		t.Fatalf("启动 SFTP 模块: %v", err)
	}
	addr := mod.Addr()
	if addr == "" {
		t.Fatal("SFTP 监听地址为空")
	}
	hostKeyPath := filepath.Join(app.Cfg.DataDir, defaultHostKeyName)
	st, err := os.Stat(hostKeyPath)
	if err != nil {
		t.Fatalf("主机密钥未持久化: %v", err)
	}
	if st.Mode().Perm()&0o077 != 0 {
		t.Fatalf("主机密钥权限过宽: %o", st.Mode().Perm())
	}

	token := loginToken(t, app, admin.Username)
	publicSigner, publicLine := testPublicKey(t)
	key := createManagedKey(t, app, token, publicLine)
	listKeys(t, app, token)
	key = updateManagedKey(t, app, token, key)
	getManagedKey(t, app, token, key.ID)

	passwordClient := dialSFTP(t, addr, admin.Username, ssh.Password(testPassword))
	defer passwordClient.Close()
	filePath := "/home/" + admin.Username + "/hello.txt"
	writeSFTP(t, passwordClient, filePath, []byte("hello over SFTP"))
	if got := readSFTP(t, passwordClient, filePath); string(got) != "hello over SFTP" {
		t.Fatalf("SFTP 往返内容不一致: %q", got)
	}

	publicKeyClient := dialSFTP(t, addr, admin.Username, ssh.PublicKeys(publicSigner))
	defer publicKeyClient.Close()
	if got := readSFTP(t, publicKeyClient, filePath); string(got) != "hello over SFTP" {
		t.Fatalf("公钥登录读取内容不一致: %q", got)
	}

	memberClient := dialSFTP(t, addr, "member-test", ssh.Password(testPassword))
	defer memberClient.Close()
	writer, err := memberClient.OpenFile("/public/denied.txt", os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err == nil {
		_ = writer.Close()
		t.Fatal("只读挂载未拒绝 SFTP 写入")
	}
	if !isSFTPPermissionError(err) {
		t.Fatalf("只读写入应返回权限拒绝，实际: %v", err)
	}

	deleteManagedKey(t, app, token, key.ID)
}

func TestSFTPExistingPasswordConnectionRejectsDisabledUser(t *testing.T) {
	app := coretest.New(t)
	app.Cfg.SFTP.Enabled = true
	app.Cfg.SFTP.Listen = "127.0.0.1:0"
	app.Cfg.SFTP.HostKeys = nil

	user := createTestUser(t, app, "disabled-test", store.RoleUser)
	mod := startTestSFTP(t, app, 0)
	client := dialSFTP(t, mod.Addr(), user.Username, ssh.Password(testPassword))

	if _, err := client.Stat("/"); err != nil {
		t.Fatalf("禁用前 Stat 失败: %v", err)
	}
	if err := app.Store.UpdateUserFields(context.Background(), user.ID, map[string]any{
		"status": store.StatusDisabled, "token_version": user.TokenVersion + 1,
	}); err != nil {
		t.Fatalf("禁用测试用户: %v", err)
	}
	if _, err := client.Stat("/"); !isSFTPPermissionError(err) {
		t.Fatalf("同一连接禁用后应拒绝下一操作，实际: %v", err)
	}
}

func TestSFTPExistingPasswordConnectionRejectsPasswordChange(t *testing.T) {
	app := coretest.New(t)
	app.Cfg.SFTP.Enabled = true
	app.Cfg.SFTP.Listen = "127.0.0.1:0"
	app.Cfg.SFTP.HostKeys = nil

	user := createTestUser(t, app, "token-test", store.RoleUser)
	mod := startTestSFTP(t, app, 0)
	client := dialSFTP(t, mod.Addr(), user.Username, ssh.Password(testPassword))

	if _, err := client.Stat("/"); err != nil {
		t.Fatalf("改密前 Stat 失败: %v", err)
	}
	if err := app.Auth.SetPassword(context.Background(), user, "tovjefex-nvprci-fhsgzp-rjkghd"); err != nil {
		t.Fatalf("修改测试用户密码: %v", err)
	}
	if _, err := client.Stat("/"); !isSFTPPermissionError(err) {
		t.Fatalf("改密后应拒绝现有连接，实际: %v", err)
	}
}

func TestSFTPExistingPublicKeyConnectionRejectsRevocation(t *testing.T) {
	app := coretest.New(t)
	app.Cfg.SFTP.Enabled = true
	app.Cfg.SFTP.Listen = "127.0.0.1:0"
	app.Cfg.SFTP.HostKeys = nil

	user := createTestUser(t, app, "revoke-test", store.RoleAdmin)
	mod := startTestSFTP(t, app, 0)
	token := loginToken(t, app, user.Username)
	signer, publicLine := testPublicKey(t)
	key := createManagedKey(t, app, token, publicLine)
	client := dialSFTP(t, mod.Addr(), user.Username, ssh.PublicKeys(signer))

	if _, err := client.Stat("/"); err != nil {
		t.Fatalf("撤销公钥前 Stat 失败: %v", err)
	}
	deleteManagedKey(t, app, token, key.ID)
	if _, err := client.Stat("/"); !isSFTPPermissionError(err) {
		t.Fatalf("公钥撤销后应拒绝现有连接，实际: %v", err)
	}
}

func TestSFTPExistingConnectionRefreshesGroupReadOnly(t *testing.T) {
	app := coretest.New(t)
	app.Cfg.SFTP.Enabled = true
	app.Cfg.SFTP.Listen = "127.0.0.1:0"
	app.Cfg.SFTP.HostKeys = nil

	user := createTestUser(t, app, "group-test", store.RoleUser)
	group := &store.Group{Name: "demo", GID: 4100, Source: store.SourceLocal}
	if err := app.Store.CreateGroup(context.Background(), group); err != nil {
		t.Fatalf("创建测试组: %v", err)
	}
	if err := app.Store.SetUserGroups(context.Background(), user.ID, []store.UserGroup{{
		GroupID: group.ID,
	}}); err != nil {
		t.Fatalf("加入测试组: %v", err)
	}
	mod := startTestSFTP(t, app, 0)
	client := dialSFTP(t, mod.Addr(), user.Username, ssh.Password(testPassword))

	if err := app.Store.SetUserGroups(context.Background(), user.ID, []store.UserGroup{{
		GroupID: group.ID, ReadOnly: true,
	}}); err != nil {
		t.Fatalf("将测试组成员设为只读: %v", err)
	}
	writer, err := client.OpenFile("/groups/demo/denied.txt", os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err == nil {
		_ = writer.Close()
		t.Fatal("组成员改为只读后仍允许写入")
	}
	if !isSFTPPermissionError(err) {
		t.Fatalf("组成员改为只读后应返回权限拒绝，实际: %v", err)
	}
}

func TestSFTPMonitorClosesGroupChange(t *testing.T) {
	app := coretest.New(t)
	app.Cfg.SFTP.Enabled = true
	app.Cfg.SFTP.Listen = "127.0.0.1:0"
	app.Cfg.SFTP.HostKeys = nil

	user := createTestUser(t, app, "monitor-test", store.RoleUser)
	group := &store.Group{Name: "monitor", GID: 4101, Source: store.SourceLocal}
	if err := app.Store.CreateGroup(context.Background(), group); err != nil {
		t.Fatalf("创建监控测试组: %v", err)
	}
	if err := app.Store.SetUserGroups(context.Background(), user.ID, []store.UserGroup{{
		GroupID: group.ID,
	}}); err != nil {
		t.Fatalf("加入监控测试组: %v", err)
	}
	mod := startTestSFTP(t, app, 0)
	mod.mu.Lock()
	mod.revalidateInterval = 20 * time.Millisecond
	mod.mu.Unlock()
	client := dialSFTP(t, mod.Addr(), user.Username, ssh.Password(testPassword))

	if err := app.Store.SetUserGroups(context.Background(), user.ID, nil); err != nil {
		t.Fatalf("移除监控测试组成员: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, err := client.Stat("/")
		if err != nil {
			if !isSFTPPermissionError(err) && !errors.Is(err, io.EOF) &&
				!strings.Contains(strings.ToLower(err.Error()), "connection lost") {
				t.Fatalf("组变化后监控器应关闭连接，实际: %v", err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("组成员变化后连接未被监控器关闭")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestSFTPRejectsMFAWithoutSecondFactor(t *testing.T) {
	app := coretest.New(t)
	app.Cfg.SFTP.Enabled = true
	app.Cfg.SFTP.Listen = "127.0.0.1:0"
	_ = createTestUser(t, app, "mfa-test", store.RoleUser)
	app.Auth.AddLoginHook(auth.LoginHookFuncs{
		After: func(_ context.Context, attempt *auth.LoginAttempt, _ *store.User) error {
			if attempt.OTP != "123456" {
				return auth.ErrMFARequired()
			}
			return nil
		},
	})

	mod := New().(*Module)
	app.Register(mod)
	if err := app.Init(); err != nil {
		t.Fatalf("初始化 SFTP 模块: %v", err)
	}
	if err := app.Start(context.Background()); err != nil {
		t.Fatalf("启动 SFTP 模块: %v", err)
	}

	client, err := ssh.Dial("tcp", mod.Addr(), &ssh.ClientConfig{
		User:            "mfa-test",
		Auth:            []ssh.AuthMethod{ssh.Password(testPassword)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	})
	if err == nil {
		_ = client.Close()
		t.Fatal("MFA 账号不得在缺少第二因子时通过 SFTP 登录")
	}
}

func TestSFTPRejectsNonSFTPFeatures(t *testing.T) {
	app := coretest.New(t)
	app.Cfg.SFTP.Enabled = true
	app.Cfg.SFTP.Listen = "127.0.0.1:0"
	app.Cfg.SFTP.HostKeys = nil

	user := createTestUser(t, app, "channel-test", store.RoleUser)
	mod := startTestSFTP(t, app, 0)
	sshClient := dialSSH(t, mod.Addr(), user.Username, ssh.Password(testPassword))

	session, err := sshClient.NewSession()
	if err != nil {
		t.Fatalf("打开 SSH session: %v", err)
	}
	if err := session.Run("id"); err == nil {
		_ = session.Close()
		t.Fatal("SFTP 服务不得执行 shell 命令")
	}
	_ = session.Close()

	channel, _, err := sshClient.OpenChannel("direct-tcpip", ssh.Marshal(struct {
		Host       string
		Port       uint32
		OriginHost string
		OriginPort uint32
	}{
		Host: "127.0.0.1", Port: 22, OriginHost: "127.0.0.1", OriginPort: 12345,
	}))
	if err == nil {
		_ = channel.Close()
		t.Fatal("SFTP 服务不得接受端口转发通道")
	}
}

func TestSFTPHandshakeTimeoutClosesConnection(t *testing.T) {
	app := coretest.New(t)
	app.Cfg.SFTP.Enabled = true
	app.Cfg.SFTP.Listen = "127.0.0.1:0"
	app.Cfg.SFTP.HostKeys = nil

	mod := startTestSFTP(t, app, 75*time.Millisecond)
	conn, err := net.DialTimeout("tcp", mod.Addr(), time.Second)
	if err != nil {
		t.Fatalf("连接 SFTP 端口: %v", err)
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("设置读取超时: %v", err)
	}

	buf := make([]byte, 256)
	for {
		_, err := conn.Read(buf)
		if err != nil {
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				t.Fatal("SFTP 握手空闲连接未被超时关闭")
			}
			break
		}
	}
	deadline := time.Now().Add(time.Second)
	for {
		mod.mu.Lock()
		tracked := len(mod.conns)
		mod.mu.Unlock()
		if tracked == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("握手超时后仍跟踪 %d 个连接", tracked)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestLoadOrCreateHostKeyConcurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), defaultHostKeyName)
	const workers = 16
	signers := make([]ssh.Signer, workers)
	errsByWorker := make([]error, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			signers[i], errsByWorker[i] = loadOrCreateHostKey(path)
		}()
	}
	close(start)
	wg.Wait()

	for i, err := range errsByWorker {
		if err != nil {
			t.Fatalf("并发实例 %d 创建主机密钥失败: %v", i, err)
		}
		if signers[i] == nil || !bytes.Equal(signers[0].PublicKey().Marshal(), signers[i].PublicKey().Marshal()) {
			t.Fatalf("并发实例 %d 读取到不同的主机密钥", i)
		}
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("读取主机密钥状态: %v", err)
	}
	if st.Mode().Perm() != fileModeForHostKey() {
		t.Fatalf("主机密钥权限 = %#o，期望 %#o", st.Mode().Perm(), fileModeForHostKey())
	}
}

func createTestUser(t *testing.T, app *core.App, username, role string) *store.User {
	t.Helper()
	password, err := auth.HashPassword(testPassword)
	if err != nil {
		t.Fatalf("生成测试密码: %v", err)
	}
	u := &store.User{
		Username: username, DisplayName: username, PasswordHash: password,
		Role: role, Status: store.StatusActive, Source: store.SourceLocal,
		Permissions: "*", UID: 2000 + int(time.Now().UnixNano()%1000),
		GID: 3000 + int(time.Now().UnixNano()%1000),
	}
	if err := app.Store.CreateUser(context.Background(), u); err != nil {
		t.Fatalf("创建测试用户 %s: %v", username, err)
	}
	return u
}

func loginToken(t *testing.T, app *core.App, username string) string {
	t.Helper()
	result, err := app.Auth.Login(context.Background(), auth.LoginAttempt{
		Username: username, Password: testPassword, Protocol: vfs.ProtoHTTP,
		Method: "password", IP: "127.0.0.1",
	})
	if err != nil {
		t.Fatalf("登录测试用户 %s: %v", username, err)
	}
	return result.Token
}

func testPublicKey(t *testing.T) (ssh.Signer, string) {
	t.Helper()
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成测试密钥: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(privateKey)
	if err != nil {
		t.Fatalf("创建 SSH signer: %v", err)
	}
	return signer, string(ssh.MarshalAuthorizedKey(signer.PublicKey()))
}

func createManagedKey(t *testing.T, app *core.App, token, publicKey string) publicKeyView {
	t.Helper()
	body := fmt.Sprintf(`{"name":"laptop","public_key":%s}`, strconv.Quote(publicKey))
	resp := requestJSON(t, app, http.MethodPost, "/api/v1/sftp/keys", token, body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("创建公钥状态码 = %d, body=%s", resp.StatusCode, readResponse(t, resp.Body))
	}
	var key publicKeyView
	if err := json.NewDecoder(resp.Body).Decode(&key); err != nil {
		t.Fatalf("解析创建公钥响应: %v", err)
	}
	if key.ID == 0 || key.Fingerprint == "" {
		t.Fatalf("创建公钥响应缺少字段: %+v", key)
	}
	return key
}

func listKeys(t *testing.T, app *core.App, token string) {
	t.Helper()
	resp := requestJSON(t, app, http.MethodGet, "/api/v1/sftp/keys", token, "")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("列出公钥状态码 = %d, body=%s", resp.StatusCode, readResponse(t, resp.Body))
	}
	var out struct {
		Items []publicKeyView `json:"items"`
		Total int64           `json:"total"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("解析公钥列表: %v", err)
	}
	if out.Total != 1 || len(out.Items) != 1 {
		t.Fatalf("公钥列表数量错误: %+v", out)
	}
}

func updateManagedKey(t *testing.T, app *core.App, token string, key publicKeyView) publicKeyView {
	t.Helper()
	resp := requestJSON(t, app, http.MethodPut, "/api/v1/sftp/keys/"+strconv.FormatUint(uint64(key.ID), 10), token, `{"name":"renamed"}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("更新公钥状态码 = %d, body=%s", resp.StatusCode, readResponse(t, resp.Body))
	}
	var updated publicKeyView
	if err := json.NewDecoder(resp.Body).Decode(&updated); err != nil {
		t.Fatalf("解析更新公钥响应: %v", err)
	}
	if updated.Name != "renamed" {
		t.Fatalf("公钥名称未更新: %+v", updated)
	}
	return updated
}

func getManagedKey(t *testing.T, app *core.App, token string, id uint) {
	t.Helper()
	resp := requestJSON(t, app, http.MethodGet, "/api/v1/sftp/keys/"+strconv.FormatUint(uint64(id), 10), token, "")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("读取公钥状态码 = %d, body=%s", resp.StatusCode, readResponse(t, resp.Body))
	}
}

func deleteManagedKey(t *testing.T, app *core.App, token string, id uint) {
	t.Helper()
	resp := requestJSON(t, app, http.MethodDelete, "/api/v1/sftp/keys/"+strconv.FormatUint(uint64(id), 10), token, "")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("删除公钥状态码 = %d, body=%s", resp.StatusCode, readResponse(t, resp.Body))
	}
}

func requestJSON(t *testing.T, app *core.App, method, target, token, body string) *http.Response {
	t.Helper()
	server := httptest.NewServer(app.Router)
	t.Cleanup(server.Close)
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, server.URL+target, reader)
	if err != nil {
		t.Fatalf("创建请求: %v", err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatalf("请求 %s %s: %v", method, target, err)
	}
	return resp
}

func startTestSFTP(t *testing.T, app *core.App, handshakeTimeout time.Duration) *Module {
	t.Helper()
	mod := New().(*Module)
	mod.handshakeTimeout = handshakeTimeout
	mod.revalidateInterval = 0
	app.Register(mod)
	if err := app.Init(); err != nil {
		t.Fatalf("初始化 SFTP 模块: %v", err)
	}
	if err := app.Start(context.Background()); err != nil {
		t.Fatalf("启动 SFTP 模块: %v", err)
	}
	return mod
}

func dialSSH(t *testing.T, addr, username string, method ssh.AuthMethod) *ssh.Client {
	t.Helper()
	client, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User:            username,
		Auth:            []ssh.AuthMethod{method},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatalf("连接 SSH %s: %v", username, err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func dialSFTP(t *testing.T, addr, username string, method ssh.AuthMethod) *sftp.Client {
	t.Helper()
	sshClient := dialSSH(t, addr, username, method)
	client, err := sftp.NewClient(sshClient)
	if err != nil {
		t.Fatalf("创建 SFTP 客户端: %v", err)
	}
	t.Cleanup(func() {
		_ = client.Close()
	})
	return client
}

func writeSFTP(t *testing.T, client *sftp.Client, name string, data []byte) {
	t.Helper()
	f, err := client.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		t.Fatalf("打开 SFTP 写入 %s: %v", name, err)
	}
	if _, err := io.Copy(f, bytes.NewReader(data)); err != nil {
		_ = f.Close()
		t.Fatalf("写入 SFTP %s: %v", name, err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("关闭 SFTP 写入 %s: %v", name, err)
	}
}

func TestSFTPRandomWritePreservesExistingPrefix(t *testing.T) {
	app := coretest.New(t)
	app.Cfg.SFTP.Enabled = true
	app.Cfg.SFTP.Listen = "127.0.0.1:0"
	app.Cfg.SFTP.HostKeys = nil
	member := createTestUser(t, app, "random-write", store.RoleUser)
	mod := startTestSFTP(t, app, 0)
	defer app.Stop(context.Background())
	client := dialSFTP(t, mod.Addr(), member.Username, ssh.Password(testPassword))
	defer client.Close()
	name := "/home/" + member.Username + "/random-write.bin"
	writeSFTP(t, client, name, []byte("0123456789ABCDEF"))
	f, err := client.OpenFile(name, os.O_WRONLY)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("SECOND"), 6); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	got := readSFTP(t, client, name)
	if string(got) != "012345SECONDCDEF" {
		t.Fatalf("随机写结果 %q", got)
	}
	_ = client.Remove(name)
}

func readSFTP(t *testing.T, client *sftp.Client, name string) []byte {
	t.Helper()
	f, err := client.Open(name)
	if err != nil {
		t.Fatalf("打开 SFTP 读取 %s: %v", name, err)
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("读取 SFTP %s: %v", name, err)
	}
	return data
}

func readResponse(t *testing.T, r io.Reader) string {
	t.Helper()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("读取 HTTP 响应: %v", err)
	}
	return string(b)
}

func isSFTPPermissionError(err error) bool {
	if err == nil {
		return false
	}
	code := fmt.Sprintf("%v", err)
	return strings.Contains(strings.ToLower(code), "permission denied") ||
		strings.Contains(code, "权限")
}
