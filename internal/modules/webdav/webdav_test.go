package webdav

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/webdav"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/coretest"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

const testPassword = "correct-horse-battery-staple"

func TestWebDAVRoundTripAndOperations(t *testing.T) {
	app := newApp(t)
	createUser(t, app, "webdav-user")

	put := request(t, app, "webdav-user", http.MethodPut, "/dav/home/webdav-user/note.txt", strings.NewReader("hello webdav"), nil)
	if put.Code != http.StatusCreated {
		t.Fatalf("PUT 状态 = %d, body=%s", put.Code, put.Body.String())
	}
	get := request(t, app, "webdav-user", http.MethodGet, "/dav/home/webdav-user/note.txt", nil, nil)
	if get.Code != http.StatusOK || get.Body.String() != "hello webdav" {
		t.Fatalf("GET 状态/内容错误: %d %q", get.Code, get.Body.String())
	}
	session, err := app.Auth.Login(context.Background(), auth.LoginAttempt{
		Username: "webdav-user", Password: testPassword, Protocol: "test",
	})
	if err != nil {
		t.Fatalf("签发 Bearer 会话: %v", err)
	}
	bearerReq := httptest.NewRequest(http.MethodGet, "/dav/home/webdav-user/note.txt", nil)
	bearerReq.Header.Set("Authorization", "Bearer "+session.Token)
	bearerRec := httptest.NewRecorder()
	app.Router.ServeHTTP(bearerRec, bearerReq)
	if bearerRec.Code != http.StatusOK || bearerRec.Body.String() != "hello webdav" {
		t.Fatalf("Bearer GET 状态/内容错误: %d %q", bearerRec.Code, bearerRec.Body.String())
	}
	user, err := app.Store.GetUserByUsername(context.Background(), "webdav-user")
	if err != nil {
		t.Fatal(err)
	}
	userFS, err := app.UserFSFor(context.Background(), user, vfs.ReqMeta{Protocol: vfs.ProtoWebDAV})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := userFS.Stat(context.Background(), "/home/webdav-user"); err != nil {
		t.Fatalf("直接通过 UserFS Stat 家目录: %v", err)
	}

	propfind := request(t, app, "webdav-user", "PROPFIND", "/dav/home/webdav-user", nil, map[string]string{"Depth": "1"})
	if propfind.Code != http.StatusMultiStatus || !strings.Contains(propfind.Body.String(), "note.txt") {
		t.Logf("PROPFIND headers=%v", propfind.Header())
		t.Fatalf("PROPFIND 状态/内容错误: %d %s", propfind.Code, propfind.Body.String())
	}

	copyReq := request(t, app, "webdav-user", "COPY", "/dav/home/webdav-user/note.txt", nil, map[string]string{
		"Destination": absoluteURL("/dav/home/webdav-user/copy.txt"),
		"Overwrite":   "T",
	})
	if copyReq.Code != http.StatusCreated {
		t.Fatalf("COPY 状态 = %d, body=%s", copyReq.Code, copyReq.Body.String())
	}
	moveReq := request(t, app, "webdav-user", "MOVE", "/dav/home/webdav-user/copy.txt", nil, map[string]string{
		"Destination": absoluteURL("/dav/home/webdav-user/moved.txt"),
		"Overwrite":   "T",
	})
	if moveReq.Code != http.StatusCreated {
		t.Fatalf("MOVE 状态 = %d, body=%s", moveReq.Code, moveReq.Body.String())
	}
	moved := request(t, app, "webdav-user", http.MethodGet, "/dav/home/webdav-user/moved.txt", nil, nil)
	if moved.Code != http.StatusOK || moved.Body.String() != "hello webdav" {
		t.Fatalf("MOVE 后内容错误: %d %q", moved.Code, moved.Body.String())
	}

	lockBody := `<?xml version="1.0" encoding="utf-8"?>
<D:lockinfo xmlns:D="DAV:">
  <D:lockscope><D:exclusive/></D:lockscope>
  <D:locktype><D:write/></D:locktype>
  <D:owner><D:href>webdav-test</D:href></D:owner>
</D:lockinfo>`
	lock := request(t, app, "webdav-user", "LOCK", "/dav/home/webdav-user/moved.txt", strings.NewReader(lockBody), map[string]string{
		"Timeout": "Second-60",
		"Depth":   "0",
	})
	if lock.Code != http.StatusOK || !strings.Contains(lock.Body.String(), "locktoken") {
		t.Fatalf("LOCK 状态/内容错误: %d %s", lock.Code, lock.Body.String())
	}

	readOnly := request(t, app, "webdav-user", http.MethodPut, "/dav/public/forbidden.txt", strings.NewReader("blocked"), nil)
	if readOnly.Code != http.StatusForbidden || !strings.Contains(readOnly.Body.String(), `"code":"read_only"`) {
		t.Fatalf("只读目录必须拒绝: %d %s", readOnly.Code, readOnly.Body.String())
	}
}

func TestWebDAVBasicMFAIsEnforced(t *testing.T) {
	app := newApp(t)
	createUser(t, app, "mfa-user")
	app.Auth.AddLoginHook(auth.LoginHookFuncs{
		After: func(_ context.Context, attempt *auth.LoginAttempt, _ *store.User) error {
			if attempt.OTP != "654321" {
				return auth.ErrMFARequired()
			}
			return nil
		},
	})

	requestHeaders := map[string]string{"Content-Type": "text/plain"}
	denied := request(t, app, "mfa-user", http.MethodPut, "/dav/home/mfa-user/a.txt", strings.NewReader("mfa"), requestHeaders)
	if denied.Code != http.StatusUnauthorized || !strings.Contains(denied.Body.String(), `"code":"mfa_required"`) {
		t.Fatalf("缺少 MFA 时必须拒绝: %d %s", denied.Code, denied.Body.String())
	}
	requestHeaders["X-FileBrowser-OTP"] = "654321"
	allowed := request(t, app, "mfa-user", http.MethodPut, "/dav/home/mfa-user/a.txt", strings.NewReader("mfa"), requestHeaders)
	if allowed.Code != http.StatusCreated {
		t.Fatalf("有效 MFA 应允许上传: %d %s", allowed.Code, allowed.Body.String())
	}
}

func TestWebDAVGroupLockUsesPhysicalResource(t *testing.T) {
	nodeA := newApp(t)
	nodeB := newSharedApp(t, nodeA)
	owner := createUser(t, nodeA, "group-owner")
	writer := createUser(t, nodeA, "group-writer")
	reader := createUser(t, nodeA, "readonly")
	group := &store.Group{Name: "shared-group", DisplayName: "共享用户组", GID: 4242}
	if err := nodeA.Store.CreateGroup(context.Background(), group); err != nil {
		t.Fatal(err)
	}
	for _, membership := range []store.UserGroup{
		{UserID: owner.ID, GroupID: group.ID},
		{UserID: writer.ID, GroupID: group.ID},
		{UserID: reader.ID, GroupID: group.ID, ReadOnly: true},
	} {
		if err := nodeA.Store.AddUserToGroup(context.Background(), membership); err != nil {
			t.Fatal(err)
		}
	}

	groupPath := "/dav/groups/" + group.Name + "/shared.txt"
	put := request(t, nodeA, owner.Username, http.MethodPut, groupPath, strings.NewReader("before"), nil)
	if put.Code != http.StatusCreated {
		t.Fatalf("写组共享文件失败: %d %s", put.Code, put.Body.String())
	}
	lock := request(t, nodeA, owner.Username, "LOCK", groupPath, strings.NewReader(lockBody()), map[string]string{
		"Depth": "0", "Timeout": "Second-60",
	})
	if lock.Code != http.StatusOK {
		t.Fatalf("组共享文件 LOCK 失败: %d %s", lock.Code, lock.Body.String())
	}
	token := lockToken(t, lock)

	denied := request(t, nodeB, writer.Username, http.MethodPut, groupPath, strings.NewReader("bypassed"), nil)
	if denied.Code != http.StatusLocked {
		t.Fatalf("组内另一用户无 If 写入必须返回 423: %d %s", denied.Code, denied.Body.String())
	}
	unchanged := request(t, nodeB, owner.Username, http.MethodGet, groupPath, nil, nil)
	if unchanged.Code != http.StatusOK || unchanged.Body.String() != "before" {
		t.Fatalf("被组锁保护的文件发生了写入: %d %q", unchanged.Code, unchanged.Body.String())
	}
	crossToken := request(t, nodeB, writer.Username, http.MethodPut, groupPath, strings.NewReader("cross-token"), map[string]string{
		"If": "(<" + token + ">)",
	})
	if crossToken.Code != http.StatusPreconditionFailed {
		t.Fatalf("其他用户不能复用本用户 token: %d %s", crossToken.Code, crossToken.Body.String())
	}
	crossUnlock := request(t, nodeB, writer.Username, "UNLOCK", groupPath, nil, map[string]string{
		"Lock-Token": "<" + token + ">",
	})
	if crossUnlock.Code != http.StatusConflict {
		t.Fatalf("其他用户不能解锁本用户 token: %d %s", crossUnlock.Code, crossUnlock.Body.String())
	}
	readOnlyLock := request(t, nodeB, reader.Username, "LOCK", groupPath, strings.NewReader(lockBody()), map[string]string{
		"Depth": "0", "Timeout": "Second-60",
	})
	if readOnlyLock.Code != http.StatusForbidden {
		t.Fatalf("只读组成员不能通过 LOCK 占锁: %d %s", readOnlyLock.Code, readOnlyLock.Body.String())
	}

	ownerHome := "/dav/home/" + owner.Username + "/home-lock.txt"
	writerHome := "/dav/home/" + writer.Username + "/home-lock.txt"
	if rec := request(t, nodeA, owner.Username, http.MethodPut, ownerHome, strings.NewReader("owner-home"), nil); rec.Code != http.StatusCreated {
		t.Fatalf("写用户 A home 失败: %d %s", rec.Code, rec.Body.String())
	}
	if rec := request(t, nodeA, writer.Username, http.MethodPut, writerHome, strings.NewReader("writer-home"), nil); rec.Code != http.StatusCreated {
		t.Fatalf("写用户 B home 失败: %d %s", rec.Code, rec.Body.String())
	}
	homeLock := request(t, nodeA, owner.Username, "LOCK", ownerHome, strings.NewReader(lockBody()), map[string]string{
		"Depth": "0", "Timeout": "Second-60",
	})
	if homeLock.Code != http.StatusOK {
		t.Fatalf("用户 A 锁 home 失败: %d %s", homeLock.Code, homeLock.Body.String())
	}
	if rec := request(t, nodeB, writer.Username, http.MethodPut, writerHome, strings.NewReader("writer-after"), nil); rec.Code != http.StatusCreated {
		t.Fatalf("不同 home 不应互相阻塞: %d %s", rec.Code, rec.Body.String())
	}

	unlock := request(t, nodeB, owner.Username, "UNLOCK", groupPath, nil, map[string]string{
		"Lock-Token": "<" + token + ">",
	})
	if unlock.Code != http.StatusNoContent {
		t.Fatalf("组锁 UNLOCK 失败: %d %s", unlock.Code, unlock.Body.String())
	}
	allowed := request(t, nodeB, writer.Username, http.MethodPut, groupPath, strings.NewReader("after"), nil)
	if allowed.Code != http.StatusCreated {
		t.Fatalf("组锁释放后写入失败: %d %s", allowed.Code, allowed.Body.String())
	}
}

func TestWebDAVLocksAcrossInstances(t *testing.T) {
	nodeA := newApp(t)
	nodeB := newSharedApp(t, nodeA)
	owner := createUser(t, nodeA, "lock-user")
	createUser(t, nodeA, "other-user")
	path := "/dav/home/lock-user/shared.txt"
	put := request(t, nodeA, "lock-user", http.MethodPut, path, strings.NewReader("before"), nil)
	if put.Code != http.StatusCreated {
		t.Fatalf("预置文件失败: %d %s", put.Code, put.Body.String())
	}

	lock := request(t, nodeA, "lock-user", "LOCK", path, strings.NewReader(lockBody()), map[string]string{
		"Depth": "0", "Timeout": "Second-60",
	})
	if lock.Code != http.StatusOK {
		t.Fatalf("LOCK 状态 = %d, body=%s", lock.Code, lock.Body.String())
	}
	token := lockToken(t, lock)
	var record lockRecord
	if err := nodeB.DB.Where("namespace = ? AND root = ?", "user:"+strconv.FormatUint(uint64(owner.ID), 10), "/home/lock-user/shared.txt").
		First(&record).Error; err != nil {
		t.Fatalf("读取持久化锁: %v", err)
	}
	if record.Token != token || record.OwnerXML != "<D:href>webdav-test</D:href>" {
		t.Fatalf("锁 Owner/token 落库错误: %+v", record)
	}
	denied := request(t, nodeB, "lock-user", http.MethodPut, path, strings.NewReader("denied"), nil)
	if denied.Code != http.StatusLocked {
		t.Fatalf("另一实例无 If 写入必须返回 423: %d %s", denied.Code, denied.Body.String())
	}
	unchanged := request(t, nodeA, "lock-user", http.MethodGet, path, nil, nil)
	if unchanged.Code != http.StatusOK || unchanged.Body.String() != "before" {
		t.Fatalf("无 If 写入后内容变化: %d %q", unchanged.Code, unchanged.Body.String())
	}

	allowed := request(t, nodeB, "lock-user", http.MethodPut, path, strings.NewReader("after"), map[string]string{
		"If": "(<" + token + ">)",
	})
	if allowed.Code != http.StatusCreated {
		t.Fatalf("带合法 If 的跨实例写入失败: %d %s", allowed.Code, allowed.Body.String())
	}
	written := request(t, nodeA, "lock-user", http.MethodGet, path, nil, nil)
	if written.Code != http.StatusOK || written.Body.String() != "after" {
		t.Fatalf("带 If 写入内容错误: %d %q", written.Code, written.Body.String())
	}

	other := request(t, nodeB, "other-user", "LOCK", "/dav/home/other-user/shared.txt", strings.NewReader(lockBody()), map[string]string{
		"Depth": "0", "Timeout": "Second-60",
	})
	if other.Code != http.StatusCreated {
		t.Fatalf("不同用户相同相对路径应隔离: %d %s", other.Code, other.Body.String())
	}
	otherToken := lockToken(t, other)
	crossUnlock := request(t, nodeB, "other-user", "UNLOCK", "/dav/home/other-user/shared.txt", nil, map[string]string{
		"Lock-Token": "<" + token + ">",
	})
	if crossUnlock.Code != http.StatusConflict {
		t.Fatalf("其他用户不能访问本用户锁 token: %d %s", crossUnlock.Code, crossUnlock.Body.String())
	}
	otherWrite := request(t, nodeA, "lock-user", http.MethodPut, path, strings.NewReader("owner-write"), map[string]string{
		"If": "(<" + token + ">)",
	})
	if otherWrite.Code != http.StatusCreated {
		t.Fatalf("其他用户锁影响本用户写入: %d %s", otherWrite.Code, otherWrite.Body.String())
	}
	otherUnlock := request(t, nodeB, "other-user", "UNLOCK", "/dav/home/other-user/shared.txt", nil, map[string]string{
		"Lock-Token": "<" + otherToken + ">",
	})
	if otherUnlock.Code != http.StatusNoContent {
		t.Fatalf("其他用户 UNLOCK 失败: %d %s", otherUnlock.Code, otherUnlock.Body.String())
	}

	refreshed := request(t, nodeB, "lock-user", "LOCK", path, strings.NewReader(""), map[string]string{
		"If": "(<" + token + ">)", "Timeout": "Second-60",
	})
	if refreshed.Code != http.StatusOK || !strings.Contains(refreshed.Body.String(), token) {
		t.Fatalf("跨实例刷新失败: %d %s", refreshed.Code, refreshed.Body.String())
	}

	unlock := request(t, nodeB, "lock-user", "UNLOCK", path, nil, map[string]string{
		"Lock-Token": "<" + token + ">",
	})
	if unlock.Code != http.StatusNoContent {
		t.Fatalf("跨实例 UNLOCK 失败: %d %s", unlock.Code, unlock.Body.String())
	}
	afterUnlock := request(t, nodeA, "lock-user", http.MethodPut, path, strings.NewReader("unlocked"), nil)
	if afterUnlock.Code != http.StatusCreated {
		t.Fatalf("UNLOCK 后无 If 写入失败: %d %s", afterUnlock.Code, afterUnlock.Body.String())
	}

	timeoutPath := "/dav/home/lock-user/timeout.txt"
	shortLock := request(t, nodeA, "lock-user", "LOCK", timeoutPath, strings.NewReader(lockBody()), map[string]string{
		"Depth": "0", "Timeout": "Second-1",
	})
	if shortLock.Code != http.StatusCreated {
		t.Fatalf("创建超时锁失败: %d %s", shortLock.Code, shortLock.Body.String())
	}
	time.Sleep(1200 * time.Millisecond)
	afterTimeout := request(t, nodeB, "lock-user", http.MethodPut, timeoutPath, strings.NewReader("expired"), nil)
	if afterTimeout.Code != http.StatusCreated {
		t.Fatalf("锁超时后写入失败: %d %s", afterTimeout.Code, afterTimeout.Body.String())
	}
}

func TestDBLockSystemConfirmIsMutuallyExclusive(t *testing.T) {
	nodeA := newApp(t)
	nodeB := newSharedApp(t, nodeA)
	user := createUser(t, nodeA, "lock-unit")
	fsA := userFSFor(t, nodeA, user)
	fsB := userFSFor(t, nodeB, user)
	systemA := newDBLockSystem(nodeA, fsA, "user:test", "LOCK", context.Background(), func() {})
	systemB := newDBLockSystem(nodeB, fsB, "user:test", "LOCK", context.Background(), func() {})
	root := "/home/" + user.Username + "/confirm"
	token, err := systemA.Create(time.Now(), webdav.LockDetails{
		Root: root, Duration: time.Minute, ZeroDepth: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	condition := webdav.Condition{Token: token}
	releaseA, err := systemA.Confirm(time.Now(), root, "", condition)
	if err != nil {
		t.Fatalf("实例 A Confirm: %v", err)
	}
	if _, err := systemB.Confirm(time.Now(), root, "", condition); !errors.Is(err, webdav.ErrConfirmationFailed) {
		t.Fatalf("实例 B 必须在 A 持有期间失败，got %v", err)
	}
	releaseA()
	releaseB, err := systemB.Confirm(time.Now(), root, "", condition)
	if err != nil {
		t.Fatalf("释放后实例 B Confirm: %v", err)
	}
	releaseB()
}

func TestDBLockSystemDepthAndPathOverlap(t *testing.T) {
	app := newApp(t)
	user := createUser(t, app, "depth-unit")
	fsys := userFSFor(t, app, user)
	system := newDBLockSystem(app, fsys, "user:test", "LOCK", context.Background(), func() {})
	home := "/home/" + user.Username
	now := time.Now()
	if _, err := system.Confirm(now, home+"/unlocked", "", webdav.Condition{Token: "invalid"}); !errors.Is(err, webdav.ErrConfirmationFailed) {
		t.Fatalf("未锁路径上的非法正 token 必须失败，got %v", err)
	}

	zeroToken, err := system.Create(now, webdav.LockDetails{
		Root: home + "/parent", Duration: time.Minute, ZeroDepth: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := system.Create(now, webdav.LockDetails{
		Root: home + "/parent/child", Duration: time.Minute, ZeroDepth: true,
	}); err != nil {
		t.Fatalf("Depth 0 父锁不应阻止子路径独立锁: %v", err)
	}
	if err := system.Unlock(now, zeroToken); err != nil {
		t.Fatal(err)
	}

	infiniteToken, err := system.Create(now, webdav.LockDetails{
		Root: home + "/collection", Duration: time.Minute, ZeroDepth: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := system.Create(now, webdav.LockDetails{
		Root: home + "/collection/item", Duration: time.Minute, ZeroDepth: true,
	}); !errors.Is(err, webdav.ErrLocked) {
		t.Fatalf("无限深度父锁必须阻止子路径锁，got %v", err)
	}
	if err := system.Unlock(now, infiniteToken); err != nil {
		t.Fatal(err)
	}

	childToken, err := system.Create(now, webdav.LockDetails{
		Root: home + "/collection/item", Duration: time.Minute, ZeroDepth: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := system.Create(now, webdav.LockDetails{
		Root: home + "/collection", Duration: time.Minute, ZeroDepth: false,
	}); !errors.Is(err, webdav.ErrLocked) {
		t.Fatalf("已锁子路径必须阻止父目录无限深度锁，got %v", err)
	}
	if err := system.Unlock(now, childToken); err != nil {
		t.Fatal(err)
	}

	otherUser := newDBLockSystem(app, fsys, "user:other", "LOCK", context.Background(), func() {})
	first, err := system.Create(now, webdav.LockDetails{
		Root: home + "/same", Duration: time.Minute, ZeroDepth: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := otherUser.Create(now, webdav.LockDetails{
		Root: home + "/same", Duration: time.Minute, ZeroDepth: true,
	}); !errors.Is(err, webdav.ErrLocked) {
		t.Fatalf("不同命名空间访问同一物理资源必须冲突: %v", err)
	}
	if _, err := otherUser.Confirm(now, home+"/same", "", webdav.Condition{Token: first}); !errors.Is(err, webdav.ErrConfirmationFailed) {
		t.Fatalf("其他命名空间不能确认本用户的 token: %v", err)
	}
	if err := otherUser.Unlock(now, first); !errors.Is(err, webdav.ErrNoSuchLock) {
		t.Fatalf("其他命名空间不能解锁本用户的 token: %v", err)
	}
	if err := system.Unlock(now, first); err != nil {
		t.Fatal(err)
	}
	second, err := otherUser.Create(now, webdav.LockDetails{
		Root: home + "/same", Duration: time.Minute, ZeroDepth: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := otherUser.Unlock(now, second); err != nil {
		t.Fatal(err)
	}

	refreshToken, err := system.Create(now, webdav.LockDetails{
		Root: home + "/refresh", Duration: 100 * time.Millisecond, ZeroDepth: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := system.Refresh(now.Add(50*time.Millisecond), refreshToken, time.Minute); err != nil {
		t.Fatalf("刷新锁: %v", err)
	}
	release, err := system.Confirm(now.Add(2*time.Second), home+"/refresh", "", webdav.Condition{Token: refreshToken})
	if err != nil {
		t.Fatalf("刷新后应越过原到期时间继续有效: %v", err)
	}
	release()
	if err := system.Unlock(now.Add(2*time.Second), refreshToken); err != nil {
		t.Fatal(err)
	}
}

func TestDBLockSystemLeaseLossCancelsContext(t *testing.T) {
	app := newApp(t)
	user := createUser(t, app, "lease-unit")
	fsys := userFSFor(t, app, user)
	ctx, cancel := context.WithCancel(context.Background())
	system := newDBLockSystem(app, fsys, "user:loss", "LOCK", ctx, cancel)
	locker := &losingLocker{lost: make(chan struct{})}
	app.Locker = locker
	root := "/home/" + user.Username + "/lease-loss"

	token, err := system.Create(time.Now(), webdav.LockDetails{
		Root: root, Duration: time.Minute, ZeroDepth: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	release, err := system.Confirm(time.Now(), root, "", webdav.Condition{Token: token})
	if err != nil {
		t.Fatal(err)
	}
	close(locker.lost)
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("Confirm 租约丢失后请求上下文未取消")
	}
	release()
	if !system.lost.Load() {
		t.Fatal("租约丢失未标记请求失败")
	}
	locker.mu.Lock()
	released := locker.released
	locker.mu.Unlock()
	if !released {
		t.Fatal("Confirm 租约未释放")
	}
}

func TestDBLockSystemAbandonedTemporaryLockIsPruned(t *testing.T) {
	app := newApp(t)
	user := createUser(t, app, "temp-unit")
	fsys := userFSFor(t, app, user)
	now := time.Now()
	writer := newDBLockSystem(app, fsys, "user:temp", "PUT", context.Background(), func() {})
	root := "/home/" + user.Username + "/abandoned"
	token, err := writer.Create(now, webdav.LockDetails{
		Root: root, Duration: -1, ZeroDepth: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	writer.close()

	var persisted lockRecord
	if err := app.DB.Where("namespace = ? AND token = ? AND temporary = ?", "user:temp", token, true).
		First(&persisted).Error; err != nil {
		t.Fatalf("释放请求租约不应直接删除临时锁记录: %v", err)
	}

	next := newDBLockSystem(app, fsys, "user:temp", "LOCK", context.Background(), func() {})
	newToken, err := next.Create(now.Add(time.Second), webdav.LockDetails{
		Root: root, Duration: time.Minute, ZeroDepth: true,
	})
	if err != nil {
		t.Fatalf("下一个锁操作应清理失去租约的临时锁: %v", err)
	}
	if newToken == token {
		t.Fatal("清理后应生成新的锁 token")
	}
	if err := next.Unlock(now.Add(time.Second), newToken); err != nil {
		t.Fatal(err)
	}
}

type losingLocker struct {
	mu       sync.Mutex
	lost     chan struct{}
	released bool
}

func (l *losingLocker) Owner() string { return "losing-locker" }

func (l *losingLocker) TryLock(_ context.Context, name string, _ time.Duration) (store.Lease, bool, error) {
	if strings.Contains(name, "mutation") {
		return &losingLease{}, true, nil
	}
	return &losingLease{lost: l.lost, locker: l}, true, nil
}

func (l *losingLocker) WithLock(ctx context.Context, name string, ttl time.Duration, fn func(context.Context) error) (bool, error) {
	lease, ok, err := l.TryLock(ctx, name, ttl)
	if err != nil || !ok {
		return false, err
	}
	defer lease.Unlock(context.Background())
	return true, fn(ctx)
}

type losingLease struct {
	lost   chan struct{}
	locker *losingLocker
	once   sync.Once
}

func (l *losingLease) Lost() <-chan struct{} { return l.lost }

func (l *losingLease) Unlock(context.Context) error {
	l.once.Do(func() {
		if l.locker != nil {
			l.locker.mu.Lock()
			l.locker.released = true
			l.locker.mu.Unlock()
		}
	})
	return nil
}

func lockBody() string {
	return `<?xml version="1.0" encoding="utf-8"?>
<D:lockinfo xmlns:D="DAV:">
  <D:lockscope><D:exclusive/></D:lockscope>
  <D:locktype><D:write/></D:locktype>
  <D:owner><D:href>webdav-test</D:href></D:owner>
</D:lockinfo>`
}

func lockToken(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	value := strings.TrimSpace(rec.Header().Get("Lock-Token"))
	if len(value) < 2 || value[0] != '<' || value[len(value)-1] != '>' {
		t.Fatalf("响应缺少 Lock-Token: %q body=%s", value, rec.Body.String())
	}
	return value[1 : len(value)-1]
}

func newApp(t *testing.T) *core.App {
	t.Helper()
	app := coretest.New(t)
	app.Cfg.WebDAV.Enabled = true
	app.Cfg.WebDAV.Prefix = "/dav"
	if err := New().Init(app); err != nil {
		t.Fatalf("初始化 WebDAV 模块: %v", err)
	}
	return app
}

func newSharedApp(t *testing.T, source *core.App) *core.App {
	t.Helper()
	app := coretest.New(t)
	orphanDB := app.DB
	orphanVFS := app.VFS
	app.Cfg.WebDAV.Enabled = true
	app.Cfg.WebDAV.Prefix = "/dav"
	app.Locker = store.NewLocker(source.DB, "webdav-node-b")
	app.Store = source.Store
	app.DB = source.DB
	app.VFS = source.VFS
	app.Auth = source.Auth
	_ = orphanVFS.Close()
	if sqlDB, err := orphanDB.DB(); err == nil {
		_ = sqlDB.Close()
	}
	if err := New().Init(app); err != nil {
		t.Fatalf("初始化第二个 WebDAV 模块: %v", err)
	}
	return app
}

func createUser(t *testing.T, app *core.App, username string) *store.User {
	t.Helper()
	hash, err := auth.HashPassword(testPassword)
	if err != nil {
		t.Fatal(err)
	}
	u := &store.User{
		Username: username, PasswordHash: hash, Role: store.RoleUser, Status: store.StatusActive,
		Permissions: "*",
	}
	if err := app.Store.CreateUser(context.Background(), u); err != nil {
		t.Fatalf("创建测试用户: %v", err)
	}
	return u
}

func userFSFor(t *testing.T, app *core.App, user *store.User) vfs.UserFS {
	t.Helper()
	fsys, err := app.UserFSFor(context.Background(), user, vfs.ReqMeta{Protocol: vfs.ProtoWebDAV})
	if err != nil {
		t.Fatalf("创建测试 UserFS: %v", err)
	}
	return fsys
}

func request(t *testing.T, app *core.App, username, method, target string, body *strings.Reader, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == nil {
		req = httptest.NewRequest(method, target, nil)
	} else {
		req = httptest.NewRequest(method, target, body)
	}
	req.SetBasicAuth(username, testPassword)
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	rec := httptest.NewRecorder()
	app.Router.ServeHTTP(rec, req)
	return rec
}

func absoluteURL(path string) string {
	return "http://example.com" + path
}

func TestNormalizePrefix(t *testing.T) {
	for _, tc := range []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"", "/dav", false},
		{"/files/dav/", "/files/dav", false},
		{"dav", "", true},
		{"/", "", true},
		{"/api/dav", "", true},
		{"/a/../b", "", true},
	} {
		got, err := normalizePrefix(tc.in)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Fatalf("normalizePrefix(%q) = %q, %v; want %q err=%v", tc.in, got, err, tc.want, tc.wantErr)
		}
	}
}
