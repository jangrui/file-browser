package imap

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"filebrowser/internal/auth"
	"filebrowser/internal/core/coretest"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

func TestAttachmentRetryAndRollback(t *testing.T) {
	a := coretest.New(t)
	ctx := context.Background()
	user := &store.User{Username: "member"}
	if err := a.Store.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	fsys, err := a.UserFSFor(ctx, user, vfs.ReqMeta{Protocol: vfs.ProtoSystem})
	if err != nil {
		t.Fatal(err)
	}
	folder := "/home/" + user.Username + "/mail"
	if err := fsys.MkdirAll(ctx, folder); err != nil {
		t.Fatal(err)
	}
	w, err := fsys.Create(ctx, folder+"/existing.txt", vfs.CreateOptions{Size: 3})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("old")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	_, _, err = importAttachments(ctx, fsys, folder, []attachment{{Name: "created.txt", Data: []byte("new")}, {Name: "existing.txt", Data: []byte("bad")}})
	if err == nil {
		t.Fatal("覆盖冲突未被拒绝")
	}
	if _, err := fsys.Stat(ctx, folder+"/created.txt"); !errs.IsCode(err, errs.CodeNotFound) {
		t.Fatal("失败导入残留了已写入附件")
	}
	r, err := fsys.Open(ctx, folder+"/existing.txt")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(r)
	r.Close()
	if string(data) != "old" {
		t.Fatal("冲突时破坏了原文件")
	}
	_, count, err := importAttachments(ctx, fsys, folder, []attachment{{Name: "existing.txt", Data: []byte("old")}})
	if err != nil || count != 0 {
		t.Fatalf("相同附件重试不幂等: count=%d err=%v", count, err)
	}
}

func TestMailboxCredentialsAreEncryptedAndAdminOnly(t *testing.T) {
	a := coretest.New(t)
	ctx := context.Background()
	admin := &store.User{Username: "administrator", Role: store.RoleAdmin}
	member := &store.User{Username: "member"}
	for _, user := range []*store.User{admin, member} {
		if err := a.Store.CreateUser(ctx, user); err != nil {
			t.Fatal(err)
		}
	}
	a.Register(New())
	if err := a.Init(); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(a.Router)
	defer server.Close()
	token := func(u *store.User) string {
		result, err := a.Auth.IssueSession(ctx, u, auth.LoginAttempt{})
		if err != nil {
			t.Fatal(err)
		}
		return result.Token
	}
	adminToken, memberToken := token(admin), token(member)
	credential := "unit-test-" + "mail-secret"
	payload, _ := json.Marshal(accountRequest{Name: "mail-import", Host: "imap.example.test", TLSMode: "tls", Username: "inbox", Password: credential, UserID: member.ID, Destination: "/home/" + member.Username + "/mail", Enabled: false})
	request, err := http.NewRequest("POST", server.URL+"/api/v1/admin/imap/accounts", strings.NewReader(string(payload)))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+adminToken)
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != 201 {
		t.Fatalf("创建邮箱配置失败: %d %s", response.StatusCode, body)
	}
	if strings.Contains(string(body), credential) || strings.Contains(string(body), "password_ref") {
		t.Fatal("API 泄漏邮箱凭据")
	}
	var account Account
	if err := a.DB.First(&account).Error; err != nil {
		t.Fatal(err)
	}
	var setting store.Setting
	if err := a.DB.First(&setting, "key = ?", account.PasswordRef).Error; err != nil {
		t.Fatal(err)
	}
	if !setting.Secret || strings.Contains(setting.Value, credential) {
		t.Fatal("邮箱凭据未加密保存")
	}
	decoded, ok, err := a.Settings.Secret(account.PasswordRef)
	if err != nil || !ok || decoded != credential {
		t.Fatal("加密邮箱凭据不能恢复")
	}
	request, _ = http.NewRequest("GET", server.URL+"/api/v1/admin/imap/accounts", nil)
	request.Header.Set("Authorization", "Bearer "+memberToken)
	response, err = http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 403 {
		t.Fatalf("普通用户可管理邮箱: %d", response.StatusCode)
	}
}
