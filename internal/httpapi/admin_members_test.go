package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"testing"

	"filebrowser/internal/store"
)

// 管理端列表需返回成员关系供编辑表单回填；按回填值保存时不得清空成员或丢失只读/组管理员标记。
func TestAdminEditKeepsMembershipsAndFlags(t *testing.T) {
	h, _, member := newHarness(t)
	ctx := context.Background()
	token := h.login(t, "root")

	group := &store.Group{Name: "yunchi-meteo-ai", Source: store.SourceOIDC}
	if err := h.app.Store.CreateGroup(ctx, group); err != nil {
		t.Fatal(err)
	}
	if err := h.app.Store.AddUserToGroup(ctx, store.UserGroup{UserID: member.ID, GroupID: group.ID, ReadOnly: true, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}

	var groups struct {
		Items []struct {
			ID        uint   `json:"id"`
			MemberIDs []uint `json:"member_ids"`
		} `json:"items"`
	}
	rec := h.request(t, http.MethodGet, "/api/v1/admin/groups", token, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("组列表失败 %d: %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &groups); err != nil {
		t.Fatal(err)
	}
	if len(groups.Items) != 1 || len(groups.Items[0].MemberIDs) != 1 || groups.Items[0].MemberIDs[0] != member.ID {
		t.Fatalf("组列表应返回成员 ID: %s", rec.Body.String())
	}

	groupPath := "/api/v1/admin/groups/" + strconv.FormatUint(uint64(group.ID), 10)
	body := fmt.Sprintf(`{"display_name":"示例用户组","member_ids":[%d]}`, member.ID)
	if rec = h.request(t, http.MethodPatch, groupPath, token, body, nil); rec.Code != http.StatusOK {
		t.Fatalf("更新组失败 %d: %s", rec.Code, rec.Body.String())
	}
	userPath := "/api/v1/admin/users/" + strconv.FormatUint(uint64(member.ID), 10)
	rec = h.request(t, http.MethodGet, userPath, token, "", nil)
	var user struct {
		GroupIDs []uint `json:"group_ids"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &user); err != nil || len(user.GroupIDs) != 1 || user.GroupIDs[0] != group.ID {
		t.Fatalf("用户详情应返回所属组 ID: %d %s", rec.Code, rec.Body.String())
	}
	body = fmt.Sprintf(`{"display_name":"张三","group_ids":[%d]}`, group.ID)
	if rec = h.request(t, http.MethodPatch, userPath, token, body, nil); rec.Code != http.StatusOK {
		t.Fatalf("更新用户失败 %d: %s", rec.Code, rec.Body.String())
	}

	ms, err := h.app.Store.UserMemberships(ctx, member.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 1 || !ms[0].ReadOnly || !ms[0].IsAdmin || ms[0].DisplayName != "示例用户组" {
		t.Fatalf("编辑后应保留成员与标记并更新显示名，实际 %+v", ms)
	}
}
