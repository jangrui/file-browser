package audit

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/bus"
	"filebrowser/internal/core/coretest"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

type auditFixture struct {
	app         *core.App
	module      *Module
	adminToken  string
	memberToken string
	adminUser   *store.User
	memberUser  *store.User
}

func newAuditFixture(t *testing.T) *auditFixture {
	t.Helper()
	app := coretest.New(t)
	ctx := context.Background()
	adminUser := &store.User{Username: "admin", Role: store.RoleAdmin}
	memberUser := &store.User{Username: "member", Role: store.RoleUser}
	if err := app.Auth.CreateLocalUser(ctx, adminUser, "{{SECRET_vfdyycvp}}"); err != nil {
		t.Fatalf("创建管理员失败: %v", err)
	}
	if err := app.Auth.CreateLocalUser(ctx, memberUser, "{{SECRET_hoetksnw}}"); err != nil {
		t.Fatalf("创建普通用户失败: %v", err)
	}
	moduleValue := New()
	module, ok := moduleValue.(*Module)
	if !ok {
		t.Fatalf("New 返回类型错误: %T", moduleValue)
	}
	if err := module.Init(app); err != nil {
		t.Fatalf("初始化审计模块失败: %v", err)
	}
	app.Public.Get("/audit-probe", func(writer http.ResponseWriter, request *http.Request) {
		httpx.OK(writer, map[string]any{"ok": true})
	})
	fixture := &auditFixture{
		app:         app,
		module:      module,
		adminToken:  loginAuditToken(t, app, "admin", "{{SECRET_vfdyycvp}}"),
		memberToken: loginAuditToken(t, app, "member", "{{SECRET_hoetksnw}}"),
		adminUser:   adminUser,
		memberUser:  memberUser,
	}
	flushAuditBus(t, app)
	return fixture
}

func loginAuditToken(t *testing.T, app *core.App, username, password string) string {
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

func flushAuditBus(t *testing.T, app *core.App) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := app.Bus.Flush(ctx); err != nil {
		t.Fatalf("等待审计事件处理失败: %v", err)
	}
}

func performAuditRequest(t *testing.T, fixture *auditFixture, method, target, token string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, target, nil)
	request.RemoteAddr = "127.0.0.1:32100"
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	fixture.app.Router.ServeHTTP(response, request)
	return response
}

func assertAuditError(t *testing.T, response *httptest.ResponseRecorder, status int, code string) {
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

func TestBusAuditAcrossProtocolsAndHTTPFiltering(t *testing.T) {
	fixture := newAuditFixture(t)
	ctx := context.Background()
	events := []core.Event{
		{Type: bus.Upload, Protocol: vfs.ProtoHTTP, Username: "member", UserID: fixture.memberUser.ID, VirtualPath: "/home/member/http.txt", Status: bus.StatusOK},
		{Type: bus.Upload, Protocol: vfs.ProtoTUS, Username: "member", UserID: fixture.memberUser.ID, VirtualPath: "/home/member/tus.txt", Status: bus.StatusOK},
		{Type: bus.Upload, Protocol: vfs.ProtoSFTP, Username: "member", UserID: fixture.memberUser.ID, VirtualPath: "/home/member/sftp.txt", Status: bus.StatusOK},
		{Type: bus.Upload, Protocol: vfs.ProtoWebDAV, Username: "member", UserID: fixture.memberUser.ID, VirtualPath: "/home/member/dav.txt", Status: bus.StatusOK},
	}
	for _, event := range events {
		fixture.app.Bus.Publish(ctx, event)
	}
	preEvent := &core.Event{Type: bus.PreUpload, Protocol: vfs.ProtoTask, Username: "member", VirtualPath: "/home/member/pre.txt"}
	if err := fixture.app.Bus.Pre(ctx, preEvent); err != nil {
		t.Fatalf("审计前置事件写入失败: %v", err)
	}
	flushAuditBus(t, fixture.app)

	response := performAuditRequest(t, fixture, http.MethodGet, "/api/v1/audit-probe", "")
	if response.Code != http.StatusOK {
		t.Fatalf("审计 HTTP 探测失败: %d %s", response.Code, response.Body.String())
	}
	flushAuditBus(t, fixture.app)

	response = performAuditRequest(t, fixture, http.MethodGet, "/api/v1/admin/audit?type=upload&protocol=sftp", fixture.adminToken)
	if response.Code != http.StatusOK {
		t.Fatalf("查询审计日志失败: %d %s", response.Code, response.Body.String())
	}
	var list httpx.List[auditView]
	if err := json.Unmarshal(response.Body.Bytes(), &list); err != nil {
		t.Fatalf("解析审计列表失败: %v；响应 %s", err, response.Body.String())
	}
	if list.Total != 1 || len(list.Items) != 1 || list.Items[0].Protocol != vfs.ProtoSFTP {
		t.Fatalf("协议过滤结果错误: %+v", list)
	}

	response = performAuditRequest(t, fixture, http.MethodGet, "/api/v1/admin/audit?path=sftp.txt", fixture.adminToken)
	if response.Code != http.StatusOK {
		t.Fatalf("路径过滤失败: %d %s", response.Code, response.Body.String())
	}
	if err := json.Unmarshal(response.Body.Bytes(), &list); err != nil {
		t.Fatalf("解析路径过滤失败: %v", err)
	}
	if list.Total != 1 {
		t.Fatalf("路径过滤数量 %d，期望 1", list.Total)
	}

	var requestEntry Entry
	if err := fixture.app.DB.Where("type = ? AND request_path = ?", "http-request", "/api/v1/audit-probe").First(&requestEntry).Error; err != nil {
		t.Fatalf("未记录 HTTP 请求审计: %v", err)
	}
	if requestEntry.RequestMethod != http.MethodGet || requestEntry.RequestStatus != http.StatusOK {
		t.Fatalf("HTTP 审计元数据错误: %+v", requestEntry)
	}

	var preEntry Entry
	if err := fixture.app.DB.Where("type = ?", bus.PreUpload).First(&preEntry).Error; err != nil {
		t.Fatalf("未记录 Bus 前置事件: %v", err)
	}

	assertAuditError(t, performAuditRequest(t, fixture, http.MethodGet, "/api/v1/admin/audit", fixture.memberToken), http.StatusForbidden, errs.CodeForbidden)
	assertAuditError(t, performAuditRequest(t, fixture, http.MethodGet, "/api/v1/admin/audit", ""), http.StatusUnauthorized, errs.CodeUnauthorized)
}

func TestCSVFormulaProtectionAndImmutableRecords(t *testing.T) {
	fixture := newAuditFixture(t)
	fixture.app.Bus.Publish(context.Background(), core.Event{
		Type:        "formula-test",
		Protocol:    vfs.ProtoHTTP,
		Username:    "=1+1",
		UserID:      fixture.memberUser.ID,
		VirtualPath: "@SUM(1+1)",
		TargetPath:  "+cmd",
		Status:      bus.StatusFailed,
		Error:       "-2+3",
		Extra:       map[string]any{"note": "=danger"},
	})
	flushAuditBus(t, fixture.app)

	response := performAuditRequest(t, fixture, http.MethodGet, "/api/v1/admin/audit/export.csv?type=formula-test", fixture.adminToken)
	if response.Code != http.StatusOK {
		t.Fatalf("导出 CSV 失败: %d %s", response.Code, response.Body.String())
	}
	records, err := csv.NewReader(strings.NewReader(response.Body.String())).ReadAll()
	if err != nil {
		t.Fatalf("解析 CSV 失败: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("CSV 行数 %d，期望 2: %+v", len(records), records)
	}
	row := records[1]
	for _, index := range []int{3, 7, 8, 11} {
		if !strings.HasPrefix(row[index], "'") {
			t.Fatalf("CSV 第 %d 列未防公式注入: %q", index, row[index])
		}
	}

	var entry Entry
	if err := fixture.app.DB.Where("type = ?", "formula-test").First(&entry).Error; err != nil {
		t.Fatalf("读取审计记录失败: %v", err)
	}
	deleteResponse := performAuditRequest(t, fixture, http.MethodDelete, "/api/v1/admin/audit/"+strconv.FormatUint(uint64(entry.ID), 10), fixture.adminToken)
	assertAuditError(t, deleteResponse, http.StatusMethodNotAllowed, "method_not_allowed")
	var count int64
	if err := fixture.app.DB.Model(&Entry{}).Where("id = ?", entry.ID).Count(&count).Error; err != nil {
		t.Fatalf("检查审计记录失败: %v", err)
	}
	if count != 1 {
		t.Fatalf("审计记录被删除，剩余 %d", count)
	}
	if err := fixture.app.DB.Delete(&Entry{}, entry.ID).Error; err == nil {
		t.Fatal("数据库直接删除审计记录未被拒绝")
	}
}

func TestRetentionCleanupOnlyDeletesExpiredRows(t *testing.T) {
	fixture := newAuditFixture(t)
	oldEntry := Entry{EventID: "old", Type: "old", Time: time.Now().UTC().AddDate(0, 0, -100), ExtraJSON: "{}"}
	newEntry := Entry{EventID: "new", Type: "new", Time: time.Now().UTC(), ExtraJSON: "{}"}
	seedContext := context.WithValue(context.Background(), auditBypassKey{}, true)
	if err := fixture.app.DB.WithContext(seedContext).Create(&oldEntry).Error; err != nil {
		t.Fatalf("写入旧审计记录失败: %v", err)
	}
	if err := fixture.app.DB.WithContext(seedContext).Create(&newEntry).Error; err != nil {
		t.Fatalf("写入新审计记录失败: %v", err)
	}
	if err := fixture.module.cleanupOnce(context.Background()); err != nil {
		t.Fatalf("清理过期审计记录失败: %v", err)
	}
	var oldCount int64
	if err := fixture.app.DB.Model(&Entry{}).Where("id = ?", oldEntry.ID).Count(&oldCount).Error; err != nil {
		t.Fatalf("检查旧记录失败: %v", err)
	}
	var newCount int64
	if err := fixture.app.DB.Model(&Entry{}).Where("id = ?", newEntry.ID).Count(&newCount).Error; err != nil {
		t.Fatalf("检查新记录失败: %v", err)
	}
	if oldCount != 0 || newCount != 1 {
		t.Fatalf("保留期清理结果错误: old=%d new=%d", oldCount, newCount)
	}
}
