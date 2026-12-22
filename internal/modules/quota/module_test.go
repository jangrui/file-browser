package quota

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"strings"
	"testing"
	"time"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/bus"
	"filebrowser/internal/core/coretest"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

type quotaFixture struct {
	app       *core.App
	module    *Module
	user      *store.User
	admin     *store.User
	group     *store.Group
	userToken string
	admToken  string
}

func newQuotaFixture(t *testing.T, userBytes, userFiles, groupBytes, groupFiles int64) *quotaFixture {
	t.Helper()
	app := coretest.New(t)
	ctx := context.Background()
	user := &store.User{
		Username: "member", Role: store.RoleUser, Status: store.StatusActive,
		UID: 2001, GID: 2001, Permissions: "*", QuotaBytes: userBytes, QuotaFiles: userFiles,
	}
	admin := &store.User{
		Username: "admin", Role: store.RoleAdmin, Status: store.StatusActive,
		UID: 2000, GID: 2000, Permissions: "*",
	}
	group := &store.Group{Name: "team", GID: 3001, QuotaBytes: groupBytes, QuotaFiles: groupFiles}
	for _, u := range []*store.User{user, admin} {
		if err := app.Store.CreateUser(ctx, u); err != nil {
			t.Fatalf("创建用户: %v", err)
		}
	}
	if err := app.Store.CreateGroup(ctx, group); err != nil {
		t.Fatalf("创建组: %v", err)
	}
	if err := app.Store.AddUserToGroup(ctx, store.UserGroup{UserID: user.ID, GroupID: group.ID}); err != nil {
		t.Fatalf("加入组: %v", err)
	}
	m := New().(*Module)
	if err := m.Init(app); err != nil {
		t.Fatalf("初始化 quota: %v", err)
	}
	if err := m.Rescan(ctx); err != nil {
		t.Fatalf("初始重算: %v", err)
	}
	userResult, err := app.Auth.IssueSession(ctx, user, auth.LoginAttempt{Protocol: vfs.ProtoHTTP})
	if err != nil {
		t.Fatalf("签发用户会话: %v", err)
	}
	adminResult, err := app.Auth.IssueSession(ctx, admin, auth.LoginAttempt{Protocol: vfs.ProtoHTTP})
	if err != nil {
		t.Fatalf("签发管理员会话: %v", err)
	}
	return &quotaFixture{app: app, module: m, user: user, admin: admin, group: group, userToken: userResult.Token, admToken: adminResult.Token}
}

func quotaUserFS(t *testing.T, f *quotaFixture) vfs.UserFS {
	t.Helper()
	ctx := context.Background()
	memberships, err := f.app.Store.UserMemberships(ctx, f.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	return f.app.VFS.For(ctx, vfs.NewPrincipal(f.user, memberships), vfs.ReqMeta{Protocol: vfs.ProtoSystem})
}

func writeExternal(t *testing.T, f *quotaFixture, root, name string, data []byte) {
	t.Helper()
	ctx := context.Background()
	st, err := f.app.Store.PrimaryStorage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	be, err := f.app.VFS.Backend(ctx, st.ID)
	if err != nil {
		t.Fatal(err)
	}
	w, err := be.OpenWriter(ctx, path.Join(root, name), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		_ = w.Close()
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

func mountFor(t *testing.T, fsys vfs.UserFS, kind string) vfs.MountView {
	t.Helper()
	mounts, err := fsys.Mounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, mount := range mounts {
		if mount.Kind == kind {
			return mount
		}
	}
	t.Fatalf("找不到挂载 kind=%s", kind)
	return vfs.MountView{}
}

func TestQuotaRescanAndServiceInterface(t *testing.T) {
	f := newQuotaFixture(t, 100, 0, 0, 0)
	fsys := quotaUserFS(t, f)
	home := mountFor(t, fsys, store.MountHome)
	writeExternal(t, f, home.Root, "external.bin", []byte("external"))
	if err := f.module.Rescan(context.Background()); err != nil {
		t.Fatalf("重算: %v", err)
	}
	var usage Usage
	if err := f.app.DB.First(&usage, "key = ?", userKey(f.user.ID)).Error; err != nil {
		t.Fatal(err)
	}
	if usage.Bytes != 8 || usage.Files != 1 || usage.Stale {
		t.Fatalf("用户统计 = %+v", usage)
	}
	svc, ok := f.app.Service("quota.rescan")
	if !ok {
		t.Fatal("quota.rescan 未注册")
	}
	rescan, ok := svc.(interface{ Rescan(context.Context) error })
	if !ok {
		t.Fatal("quota.rescan 接口不匹配")
	}
	if err := rescan.Rescan(context.Background()); err != nil {
		t.Fatalf("服务重算: %v", err)
	}
}

func TestQuotaBlocksUnknownAndFileCountWrites(t *testing.T) {
	f := newQuotaFixture(t, 0, 1, 0, 0)
	fsys := quotaUserFS(t, f)
	w, err := fsys.Create(context.Background(), "/home/"+f.user.Username+"/one.bin", vfs.CreateOptions{Size: 1})
	if err != nil {
		t.Fatalf("第一文件应允许: %v", err)
	}
	if _, err := w.Write([]byte("1")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.app.Bus.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := fsys.Create(context.Background(), "/home/"+f.user.Username+"/two.bin", vfs.CreateOptions{Size: 1}); !errs.IsCode(err, errs.CodeQuotaExceeded) {
		t.Fatalf("文件数超限应返回 quota_exceeded，实际 %v", err)
	}
}

func TestQuotaUnlimitedNewUserIgnoresStaleSnapshot(t *testing.T) {
	f := newQuotaFixture(t, 0, 0, 0, 0)
	ctx := context.Background()
	jit := &store.User{
		Username: "jit", Role: store.RoleUser, Status: store.StatusActive,
		UID: 2002, GID: 2002, Permissions: "*",
	}
	if err := f.app.Store.CreateUser(ctx, jit); err != nil {
		t.Fatal(err)
	}
	memberships, err := f.app.Store.UserMemberships(ctx, jit.ID)
	if err != nil {
		t.Fatal(err)
	}
	fsys := f.app.VFS.For(ctx, vfs.NewPrincipal(jit, memberships), vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	w, err := fsys.Create(ctx, "/home/"+jit.Username+"/first.bin", vfs.CreateOptions{Size: 3})
	if err != nil {
		t.Fatalf("无配额新用户不应被 stale 快照阻断: %v", err)
	}
	if _, err := w.Write([]byte("new")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.app.Bus.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	var rows int64
	if err := f.app.DB.Model(&Usage{}).Where("key = ?", userKey(jit.ID)).Count(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("无配额写入不应创建配额 reservation/usage 依赖，实际 usage 行=%d", rows)
	}
}

func TestQuotaLimitedGroupWithUnlimitedUser(t *testing.T) {
	f := newQuotaFixture(t, 0, 0, 4, 0)
	ctx := context.Background()
	jit := &store.User{
		Username: "jit-group", Role: store.RoleUser, Status: store.StatusActive,
		UID: 2011, GID: 2011, Permissions: "*",
	}
	if err := f.app.Store.CreateUser(ctx, jit); err != nil {
		t.Fatal(err)
	}
	if err := f.app.Store.AddUserToGroup(ctx, store.UserGroup{UserID: jit.ID, GroupID: f.group.ID}); err != nil {
		t.Fatal(err)
	}
	memberships, err := f.app.Store.UserMemberships(ctx, jit.ID)
	if err != nil {
		t.Fatal(err)
	}
	fsys := f.app.VFS.For(ctx, vfs.NewPrincipal(jit, memberships), vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	w, err := fsys.Create(ctx, "/groups/team/jit.bin", vfs.CreateOptions{Size: 4})
	if err != nil {
		t.Fatalf("组配额有效且用户无配额时不应阻断: %v", err)
	}
	if _, err := w.Write([]byte("data")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.app.Bus.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := fsys.Create(ctx, "/groups/team/blocked.bin", vfs.CreateOptions{Size: 1}); !errs.IsCode(err, errs.CodeQuotaExceeded) {
		t.Fatalf("组配额超限应拒绝，实际 %v", err)
	}
}

func TestQuotaBytesAndGroupApply(t *testing.T) {
	f := newQuotaFixture(t, 5, 0, 4, 0)
	fsys := quotaUserFS(t, f)
	w, err := fsys.Create(context.Background(), "/groups/team/data.bin", vfs.CreateOptions{Size: 4})
	if err != nil {
		t.Fatalf("组合法写入失败: %v", err)
	}
	if _, err := w.Write([]byte("data")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.app.Bus.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := fsys.Create(context.Background(), "/groups/team/more.bin", vfs.CreateOptions{Size: 1}); !errs.IsCode(err, errs.CodeQuotaExceeded) {
		t.Fatalf("组配额超限应返回 quota_exceeded，实际 %v", err)
	}
	var usage Usage
	if err := f.app.DB.First(&usage, "key = ?", userKey(f.user.ID)).Error; err != nil {
		t.Fatal(err)
	}
	if usage.Bytes != 4 {
		t.Fatalf("用户组空间写入统计 = %+v", usage)
	}
}

func TestQuotaReservationTTLConfigurable(t *testing.T) {
	f := newQuotaFixture(t, 100, 0, 0, 0)
	ctx := context.Background()
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/quota/settings", strings.NewReader(`{"reservation_ttl":"3h"}`))
	req.Header.Set("Authorization", "Bearer "+f.admToken)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.app.Router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("更新 reservation TTL: %d %s", rec.Code, rec.Body.String())
	}
	userReq := httptest.NewRequest(http.MethodPut, "/api/v1/admin/quota/settings", strings.NewReader(`{"reservation_ttl":"3h"}`))
	userReq.Header.Set("Authorization", "Bearer "+f.userToken)
	userReq.Header.Set("Content-Type", "application/json")
	userRec := httptest.NewRecorder()
	f.app.Router.ServeHTTP(userRec, userReq)
	if userRec.Code != http.StatusForbidden {
		t.Fatalf("普通用户不能修改 quota 设置，实际 %d", userRec.Code)
	}
	fsys := quotaUserFS(t, f)
	resolved, err := fsys.Resolve(ctx, "/home/"+f.user.Username+"/ttl.bin")
	if err != nil {
		t.Fatal(err)
	}
	memberships, err := f.app.Store.UserMemberships(ctx, f.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	principal := vfs.NewPrincipal(f.user, memberships)
	before := time.Now().UTC()
	if _, err := f.module.CheckWrite(ctx, vfs.QuotaRequest{
		Principal: principal, Meta: vfs.ReqMeta{Protocol: vfs.ProtoHTTP},
		Mount: resolved.Mount, VirtualPath: resolved.VirtualPath,
		Size: 1, OldSize: 0, NewFile: true,
	}); err != nil {
		t.Fatal(err)
	}
	key := reservationKey(f.user.ID, resolved.VirtualPath, vfs.ProtoHTTP, "", "")
	var reservation Reservation
	if err := f.app.DB.First(&reservation, "key = ?", key).Error; err != nil {
		t.Fatal(err)
	}
	want := before.Add(3 * time.Hour)
	if reservation.ExpiresAt.Before(want.Add(-time.Minute)) || reservation.ExpiresAt.After(want.Add(time.Minute)) {
		t.Fatalf("reservation TTL=%v，期望约 3h", reservation.ExpiresAt.Sub(before))
	}
}

func TestQuotaConfigChangeInvalidatesSnapshot(t *testing.T) {
	f := newQuotaFixture(t, 100, 0, 0, 0)
	ctx := context.Background()
	if err := f.app.DB.Create(&Reservation{
		Key: "stale-reservation", UserID: f.user.ID, VirtualPath: "/home/" + f.user.Username + "/old.bin",
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.app.DB.Create(&ReservationSubject{
		ReservationKey: "stale-reservation", SubjectKey: userKey(f.user.ID), ExpectedBytes: 1, NewFile: true,
	}).Error; err != nil {
		t.Fatal(err)
	}
	f.app.Bus.Publish(ctx, bus.Event{
		Type: bus.ConfigChange, Extra: map[string]any{"kind": "user", "id": f.user.ID},
	})
	if err := f.app.Bus.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	var usage Usage
	if err := f.app.DB.First(&usage, "key = ?", userKey(f.user.ID)).Error; err != nil {
		t.Fatal(err)
	}
	if !usage.Stale {
		t.Fatal("配额配置变更后快照必须标记为 stale")
	}
	var reservationCount int64
	if err := f.app.DB.Model(&Reservation{}).Where("user_id = ?", f.user.ID).Count(&reservationCount).Error; err != nil {
		t.Fatal(err)
	}
	if reservationCount != 0 {
		t.Fatalf("配额变更后仍残留 %d 个 reservation", reservationCount)
	}
	var subjectCount int64
	if err := f.app.DB.Model(&ReservationSubject{}).Where("reservation_key = ?", "stale-reservation").Count(&subjectCount).Error; err != nil {
		t.Fatal(err)
	}
	if subjectCount != 0 {
		t.Fatalf("配额变更后仍残留 %d 个 reservation subject", subjectCount)
	}
	fsys := quotaUserFS(t, f)
	if _, err := fsys.Create(ctx, "/home/"+f.user.Username+"/after-config.bin", vfs.CreateOptions{Size: 1}); !errs.IsCode(err, "quota_stale") {
		t.Fatalf("配额配置变更后必须要求重算，实际 %v", err)
	}
	if err := f.module.Rescan(ctx); err != nil {
		t.Fatalf("重算恢复失败: %v", err)
	}
	w, err := fsys.Create(ctx, "/home/"+f.user.Username+"/after-config.bin", vfs.CreateOptions{Size: 1})
	if err != nil {
		t.Fatalf("重算后写入失败: %v", err)
	}
	if _, err := w.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestQuotaDeletedSubjectDoesNotBlock(t *testing.T) {
	f := newQuotaFixture(t, 100, 0, 0, 0)
	ctx := context.Background()
	other := &store.User{
		Username: "delete-me", Role: store.RoleUser, Status: store.StatusActive,
		UID: 2010, GID: 2010, Permissions: "*", QuotaBytes: 1,
	}
	if err := f.app.Store.CreateUser(ctx, other); err != nil {
		t.Fatal(err)
	}
	f.app.Bus.Publish(ctx, bus.Event{
		Type: bus.ConfigChange, Extra: map[string]any{"kind": "user", "id": other.ID, "action": "delete"},
	})
	if err := f.app.Bus.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	var rows int64
	if err := f.app.DB.Model(&Usage{}).Where("key = ?", userKey(other.ID)).Count(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("删除用户后残留 usage 行=%d", rows)
	}
}

func TestQuotaStaleAndRescanHTTP(t *testing.T) {
	f := newQuotaFixture(t, 100, 0, 0, 0)
	// Simulate a stale snapshot after an external write until an explicit rescan.
	if err := f.app.DB.Model(&Usage{}).Where("key = ?", userKey(f.user.ID)).Update("stale", true).Error; err != nil {
		t.Fatal(err)
	}
	fsys := quotaUserFS(t, f)
	if _, err := fsys.Create(context.Background(), "/home/"+f.user.Username+"/stale.bin", vfs.CreateOptions{Size: 1}); !errs.IsCode(err, "quota_stale") {
		t.Fatalf("过期统计应拒绝写入，实际 %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/quota/rescan", nil)
	req.Header.Set("Authorization", "Bearer "+f.admToken)
	rec := httptest.NewRecorder()
	f.app.Router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("重算 HTTP 状态 = %d body=%s", rec.Code, rec.Body.String())
	}
	self := httptest.NewRequest(http.MethodGet, "/api/v1/quota", nil)
	self.Header.Set("Authorization", "Bearer "+f.userToken)
	selfRec := httptest.NewRecorder()
	f.app.Router.ServeHTTP(selfRec, self)
	if selfRec.Code != http.StatusOK || !bytes.Contains(selfRec.Body.Bytes(), []byte("limitations")) {
		t.Fatalf("个人配额响应 = %d %s", selfRec.Code, selfRec.Body.String())
	}
}

func TestQuotaRescanRejectsHeldLease(t *testing.T) {
	f := newQuotaFixture(t, 100, 0, 0, 0)
	lease, ok, err := f.app.Locker.TryLock(context.Background(), "quota.write", 5*time.Second)
	if err != nil || !ok {
		t.Fatalf("获取测试锁: ok=%v err=%v", ok, err)
	}
	defer lease.Unlock(context.Background())
	if err := f.module.Rescan(context.Background()); !errs.IsCode(err, errs.CodeConflict) {
		t.Fatalf("租约占用应拒绝重算，实际 %v", err)
	}
}

func TestQuotaSelfUnauthorized(t *testing.T) {
	f := newQuotaFixture(t, 100, 0, 0, 0)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/quota", nil)
	rec := httptest.NewRecorder()
	f.app.Router.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("未登录应 401，实际 %d", rec.Code)
	}
}

func TestQuotaIncludesDisplayName(t *testing.T) {
	f := newQuotaFixture(t, 100, 0, 200, 0)
	ctx := context.Background()
	f.user.DisplayName = "测试成员"
	if err := f.app.Store.SaveUser(ctx, f.user); err != nil {
		t.Fatal(err)
	}
	f.group.DisplayName = "  示例用户组  "
	if err := f.app.Store.SaveGroup(ctx, f.group); err != nil {
		t.Fatal(err)
	}
	wsGroup := &store.Group{Name: "ws-group", DisplayName: "   ", GID: 3002}
	if err := f.app.Store.CreateGroup(ctx, wsGroup); err != nil {
		t.Fatal(err)
	}
	if err := f.app.Store.AddUserToGroup(ctx, store.UserGroup{UserID: f.user.ID, GroupID: wsGroup.ID}); err != nil {
		t.Fatal(err)
	}

	selfReq := httptest.NewRequest(http.MethodGet, "/api/v1/quota", nil)
	selfReq.Header.Set("Authorization", "Bearer "+f.userToken)
	selfRec := httptest.NewRecorder()
	f.app.Router.ServeHTTP(selfRec, selfReq)
	if selfRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/quota = %d body=%s", selfRec.Code, selfRec.Body.String())
	}
	var selfResp selfQuotaResponse
	if err := json.Unmarshal(selfRec.Body.Bytes(), &selfResp); err != nil {
		t.Fatal(err)
	}
	if selfResp.User.DisplayName != "测试成员" {
		t.Fatalf("用户显示名 = %q，期望 测试成员", selfResp.User.DisplayName)
	}
	if len(selfResp.Groups) != 2 ||
		selfResp.Groups[0].DisplayName != "示例用户组" ||
		selfResp.Groups[1].DisplayName != "" {
		t.Fatalf("用户组配额显示名 = %+v", selfResp.Groups)
	}

	adminReq := httptest.NewRequest(http.MethodGet, "/api/v1/admin/quota", nil)
	adminReq.Header.Set("Authorization", "Bearer "+f.admToken)
	adminRec := httptest.NewRecorder()
	f.app.Router.ServeHTTP(adminRec, adminReq)
	if adminRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/admin/quota = %d body=%s", adminRec.Code, adminRec.Body.String())
	}
	var adminResp adminQuotaResponse
	if err := json.Unmarshal(adminRec.Body.Bytes(), &adminResp); err != nil {
		t.Fatal(err)
	}
	var foundGroup bool
	for _, item := range adminResp.Items {
		if item.Kind == "group" && item.SubjectID == f.group.ID {
			foundGroup = true
			if item.DisplayName != "示例用户组" {
				t.Fatalf("管理端用户组配额显示名 = %q，期望 示例用户组", item.DisplayName)
			}
		}
	}
	if !foundGroup {
		t.Fatalf("管理端配额列表中缺少测试用户组: %+v", adminResp.Items)
	}
}

func TestQuotaRecoversAfterMissedUploadSettlement(t *testing.T) {
	f := newQuotaFixture(t, 5, 0, 0, 0)
	ctx := context.Background()
	fsys := quotaUserFS(t, f)
	home := "/home/" + f.user.Username
	file := home + "/published.bin"
	writer, err := fsys.Create(ctx, file, vfs.CreateOptions{Size: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Abort()
	if _, err := writer.Write([]byte("data")); err != nil {
		t.Fatal(err)
	}

	// Hold the quota lease across the upload event, so settlement misses it.
	lease, ok, err := f.app.Locker.TryLock(ctx, "quota.write", time.Minute)
	if err != nil || !ok {
		t.Fatalf("acquiring quota lease: ok=%v err=%v", ok, err)
	}
	defer lease.Unlock(ctx)
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.app.Bus.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := lease.Unlock(ctx); err != nil {
		t.Fatal(err)
	}

	if err := f.module.Rescan(ctx); !errs.IsCode(err, errs.CodeConflict) {
		t.Fatalf("active reservation should block rescan, got %v", err)
	}
	expired := f.app.DB.Model(&Reservation{}).Where("user_id = ?", f.user.ID).
		Update("expires_at", time.Now().UTC().Add(-time.Minute))
	if expired.Error != nil || expired.RowsAffected != 1 {
		t.Fatalf("expected one outstanding reservation: rows=%d err=%v", expired.RowsAffected, expired.Error)
	}
	if next, err := fsys.Create(ctx, home+"/more.bin", vfs.CreateOptions{Size: 1}); !errs.IsCode(err, "quota_stale") {
		if next != nil {
			_ = next.Abort()
		}
		t.Fatalf("expired reservation should block writes until rescan, got %v", err)
	}
	if err := f.module.Rescan(ctx); err != nil {
		t.Fatal(err)
	}
	var usage Usage
	if err := f.app.DB.First(&usage, "key = ?", userKey(f.user.ID)).Error; err != nil {
		t.Fatal(err)
	}
	if usage.Stale || usage.Bytes != 4 || usage.Files != 1 {
		t.Fatalf("rescan should account for the published file: %+v", usage)
	}
	if next, err := fsys.Create(ctx, home+"/too-large.bin", vfs.CreateOptions{Size: 2}); !errs.IsCode(err, errs.CodeQuotaExceeded) {
		if next != nil {
			_ = next.Abort()
		}
		t.Fatalf("recovered quota should reject overflow, got %v", err)
	}
	allowed, err := fsys.Create(ctx, home+"/fits.bin", vfs.CreateOptions{Size: 1})
	if err != nil {
		t.Fatalf("recovered quota should allow the remaining byte: %v", err)
	}
	defer allowed.Abort()
	if _, err := allowed.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := allowed.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.app.Bus.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.app.DB.First(&usage, "key = ?", userKey(f.user.ID)).Error; err != nil {
		t.Fatal(err)
	}
	if usage.Stale || usage.Bytes != 5 || usage.Files != 2 {
		t.Fatalf("normal settlement should resume after recovery: %+v", usage)
	}
}

func TestQuotaAbortReleasesReservationWithoutStaling(t *testing.T) {
	f := newQuotaFixture(t, 10, 0, 0, 0)
	ctx := context.Background()
	fsys := quotaUserFS(t, f)
	home := "/home/" + f.user.Username

	// Unknown-size upload reserves all remaining quota (10 bytes), then exceeds it.
	writer, err := fsys.Create(ctx, home+"/over.bin", vfs.CreateOptions{Size: -1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write(bytes.Repeat([]byte("a"), 11)); !errs.IsCode(err, errs.CodeQuotaExceeded) {
		_ = writer.Abort()
		t.Fatalf("expected quota_exceeded on overflow write, got %v", err)
	}
	if err := writer.Abort(); err != nil {
		t.Fatalf("abort failed: %v", err)
	}
	if err := f.app.Bus.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	var reservations int64
	if err := f.app.DB.Model(&Reservation{}).Where("user_id = ?", f.user.ID).Count(&reservations).Error; err != nil {
		t.Fatal(err)
	}
	if reservations != 0 {
		t.Fatalf("aborted upload leaked %d reservation(s)", reservations)
	}
	var usage Usage
	if err := f.app.DB.First(&usage, "key = ?", userKey(f.user.ID)).Error; err != nil {
		t.Fatal(err)
	}
	if usage.Stale || usage.Bytes != 0 || usage.Files != 0 {
		t.Fatalf("cleanly aborted upload should keep usage fresh and unchanged: %+v", usage)
	}

	// Subsequent upload fitting within the quota must succeed immediately.
	fit, err := fsys.Create(ctx, home+"/fit.bin", vfs.CreateOptions{Size: 10})
	if err != nil {
		t.Fatalf("upload fitting remaining quota failed after abort: %v", err)
	}
	if _, err := fit.Write(bytes.Repeat([]byte("b"), 10)); err != nil {
		_ = fit.Abort()
		t.Fatal(err)
	}
	if err := fit.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.app.Bus.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.app.DB.First(&usage, "key = ?", userKey(f.user.ID)).Error; err != nil {
		t.Fatal(err)
	}
	if usage.Stale || usage.Bytes != 10 || usage.Files != 1 {
		t.Fatalf("unexpected usage after fit upload: %+v", usage)
	}
}
