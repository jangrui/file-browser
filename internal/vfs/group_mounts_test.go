package vfs_test

import (
	"context"
	"sort"
	"strings"
	"testing"

	"filebrowser/internal/core/coretest"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

func groupMountKeys(t *testing.T, views []vfs.MountView) []string {
	t.Helper()
	var keys []string
	for _, v := range views {
		if v.Kind == store.MountGroup {
			keys = append(keys, v.Key)
		}
	}
	sort.Strings(keys)
	return keys
}

func TestAdminSeesAllGroupMounts(t *testing.T) {
	app := coretest.New(t)
	ctx := context.Background()
	for _, g := range []*store.Group{{Name: "group-a", DisplayName: "示例用户组", GID: 5001}, {Name: "group-b", GID: 5002}} {
		if err := app.Store.CreateGroup(ctx, g); err != nil {
			t.Fatal(err)
		}
	}
	groupA, err := app.Store.GetGroupByName(ctx, "group-a")
	if err != nil {
		t.Fatal(err)
	}

	member := createUser(t, app, "group-a-member")
	memberViews, err := app.VFS.ResolveMounts(ctx, vfs.NewPrincipal(member, []store.Membership{{GroupID: groupA.ID, Name: "group-a", GID: 5001}}))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(groupMountKeys(t, memberViews), ","); got != "groups/group-a" {
		t.Fatalf("普通成员应只看到所属组，实际 %q", got)
	}
	// 成员关系由 store 查询得到时应带上显示名
	ms, err := app.Store.UserMemberships(ctx, member.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 0 {
		t.Fatalf("未写入成员关系前应为空，实际 %v", ms)
	}
	if err := app.Store.AddUserToGroup(ctx, store.UserGroup{UserID: member.ID, GroupID: groupA.ID}); err != nil {
		t.Fatal(err)
	}
	if ms, err = app.Store.UserMemberships(ctx, member.ID); err != nil || len(ms) != 1 || ms[0].DisplayName != "示例用户组" {
		t.Fatalf("UserMemberships 应返回显示名，实际 %v err=%v", ms, err)
	}

	outsider := createUser(t, app, "no-group")
	outsiderViews, err := app.VFS.ResolveMounts(ctx, vfs.NewPrincipal(outsider, nil))
	if err != nil {
		t.Fatal(err)
	}
	if got := groupMountKeys(t, outsiderViews); len(got) != 0 {
		t.Fatalf("无组用户不应看到组挂载，实际 %v", got)
	}

	admin := &store.User{Username: "root-admin", Role: store.RoleAdmin, Status: store.StatusActive, Permissions: "*"}
	if err := app.Store.CreateUser(ctx, admin); err != nil {
		t.Fatal(err)
	}
	adminViews, err := app.VFS.ResolveMounts(ctx, vfs.NewPrincipal(admin, nil))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(groupMountKeys(t, adminViews), ","); got != "groups/group-a,groups/group-b" {
		t.Fatalf("管理员应看到全部用户组，实际 %q", got)
	}
	names := map[string]string{}
	for _, v := range adminViews {
		if v.Kind == store.MountGroup {
			names[v.Key] = v.Name
		}
	}
	if names["groups/group-a"] != "示例用户组" || names["groups/group-b"] != "group-b" {
		t.Fatalf("组挂载名应优先用显示名、缺省回退组标识，实际 %v", names)
	}
	for _, v := range adminViews {
		if v.Kind == store.MountGroup && v.ReadOnly {
			t.Fatalf("管理员的组挂载不应只读：%s", v.Key)
		}
	}

	// 受限主体（如分享链接）即使来自管理员也不扩展全部用户组
	scoped := vfs.NewPrincipal(admin, nil)
	scoped.Scope = &vfs.Scope{Root: "/public", Perms: vfs.PermRead, ShareID: "s"}
	scopedViews, err := app.VFS.ResolveMounts(ctx, scoped)
	if err != nil {
		t.Fatal(err)
	}
	if got := groupMountKeys(t, scopedViews); len(got) != 0 {
		t.Fatalf("受限主体不应看到全部用户组，实际 %v", got)
	}
}
