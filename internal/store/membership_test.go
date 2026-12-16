package store_test

import (
	"context"
	"testing"

	"filebrowser/internal/core/coretest"
	"filebrowser/internal/store"
)

func TestMembershipPreservesNumericGroupID(t *testing.T) {
	a := coretest.New(t)
	ctx := context.Background()
	user := &store.User{Username: "member", UID: 10001, GID: 10001}
	group := &store.Group{Name: "team", GID: 20001}
	if err := a.Store.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.CreateGroup(ctx, group); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.SetUserGroups(ctx, user.ID, []store.UserGroup{{GroupID: group.ID}}); err != nil {
		t.Fatal(err)
	}
	memberships, err := a.Store.UserMemberships(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(memberships) != 1 || memberships[0].GID != group.GID {
		t.Fatalf("用户组 GID 查询丢失: %+v", memberships)
	}
}
