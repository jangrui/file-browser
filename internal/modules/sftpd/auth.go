package sftpd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"golang.org/x/crypto/ssh"
	"gorm.io/gorm"

	"filebrowser/internal/auth"
	"filebrowser/internal/core/bus"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

var errSFTPAuthentication = errors.New("认证失败")

func (m *Module) passwordCallback(conn ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
	attempt := auth.LoginAttempt{
		Username:  conn.User(),
		Password:  string(password),
		IP:        remoteHost(conn.RemoteAddr()),
		UserAgent: clientVersion(conn),
		Protocol:  vfs.ProtoSFTP,
		Method:    "password",
	}
	u, err := m.app.Auth.Authenticate(m.app.Context(), &attempt)
	if err != nil {
		logAuthError(m.app, conn.RemoteAddr(), conn.User(), err)
		if errs.IsCode(err, errs.CodeMFARequired) {
			return nil, errors.New("该账号启用了两步验证，SFTP 不支持绕过 MFA，登录已拒绝")
		}
		return nil, errSFTPAuthentication
	}
	m.publishPasswordLogin(u, conn)
	return permissionsForUser(u, "password", 0, ""), nil
}

func (m *Module) publicKeyCallback(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
	keyRow, u, err := m.findSSHKey(m.app.Context(), conn.User(), key)
	if err != nil {
		logAuthError(m.app, conn.RemoteAddr(), conn.User(), err)
		return nil, errSFTPAuthentication
	}
	return permissionsForUser(u, "publickey", keyRow.ID, keyRow.Fingerprint), nil
}

// verifiedPublicKeyCallback 只在客户端证明私钥所有权后执行登录钩子。
func (m *Module) verifiedPublicKeyCallback(conn ssh.ConnMetadata, key ssh.PublicKey, perms *ssh.Permissions, _ string) (*ssh.Permissions, error) {
	if perms == nil {
		return nil, errSFTPAuthentication
	}
	userID, err := strconv.ParseUint(perms.Extensions[hostKeyIDExtension], 10, 64)
	if err != nil {
		return nil, errSFTPAuthentication
	}
	keyID, err := strconv.ParseUint(perms.Extensions[keyIDExtension], 10, 64)
	if err != nil {
		return nil, errSFTPAuthentication
	}
	u, err := m.app.Store.GetUser(m.app.Context(), uint(userID))
	if err != nil || !u.Active() {
		return nil, errSFTPAuthentication
	}
	keyRow, foundUser, err := m.findSSHKey(m.app.Context(), conn.User(), key)
	if err != nil || foundUser.ID != u.ID || keyRow.ID != uint(keyID) {
		return nil, errSFTPAuthentication
	}

	attempt := auth.LoginAttempt{
		Username:  u.Username,
		IP:        remoteHost(conn.RemoteAddr()),
		UserAgent: clientVersion(conn),
		Protocol:  vfs.ProtoSFTP,
		Method:    "publickey",
		Extra:     map[string]any{"fingerprint": keyRow.Fingerprint},
	}
	if err := m.app.Auth.VerifyUser(m.app.Context(), &attempt, u); err != nil {
		logAuthError(m.app, conn.RemoteAddr(), conn.User(), err)
		if errs.IsCode(err, errs.CodeMFARequired) {
			return nil, errors.New("该账号启用了两步验证，SFTP 不支持绕过 MFA，登录已拒绝")
		}
		return nil, errSFTPAuthentication
	}

	now := time.Now().UTC()
	if err := m.app.DB.WithContext(m.app.Context()).Model(&store.SSHKey{}).
		Where("id = ? AND user_id = ?", keyRow.ID, u.ID).
		Update("last_used_at", now).Error; err != nil {
		return nil, errSFTPAuthentication
	}
	return perms, nil
}

func permissionsForUser(u *store.User, method string, keyID uint, keyFingerprint string) *ssh.Permissions {
	extensions := map[string]string{
		hostKeyIDExtension:    strconv.FormatUint(uint64(u.ID), 10),
		authMethodExtension:   method,
		tokenVersionExtension: strconv.Itoa(u.TokenVersion),
	}
	if keyID != 0 {
		extensions[keyIDExtension] = strconv.FormatUint(uint64(keyID), 10)
		extensions[keyFingerprintExtension] = keyFingerprint
	}
	return &ssh.Permissions{Extensions: extensions}
}

func (m *Module) findSSHKey(ctx context.Context, username string, offered ssh.PublicKey) (*store.SSHKey, *store.User, error) {
	u, err := m.app.Store.GetUserByUsername(ctx, username)
	if err != nil || !u.Active() {
		return nil, nil, errSFTPAuthentication
	}
	var row store.SSHKey
	err = m.app.DB.WithContext(ctx).
		Where("user_id = ? AND fingerprint = ?", u.ID, ssh.FingerprintSHA256(offered)).
		First(&row).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, errSFTPAuthentication
		}
		return nil, nil, err
	}
	stored, _, _, rest, err := ssh.ParseAuthorizedKey([]byte(row.PublicKey))
	if err != nil || len(bytes.TrimSpace(rest)) != 0 ||
		!bytes.Equal(stored.Marshal(), offered.Marshal()) {
		return nil, nil, errSFTPAuthentication
	}
	return &row, u, nil
}

func (m *Module) publishPasswordLogin(u *store.User, conn ssh.ConnMetadata) {
	if m.app == nil || m.app.Bus == nil || u == nil {
		return
	}
	m.app.Bus.Publish(context.Background(), bus.Event{
		Type:     bus.Login,
		Username: u.Username,
		UserID:   u.ID,
		Protocol: vfs.ProtoSFTP,
		IP:       remoteHost(conn.RemoteAddr()),
		Extra: map[string]any{
			"method":     "password",
			"user_agent": clientVersion(conn),
		},
	})
}

func parsePermissionUint(perms *ssh.Permissions, key string) (uint, error) {
	if perms == nil {
		return 0, fmt.Errorf("缺少 SSH 权限扩展 %s", key)
	}
	n, err := strconv.ParseUint(perms.Extensions[key], 10, 64)
	if err != nil || n == 0 {
		return 0, fmt.Errorf("无效的 SSH 权限扩展 %s", key)
	}
	return uint(n), nil
}
