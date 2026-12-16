package dataexchange

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/coretest"
	"filebrowser/internal/httpapi"
	"filebrowser/internal/modules/apikey"
	"filebrowser/internal/modules/tus"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

const testPassword = "Kq8fzmcp-vfwz-j8h6"

type fixture struct {
	module *Module
	app    *core.App
	router http.Handler
	admin  *store.User
	user   *store.User
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	app := coretest.New(t)
	ctx := context.Background()
	admin := &store.User{Username: "root", Role: store.RoleAdmin}
	user := &store.User{Username: "source"}
	for _, candidate := range []*store.User{admin, user} {
		if err := app.Auth.CreateLocalUser(ctx, candidate, testPassword); err != nil {
			t.Fatal(err)
		}
	}
	module := New().(*Module)
	if err := module.Init(app); err != nil {
		t.Fatal(err)
	}
	return &fixture{app: app, router: app.Router, admin: admin, user: user, module: module}
}

func (f *fixture) start(t *testing.T) {
	t.Helper()
	if err := f.app.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) token(t *testing.T, user *store.User) string {
	t.Helper()
	result, err := f.app.Auth.IssueSession(context.Background(), user, auth.LoginAttempt{})
	if err != nil {
		t.Fatal(err)
	}
	return result.Token
}

func (f *fixture) request(t *testing.T, method, path, token, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)
	return rec
}

func createSource(t *testing.T, f *fixture, name, content string) string {
	t.Helper()
	ufs, err := f.app.UserFSFor(context.Background(), f.user, vfs.ReqMeta{Protocol: vfs.ProtoTask})
	if err != nil {
		t.Fatal(err)
	}
	root := "/home/" + f.user.Username + "/project"
	if err := ufs.MkdirAll(context.Background(), root); err != nil {
		t.Fatal(err)
	}
	writer, err := ufs.Create(context.Background(), root+"/"+name, vfs.CreateOptions{Size: int64(len(content))})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return root
}

func createTargetAPIKey(t *testing.T, f *fixture, targetApp *core.App, targetUser *store.User) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/apikeys", strings.NewReader(`{"name":"exchange","scope":"write"}`))
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Content-Type", "application/json")
	result, err := targetApp.Auth.IssueSession(context.Background(), targetUser, auth.LoginAttempt{})
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+result.Token)
	rec := httptest.NewRecorder()
	targetApp.Router.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建目标 API Key 失败: %d %s", rec.Code, rec.Body.String())
	}
	var response struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	return response.Token
}

func TestDataExchangeUploadsHashesAndVerifies(t *testing.T) {
	source := newFixture(t)
	target := newFixture(t)
	source.app.Register(apikey.New())
	if err := source.app.Init(); err != nil {
		t.Fatal(err)
	}
	target.app.Register(apikey.New())
	target.app.Register(tus.New())
	target.app.Register(httpapi.New())
	if err := target.app.Init(); err != nil {
		t.Fatal(err)
	}
	if err := target.app.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	createSource(t, source, "hello.txt", "hello archive")
	apiKey := createTargetAPIKey(t, target, target.app, target.user)
	targetServer := httptest.NewServer(target.router)
	defer targetServer.Close()
	baseURL := targetServer.URL
	if err := source.app.Settings.Set(context.Background(), "dataexchange.allowed_cidrs", []string{"127.0.0.1/32"}); err != nil {
		t.Fatal(err)
	}
	if err := source.app.Settings.Set(context.Background(), "dataexchange.allow_http", true); err != nil {
		t.Fatal(err)
	}
	if err := source.app.Settings.Set(context.Background(), "dataexchange.allowed_hosts", []string{"127.0.0.1"}); err != nil {
		t.Fatal(err)
	}
	if err := target.app.Settings.Set(context.Background(), "tus.async_publish_threshold", 1); err != nil {
		t.Fatal(err)
	}
	jobPayload, _ := json.Marshal(jobRequest{
		Name:          "real",
		Enabled:       boolPtr(true),
		SourceUserID:  source.user.ID,
		SourceRoot:    "/home/" + source.user.Username + "/project",
		TargetBaseURL: baseURL,
		TargetRoot:    "/home/" + target.user.Username + "/archive",
		APIKey:        &apiKey,
	})
	rec := source.request(t, http.MethodPost, "/api/v1/admin/data-exchange/jobs", source.token(t, source.admin), string(jobPayload), nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建任务失败: %d %s", rec.Code, rec.Body.String())
	}
	var job Job
	if err := json.Unmarshal(rec.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	if !job.HasKey || job.KeyRef == "" {
		t.Fatalf("API Key 回执异常: has_key=%v ref=%q", job.HasKey, job.KeyRef)
	}
	if strings.Contains(rec.Body.String(), apiKey) {
		t.Fatal("响应泄露了 API Key")
	}
	runRec := source.request(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/data-exchange/jobs/%d/run", job.ID), source.token(t, source.admin), "", nil)
	if runRec.Code != http.StatusCreated {
		t.Fatalf("创建执行失败: %d %s", runRec.Code, runRec.Body.String())
	}
	var run Run
	if err := json.Unmarshal(runRec.Body.Bytes(), &run); err != nil {
		t.Fatal(err)
	}
	run = waitRun(t, source.app, run.ID)
	if run.Status != StatusSucceeded {
		t.Fatalf("执行状态 %s: %s", run.Status, run.Message)
	}
	var items []Item
	if err := source.app.DB.Where("run_id = ?", run.ID).Find(&items).Error; err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Status != StatusVerified || !items[0].RemoteStatus {
		t.Fatalf("items=%+v", items)
	}
	ufs, ufsErr := target.app.UserFSFor(context.Background(), target.user, vfs.ReqMeta{Protocol: vfs.ProtoSystem})
	if ufsErr != nil {
		t.Fatal(ufsErr)
	}
	reader, openErr := ufs.Open(context.Background(), run.VersionDir+"/hello.txt")
	if openErr != nil {
		t.Fatal(openErr)
	}
	content, readErr := io.ReadAll(reader)
	reader.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(content) != "hello archive" || hashContent(string(content)) != items[0].RemoteSHA256 {
		t.Fatalf("远端内容或哈希错误: %q %s", content, items[0].RemoteSHA256)
	}
}

func boolPtr(value bool) *bool { return &value }

func waitRun(t *testing.T, app *core.App, runID uint) Run {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var run Run
		if err := app.DB.First(&run, runID).Error; err != nil {
			t.Fatal(err)
		}
		switch run.Status {
		case StatusSucceeded, StatusPartial, StatusFailed, StatusCanceled:
			return run
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("执行超时")
	return Run{}
}

func hashContent(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func metadata(path, filename string) string {
	encode := func(key, value string) string {
		return key + " " + base64.StdEncoding.EncodeToString([]byte(value))
	}
	return encode("path", path) + "," + encode("filename", filename)
}

var _ = fmt.Sprintf
var _ = io.Discard
var _ = bytes.MinRead
