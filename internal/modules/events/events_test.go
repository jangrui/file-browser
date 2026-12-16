package events

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"filebrowser/internal/core"
	"filebrowser/internal/core/coretest"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

func eventUser(t *testing.T, app *core.App, username string) *store.User {
	t.Helper()
	user := &store.User{Username: username, Role: store.RoleUser}
	if err := app.Auth.CreateLocalUser(context.Background(), user, "Passw0rd-Events-123"); err != nil {
		t.Fatal(err)
	}
	return user
}

func eventIdentityFS(t *testing.T, app *core.App, user *store.User) vfs.UserFS {
	t.Helper()
	fs, err := app.UserFSFor(context.Background(), user, vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	if err != nil {
		t.Fatal(err)
	}
	return fs
}

func writeEventFile(t *testing.T, fs vfs.UserFS, virtualPath, body string) {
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

func readEventFile(t *testing.T, fs vfs.UserFS, virtualPath string) string {
	t.Helper()
	reader, err := fs.Open(context.Background(), virtualPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	body, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestConditionsMatchPathSizeUserAndProtocol(t *testing.T) {
	app := coretest.New(t)
	module := &Module{}
	if err := module.Init(app); err != nil {
		t.Fatal(err)
	}
	user := eventUser(t, app, "irhnvkvv")
	rule := Rule{Conditions: string(mustJSON(t, []Condition{
		{Type: "path", Value: "/home/irhnvkvv/*.txt"},
		{Type: "size", MinBytes: 4, MaxBytes: 8},
		{Type: "user", Values: []string{"IRHNVKVV"}},
		{Type: "protocol", Values: []string{"http"}},
		{Type: "extension", Values: []string{".txt"}},
	}))}
	event := core.Event{
		VirtualPath: "/home/irhnvkvv/a.txt", Size: 6, Username: "irhnvkvv",
		UserID: user.ID, Protocol: vfs.ProtoHTTP,
	}
	matched, err := module.conditionsMatch(context.Background(), rule, event)
	if err != nil {
		t.Fatal(err)
	}
	if !matched {
		t.Fatal("满足全部条件的普通文件事件应匹配")
	}
	event.Protocol = vfs.ProtoSFTP
	matched, err = module.conditionsMatch(context.Background(), rule, event)
	if err != nil {
		t.Fatal(err)
	}
	if matched {
		t.Fatal("错误协议不应匹配")
	}
}

func TestWebhookFailsClosedWithoutAllowlist(t *testing.T) {
	app := coretest.New(t)
	module := &Module{}
	if err := module.Init(app); err != nil {
		t.Fatal(err)
	}
	module.setPolicyForTest(WebhookPolicy{Timeout: time.Second, AllowedCIDRs: nil, BlockPrivate: true})
	action := &actionContext{
		m: module, ctx: context.Background(),
		action: Action{Type: "webhook", URL: "https://198.51.100.10/hook", Method: http.MethodPost},
		tpl:    ActionTemplate{},
	}
	if err := action.webhook(); !errs.IsCode(err, errs.CodeForbidden) {
		t.Fatalf("空白名单必须拒绝 webhook，得到 %v", err)
	}
}

func TestWebhookDoesNotFollowRedirect(t *testing.T) {
	var redirected atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()
	start := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer start.Close()

	app := coretest.New(t)
	module := &Module{}
	if err := module.Init(app); err != nil {
		t.Fatal(err)
	}
	module.setPolicyForTest(WebhookPolicy{
		Timeout: time.Second, MaxBodyBytes: 1024, AllowedCIDRs: []string{"127.0.0.1/32"},
	})
	action := &actionContext{
		m: module, ctx: context.Background(),
		action: Action{Type: "webhook", URL: start.URL, Method: http.MethodGet},
		tpl:    ActionTemplate{},
	}
	err := action.webhook()
	if !errs.IsCode(err, "webhook_failed") {
		t.Fatalf("重定向应作为失败返回，得到 %v", err)
	}
	if redirected.Load() != 0 {
		t.Fatal("webhook 不应跟随重定向")
	}
}

func TestFileActionUsesUserFSAndPersistsRun(t *testing.T) {
	app := coretest.New(t)
	module := &Module{}
	if err := module.Init(app); err != nil {
		t.Fatal(err)
	}
	user := eventUser(t, app, "hqvnvzjd")
	fs := eventIdentityFS(t, app, user)
	source := "/home/hqvnvzjd/source.txt"
	destination := "/home/hqvnvzjd/copied-source.txt"
	writeEventFile(t, fs, source, "copy me")

	action := Action{
		Name: "copy", Type: "copy", Scope: "user", Path: "/home/hqvnvzjd/copied-{{.Base}}",
	}
	if err := app.DB.Create(&action).Error; err != nil {
		t.Fatal(err)
	}
	rule := Rule{
		Name: "manual-copy", Enabled: true, Triggers: string(mustJSON(t, []string{"manual"})),
		Conditions: "[]", ActionIDs: string(mustJSON(t, []uint{action.ID})),
	}
	if err := app.DB.Create(&rule).Error; err != nil {
		t.Fatal(err)
	}
	event := core.Event{
		ID: "evt-copy", Type: "manual", UserID: user.ID, Username: user.Username,
		VirtualPath: source, Size: int64(len("copy me")), Protocol: vfs.ProtoHTTP,
	}
	runID, err := module.createRun(context.Background(), rule, "manual", event, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := readEventFile(t, fs, destination); got != "copy me" {
		t.Fatalf("复制内容不一致：%q", got)
	}
	run, err := module.loadRun(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != "success" || run.Attempts != 1 {
		t.Fatalf("运行记录不正确：%+v", run)
	}
}

func TestMissingExtensionFailsRunAndSchedulesRetry(t *testing.T) {
	app := coretest.New(t)
	module := &Module{}
	if err := module.Init(app); err != nil {
		t.Fatal(err)
	}
	user := eventUser(t, app, "jvrnvjwr")
	action := Action{Name: "quota", Type: "quota_rescan", Scope: "system"}
	if err := app.DB.Create(&action).Error; err != nil {
		t.Fatal(err)
	}
	rule := Rule{
		Name: "quota-missing", Enabled: true, Triggers: string(mustJSON(t, []string{"manual"})),
		Conditions: "[]", ActionIDs: string(mustJSON(t, []uint{action.ID})), MaxRetries: 1,
	}
	if err := app.DB.Create(&rule).Error; err != nil {
		t.Fatal(err)
	}
	event := core.Event{ID: "evt-quota", Type: "manual", UserID: user.ID, Protocol: vfs.ProtoHTTP}
	runID, err := module.createRun(context.Background(), rule, "manual", event, true)
	if err != nil {
		t.Fatal(err)
	}
	run, err := module.loadRun(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != "pending" || run.NextRetryAt == nil || !strings.Contains(run.Error, "quota.rescan") {
		t.Fatalf("扩展缺失应生成可重试失败记录：%+v", run)
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
