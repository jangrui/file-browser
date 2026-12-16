package thumb_test

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"strconv"
	"testing"

	"golang.org/x/image/bmp"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/coretest"
	"filebrowser/internal/modules/thumb"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

type fixture struct {
	app        *core.App
	admin      *auth.Identity
	user       *auth.Identity
	adminToken string
	userToken  string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	a := coretest.New(t)
	ctx := context.Background()
	adminUser := &store.User{Username: "admin", Role: store.RoleAdmin}
	memberUser := &store.User{Username: "member"}
	if err := a.Auth.CreateLocalUser(ctx, adminUser, "Passw0rd-Admin-123"); err != nil {
		t.Fatalf("创建管理员: %v", err)
	}
	if err := a.Auth.CreateLocalUser(ctx, memberUser, "Passw0rd-Member-123"); err != nil {
		t.Fatalf("创建普通用户: %v", err)
	}
	admin, err := a.Auth.LoadIdentity(ctx, adminUser, auth.MethodBearer)
	if err != nil {
		t.Fatalf("加载管理员身份: %v", err)
	}
	member, err := a.Auth.LoadIdentity(ctx, memberUser, auth.MethodBearer)
	if err != nil {
		t.Fatalf("加载普通用户身份: %v", err)
	}
	adminSession, err := a.Auth.IssueSession(ctx, adminUser, auth.LoginAttempt{Username: adminUser.Username, Method: auth.MethodBearer})
	if err != nil {
		t.Fatalf("签发管理员会话: %v", err)
	}
	userSession, err := a.Auth.IssueSession(ctx, memberUser, auth.LoginAttempt{Username: memberUser.Username, Method: auth.MethodBearer})
	if err != nil {
		t.Fatalf("签发普通用户会话: %v", err)
	}
	if err := thumb.New().Init(a); err != nil {
		t.Fatalf("初始化缩略图模块: %v", err)
	}
	return &fixture{app: a, admin: admin, user: member, adminToken: adminSession.Token, userToken: userSession.Token}
}

func (f *fixture) request(t *testing.T, id *auth.Identity, target string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, target, nil)
	if id != nil {
		token := f.userToken
		if id == f.admin {
			token = f.adminToken
		}
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	f.app.Router.ServeHTTP(w, r)
	return w
}

func (f *fixture) homePath(t *testing.T, id *auth.Identity, filename string) string {
	t.Helper()
	ufs, err := f.app.UserFSFor(context.Background(), id.User, vfsMeta())
	if err != nil {
		t.Fatalf("创建 UserFS: %v", err)
	}
	mounts, err := ufs.Mounts(context.Background())
	if err != nil {
		t.Fatalf("读取挂载: %v", err)
	}
	for _, mount := range mounts {
		if mount.Kind == store.MountHome {
			if filename == "" {
				return mount.Path
			}
			return path.Join(mount.Path, filename)
		}
	}
	t.Fatal("未找到 home 挂载")
	return ""
}

func thumbTarget(virtualPath string, size int) string {
	query := url.Values{"path": []string{virtualPath}}
	if size != 0 {
		query.Set("size", strconv.Itoa(size))
	}
	return "/api/v1/thumb?" + query.Encode()
}

func (f *fixture) write(t *testing.T, id *auth.Identity, virtualPath string, data []byte) {
	t.Helper()
	ufs, err := f.app.UserFSFor(context.Background(), id.User, vfsMeta())
	if err != nil {
		t.Fatalf("创建 UserFS: %v", err)
	}
	w, err := ufs.Create(context.Background(), virtualPath, vfsCreateOptions())
	if err != nil {
		t.Fatalf("创建文件 %s: %v", virtualPath, err)
	}
	if _, err := w.Write(data); err != nil {
		_ = w.Abort()
		t.Fatalf("写入文件 %s: %v", virtualPath, err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("关闭文件 %s: %v", virtualPath, err)
	}
}

func vfsMeta() vfs.ReqMeta {
	return vfs.ReqMeta{Protocol: vfs.ProtoHTTP}
}

func vfsCreateOptions() vfs.CreateOptions {
	return vfs.CreateOptions{Overwrite: true}
}

func encodeImage(t *testing.T, encode func(*bytes.Buffer) error) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := encode(&out); err != nil {
		t.Fatalf("编码测试图片: %v", err)
	}
	return out.Bytes()
}

func testImage() image.Image {
	img := image.NewNRGBA(image.Rect(0, 0, 80, 40))
	for y := 0; y < 40; y++ {
		for x := 0; x < 80; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(x * 3), G: uint8(y * 6), B: 90, A: 255})
		}
	}
	return img
}

func pngData(t *testing.T) []byte {
	return encodeImage(t, func(out *bytes.Buffer) error { return png.Encode(out, testImage()) })
}

func jpegData(t *testing.T) []byte {
	return encodeImage(t, func(out *bytes.Buffer) error { return jpeg.Encode(out, testImage(), nil) })
}

func gifData(t *testing.T) []byte {
	return encodeImage(t, func(out *bytes.Buffer) error { return gif.Encode(out, testImage(), nil) })
}

func bmpData(t *testing.T) []byte {
	return encodeImage(t, func(out *bytes.Buffer) error { return bmp.Encode(out, testImage()) })
}

func assertError(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("状态码 %d，期望 %d；响应 %s", w.Code, status, w.Body.String())
	}
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析错误响应: %v；响应 %s", err, w.Body.String())
	}
	if body.Error.Code != code {
		t.Fatalf("错误码 %q，期望 %q", body.Error.Code, code)
	}
}

func assertThumbnail(t *testing.T, w *httptest.ResponseRecorder, wantType string, wantMax int) {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("状态码 %d，响应 %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Content-Type"); got != wantType {
		t.Fatalf("Content-Type %q，期望 %q", got, wantType)
	}
	if got := w.Header().Get("Cache-Control"); got != "private, max-age=300, must-revalidate, no-store" {
		t.Fatalf("Cache-Control 不安全: %q", got)
	}
	if got := w.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options: %q", got)
	}
	var cfg image.Config
	var err error
	switch wantType {
	case "image/png":
		cfg, err = png.DecodeConfig(bytes.NewReader(w.Body.Bytes()))
	case "image/jpeg":
		cfg, err = jpeg.DecodeConfig(bytes.NewReader(w.Body.Bytes()))
	default:
		t.Fatalf("未知输出格式 %q", wantType)
	}
	if err != nil {
		t.Fatalf("缩略图不是有效 %s 图像: %v", wantType, err)
	}
	if cfg.Width < 1 || cfg.Height < 1 || cfg.Width > wantMax || cfg.Height > wantMax {
		t.Fatalf("缩略图尺寸 %dx%d 超出 %d", cfg.Width, cfg.Height, wantMax)
	}
}

func TestRejectsUnauthorizedAndForeignPaths(t *testing.T) {
	f := newFixture(t)
	adminPath := f.homePath(t, f.admin, "photo.png")
	userPath := f.homePath(t, f.user, "photo.png")
	f.write(t, f.admin, adminPath, pngData(t))
	f.write(t, f.user, userPath, pngData(t))

	assertError(t, f.request(t, nil, thumbTarget(userPath, 64)), http.StatusUnauthorized, "unauthorized")
	assertError(t, f.request(t, f.user, thumbTarget(adminPath, 64)), http.StatusNotFound, "not_found")
	memberHome := f.homePath(t, f.user, "")
	assertError(t, f.request(t, f.user, thumbTarget(memberHome+"/../admin/photo.png", 64)), http.StatusBadRequest, "invalid_path")
	assertError(t, f.request(t, f.user, thumbTarget("/public/admin/photo.png.png", 64)), http.StatusNotFound, "not_found")
}

func TestRejectsUnsupportedInputs(t *testing.T) {
	f := newFixture(t)
	notePath := f.homePath(t, f.user, "note.txt")
	brokenPath := f.homePath(t, f.user, "broken.png")
	emptyPath := f.homePath(t, f.user, "empty.png")
	f.write(t, f.user, notePath, []byte("不是图片"))
	f.write(t, f.user, brokenPath, []byte("不是 PNG 图片"))
	f.write(t, f.user, emptyPath, nil)

	for _, tt := range []struct {
		virtualPath string
		status      int
		code        string
	}{
		{notePath, http.StatusBadRequest, "bad_request"},
		{f.homePath(t, f.user, "note.png"), http.StatusNotFound, "not_found"},
		{brokenPath, http.StatusBadRequest, "bad_request"},
	} {
		assertError(t, f.request(t, f.user, thumbTarget(tt.virtualPath, 64)), tt.status, tt.code)
	}
	assertError(t, f.request(t, f.user, thumbTarget(emptyPath, 64)), http.StatusRequestEntityTooLarge, "too_large")
	assertError(t, f.request(t, f.user, thumbTarget("", 0)), http.StatusBadRequest, "bad_request")
	assertError(t, f.request(t, f.user, thumbTarget(notePath, 15)), http.StatusBadRequest, "bad_request")
	assertError(t, f.request(t, f.user, thumbTarget(notePath, 513)), http.StatusBadRequest, "bad_request")
	assertError(t, f.request(t, f.user, thumbTarget(notePath, 0)+""), http.StatusBadRequest, "bad_request")
}

func TestGeneratesRealThumbnails(t *testing.T) {
	f := newFixture(t)
	for _, tt := range []struct {
		name string
		data []byte
		want string
	}{
		{"photo.png", pngData(t), "image/png"},
		{"photo.jpg", jpegData(t), "image/jpeg"},
		{"photo.jpeg", jpegData(t), "image/jpeg"},
		{"photo.gif", gifData(t), "image/png"},
		{"photo.bmp", bmpData(t), "image/png"},
	} {
		p := f.homePath(t, f.user, tt.name)
		f.write(t, f.user, p, tt.data)
		assertThumbnail(t, f.request(t, f.user, thumbTarget(p, 64)), tt.want, 64)
	}
	assertThumbnail(t, f.request(t, f.user, thumbTarget(f.homePath(t, f.user, "photo.png"), 0)), "image/png", 160)
}

func TestRejectsOversizeSourceBeforeDecoding(t *testing.T) {
	f := newFixture(t)
	raw := pngData(t)
	prefix := raw[:len(raw)-1]
	p := f.homePath(t, f.admin, "large.png")
	f.write(t, f.admin, p, append(prefix, bytes.Repeat([]byte{0}, (32<<20)+1)...))
	assertError(t, f.request(t, f.admin, thumbTarget(p, 64)), http.StatusRequestEntityTooLarge, "too_large")
}
