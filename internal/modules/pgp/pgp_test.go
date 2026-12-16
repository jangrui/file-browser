package pgp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/coretest"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

type pgpFixture struct {
	app    *core.App
	module *Module
	user   *store.User
	admin  *auth.Identity
}

func newPGPFixture(t *testing.T) *pgpFixture {
	t.Helper()
	app := coretest.New(t)
	ctx := context.Background()
	adminUser := &store.User{Username: "admin", Role: store.RoleAdmin}
	user := &store.User{Username: "hqvnvzjd"}
	if err := app.Auth.CreateLocalUser(ctx, adminUser, "Passw0rd-PGP-Admin"); err != nil {
		t.Fatal(err)
	}
	if err := app.Auth.CreateLocalUser(ctx, user, "Passw0rd-PGP-User"); err != nil {
		t.Fatal(err)
	}
	admin, err := app.Auth.LoadIdentity(ctx, adminUser, auth.MethodBearer)
	if err != nil {
		t.Fatal(err)
	}
	module := &Module{}
	if err := module.Init(app); err != nil {
		t.Fatal(err)
	}
	return &pgpFixture{app: app, module: module, user: user, admin: admin}
}

func (f *pgpFixture) request(t *testing.T, method, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(data)
	}
	req := httptest.NewRequest(method, target, reader)
	session, err := f.app.Auth.IssueSession(context.Background(), f.admin.User, auth.LoginAttempt{Username: f.admin.User.Username})
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+session.Token)
	req = req.WithContext(auth.WithIdentity(req.Context(), f.admin))
	rec := httptest.NewRecorder()
	f.app.Router.ServeHTTP(rec, req)
	return rec
}

func (f *pgpFixture) userFS(t *testing.T) vfs.UserFS {
	t.Helper()
	fs, err := f.app.UserFSFor(context.Background(), f.user, vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	if err != nil {
		t.Fatal(err)
	}
	return fs
}

func writePGPFile(t *testing.T, fs vfs.UserFS, virtualPath, body string) {
	t.Helper()
	writer, err := fs.Create(context.Background(), virtualPath, vfs.CreateOptions{MkdirAll: true})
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

func readPGPFile(t *testing.T, fs vfs.UserFS, virtualPath string) string {
	t.Helper()
	reader, err := fs.Open(context.Background(), virtualPath)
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

func TestGeneratedKeyEncryptDecryptRoundTrip(t *testing.T) {
	f := newPGPFixture(t)
	rec := f.request(t, http.MethodPost, "/api/v1/admin/pgp/keys/generate", map[string]any{
		"name": "operations", "email": "ops@example.com", "passphrase": "correct-horse-battery",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("生成密钥失败：status=%d body=%s", rec.Code, rec.Body.String())
	}
	privateArmor, ok, err := f.app.Settings.Secret("pgp.private.operations")
	if err != nil || !ok {
		t.Fatalf("私钥未安全保存：ok=%v err=%v", ok, err)
	}
	entities, err := openpgp.ReadArmoredKeyRing(strings.NewReader(privateArmor))
	if err != nil || len(entities) == 0 {
		t.Fatalf("保存的私钥无效：%v", err)
	}
	if entities[0].PrivateKey == nil || !entities[0].PrivateKey.Encrypted {
		t.Fatal("生成的私钥必须使用口令加密")
	}
	storedPassphrase, ok, err := f.app.Settings.Secret("pgp.passphrase.operations")
	if err != nil || !ok || storedPassphrase != "correct-horse-battery" {
		t.Fatalf("保存的口令不正确：ok=%v err=%v", ok, err)
	}
	if err := entities[0].PrivateKey.Decrypt([]byte(storedPassphrase)); err != nil {
		t.Fatalf("保存的私钥无法用保存口令解锁：%v", err)
	}
	for _, subkey := range entities[0].Subkeys {
		if subkey.PrivateKey != nil && subkey.PrivateKey.Encrypted {
			if err := subkey.PrivateKey.Decrypt([]byte(storedPassphrase)); err != nil {
				t.Fatalf("保存的子私钥无法用保存口令解锁：%v", err)
			}
		}
	}

	fs := f.userFS(t)
	source := "/home/hqvnvzjd/plain.txt"
	encrypted := "/home/hqvnvzjd/plain.txt.pgp"
	decrypted := "/home/hqvnvzjd/decrypted.txt"
	writePGPFile(t, fs, source, "top secret")
	ctx := context.Background()
	if err := f.module.Transform(ctx, f.user.ID, "encrypt", source, encrypted, "operations"); err != nil {
		t.Fatalf("加密失败：%v", err)
	}
	if got := readPGPFile(t, fs, encrypted); !strings.Contains(got, "BEGIN PGP MESSAGE") {
		t.Fatalf("未生成 armored PGP 密文：%q", got)
	}
	if err := f.module.Transform(ctx, f.user.ID, "decrypt", encrypted, decrypted, "operations"); err != nil {
		t.Fatalf("解密失败：%v", err)
	}
	if got := readPGPFile(t, fs, decrypted); got != "top secret" {
		t.Fatalf("解密内容不一致：%q", got)
	}
}

func TestPGPRejectsMissingKeyAndKeepsFailedDestinationAbsent(t *testing.T) {
	f := newPGPFixture(t)
	ctx := context.Background()
	if err := f.module.Transform(ctx, f.user.ID, "encrypt", "/home/hqvnvzjd/file", "/home/hqvnvzjd/file.pgp", "missing"); !errs.IsCode(err, errs.CodeNotFound) {
		t.Fatalf("缺失密钥必须拒绝，得到 %v", err)
	}

	rec := f.request(t, http.MethodPost, "/api/v1/admin/pgp/keys/generate", map[string]any{
		"name": "test-key", "email": "test@example.com", "passphrase": "correct-horse-battery",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("生成测试密钥失败：status=%d body=%s", rec.Code, rec.Body.String())
	}
	fs := f.userFS(t)
	source := "/home/hqvnvzjd/plain.txt"
	encrypted := "/home/hqvnvzjd/plain.txt.pgp"
	writePGPFile(t, fs, source, "secret")
	if err := f.module.Transform(ctx, f.user.ID, "encrypt", source, encrypted, "test-key"); err != nil {
		t.Fatal(err)
	}
	destination := "/home/hqvnvzjd/wrong-pass.txt"
	_, err := f.module.decrypt(ctx, fs, encrypted, destination, "test-key", "wrong-passphrase")
	if !errs.IsCode(err, errs.CodeBadRequest) {
		t.Fatalf("错误口令必须拒绝，得到 %v", err)
	}
	if _, statErr := fs.Stat(ctx, destination); !errs.IsCode(statErr, errs.CodeNotFound) {
		t.Fatalf("失败解密不应发布目标文件，stat=%v", statErr)
	}
}
