package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"filebrowser/internal/auth"
	"filebrowser/internal/core/bus"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
	"filebrowser/internal/core/settings"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

const sensitivePlaceholder = "******"

var dangerousSettingKey = regexp.MustCompile(`(?i)^(auth\.jwt_secret|security\.master_key)$|(?i)password_hash`)

var sensitiveStorageNames = map[string]string{
	"accesskey":             "access_key",
	"secretkey":             "secret_key",
	"secretaccesskey":       "secret_key",
	"accesskeyref":          "access_key",
	"secretkeyref":          "secret_key",
	"secretaccesskeyref":    "secret_key",
	"sessiontoken":          "session_token",
	"sessiontokenref":       "session_token",
	"accesskeycipher":       "access_key",
	"secretkeycipher":       "secret_key",
	"secretaccesskeycipher": "secret_key",
	"sessiontokencipher":    "session_token",
}

type userRequest struct {
	Username       string `json:"username"`
	Password       string `json:"password,omitempty"`
	DisplayName    string `json:"display_name,omitempty"`
	Email          string `json:"email,omitempty"`
	Role           string `json:"role,omitempty"`
	Status         string `json:"status,omitempty"`
	UID            int    `json:"uid,omitempty"`
	GID            int    `json:"gid,omitempty"`
	PrimaryGroupID *uint  `json:"primary_group_id,omitempty"`
	QuotaBytes     *int64 `json:"quota_bytes,omitempty"`
	QuotaFiles     *int64 `json:"quota_files,omitempty"`
	Permissions    string `json:"permissions,omitempty"`
	Description    string `json:"description,omitempty"`
	GroupIDs       []uint `json:"group_ids,omitempty"`
}

type groupRequest struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name,omitempty"`
	GID         int    `json:"gid,omitempty"`
	QuotaBytes  *int64 `json:"quota_bytes,omitempty"`
	QuotaFiles  *int64 `json:"quota_files,omitempty"`
	Description string `json:"description,omitempty"`
	MemberIDs   []uint `json:"member_ids,omitempty"`
}

type storageRequest struct {
	Name      string          `json:"name"`
	Type      string          `json:"type,omitempty"`
	Config    json.RawMessage `json:"config,omitempty"`
	IsPrimary *bool           `json:"is_primary,omitempty"`
	Enabled   *bool           `json:"enabled,omitempty"`
	OwnerID   *uint           `json:"owner_id,omitempty"`
}

type mountRequest struct {
	Key          string          `json:"key"`
	Kind         string          `json:"kind,omitempty"`
	Name         string          `json:"name,omitempty"`
	StorageID    uint            `json:"storage_id,omitempty"`
	PathTemplate string          `json:"path_template,omitempty"`
	ReadOnly     *bool           `json:"read_only,omitempty"`
	RequireGrant *bool           `json:"require_grant,omitempty"`
	Grants       store.GrantList `json:"grants,omitempty"`
	AutoCreate   *bool           `json:"auto_create,omitempty"`
	Enabled      *bool           `json:"enabled,omitempty"`
	SortOrder    int             `json:"sort_order,omitempty"`
	Description  string          `json:"description,omitempty"`
}

type settingRequest struct {
	Key    string          `json:"key"`
	Value  json.RawMessage `json:"value,omitempty"`
	Secret *bool           `json:"secret,omitempty"`
}

func (m *Module) publishConfig(kind string, id uint, action string) {
	m.app.Bus.Publish(m.app.Context(), bus.Event{Type: bus.ConfigChange, Protocol: vfs.ProtoHTTP,
		Extra: map[string]any{"kind": kind, "id": id, "action": action}})
}

func validateRole(role string) error {
	if role != store.RoleAdmin && role != store.RoleUser {
		return errs.BadRequest("role 只能是 admin 或 user")
	}
	return nil
}

func validateStatus(status string) error {
	if status != store.StatusActive && status != store.StatusDisabled {
		return errs.BadRequest("status 只能是 active 或 disabled")
	}
	return nil
}

func validatePermissions(perms string) error {
	if perms == "" || perms == "*" {
		return nil
	}
	valid := map[string]bool{}
	for _, name := range vfs.PermNames() {
		valid[name] = true
	}
	for _, part := range strings.Split(perms, ",") {
		part = strings.TrimSpace(part)
		if part == "*" {
			return nil
		}
		if part == "" || !valid[part] {
			return errs.BadRequest("permissions 包含无效权限位 %q", part)
		}
	}
	return nil
}

func (m *Module) validatePrimaryGroup(id *uint) error {
	if id == nil || *id == 0 {
		return nil
	}
	if _, err := m.app.Store.GetGroup(m.app.Context(), *id); err != nil {
		return err
	}
	return nil
}

func (m *Module) validateGroupIDs(ids []uint) error {
	for _, id := range ids {
		if id == 0 {
			return errs.BadRequest("group_ids 不能包含 0")
		}
		if _, err := m.app.Store.GetGroup(m.app.Context(), id); err != nil {
			return errs.BadRequest("组 %d 不存在", id)
		}
	}
	return nil
}

func applyUserRequest(u *store.User, req userRequest, create bool) error {
	if create {
		if err := auth.ValidateUsername(req.Username); err != nil {
			return err
		}
		u.Username = req.Username
		u.Source = store.SourceLocal
		u.Role = store.RoleUser
		u.Status = store.StatusActive
		u.Permissions = "*"
	}
	if req.DisplayName != "" {
		u.DisplayName = req.DisplayName
	}
	if req.Email != "" {
		u.Email = req.Email
	}
	if req.Role != "" {
		if err := validateRole(req.Role); err != nil {
			return err
		}
		u.Role = req.Role
	}
	if req.Status != "" {
		if err := validateStatus(req.Status); err != nil {
			return err
		}
		u.Status = req.Status
	}
	if req.UID != 0 {
		if req.UID < 0 {
			return errs.BadRequest("uid 不能为负数")
		}
		u.UID = req.UID
	}
	if req.GID != 0 {
		if req.GID < 0 {
			return errs.BadRequest("gid 不能为负数")
		}
		u.GID = req.GID
	}
	if req.PrimaryGroupID != nil {
		u.PrimaryGroupID = req.PrimaryGroupID
	}
	if req.QuotaBytes != nil {
		if *req.QuotaBytes < 0 {
			return errs.BadRequest("quota_bytes 无效")
		}
		u.QuotaBytes = *req.QuotaBytes
	}
	if req.QuotaFiles != nil {
		if *req.QuotaFiles < 0 {
			return errs.BadRequest("quota_files 无效")
		}
		u.QuotaFiles = *req.QuotaFiles
	}
	if req.Permissions != "" {
		if err := validatePermissions(req.Permissions); err != nil {
			return err
		}
		u.Permissions = req.Permissions
	}
	if req.Description != "" {
		u.Description = req.Description
	}
	return nil
}

func (m *Module) handleListUsers(w http.ResponseWriter, r *http.Request) {
	offset, limit := pageQuery(r)
	q := store.UserQuery{
		Q: r.URL.Query().Get("q"), Role: r.URL.Query().Get("role"), Status: r.URL.Query().Get("status"),
		Offset: offset, Limit: limit,
	}
	users, total, err := m.app.Store.ListUsers(r.Context(), q)
	if err != nil {
		fail(w, r, err)
		return
	}
	views, err := m.userViews(r, users)
	if err != nil {
		fail(w, r, err)
		return
	}
	httpx.OK(w, httpx.NewList(views, total))
}

func (m *Module) handleGetUser(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		fail(w, r, err)
		return
	}
	u, err := m.app.Store.GetUser(r.Context(), id)
	if err != nil {
		fail(w, r, err)
		return
	}
	views, err := m.userViews(r, []store.User{*u})
	if err != nil {
		fail(w, r, err)
		return
	}
	httpx.OK(w, views[0])
}

func (m *Module) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	var req userRequest
	if err := decodeStrict(r, &req); err != nil {
		fail(w, r, err)
		return
	}
	if req.Username == "" {
		fail(w, r, errs.BadRequest("缺少 username"))
		return
	}
	if err := m.validatePrimaryGroup(req.PrimaryGroupID); err != nil {
		fail(w, r, err)
		return
	}
	if err := m.validateGroupIDs(req.GroupIDs); err != nil {
		fail(w, r, err)
		return
	}
	u := &store.User{}
	if err := applyUserRequest(u, req, true); err != nil {
		fail(w, r, err)
		return
	}
	if err := m.app.Auth.CreateLocalUser(r.Context(), u, req.Password); err != nil {
		fail(w, r, err)
		return
	}
	if len(req.GroupIDs) > 0 {
		members := make([]store.UserGroup, 0, len(req.GroupIDs))
		for _, id := range req.GroupIDs {
			members = append(members, store.UserGroup{GroupID: id})
		}
		if err := m.app.Store.SetUserGroups(r.Context(), u.ID, members); err != nil {
			fail(w, r, err)
			return
		}
	}
	m.publishConfig("user", u.ID, "create")
	httpx.Created(w, u)
}

func (m *Module) handleUpdateUser(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		fail(w, r, err)
		return
	}
	var req userRequest
	if err := decodeStrict(r, &req); err != nil {
		fail(w, r, err)
		return
	}
	u, err := m.app.Store.GetUser(r.Context(), id)
	if err != nil {
		fail(w, r, err)
		return
	}
	if err := m.validatePrimaryGroup(req.PrimaryGroupID); err != nil {
		fail(w, r, err)
		return
	}
	if err := m.validateGroupIDs(req.GroupIDs); err != nil {
		fail(w, r, err)
		return
	}
	wasActive := u.Active()
	if err := applyUserRequest(u, req, false); err != nil {
		fail(w, r, err)
		return
	}
	if err := m.app.Store.SaveUser(r.Context(), u); err != nil {
		fail(w, r, err)
		return
	}
	if req.Password != "" {
		if err := m.app.Auth.SetPassword(r.Context(), u, req.Password); err != nil {
			fail(w, r, err)
			return
		}
	} else if wasActive && !u.Active() {
		if err := m.app.Auth.RevokeSessions(r.Context(), u); err != nil {
			fail(w, r, err)
			return
		}
	}
	if req.GroupIDs != nil {
		if err := m.setUserGroups(r, u.ID, req.GroupIDs); err != nil {
			fail(w, r, err)
			return
		}
	}
	m.publishConfig("user", u.ID, "update")
	httpx.OK(w, u)
}

func (m *Module) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		fail(w, r, err)
		return
	}
	current, err := m.currentUser(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	if id == current.User.ID {
		fail(w, r, errs.Conflict("不能删除当前登录账号"))
		return
	}
	u, err := m.app.Store.GetUser(r.Context(), id)
	if err != nil {
		fail(w, r, err)
		return
	}
	if err := m.app.Auth.RevokeSessions(r.Context(), u); err != nil {
		fail(w, r, err)
		return
	}
	if err := m.app.Store.DeleteUser(r.Context(), id); err != nil {
		fail(w, r, err)
		return
	}
	m.publishConfig("user", id, "delete")
	httpx.NoContent(w)
}

func applyGroupRequest(g *store.Group, req groupRequest, create bool) error {
	if create {
		if err := auth.ValidateGroupName(req.Name); err != nil {
			return err
		}
		g.Name = req.Name
		g.Source = store.SourceLocal
	}
	if req.DisplayName != "" {
		g.DisplayName = req.DisplayName
	}
	if req.GID != 0 {
		if req.GID < 0 {
			return errs.BadRequest("gid 不能为负数")
		}
		g.GID = req.GID
	}
	if req.QuotaBytes != nil {
		if *req.QuotaBytes < 0 {
			return errs.BadRequest("quota_bytes 不能为负数")
		}
		g.QuotaBytes = *req.QuotaBytes
	}
	if req.QuotaFiles != nil {
		if *req.QuotaFiles < 0 {
			return errs.BadRequest("quota_files 不能为负数")
		}
		g.QuotaFiles = *req.QuotaFiles
	}
	if req.Description != "" {
		g.Description = req.Description
	}
	return nil
}

func (m *Module) handleListGroups(w http.ResponseWriter, r *http.Request) {
	offset, limit := pageQuery(r)
	groups, total, err := m.app.Store.ListGroups(r.Context(), r.URL.Query().Get("q"), offset, limit)
	if err != nil {
		fail(w, r, err)
		return
	}
	views, err := m.groupViews(r, groups)
	if err != nil {
		fail(w, r, err)
		return
	}
	httpx.OK(w, httpx.NewList(views, total))
}

func (m *Module) handleGetGroup(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		fail(w, r, err)
		return
	}
	group, err := m.app.Store.GetGroup(r.Context(), id)
	if err != nil {
		fail(w, r, err)
		return
	}
	views, err := m.groupViews(r, []store.Group{*group})
	if err != nil {
		fail(w, r, err)
		return
	}
	httpx.OK(w, views[0])
}

func (m *Module) handleCreateGroup(w http.ResponseWriter, r *http.Request) {
	var req groupRequest
	if err := decodeStrict(r, &req); err != nil {
		fail(w, r, err)
		return
	}
	if err := m.validateMemberIDs(req.MemberIDs); err != nil {
		fail(w, r, err)
		return
	}
	g := &store.Group{}
	if err := applyGroupRequest(g, req, true); err != nil {
		fail(w, r, err)
		return
	}
	if err := m.app.Store.CreateGroup(r.Context(), g); err != nil {
		fail(w, r, err)
		return
	}
	if req.MemberIDs != nil {
		if err := m.setGroupMembers(r, g.ID, req.MemberIDs); err != nil {
			fail(w, r, err)
			return
		}
	}
	m.publishConfig("group", g.ID, "create")
	httpx.Created(w, g)
}

func (m *Module) validateMemberIDs(ids []uint) error {
	for _, id := range ids {
		if id == 0 {
			return errs.BadRequest("member_ids 不能包含 0")
		}
		if _, err := m.app.Store.GetUser(m.app.Context(), id); err != nil {
			return errs.BadRequest("用户 %d 不存在", id)
		}
	}
	return nil
}

// setGroupMembers 以 ids 替换组成员；仍在组内的成员保留原有的只读与组管理员标记。
func (m *Module) setGroupMembers(r *http.Request, groupID uint, ids []uint) error {
	current, err := m.app.Store.MembershipsOf(r.Context(), []uint{groupID}, true)
	if err != nil {
		return err
	}
	old := make(map[uint]store.UserGroup, len(current))
	for _, ug := range current {
		old[ug.UserID] = ug
	}
	members := make([]store.UserGroup, 0, len(ids))
	for _, id := range ids {
		ug := store.UserGroup{UserID: id}
		if o, ok := old[id]; ok {
			ug.ReadOnly, ug.IsAdmin = o.ReadOnly, o.IsAdmin
		}
		members = append(members, ug)
	}
	return m.app.Store.SetGroupMembers(r.Context(), groupID, members)
}

// setUserGroups 以 groupIDs 替换用户所属组；仍保留的组沿用原有的只读与组管理员标记。
func (m *Module) setUserGroups(r *http.Request, userID uint, groupIDs []uint) error {
	current, err := m.app.Store.MembershipsOf(r.Context(), []uint{userID}, false)
	if err != nil {
		return err
	}
	old := make(map[uint]store.UserGroup, len(current))
	for _, ug := range current {
		old[ug.GroupID] = ug
	}
	members := make([]store.UserGroup, 0, len(groupIDs))
	for _, gid := range groupIDs {
		ug := store.UserGroup{GroupID: gid}
		if o, ok := old[gid]; ok {
			ug.ReadOnly, ug.IsAdmin = o.ReadOnly, o.IsAdmin
		}
		members = append(members, ug)
	}
	return m.app.Store.SetUserGroups(r.Context(), userID, members)
}

// adminGroupView / adminUserView 在管理列表中附带成员关系，供编辑表单回填，避免保存时清空成员。
type adminGroupView struct {
	store.Group
	MemberIDs []uint `json:"member_ids"`
}

type adminUserView struct {
	store.User
	GroupIDs []uint `json:"group_ids"`
}

func (m *Module) groupViews(r *http.Request, groups []store.Group) ([]adminGroupView, error) {
	ids := make([]uint, 0, len(groups))
	for _, g := range groups {
		ids = append(ids, g.ID)
	}
	rows, err := m.app.Store.MembershipsOf(r.Context(), ids, true)
	if err != nil {
		return nil, err
	}
	members := map[uint][]uint{}
	for _, ug := range rows {
		members[ug.GroupID] = append(members[ug.GroupID], ug.UserID)
	}
	out := make([]adminGroupView, 0, len(groups))
	for _, g := range groups {
		out = append(out, adminGroupView{Group: g, MemberIDs: append([]uint{}, members[g.ID]...)})
	}
	return out, nil
}

func (m *Module) userViews(r *http.Request, users []store.User) ([]adminUserView, error) {
	ids := make([]uint, 0, len(users))
	for _, u := range users {
		ids = append(ids, u.ID)
	}
	rows, err := m.app.Store.MembershipsOf(r.Context(), ids, false)
	if err != nil {
		return nil, err
	}
	groups := map[uint][]uint{}
	for _, ug := range rows {
		groups[ug.UserID] = append(groups[ug.UserID], ug.GroupID)
	}
	out := make([]adminUserView, 0, len(users))
	for _, u := range users {
		out = append(out, adminUserView{User: u, GroupIDs: append([]uint{}, groups[u.ID]...)})
	}
	return out, nil
}

func (m *Module) handleUpdateGroup(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		fail(w, r, err)
		return
	}
	var req groupRequest
	if err := decodeStrict(r, &req); err != nil {
		fail(w, r, err)
		return
	}
	if err := m.validateMemberIDs(req.MemberIDs); err != nil {
		fail(w, r, err)
		return
	}
	g, err := m.app.Store.GetGroup(r.Context(), id)
	if err != nil {
		fail(w, r, err)
		return
	}
	if err := applyGroupRequest(g, req, false); err != nil {
		fail(w, r, err)
		return
	}
	if err := m.app.Store.SaveGroup(r.Context(), g); err != nil {
		fail(w, r, err)
		return
	}
	if req.MemberIDs != nil {
		if err := m.setGroupMembers(r, g.ID, req.MemberIDs); err != nil {
			fail(w, r, err)
			return
		}
	}
	m.publishConfig("group", g.ID, "update")
	httpx.OK(w, g)
}

func (m *Module) handleDeleteGroup(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		fail(w, r, err)
		return
	}
	if err := m.app.Store.DeleteGroup(r.Context(), id); err != nil {
		fail(w, r, err)
		return
	}
	m.publishConfig("group", id, "delete")
	httpx.NoContent(w)
}

func redactStorage(st store.Storage) store.Storage {
	var cfg map[string]any
	if err := st.Config.Decode(&cfg); err == nil {
		configured := map[string]bool{}
		for k, v := range cfg {
			key := normalizedKey(k)
			if field, ok := sensitiveStorageNames[key]; ok {
				if strings.HasSuffix(key, "ref") {
					if value, ok := v.(string); ok && value != "" {
						configured[field] = true
					}
				} else if strings.HasSuffix(key, "cipher") {
					configured[field] = true
				} else {
					configured[field] = true
				}
				delete(cfg, k)
				continue
			}
			if isSensitiveField(k) || (func() bool {
				s, ok := v.(string)
				return ok && settings.IsEncrypted(s)
			}()) {
				delete(cfg, k)
			}
		}
		for _, field := range []string{"access_key", "secret_key", "session_token"} {
			cfg[field+"_configured"] = configured[field]
		}
		st.Config = store.MustJSON(cfg)
	}
	return st
}

func isSensitiveField(name string) bool {
	key := normalizedKey(name)
	return strings.Contains(key, "secret") || strings.Contains(key, "password") ||
		strings.Contains(key, "accesskey") || strings.Contains(key, "apikey") ||
		strings.Contains(key, "token") || strings.Contains(key, "credential")
}

func isS3Storage(st *store.Storage) bool { return st != nil && st.Type == store.StorageS3 }

func (m *Module) settingRef(storageID uint, field string) string {
	if storageID == 0 {
		storageID = uint(time.Now().UnixNano())
	}
	return fmt.Sprintf("storage.%d.%s", storageID, field)
}

func (m *Module) writeSensitiveConfig(ctx context.Context, st *store.Storage, field, plain string) (string, error) {
	key := m.settingRef(st.ID, field)
	if err := m.app.Settings.SetSecret(ctx, key, plain); err != nil {
		return "", err
	}
	return key, nil
}

func (m *Module) prepareSensitiveStorage(ctx context.Context, st *store.Storage, req storageRequest) error {
	if len(req.Config) == 0 || string(req.Config) == "null" {
		return nil
	}
	var cfg map[string]any
	if err := json.Unmarshal(req.Config, &cfg); err != nil || cfg == nil {
		return errs.BadRequest("config 必须是 JSON 对象")
	}
	var old map[string]any
	if st.ID != 0 {
		_ = st.Config.Decode(&old)
	}
	out := map[string]any{}
	for k, v := range old {
		if !isSensitiveConfigKey(k) {
			out[k] = v
		}
	}
	for k, v := range cfg {
		if !isSensitiveConfigKey(k) {
			out[k] = v
		}
	}
	refs := map[string]string{}
	inputFields := map[string]bool{}
	clearFields := map[string]bool{}
	for k, v := range cfg {
		key := normalizedKey(k)
		field, isSecret := sensitiveStorageNames[key]
		if !isSecret {
			continue
		}
		inputFields[field] = true
		value, ok := v.(string)
		if !ok {
			return errs.BadRequest("敏感配置 %s 必须是字符串", k)
		}
		if value == "" && field == "session_token" {
			clearFields[field] = true
			continue
		}
		refKey := field + "_ref"
		switch {
		case strings.HasSuffix(key, "ref"):
			if st.ID == 0 {
				return errs.BadRequest("创建存储时由服务端生成 %s", refKey)
			}
			expected := fmt.Sprintf("storage.%d.%s", st.ID, field)
			if value != expected {
				return errs.BadRequest("%s 引用不匹配", refKey)
			}
			refs[field] = value
		case value == sensitivePlaceholder:
			ref, ok := old[refKey].(string)
			if !ok || !isStorageRef(ref, st.ID, field) {
				return errs.BadRequest("敏感配置 %s 不存在，请提供明文", k)
			}
			refs[field] = ref
		case strings.HasSuffix(key, "cipher"):
			if !settings.IsEncrypted(value) {
				return errs.BadRequest("加密配置 %s 格式无效", k)
			}
			plain, err := m.app.Settings.Decrypt(value)
			if err != nil {
				return errs.BadRequest("加密配置 %s 无法解密", k)
			}
			ref, err := m.writeSensitiveConfig(ctx, st, field, string(plain))
			if err != nil {
				return err
			}
			refs[field] = ref
		default:
			ref, err := m.writeSensitiveConfig(ctx, st, field, value)
			if err != nil {
				return err
			}
			refs[field] = ref
		}
	}
	for _, field := range []string{"access_key", "secret_key", "session_token"} {
		if inputFields[field] {
			if clearFields[field] {
				if ref, ok := old[field+"_ref"].(string); ok && ref != "" {
					_ = m.app.Settings.Delete(ctx, ref)
				}
			}
			continue
		}
		refKey := field + "_ref"
		if ref, ok := old[refKey].(string); ok && ref != "" {
			refs[field] = ref
			continue
		}
		if cipher, ok := old[field+"_cipher"].(string); ok && settings.IsEncrypted(cipher) {
			plain, err := m.app.Settings.Decrypt(cipher)
			if err != nil {
				return errs.BadRequest("加密配置 %s 无法解密", field+"_cipher")
			}
			ref, err := m.writeSensitiveConfig(ctx, st, field, string(plain))
			if err != nil {
				return err
			}
			refs[field] = ref
		}
	}
	for field, ref := range refs {
		out[field+"_ref"] = ref
	}
	st.Config = store.MustJSON(out)
	return nil
}

func isSensitiveConfigKey(name string) bool {
	key := normalizedKey(name)
	if _, ok := sensitiveStorageNames[key]; ok {
		return true
	}
	return strings.HasSuffix(key, "ref") || strings.HasSuffix(key, "cipher") || isSensitiveField(name)
}

func isStorageRef(ref string, storageID uint, field string) bool {
	return ref == fmt.Sprintf("storage.%d.%s", storageID, field)
}

func (m *Module) finalizeStorageRefs(ctx context.Context, st *store.Storage) error {
	var cfg map[string]any
	if err := st.Config.Decode(&cfg); err != nil {
		return errs.BadRequest("存储 config 无效")
	}
	if cfg == nil {
		return nil
	}
	for _, field := range []string{"access_key", "secret_key", "session_token"} {
		refKey := field + "_ref"
		raw, exists := cfg[refKey]
		if !exists {
			continue
		}
		ref, ok := raw.(string)
		if !ok {
			return errs.BadRequest("%s 必须是有效引用", refKey)
		}
		if ref == "" {
			delete(cfg, refKey)
			continue
		}
		expected := fmt.Sprintf("storage.%d.%s", st.ID, field)
		if ref != expected {
			plain, found, err := m.app.Settings.Secret(ref)
			if err != nil || !found {
				return errs.BadRequest("%s 引用不存在或无法解密", refKey)
			}
			if err := m.app.Settings.SetSecret(ctx, expected, plain); err != nil {
				return err
			}
			_ = m.app.Settings.Delete(ctx, ref)
			cfg[refKey] = expected
		} else {
			if _, found, err := m.app.Settings.Secret(expected); err != nil || !found {
				return errs.BadRequest("%s 引用不存在或无法解密", refKey)
			}
		}
	}
	if isS3Storage(st) {
		for _, field := range []string{"access_key", "secret_key"} {
			if _, ok := cfg[field+"_ref"].(string); !ok {
				return errs.BadRequest("S3 存储必须配置 %s_ref", field)
			}
		}
	}
	st.Config = store.MustJSON(cfg)
	return nil
}

func (m *Module) prepareStorageConfig(ctx context.Context, st *store.Storage, req storageRequest) error {
	if len(req.Config) == 0 || string(req.Config) == "null" {
		return nil
	}
	return m.prepareSensitiveStorage(ctx, st, req)
}

func (m *Module) validateStorage(st *store.Storage) error {
	if st.Name == "" {
		return errs.BadRequest("缺少存储名称")
	}
	if st.Type != store.StorageLocal && !containsString(m.app.VFS.BackendTypes(), st.Type) {
		if st.Type == store.StorageS3 {
			// S3 工厂可能由 s3fs 模块稍后注册；允许保存配置，加载失败会安全跳过该挂载。
			return nil
		}
		return errs.BadRequest("不支持的存储类型 %s", st.Type)
	}
	if st.Type == store.StorageLocal {
		var cfg map[string]any
		if err := st.Config.Decode(&cfg); err != nil {
			return errs.BadRequest("存储 config 无效")
		}
		root, _ := cfg["root"].(string)
		if root == "" || !path.IsAbs(root) {
			return errs.BadRequest("local 存储 config.root 必须是绝对路径")
		}
	}
	return nil
}

func containsString(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}

func (m *Module) reloadVFS() {
	if err := m.app.VFS.Reload(m.app.Context()); err != nil {
		m.app.Log.Warn("重载 VFS 配置失败", "err", err)
	}
}

func (m *Module) handleListStorages(w http.ResponseWriter, r *http.Request) {
	storages, err := m.app.Store.ListStorages(r.Context())
	if err != nil {
		fail(w, r, err)
		return
	}
	out := make([]store.Storage, 0, len(storages))
	for _, st := range storages {
		out = append(out, redactStorage(st))
	}
	httpx.OK(w, httpx.NewList(out, int64(len(out))))
}

func (m *Module) handleGetStorage(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		fail(w, r, err)
		return
	}
	st, err := m.app.Store.GetStorage(r.Context(), id)
	if err != nil {
		fail(w, r, err)
		return
	}
	httpx.OK(w, redactStorage(*st))
}

func (m *Module) applyStorageRequest(ctx context.Context, st *store.Storage, req storageRequest, create bool) error {
	if create {
		st.Name = req.Name
		st.Type = req.Type
		if st.Type == "" {
			st.Type = store.StorageLocal
		}
		st.Enabled = true
		if req.IsPrimary != nil {
			st.IsPrimary = *req.IsPrimary
		}
		if req.Enabled != nil {
			st.Enabled = *req.Enabled
		}
		if req.OwnerID != nil {
			st.OwnerID = req.OwnerID
		}
	} else {
		if req.Name != "" {
			st.Name = req.Name
		}
		if req.Type != "" {
			st.Type = req.Type
		}
		if req.IsPrimary != nil {
			st.IsPrimary = *req.IsPrimary
		}
		if req.Enabled != nil {
			st.Enabled = *req.Enabled
		}
		if req.OwnerID != nil {
			st.OwnerID = req.OwnerID
		}
	}
	return m.prepareStorageConfig(ctx, st, req)
}

func (m *Module) handleCreateStorage(w http.ResponseWriter, r *http.Request) {
	var req storageRequest
	if err := decodeStrict(r, &req); err != nil {
		fail(w, r, err)
		return
	}
	st := &store.Storage{}
	if err := m.applyStorageRequest(r.Context(), st, req, true); err != nil {
		fail(w, r, err)
		return
	}
	if err := m.validateStorage(st); err != nil {
		fail(w, r, err)
		return
	}
	if err := m.app.Store.CreateStorage(r.Context(), st); err != nil {
		fail(w, r, err)
		return
	}
	if err := m.finalizeStorageRefs(r.Context(), st); err != nil {
		_ = m.app.Store.DeleteStorage(r.Context(), st.ID)
		fail(w, r, err)
		return
	}
	if err := m.app.Store.SaveStorage(r.Context(), st); err != nil {
		_ = m.app.Store.DeleteStorage(r.Context(), st.ID)
		fail(w, r, err)
		return
	}
	m.reloadVFS()
	m.publishConfig("storage", st.ID, "create")
	httpx.Created(w, redactStorage(*st))
}

func (m *Module) handleUpdateStorage(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		fail(w, r, err)
		return
	}
	var req storageRequest
	if err := decodeStrict(r, &req); err != nil {
		fail(w, r, err)
		return
	}
	st, err := m.app.Store.GetStorage(r.Context(), id)
	if err != nil {
		fail(w, r, err)
		return
	}
	if err := m.applyStorageRequest(r.Context(), st, req, false); err != nil {
		fail(w, r, err)
		return
	}
	if err := m.finalizeStorageRefs(r.Context(), st); err != nil {
		fail(w, r, err)
		return
	}
	if err := m.validateStorage(st); err != nil {
		fail(w, r, err)
		return
	}
	if err := m.app.Store.SaveStorage(r.Context(), st); err != nil {
		fail(w, r, err)
		return
	}
	m.reloadVFS()
	m.publishConfig("storage", st.ID, "update")
	httpx.OK(w, redactStorage(*st))
}

func (m *Module) handleDeleteStorage(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		fail(w, r, err)
		return
	}
	if err := m.app.Store.DeleteStorage(r.Context(), id); err != nil {
		fail(w, r, err)
		return
	}
	m.reloadVFS()
	m.publishConfig("storage", id, "delete")
	httpx.NoContent(w)
}

func (m *Module) applyMountRequest(mt *store.Mount, req mountRequest, create bool) error {
	if create {
		if req.Key == "" {
			return errs.BadRequest("缺少挂载 key")
		}
		mt.Key = strings.Trim(req.Key, "/")
		mt.Kind = req.Kind
		if mt.Kind == "" {
			mt.Kind = store.MountCustom
		}
		mt.PathTemplate = req.PathTemplate
		mt.Name = req.Name
		mt.StorageID = req.StorageID
		mt.SortOrder = req.SortOrder
		mt.Description = req.Description
		mt.Enabled = true
		mt.ReadOnly = mt.Kind == store.MountPublic || mt.Kind == store.MountDataset
		if req.ReadOnly != nil {
			mt.ReadOnly = *req.ReadOnly
		}
		if req.RequireGrant != nil {
			mt.RequireGrant = *req.RequireGrant
		}
		mt.Grants = req.Grants
		if req.AutoCreate != nil {
			mt.AutoCreate = *req.AutoCreate
		}
		if req.Enabled != nil {
			mt.Enabled = *req.Enabled
		}
	} else {
		if req.Key != "" {
			mt.Key = strings.Trim(req.Key, "/")
		}
		if req.Kind != "" {
			mt.Kind = req.Kind
		}
		if req.ReadOnly == nil && (mt.Kind == store.MountPublic || mt.Kind == store.MountDataset) {
			mt.ReadOnly = true
		}
		if req.Name != "" {
			mt.Name = req.Name
		}
		if req.StorageID != 0 {
			mt.StorageID = req.StorageID
		}
		if req.PathTemplate != "" {
			mt.PathTemplate = req.PathTemplate
		}
		if req.ReadOnly != nil {
			mt.ReadOnly = *req.ReadOnly
		}
		if req.RequireGrant != nil {
			mt.RequireGrant = *req.RequireGrant
		}
		if req.Grants != nil {
			mt.Grants = req.Grants
		}
		if req.AutoCreate != nil {
			mt.AutoCreate = *req.AutoCreate
		}
		if req.Enabled != nil {
			mt.Enabled = *req.Enabled
		}
		if req.SortOrder != 0 {
			mt.SortOrder = req.SortOrder
		}
		if req.Description != "" {
			mt.Description = req.Description
		}
	}
	return m.validateMount(mt)
}

func (m *Module) validateMount(mt *store.Mount) error {
	if mt.Key == "" || strings.Contains(mt.Key, "..") || strings.ContainsAny(mt.Key, "/\\") || mt.Key == "." {
		return errs.BadRequest("挂载 key 无效")
	}
	switch mt.Kind {
	case store.MountHome, store.MountGroup, store.MountPublic, store.MountDataset, store.MountCustom:
	default:
		return errs.BadRequest("挂载 kind 无效")
	}
	if mt.PathTemplate == "" || strings.Contains(mt.PathTemplate, "..") || strings.HasPrefix(mt.PathTemplate, "/") {
		return errs.BadRequest("挂载 path_template 必须是后端内安全相对路径")
	}
	if mt.StorageID == 0 {
		return errs.BadRequest("缺少 storage_id")
	}
	if _, err := m.app.Store.GetStorage(m.app.Context(), mt.StorageID); err != nil {
		return errs.BadRequest("存储 %d 不存在", mt.StorageID)
	}
	for _, g := range mt.Grants {
		if g.Type != "user" && g.Type != "group" {
			return errs.BadRequest("grants.type 只能是 user 或 group")
		}
		if g.ID == 0 {
			return errs.BadRequest("grants.id 不能为 0")
		}
		if g.Type == "user" {
			if _, err := m.app.Store.GetUser(m.app.Context(), g.ID); err != nil {
				return errs.BadRequest("授权用户 %d 不存在", g.ID)
			}
		} else if _, err := m.app.Store.GetGroup(m.app.Context(), g.ID); err != nil {
			return errs.BadRequest("授权组 %d 不存在", g.ID)
		}
	}
	return nil
}

func (m *Module) handleListMounts(w http.ResponseWriter, r *http.Request) {
	mounts, err := m.app.Store.ListMounts(r.Context())
	if err != nil {
		fail(w, r, err)
		return
	}
	httpx.OK(w, httpx.NewList(mounts, int64(len(mounts))))
}

func (m *Module) handleGetMount(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		fail(w, r, err)
		return
	}
	mt, err := m.app.Store.GetMount(r.Context(), id)
	if err != nil {
		fail(w, r, err)
		return
	}
	httpx.OK(w, mt)
}

func (m *Module) handleCreateMount(w http.ResponseWriter, r *http.Request) {
	var req mountRequest
	if err := decodeStrict(r, &req); err != nil {
		fail(w, r, err)
		return
	}
	mt := &store.Mount{}
	if err := m.applyMountRequest(mt, req, true); err != nil {
		fail(w, r, err)
		return
	}
	if err := m.app.Store.CreateMount(r.Context(), mt); err != nil {
		fail(w, r, err)
		return
	}
	m.reloadVFS()
	m.publishConfig("mount", mt.ID, "create")
	httpx.Created(w, mt)
}

func (m *Module) handleUpdateMount(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		fail(w, r, err)
		return
	}
	var req mountRequest
	if err := decodeStrict(r, &req); err != nil {
		fail(w, r, err)
		return
	}
	mt, err := m.app.Store.GetMount(r.Context(), id)
	if err != nil {
		fail(w, r, err)
		return
	}
	if err := m.applyMountRequest(mt, req, false); err != nil {
		fail(w, r, err)
		return
	}
	if err := m.app.Store.SaveMount(r.Context(), mt); err != nil {
		fail(w, r, err)
		return
	}
	m.reloadVFS()
	m.publishConfig("mount", mt.ID, "update")
	httpx.OK(w, mt)
}

func (m *Module) handleDeleteMount(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		fail(w, r, err)
		return
	}
	if err := m.app.Store.DeleteMount(r.Context(), id); err != nil {
		fail(w, r, err)
		return
	}
	m.reloadVFS()
	m.publishConfig("mount", id, "delete")
	httpx.NoContent(w)
}

func validateSettingKey(key string) error {
	if key == "" || len(key) > 191 || strings.TrimSpace(key) != key {
		return errs.BadRequest("设置键无效")
	}
	for _, c := range key {
		if c < 0x20 || c == 0x7f {
			return errs.BadRequest("设置键包含控制字符")
		}
	}
	if dangerousSettingKey.MatchString(key) || strings.HasPrefix(key, "system.") {
		return errs.Forbidden("该设置项不允许通过管理端修改")
	}
	if strings.HasPrefix(key, "storage.") {
		return errs.Forbidden("存储敏感值只能通过存储配置接口修改")
	}
	return nil
}

func (m *Module) handleListSettings(w http.ResponseWriter, r *http.Request) {
	entries := m.app.Settings.List(r.URL.Query().Get("prefix"))
	httpx.OK(w, httpx.NewList(entries, int64(len(entries))))
}

func (m *Module) handleGetSetting(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(chi.URLParam(r, "key"))
	if key == "" {
		key = strings.TrimSpace(r.URL.Query().Get("key"))
	}
	if err := validateSettingKey(key); err != nil {
		fail(w, r, err)
		return
	}
	for _, entry := range m.app.Settings.List("") {
		if entry.Key == key {
			httpx.OK(w, entry)
			return
		}
	}
	fail(w, r, errs.NotFound("设置不存在"))
}

func (m *Module) handlePutSetting(w http.ResponseWriter, r *http.Request) {
	var req settingRequest
	if err := decodeStrict(r, &req); err != nil {
		fail(w, r, err)
		return
	}
	if err := validateSettingKey(req.Key); err != nil {
		fail(w, r, err)
		return
	}
	if len(req.Value) == 0 || string(req.Value) == "null" {
		fail(w, r, errs.BadRequest("缺少 value"))
		return
	}
	if !json.Valid(req.Value) {
		fail(w, r, errs.BadRequest("value 必须是合法 JSON"))
		return
	}
	secret := req.Secret != nil && *req.Secret
	if secret {
		var plain string
		if err := json.Unmarshal(req.Value, &plain); err != nil {
			fail(w, r, errs.BadRequest("secret=true 时 value 必须是字符串"))
			return
		}
		if err := m.app.Settings.SetSecret(r.Context(), req.Key, plain); err != nil {
			fail(w, r, err)
			return
		}
	} else {
		if m.app.Settings.IsSecret(req.Key) {
			fail(w, r, errs.BadRequest("敏感设置必须使用 secret=true 更新"))
			return
		}
		if err := m.app.Settings.SetRaw(r.Context(), req.Key, req.Value); err != nil {
			fail(w, r, err)
			return
		}
	}
	m.publishConfig("setting", 0, "update")
	for _, entry := range m.app.Settings.List("") {
		if entry.Key == req.Key {
			httpx.OK(w, entry)
			return
		}
	}
	httpx.NoContent(w)
}

func (m *Module) handleDeleteSetting(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(chi.URLParam(r, "key"))
	if key == "" {
		key = strings.TrimSpace(r.URL.Query().Get("key"))
	}
	if err := validateSettingKey(key); err != nil {
		fail(w, r, err)
		return
	}
	if err := m.app.Settings.Delete(r.Context(), key); err != nil {
		fail(w, r, err)
		return
	}
	m.publishConfig("setting", 0, "delete")
	httpx.NoContent(w)
}
