package tus

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/coretest"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/modules/quota"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

type testUpload struct {
	app   *core.App
	token string
	user  *store.User
}

func TestTusAsyncPublishesThroughUserFSWithQuotaAndHash(t *testing.T) {
	app, m, owner, other := newTestUpload(t)
	if err := app.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := app.Settings.Set(context.Background(), "tus.async_publish_threshold", 1); err != nil {
		t.Fatal(err)
	}
	if err := app.Settings.Set(context.Background(), "tus.capacity_reserve_bytes", 0); err != nil {
		t.Fatal(err)
	}
	if err := app.Settings.Set(context.Background(), "tus.max_capacity_bytes", 0); err != nil {
		t.Fatal(err)
	}
	quotaModule := quota.New().(*quota.Module)
	if err := quotaModule.Init(app); err != nil {
		t.Fatalf("初始化配额: %v", err)
	}
	if err := quotaModule.Rescan(context.Background()); err != nil {
		t.Fatal(err)
	}
	owner.user.QuotaBytes = 2 * int64(len("hello world"))
	if err := app.DB.Save(owner.user).Error; err != nil {
		t.Fatal(err)
	}

	target := "/home/" + owner.user.Username + "/async.bin"
	rec := request(t, app, owner.token, http.MethodPost, "/api/v1/tus", nil, map[string]string{
		"Upload-Length":   "11",
		"Upload-Metadata": metadata(target, "async.bin"),
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建失败: %d %s", rec.Code, rec.Body.String())
	}
	id := uploadID(t, rec)
	final := request(t, app, owner.token, http.MethodPatch, "/api/v1/tus/"+id, []byte("hello world"), map[string]string{
		"Content-Type":    "application/offset+octet-stream",
		"Upload-Offset":   "0",
		"Upload-Checksum": checksum("sha256", "hello world"),
	})
	if final.Code != http.StatusNoContent || final.Header().Get("Upload-Complete") == "true" {
		t.Fatalf("大文件完成应同步返回且不报成功: %d %s", final.Code, final.Body.String())
	}

	deadline := time.Now().Add(10 * time.Second)
	var published Upload
	for {
		if err := app.DB.First(&published, "id = ?", id).Error; err != nil {
			t.Fatal(err)
		}
		if published.Published && published.PublicationStatus == publicationPublished {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("上传未异步发布: %+v", published)
		}
		time.Sleep(20 * time.Millisecond)
	}
	want := sha256.Sum256([]byte("hello world"))
	if published.ContentSHA256 != hex.EncodeToString(want[:]) {
		t.Fatalf("content_sha256 = %q", published.ContentSHA256)
	}
	status := request(t, app, owner.token, http.MethodGet, "/api/v1/tus/"+id, nil, nil)
	if status.Code != http.StatusOK {
		t.Fatalf("状态查询失败: %d %s", status.Code, status.Body.String())
	}
	var state Upload
	if err := json.Unmarshal(status.Body.Bytes(), &state); err != nil {
		t.Fatal(err)
	}
	if state.PublicationStatus != publicationPublished || state.ContentSHA256 != published.ContentSHA256 {
		t.Fatalf("公开状态契约错误: %+v", state)
	}
	ufs, err := app.UserFSFor(context.Background(), owner.user, vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	if err != nil {
		t.Fatal(err)
	}
	reader, err := ufs.Open(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "hello world" {
		t.Fatalf("目标内容 = %q", data)
	}
	if _, err := m.temp.openRead(published.TempName); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("发布后临时文件应删除，实际 %v", err)
	}
	otherRetry := request(t, app, other.token, http.MethodPost, "/api/v1/tus/"+id+"/publish", nil, nil)
	if otherRetry.Code != http.StatusNotFound {
		t.Fatalf("越权重试应 404，实际 %d %s", otherRetry.Code, otherRetry.Body.String())
	}
}

// 上传被占用时，他人仍应得到 404：鉴权在取锁之前。
func TestTusBusyUploadStaysHiddenFromOthers(t *testing.T) {
	app, _, owner, other := newTestUpload(t)
	rec := request(t, app, owner.token, http.MethodPost, "/api/v1/tus", nil, map[string]string{
		"Upload-Length":   "3",
		"Upload-Metadata": metadata("/home/"+owner.user.Username+"/busy.bin", "busy.bin"),
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建失败: %d %s", rec.Code, rec.Body.String())
	}
	id := uploadID(t, rec)
	lease, ok, err := app.Locker.TryLock(context.Background(), "tus:upload:"+id, time.Minute)
	if err != nil || !ok {
		t.Fatalf("占用上传锁: ok=%v err=%v", ok, err)
	}
	defer func() { _ = lease.Unlock(context.Background()) }()

	patch := map[string]string{"Content-Type": "application/offset+octet-stream", "Upload-Offset": "0"}
	for _, c := range []struct {
		method, path string
		body         []byte
		headers      map[string]string
	}{
		{http.MethodPost, "/api/v1/tus/" + id + "/publish", nil, nil},
		{http.MethodPatch, "/api/v1/tus/" + id, []byte("abc"), patch},
		{http.MethodDelete, "/api/v1/tus/" + id, nil, nil},
	} {
		if got := request(t, app, other.token, c.method, c.path, c.body, c.headers); got.Code != http.StatusNotFound {
			t.Errorf("他人 %s 应 404，实际 %d %s", c.method, got.Code, got.Body.String())
		}
		if got := request(t, app, owner.token, c.method, c.path, c.body, c.headers); got.Code != http.StatusConflict {
			t.Errorf("属主 %s 应 409，实际 %d %s", c.method, got.Code, got.Body.String())
		}
	}
}

func TestTusCapacityRejectsDeclaredLengthWithoutLargeFile(t *testing.T) {
	app, _, owner, _ := newTestUpload(t)
	if err := app.Settings.Set(context.Background(), "tus.capacity_reserve_bytes", 1); err != nil {
		t.Fatal(err)
	}
	if err := app.Settings.Set(context.Background(), "tus.max_capacity_bytes", 3); err != nil {
		t.Fatal(err)
	}
	target := "/home/" + owner.user.Username + "/too-large.bin"
	rec := request(t, app, owner.token, http.MethodPost, "/api/v1/tus", nil, map[string]string{
		"Upload-Length":   "2",
		"Upload-Metadata": metadata(target, "too-large.bin"),
	})
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("容量拒绝状态: %d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "/") {
		t.Fatalf("容量错误不应泄露路径: %s", rec.Body.String())
	}
}

func TestTusPublicationFailureDisabledOwnerAndRetry(t *testing.T) {
	app, m, owner, other := newTestUpload(t)
	if err := app.Settings.Set(context.Background(), "tus.async_publish_threshold", 1); err != nil {
		t.Fatal(err)
	}
	if err := app.Settings.Set(context.Background(), "tus.capacity_reserve_bytes", 0); err != nil {
		t.Fatal(err)
	}
	target := "/home/" + owner.user.Username + "/retry.bin"
	rec := request(t, app, owner.token, http.MethodPost, "/api/v1/tus", nil, map[string]string{
		"Upload-Length":   "4",
		"Upload-Metadata": metadata(target, "retry.bin"),
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建失败: %d %s", rec.Code, rec.Body.String())
	}
	id := uploadID(t, rec)
	final := request(t, app, owner.token, http.MethodPatch, "/api/v1/tus/"+id, []byte("data"), map[string]string{
		"Content-Type":  "application/offset+octet-stream",
		"Upload-Offset": "0",
	})
	if final.Code != http.StatusNoContent || final.Header().Get("Upload-Complete") == "true" {
		t.Fatalf("异步完成响应错误: %d %s", final.Code, final.Body.String())
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		var up Upload
		if err := app.DB.First(&up, "id = ?", id).Error; err != nil {
			t.Fatal(err)
		}
		if up.PublicationStatus == publicationPublishing || up.PublicationStatus == publicationPending {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("上传未进入发布队列: %+v", up)
		}
		time.Sleep(20 * time.Millisecond)
	}
	owner.user.Status = store.StatusDisabled
	if err := app.DB.Save(owner.user).Error; err != nil {
		t.Fatal(err)
	}
	err := m.publishReady(context.Background())
	if err == nil || !errs.IsCode(err, errs.CodeForbidden) {
		t.Fatalf("禁用所有者应拒绝发布，实际 %v", err)
	}
	var failed Upload
	if err := app.DB.First(&failed, "id = ?", id).Error; err != nil {
		t.Fatal(err)
	}
	if failed.PublicationStatus != publicationFailed || failed.PublicationError == "" {
		t.Fatalf("禁用所有者应失败且包含安全错误: %+v", failed)
	}
	otherStatus := request(t, app, other.token, http.MethodGet, "/api/v1/tus/"+id, nil, nil)
	if otherStatus.Code != http.StatusNotFound {
		t.Fatalf("越权状态应 404，实际 %d", otherStatus.Code)
	}
	otherRetry := request(t, app, other.token, http.MethodPost, "/api/v1/tus/"+id+"/publish", nil, nil)
	if otherRetry.Code != http.StatusNotFound {
		t.Fatalf("越权重试应 404，实际 %d %s", otherRetry.Code, otherRetry.Body.String())
	}
	owner.user.Status = store.StatusActive
	if err := app.DB.Save(owner.user).Error; err != nil {
		t.Fatal(err)
	}
	retry := request(t, app, owner.token, http.MethodPost, "/api/v1/tus/"+id+"/publish", nil, nil)
	if retry.Code != http.StatusNoContent {
		t.Fatalf("拥有者重试失败: %d %s", retry.Code, retry.Body.String())
	}
	if err := m.publishReady(context.Background()); err != nil {
		t.Fatal(err)
	}

	ufs, err := app.UserFSFor(context.Background(), owner.user, vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	if err != nil {
		t.Fatal(err)
	}
	reader, err := ufs.Open(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	data, readErr := io.ReadAll(reader)
	_ = reader.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(data) != "data" {
		t.Fatalf("重试发布内容 = %q", data)
	}
}

func TestTusPublishedLegacyAndPendingCleanupProtection(t *testing.T) {
	app, m, owner, _ := newTestUpload(t)
	if err := app.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := app.Settings.Set(context.Background(), "tus.async_publish_threshold", 1); err != nil {
		t.Fatal(err)
	}
	target := "/home/" + owner.user.Username + "/legacy.bin"
	rec := request(t, app, owner.token, http.MethodPost, "/api/v1/tus", nil, map[string]string{
		"Upload-Length":   "4",
		"Upload-Metadata": metadata(target, "legacy.bin"),
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建失败: %d %s", rec.Code, rec.Body.String())
	}
	id := uploadID(t, rec)
	now := time.Now().UTC().Add(-time.Second)
	if err := app.DB.Model(&Upload{}).Where("id = ?", id).Updates(map[string]any{
		"offset": 4, "published": true, "publication_status": "", "expires_at": now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := m.publishReady(context.Background()); err != nil {
		t.Fatal(err)
	}

	var legacy Upload
	loaded, loadErr := m.load(context.Background(), id)
	if loadErr != nil {
		t.Fatalf("旧 Published 记录应兼容加载: %v", loadErr)
	}
	legacy = *loaded
	if legacy.PublicationStatus != publicationPublished {
		t.Fatalf("旧 Published 记录状态 = %q", legacy.PublicationStatus)
	}
	if err := m.Rescan(context.Background()); err != nil {
		t.Fatal(err)
	}
	var publishedCount int64
	if err := app.DB.Model(&Upload{}).Where("id = ? AND published = ?", id, true).Count(&publishedCount).Error; err != nil {
		t.Fatal(err)
	}
	if publishedCount != 1 {
		t.Fatal("Published 清理不应删除目标记录")
	}
}

func newTestUpload(t *testing.T) (*core.App, *Module, *testUpload, *testUpload) {
	t.Helper()
	app := coretest.New(t)
	m := New().(*Module)
	if err := m.Init(app); err != nil {
		t.Fatalf("初始化 TUS: %v", err)
	}
	create := func(username string, uid int) *testUpload {
		u := &store.User{
			Username: username, Role: store.RoleUser, Status: store.StatusActive,
			UID: uid, GID: uid, Permissions: "*",
		}
		if err := app.Store.CreateUser(context.Background(), u); err != nil {
			t.Fatalf("创建测试用户 %s: %v", username, err)
		}
		result, err := app.Auth.IssueSession(context.Background(), u, auth.LoginAttempt{Protocol: vfs.ProtoHTTP})
		if err != nil {
			t.Fatalf("签发测试会话 %s: %v", username, err)
		}
		return &testUpload{app: app, token: result.Token, user: u}
	}
	return app, m, create("member", 1001), create("other", 1002)
}

func request(t *testing.T, app *core.App, token, method, target string, body []byte, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req := httptest.NewRequest(method, target, reader)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set(tusResumable, tusVersion)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	app.Router.ServeHTTP(rec, req)
	return rec
}

func metadata(target, filename string) string {
	enc := base64.StdEncoding.EncodeToString
	return "path " + enc([]byte(target)) + ",filename " + enc([]byte(filename))
}

func checksum(alg, data string) string {
	var sum []byte
	switch alg {
	case "sha1":
		v := sha1.Sum([]byte(data))
		sum = v[:]
	case "sha256":
		v := sha256.Sum256([]byte(data))
		sum = v[:]
	case "crc32":
		sum = make([]byte, 4)
		binary.BigEndian.PutUint32(sum, crc32.ChecksumIEEE([]byte(data)))
	default:
		panic("unsupported test checksum algorithm: " + alg)
	}
	return alg + " " + base64.StdEncoding.EncodeToString(sum)
}

func uploadID(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || loc.Path == "" {
		t.Fatalf("Location 无效: %q", rec.Header().Get("Location"))
	}
	return path.Base(loc.Path)
}

func TestTusCreateResumeAndPublish(t *testing.T) {
	app, m, owner, other := newTestUpload(t)
	target := "/home/" + owner.user.Username + "/file.bin"
	options := request(t, app, owner.token, http.MethodOptions, "/api/v1/tus", nil, nil)
	if options.Code != http.StatusNoContent {
		t.Fatalf("OPTIONS 状态: %d body=%s", options.Code, options.Body.String())
	}
	if got := options.Header().Get("Allow"); got != "OPTIONS, POST, HEAD, PATCH, DELETE" {
		t.Fatalf("Allow = %q", got)
	}
	if got := options.Header().Get("Tus-Checksum-Algorithm"); got != checksumAlgs {
		t.Fatalf("Checksum 算法 = %q", got)
	}
	if got := options.Header().Get("Tus-Extension"); got != "creation,creation-with-upload,creation-defer-length,termination,checksum,expiration" {
		t.Fatalf("Tus-Extension = %q", got)
	}
	maxSize := int64(app.Cfg.Upload.MaxFileSize)
	if got := options.Header().Get("Tus-Max-Size"); got != strconv.FormatInt(maxSize, 10) {
		t.Fatalf("Tus-Max-Size = %q，期望 %d", got, maxSize)
	}
	rec := request(t, app, owner.token, http.MethodPost, "/api/v1/tus/", nil, map[string]string{
		"Upload-Length":   "11",
		"Upload-Metadata": metadata(target, "file.bin"),
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建上传状态: %d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Tus-Max-Size"); got == "" {
		t.Fatalf("默认 20GB 限制应发送 Tus-Max-Size")
	} else if n, err := strconv.ParseInt(got, 10, 64); err != nil || n <= 0 {
		t.Fatalf("Tus-Max-Size 无效: %q", got)
	}
	id := uploadID(t, rec)
	if got := rec.Header().Get("Upload-Offset"); got != "0" {
		t.Fatalf("创建偏移 = %q", got)
	}
	head := request(t, app, owner.token, http.MethodHead, "/api/v1/tus/"+id, nil, nil)
	if head.Code != http.StatusOK || head.Header().Get("Upload-Offset") != "0" {
		t.Fatalf("HEAD 失败: %d %s", head.Code, head.Body.String())
	}
	if got := head.Header().Get("Tus-Checksum-Algorithm"); !strings.Contains(got, "sha256") {
		t.Fatalf("Checksum 算法未宣传: %q", got)
	}

	first := request(t, app, owner.token, http.MethodPatch, "/api/v1/tus/"+id, []byte("hello "), map[string]string{
		"Content-Type":  "application/offset+octet-stream",
		"Upload-Offset": "0",
	})
	if first.Code != http.StatusNoContent || first.Header().Get("Upload-Offset") != "6" {
		t.Fatalf("首片失败: %d %s", first.Code, first.Body.String())
	}
	// 重新打开共享临时目录，确保后续分片只依赖持久化记录和共享文件。
	if err := m.temp.close(); err != nil {
		t.Fatalf("关闭临时目录: %v", err)
	}
	temp, err := openTempStore(app.Cfg.Upload.TempDir)
	if err != nil {
		t.Fatalf("重新打开临时目录: %v", err)
	}
	m.temp = temp
	conflict := request(t, app, owner.token, http.MethodPatch, "/api/v1/tus/"+id, []byte("x"), map[string]string{
		"Content-Type":  "application/offset+octet-stream",
		"Upload-Offset": "0",
	})
	if conflict.Code != http.StatusConflict {
		t.Fatalf("偏移冲突应为 409，实际 %d", conflict.Code)
	}
	otherHead := request(t, app, other.token, http.MethodHead, "/api/v1/tus/"+id, nil, nil)
	if otherHead.Code != http.StatusNotFound {
		t.Fatalf("其他用户应看不到上传，实际 %d", otherHead.Code)
	}
	otherPatch := request(t, app, other.token, http.MethodPatch, "/api/v1/tus/"+id, []byte("x"), map[string]string{
		"Content-Type":  "application/offset+octet-stream",
		"Upload-Offset": "0",
	})
	if otherPatch.Code != http.StatusNotFound {
		t.Fatalf("其他用户不能续传，实际 %d", otherPatch.Code)
	}
	otherDelete := request(t, app, other.token, http.MethodDelete, "/api/v1/tus/"+id, nil, nil)
	if otherDelete.Code != http.StatusNotFound {
		t.Fatalf("其他用户不能终止上传，实际 %d", otherDelete.Code)
	}
	final := request(t, app, owner.token, http.MethodPatch, "/api/v1/tus/"+id, []byte("world"), map[string]string{
		"Content-Type":  "application/offset+octet-stream",
		"Upload-Offset": "6",
	})
	if final.Code != http.StatusNoContent || final.Header().Get("Upload-Offset") != "11" {
		t.Fatalf("末片失败: %d %s", final.Code, final.Body.String())
	}
	ufs, err := app.UserFSFor(context.Background(), owner.user, vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	if err != nil {
		t.Fatal(err)
	}
	reader, err := ufs.Open(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "hello world" {
		t.Fatalf("发布内容 = %q", data)
	}
	app.Cfg.Upload.MaxFileSize = 0
	unlimited := request(t, app, owner.token, http.MethodOptions, "/api/v1/tus", nil, nil)
	if got := unlimited.Header().Get("Tus-Max-Size"); got != "" {
		t.Fatalf("无上限时不应发送 Tus-Max-Size，实际 %q", got)
	}
}

func TestTusChecksumRollbackAndRetry(t *testing.T) {
	app, m, owner, _ := newTestUpload(t)
	target := "/home/" + owner.user.Username + "/check.bin"
	rec := request(t, app, owner.token, http.MethodPost, "/api/v1/tus", nil, map[string]string{
		"Upload-Length":   "3",
		"Upload-Metadata": metadata(target, "check.bin"),
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建失败: %d %s", rec.Code, rec.Body.String())
	}
	id := uploadID(t, rec)
	bad := request(t, app, owner.token, http.MethodPatch, "/api/v1/tus/"+id, []byte("abc"), map[string]string{
		"Content-Type":    "application/offset+octet-stream",
		"Upload-Offset":   "0",
		"Upload-Checksum": checksum("sha256", "abd"),
	})
	if bad.Code != http.StatusPreconditionFailed {
		t.Fatalf("错误 checksum 应 412，实际 %d body=%s", bad.Code, bad.Body.String())
	}
	var up Upload
	if err := app.DB.First(&up, "id = ?", id).Error; err != nil {
		t.Fatal(err)
	}
	f, err := m.temp.openRead(up.TempName)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := f.Stat()
	closeErr := f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}
	if fi.Size() != 0 {
		t.Fatalf("checksum 失败后临时文件未物理回滚，大小=%d", fi.Size())
	}
	head := request(t, app, owner.token, http.MethodHead, "/api/v1/tus/"+id, nil, nil)
	if head.Header().Get("Upload-Offset") != "0" {
		t.Fatalf("checksum 失败后偏移未回滚: %q", head.Header().Get("Upload-Offset"))
	}
	good := request(t, app, owner.token, http.MethodPatch, "/api/v1/tus/"+id, []byte("abc"), map[string]string{
		"Content-Type":    "application/offset+octet-stream",
		"Upload-Offset":   "0",
		"Upload-Checksum": checksum("sha256", "abc"),
	})
	if good.Code != http.StatusNoContent {
		t.Fatalf("正确 checksum 重试失败: %d %s", good.Code, good.Body.String())
	}
}

func TestTusAdvertisedChecksumAlgorithms(t *testing.T) {
	app, _, owner, _ := newTestUpload(t)
	for _, alg := range []string{"sha1", "sha256", "crc32"} {
		t.Run(alg, func(t *testing.T) {
			target := "/home/" + owner.user.Username + "/" + alg + ".bin"
			rec := request(t, app, owner.token, http.MethodPost, "/api/v1/tus", nil, map[string]string{
				"Upload-Length":   "3",
				"Upload-Metadata": metadata(target, alg+".bin"),
			})
			if rec.Code != http.StatusCreated {
				t.Fatalf("创建失败: %d %s", rec.Code, rec.Body.String())
			}
			done := request(t, app, owner.token, http.MethodPatch, "/api/v1/tus/"+uploadID(t, rec), []byte("abc"), map[string]string{
				"Content-Type":    "application/offset+octet-stream",
				"Upload-Offset":   "0",
				"Upload-Checksum": checksum(alg, "abc"),
			})
			if done.Code != http.StatusNoContent || done.Header().Get("Upload-Offset") != "3" {
				t.Fatalf("算法 %s 上传失败: %d %s", alg, done.Code, done.Body.String())
			}
		})
	}
}

func TestTusCreationWithUploadAndDeferredLength(t *testing.T) {
	app, _, owner, _ := newTestUpload(t)
	target := "/home/" + owner.user.Username + "/direct.bin"
	direct := request(t, app, owner.token, http.MethodPost, "/api/v1/tus", []byte("direct"), map[string]string{
		"Content-Type":    "application/offset+octet-stream",
		"Upload-Length":   "6",
		"Upload-Metadata": metadata(target, "direct.bin"),
	})
	if direct.Code != http.StatusCreated || direct.Header().Get("Upload-Offset") != "6" {
		t.Fatalf("creation-with-upload 失败: %d %s", direct.Code, direct.Body.String())
	}

	deferredTarget := "/home/" + owner.user.Username + "/deferred.bin"
	deferred := request(t, app, owner.token, http.MethodPost, "/api/v1/tus", nil, map[string]string{
		"Upload-Defer-Length": "1",
		"Upload-Metadata":     metadata(deferredTarget, "deferred.bin"),
	})
	if deferred.Code != http.StatusCreated || deferred.Header().Get("Upload-Defer-Length") != "1" {
		t.Fatalf("deferred 创建失败: %d %s", deferred.Code, deferred.Body.String())
	}
	id := uploadID(t, deferred)
	final := request(t, app, owner.token, http.MethodPatch, "/api/v1/tus/"+id, []byte("late"), map[string]string{
		"Content-Type":  "application/offset+octet-stream",
		"Upload-Offset": "0",
		"Upload-Length": "4",
	})
	if final.Code != http.StatusNoContent {
		t.Fatalf("deferred 完成失败: %d %s", final.Code, final.Body.String())
	}
}

func TestTusLeaseAndExpiration(t *testing.T) {
	app, m, owner, _ := newTestUpload(t)
	target := "/home/" + owner.user.Username + "/locked.bin"
	rec := request(t, app, owner.token, http.MethodPost, "/api/v1/tus", nil, map[string]string{
		"Upload-Length":   "4",
		"Upload-Metadata": metadata(target, "locked.bin"),
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建失败: %d %s", rec.Code, rec.Body.String())
	}
	id := uploadID(t, rec)
	lease, ok, err := app.Locker.TryLock(context.Background(), "tus:upload:"+id, 5*time.Second)
	if err != nil || !ok {
		t.Fatalf("获取测试锁: ok=%v err=%v", ok, err)
	}
	locked := request(t, app, owner.token, http.MethodPatch, "/api/v1/tus/"+id, []byte("data"), map[string]string{
		"Content-Type":  "application/offset+octet-stream",
		"Upload-Offset": "0",
	})
	_ = lease.Unlock(context.Background())
	if locked.Code != http.StatusConflict {
		t.Fatalf("租约占用应 409，实际 %d", locked.Code)
	}

	var up Upload
	if err := app.DB.First(&up, "id = ?", id).Error; err != nil {
		t.Fatal(err)
	}
	lease2, ok, err := app.Locker.TryLock(context.Background(), "tus:upload:"+id, 5*time.Second)
	if err != nil || !ok {
		t.Fatalf("获取清理锁: ok=%v err=%v", ok, err)
	}
	up.ExpiresAt = time.Now().UTC().Add(-time.Second)
	if err := app.DB.Save(&up).Error; err != nil {
		t.Fatal(err)
	}
	if err := m.Rescan(context.Background()); err != nil {
		t.Fatalf("过期清理: %v", err)
	}
	var stillPresent int64
	if err := app.DB.Model(&Upload{}).Where("id = ?", id).Count(&stillPresent).Error; err != nil {
		t.Fatal(err)
	}
	if stillPresent != 1 {
		t.Fatal("清理器不应删除仍被上传请求持有的记录")
	}
	if err := lease2.Unlock(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := m.Rescan(context.Background()); err != nil {
		t.Fatalf("过期清理重试: %v", err)
	}
	after := request(t, app, owner.token, http.MethodHead, "/api/v1/tus/"+id, nil, nil)
	if after.Code != http.StatusNotFound {
		t.Fatalf("过期上传应 404，实际 %d", after.Code)
	}
}

type blockingReader struct {
	once    sync.Once
	started chan struct{}
	release <-chan struct{}
	reader  *bytes.Reader
}

func (r *blockingReader) Read(p []byte) (int, error) {
	r.once.Do(func() { close(r.started) })
	<-r.release
	return r.reader.Read(p)
}

func TestTusConcurrentPatchUsesDistributedLease(t *testing.T) {
	app, _, owner, _ := newTestUpload(t)
	target := "/home/" + owner.user.Username + "/concurrent.bin"
	rec := request(t, app, owner.token, http.MethodPost, "/api/v1/tus", nil, map[string]string{
		"Upload-Length":   "8",
		"Upload-Metadata": metadata(target, "concurrent.bin"),
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建失败: %d %s", rec.Code, rec.Body.String())
	}
	id := uploadID(t, rec)
	release := make(chan struct{})
	body := &blockingReader{
		started: make(chan struct{}), release: release,
		reader: bytes.NewReader([]byte("abcdefgh")),
	}
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/tus/"+id, body)
	req.Header.Set("Authorization", "Bearer "+owner.token)
	req.Header.Set(tusResumable, tusVersion)
	req.Header.Set("Content-Type", "application/offset+octet-stream")
	req.Header.Set("Upload-Offset", "0")
	first := httptest.NewRecorder()
	firstDone := make(chan struct{})
	go func() {
		app.Router.ServeHTTP(first, req)
		close(firstDone)
	}()
	select {
	case <-body.started:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("首个 PATCH 未进入持锁写入阶段")
	}
	conflict := request(t, app, owner.token, http.MethodPatch, "/api/v1/tus/"+id, []byte("x"), map[string]string{
		"Content-Type":  "application/offset+octet-stream",
		"Upload-Offset": "0",
	})
	if conflict.Code != http.StatusConflict {
		close(release)
		<-firstDone
		t.Fatalf("并发 PATCH 应被上传锁拒绝，实际 %d body=%s", conflict.Code, conflict.Body.String())
	}
	close(release)
	select {
	case <-firstDone:
	case <-time.After(2 * time.Second):
		t.Fatal("首个 PATCH 未完成")
	}
	if first.Code != http.StatusNoContent || first.Header().Get("Upload-Offset") != "8" {
		t.Fatalf("首个 PATCH 结果: %d %s", first.Code, first.Body.String())
	}
}

func TestTusLeaseLossCancelsOperation(t *testing.T) {
	app, m, _, _ := newTestUpload(t)
	if err := app.Settings.Set(context.Background(), "tus.lock_ttl", "1s"); err != nil {
		t.Fatal(err)
	}
	lockName := "tus:upload:lease-loss"
	entered := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		result <- m.withUploadLease(context.Background(), "lease-loss", func(ctx context.Context) error {
			close(entered)
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("未进入上传锁临界区")
	}
	if err := app.DB.Where("name = ?", lockName).Delete(&store.Lock{}).Error; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if !errs.IsCode(err, errs.CodeConflict) {
			t.Fatalf("租约丢失应返回 conflict，实际 %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("租约丢失后操作 context 未取消")
	}
}

func TestTusLeaseLossDiscardsBlockedPatchBytes(t *testing.T) {
	app, m, owner, _ := newTestUpload(t)
	if err := app.Settings.Set(context.Background(), "tus.lock_ttl", "1s"); err != nil {
		t.Fatal(err)
	}
	target := "/home/" + owner.user.Username + "/lease-loss.bin"
	rec := request(t, app, owner.token, http.MethodPost, "/api/v1/tus", nil, map[string]string{
		"Upload-Length":   "4",
		"Upload-Metadata": metadata(target, "lease-loss.bin"),
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建失败: %d %s", rec.Code, rec.Body.String())
	}
	id := uploadID(t, rec)
	release := make(chan struct{})
	body := &blockingReader{
		started: make(chan struct{}), release: release,
		reader: bytes.NewReader([]byte("data")),
	}
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/tus/"+id, body)
	req.Header.Set("Authorization", "Bearer "+owner.token)
	req.Header.Set(tusResumable, tusVersion)
	req.Header.Set("Content-Type", "application/offset+octet-stream")
	req.Header.Set("Upload-Offset", "0")
	patch := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		app.Router.ServeHTTP(patch, req)
		close(done)
	}()
	select {
	case <-body.started:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("PATCH 未进入阻塞读取阶段")
	}
	if err := app.DB.Where("name = ?", "tus:upload:"+id).Delete(&store.Lock{}).Error; err != nil {
		close(release)
		t.Fatal(err)
	}
	// Locker 按 ttl/3 续期；删除锁后给它一个续期周期感知租约丢失。
	time.Sleep(500 * time.Millisecond)
	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("丢失租约后的 PATCH 未结束")
	}
	if patch.Code != http.StatusConflict {
		t.Fatalf("丢失租约应 409，实际 %d body=%s", patch.Code, patch.Body.String())
	}
	var up Upload
	if err := app.DB.First(&up, "id = ?", id).Error; err != nil {
		t.Fatal(err)
	}
	if up.Offset != 0 {
		t.Fatalf("丢失租约后 DB offset=%d，期望 0", up.Offset)
	}
	f, err := m.temp.openRead(up.TempName)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := f.Stat()
	closeErr := f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}
	if fi.Size() != 0 {
		t.Fatalf("丢失租约后临时文件被旧请求写入，大小=%d", fi.Size())
	}
}

func TestTusNoReplacePublishRejectsExistingTarget(t *testing.T) {
	app, _, owner, other := newTestUpload(t)
	target := "/home/" + owner.user.Username + "/no-replace.bin"
	ufs, err := app.UserFSFor(context.Background(), owner.user, vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	if err != nil {
		t.Fatal(err)
	}
	existing, err := ufs.Create(context.Background(), target, vfs.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := existing.Write([]byte("original")); err != nil {
		t.Fatal(err)
	}
	if err := existing.Close(); err != nil {
		t.Fatal(err)
	}

	rejected := request(t, app, owner.token, http.MethodPost, "/api/v1/tus", nil, map[string]string{
		"Upload-Length":   "5",
		"Upload-Metadata": metadata(target, "no-replace.bin") + ",no_replace " + base64.StdEncoding.EncodeToString([]byte("true")),
	})
	if rejected.Code != http.StatusConflict {
		t.Fatalf("创建时目标已存在应拒绝: %d %s", rejected.Code, rejected.Body.String())
	}

	raceTarget := "/home/" + owner.user.Username + "/no-replace-race.bin"
	rec := request(t, app, owner.token, http.MethodPost, "/api/v1/tus", nil, map[string]string{
		"Upload-Length":   "7",
		"Upload-Metadata": metadata(raceTarget, "no-replace-race.bin") + ",no_replace " + base64.StdEncoding.EncodeToString([]byte("true")),
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建无覆盖上传失败: %d %s", rec.Code, rec.Body.String())
	}
	id := uploadID(t, rec)
	// 同用户在创建后、发布前普通创建同名目标；publish 必须依赖 VFS 原子 NoReplace。
	conflicting, err := ufs.Create(context.Background(), raceTarget, vfs.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conflicting.Write([]byte("original")); err != nil {
		t.Fatal(err)
	}
	if err := conflicting.Close(); err != nil {
		t.Fatal(err)
	}

	final := request(t, app, owner.token, http.MethodPatch, "/api/v1/tus/"+id, []byte("updated"), map[string]string{
		"Content-Type":  "application/offset+octet-stream",
		"Upload-Offset": "0",
	})
	if final.Code != http.StatusNoContent {
		t.Fatalf("上传分片失败: %d %s", final.Code, final.Body.String())
	}
	var failed Upload
	if err := app.DB.First(&failed, "id = ?", id).Error; err != nil {
		t.Fatal(err)
	}
	if failed.PublicationStatus == publicationPublished {
		t.Fatal("目标已存在时无覆盖上传不应发布成功")
	}
	if failed.PublicationStatus != publicationFailed || failed.PublicationError == "" {
		t.Fatalf("发布冲突应记录失败: %+v", failed)
	}
	if failed.PublicationStatus == publicationFailed && failed.PublicationError == "" {
		t.Fatal("发布失败应有安全中文错误")
	}
	reader, err := ufs.Open(context.Background(), raceTarget)
	if err != nil {
		t.Fatal(err)
	}
	data, readErr := io.ReadAll(reader)
	_ = reader.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(data) != "original" {
		t.Fatalf("原内容被修改: %q", data)
	}
	otherStatus := request(t, app, other.token, http.MethodGet, "/api/v1/tus/"+id, nil, nil)
	if otherStatus.Code != http.StatusNotFound {
		t.Fatalf("他人查看无覆盖上传应 404，实际 %d", otherStatus.Code)
	}
}

func TestTusNoReplaceCapabilityAndSuccessfulPublish(t *testing.T) {
	app, _, owner, _ := newTestUpload(t)
	target := "/home/" + owner.user.Username + "/new-version.bin"
	rec := request(t, app, owner.token, http.MethodPost, "/api/v1/tus", nil, map[string]string{
		"Upload-Length": "7", "Upload-Metadata": metadata(target, "new-version.bin") + ",no_replace " + base64.StdEncoding.EncodeToString([]byte("true")),
	})
	if rec.Code != http.StatusCreated || rec.Header().Get("Upload-No-Replace") != "true" {
		t.Fatalf("无覆盖能力未确认: %d", rec.Code)
	}
	id := uploadID(t, rec)
	final := request(t, app, owner.token, http.MethodPatch, "/api/v1/tus/"+id, []byte("version"), map[string]string{"Content-Type": "application/offset+octet-stream", "Upload-Offset": "0"})
	if final.Code != http.StatusNoContent {
		t.Fatalf("上传失败 %d %s", final.Code, final.Body.String())
	}
	var up Upload
	if err := app.DB.First(&up, "id = ?", id).Error; err != nil {
		t.Fatal(err)
	}
	if !up.Published || !up.NoReplace || up.ContentSHA256 == "" {
		t.Fatalf("发布状态无效 %+v", up)
	}
	ufs, err := app.UserFSFor(context.Background(), owner.user, vfs.ReqMeta{Protocol: vfs.ProtoTUS})
	if err != nil {
		t.Fatal(err)
	}
	reader, err := ufs.Open(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	body, err := io.ReadAll(reader)
	if err != nil || string(body) != "version" {
		t.Fatalf("内容不一致 %q %v", body, err)
	}
}

func TestTusPublicationRecoversAfterCommitFailure(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		t.Run(fmt.Sprintf("replaced=%t", replaced), func(t *testing.T) {
			app, m, owner, _ := newTestUpload(t)
			ctx := context.Background()
			const filename = "receipt.bin"
			const content = "receipt-content"
			target := "/home/" + owner.user.Username + "/" + filename
			rec := request(t, app, owner.token, http.MethodPost, "/api/v1/tus", nil, map[string]string{
				"Upload-Length":   strconv.Itoa(len(content)),
				"Upload-Metadata": metadata(target, filename) + ",no_replace " + base64.StdEncoding.EncodeToString([]byte("true")),
			})
			if rec.Code != http.StatusCreated {
				t.Fatalf("创建上传失败: %d", rec.Code)
			}
			id := uploadID(t, rec)
			if err := app.DB.Exec(`CREATE TRIGGER reject_publication BEFORE UPDATE OF published ON uploads
				WHEN NEW.published = 1 BEGIN SELECT RAISE(ABORT, 'test commit failure'); END`).Error; err != nil {
				t.Fatal(err)
			}
			final := request(t, app, owner.token, http.MethodPatch, "/api/v1/tus/"+id, []byte(content), map[string]string{
				"Content-Type": "application/offset+octet-stream", "Upload-Offset": "0",
			})
			if final.Code != http.StatusNoContent {
				t.Fatalf("上传失败: %d", final.Code)
			}
			var up Upload
			if err := app.DB.First(&up, "id = ?", id).Error; err != nil {
				t.Fatal(err)
			}
			if up.Published || up.PublicationStatus != publicationPublishing || up.PublicationReceipt == "" {
				t.Fatalf("提交失败后必须保留发布凭证: %s", up.PublicationStatus)
			}
			ufs, err := app.UserFSFor(ctx, owner.user, vfs.ReqMeta{Protocol: vfs.ProtoTUS})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ufs.Stat(ctx, target); err != nil {
				t.Fatalf("文件应已发布: %v", err)
			}
			if replaced {
				w, err := ufs.Create(ctx, target, vfs.CreateOptions{Overwrite: true, Size: int64(len(content))})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := io.WriteString(w, content); err != nil {
					t.Fatal(err)
				}
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if err := app.DB.Exec("DROP TRIGGER reject_publication").Error; err != nil {
				t.Fatal(err)
			}
			err = m.publishReady(ctx)
			if replaced && !errs.IsCode(err, errs.CodeAlreadyExists) || !replaced && err != nil {
				t.Fatalf("重试结果错误: %v", err)
			}
			if err := app.DB.First(&up, "id = ?", id).Error; err != nil {
				t.Fatal(err)
			}
			expected := publicationPublished
			if replaced {
				expected = publicationFailed
			}
			if up.Published == replaced || up.PublicationStatus != expected {
				t.Fatalf("重试状态为 %s，应为 %s", up.PublicationStatus, expected)
			}
			if !replaced {
				want := sha256.Sum256([]byte(content))
				if up.ContentSHA256 != hex.EncodeToString(want[:]) {
					t.Fatal("恢复后的 SHA-256 不一致")
				}
			}
		})
	}
}
