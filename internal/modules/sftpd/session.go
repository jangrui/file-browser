package sftpd

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"time"

	"golang.org/x/crypto/ssh"
	"gorm.io/gorm"

	"filebrowser/internal/core/errs"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

type sessionAccess struct {
	module         *Module
	userID         uint
	tokenVersion   int
	keyID          uint
	keyFingerprint string
	meta           vfs.ReqMeta
	baseline       sessionState
}

type sessionState struct {
	username       string
	role           string
	uid            int
	gid            int
	primaryGroupID uint
	permissions    string
	quotaBytes     int64
	quotaFiles     int64
	groups         []store.Membership
}

func stateForSession(user *store.User, groups []store.Membership) sessionState {
	state := sessionState{
		username: user.Username, role: user.Role, uid: user.UID, gid: user.GID,
		permissions: user.Permissions, quotaBytes: user.QuotaBytes, quotaFiles: user.QuotaFiles,
		groups: append([]store.Membership(nil), groups...),
	}
	if user.PrimaryGroupID != nil {
		state.primaryGroupID = *user.PrimaryGroupID
	}
	return state
}

func (s sessionState) equal(other sessionState) bool {
	return s.username == other.username &&
		s.role == other.role &&
		s.uid == other.uid &&
		s.gid == other.gid &&
		s.primaryGroupID == other.primaryGroupID &&
		s.permissions == other.permissions &&
		s.quotaBytes == other.quotaBytes &&
		s.quotaFiles == other.quotaFiles &&
		slices.Equal(s.groups, other.groups)
}

func (m *Module) newSessionAccess(ctx context.Context, meta vfs.ReqMeta, perms *ssh.Permissions) (*sessionAccess, error) {
	userID, err := parsePermissionUint(perms, hostKeyIDExtension)
	if err != nil {
		return nil, errs.Unauthorized("SFTP 会话身份无效")
	}
	rawTokenVersion, ok := perms.Extensions[tokenVersionExtension]
	if !ok {
		return nil, errs.Unauthorized("SFTP 会话版本缺失")
	}
	tokenVersion, err := strconv.Atoi(rawTokenVersion)
	if err != nil || tokenVersion < 0 {
		return nil, errs.Unauthorized("SFTP 会话版本无效")
	}

	access := &sessionAccess{
		module: m, userID: userID, tokenVersion: tokenVersion, meta: meta,
	}
	switch method := perms.Extensions[authMethodExtension]; method {
	case "password":
		if perms.Extensions[keyIDExtension] != "" || perms.Extensions[keyFingerprintExtension] != "" {
			return nil, errs.Unauthorized("SFTP 认证信息无效")
		}
	case "publickey":
		access.keyID, err = parsePermissionUint(perms, keyIDExtension)
		if err != nil || perms.Extensions[keyFingerprintExtension] == "" {
			return nil, errs.Unauthorized("SFTP 公钥身份无效")
		}
		access.keyFingerprint = perms.Extensions[keyFingerprintExtension]
	default:
		return nil, errs.Unauthorized("SFTP 认证方式无效")
	}

	user, groups, err := access.loadValidated(ctx)
	if err != nil {
		return nil, err
	}
	access.baseline = stateForSession(user, groups)
	return access, nil
}

// loadValidated 在操作入口重新读取账号、TokenVersion、使用中的公钥和组关系。
func (a *sessionAccess) loadValidated(ctx context.Context) (*store.User, []store.Membership, error) {
	user, err := a.module.app.Store.GetUser(ctx, a.userID)
	if err != nil {
		if errs.IsCode(err, errs.CodeNotFound) {
			return nil, nil, staleSessionError()
		}
		return nil, nil, errs.Internal(err)
	}
	if !user.Active() || user.TokenVersion != a.tokenVersion {
		return nil, nil, staleSessionError()
	}
	if a.keyID != 0 {
		var key store.SSHKey
		err := a.module.app.DB.WithContext(ctx).
			Where("id = ? AND user_id = ? AND fingerprint = ?", a.keyID, user.ID, a.keyFingerprint).
			First(&key).Error
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, nil, staleSessionError()
			}
			return nil, nil, errs.Internal(err)
		}
	}
	groups, err := a.module.app.Store.UserMemberships(ctx, user.ID)
	if err != nil {
		return nil, nil, errs.Internal(err)
	}
	return user, groups, nil
}

func (a *sessionAccess) currentFS(ctx context.Context) (vfs.UserFS, error) {
	user, groups, err := a.loadValidated(ctx)
	if err != nil {
		return nil, err
	}
	return a.module.app.VFS.For(ctx, vfs.NewPrincipal(user, groups), a.meta), nil
}

func (m *Module) watchSession(ctx context.Context, access *sessionAccess, closeConnection func()) {
	m.mu.Lock()
	revalidateInterval := m.revalidateInterval
	m.mu.Unlock()
	if revalidateInterval <= 0 {
		return
	}
	ticker := time.NewTicker(revalidateInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			user, groups, err := access.loadValidated(ctx)
			if ctx.Err() != nil {
				return
			}
			if err == nil && access.baseline.equal(stateForSession(user, groups)) {
				continue
			}
			if m.app.Log != nil {
				m.app.Log.Debug("SFTP 会话权限已失效，主动断开连接", "user_id", access.userID, "err", err)
			}
			closeConnection()
			return
		}
	}
}

func staleSessionError() error {
	return errs.Unauthorized("SFTP 会话已失效，请重新登录")
}
