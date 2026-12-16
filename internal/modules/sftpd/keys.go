package sftpd

import (
	"bytes"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"golang.org/x/crypto/ssh"
	"gorm.io/gorm"

	"filebrowser/internal/auth"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

type publicKeyInput struct {
	Name      string `json:"name"`
	PublicKey string `json:"public_key"`
}

type publicKeyUpdate struct {
	Name      *string `json:"name,omitempty"`
	PublicKey *string `json:"public_key,omitempty"`
}

type publicKeyView struct {
	ID          uint       `json:"id"`
	Name        string     `json:"name"`
	PublicKey   string     `json:"public_key"`
	Fingerprint string     `json:"fingerprint"`
	LastUsedAt  *time.Time `json:"last_used_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
}

func viewKey(key *store.SSHKey) publicKeyView {
	return publicKeyView{
		ID: key.ID, Name: key.Name, PublicKey: key.PublicKey,
		Fingerprint: key.Fingerprint, LastUsedAt: key.LastUsedAt, CreatedAt: key.CreatedAt,
	}
}

func (m *Module) listKeys(w http.ResponseWriter, r *http.Request) {
	userID, err := m.currentKeyUser(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	page := httpx.ParsePage(r)
	q := m.app.DB.WithContext(r.Context()).Model(&store.SSHKey{}).Where("user_id = ?", userID)
	var total int64
	if err := q.Count(&total).Error; err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	var rows []store.SSHKey
	if err := q.Order("id").Offset(page.Offset()).Limit(page.Limit()).Find(&rows).Error; err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	items := make([]publicKeyView, 0, len(rows))
	for i := range rows {
		items = append(items, viewKey(&rows[i]))
	}
	httpx.OK(w, httpx.NewList(items, total))
}

func (m *Module) getKey(w http.ResponseWriter, r *http.Request) {
	userID, err := m.currentKeyUser(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	id, err := parseKeyID(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var row store.SSHKey
	if err := m.app.DB.WithContext(r.Context()).Where("id = ? AND user_id = ?", id, userID).First(&row).Error; err != nil {
		httpx.Error(w, r, keyDBError(err))
		return
	}
	httpx.OK(w, viewKey(&row))
}

func (m *Module) createKey(w http.ResponseWriter, r *http.Request) {
	userID, err := m.currentKeyUser(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var in publicKeyInput
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	name, publicKey, fingerprint, err := normalizeKeyInput(in.Name, in.PublicKey)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var duplicate int64
	if err := m.app.DB.WithContext(r.Context()).Model(&store.SSHKey{}).
		Where("fingerprint = ?", fingerprint).Count(&duplicate).Error; err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	if duplicate > 0 {
		httpx.Error(w, r, errs.AlreadyExists("该公钥已存在"))
		return
	}
	row := &store.SSHKey{UserID: userID, Name: name, PublicKey: publicKey, Fingerprint: fingerprint}
	if err := m.app.DB.WithContext(r.Context()).Create(row).Error; err != nil {
		httpx.Error(w, r, keyDBError(err))
		return
	}
	httpx.Created(w, viewKey(row))
}

func (m *Module) updateKey(w http.ResponseWriter, r *http.Request) {
	userID, err := m.currentKeyUser(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	id, err := parseKeyID(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var in publicKeyUpdate
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if in.Name == nil && in.PublicKey == nil {
		httpx.Error(w, r, errs.BadRequest("至少需要修改 name 或 public_key"))
		return
	}
	var row store.SSHKey
	if err := m.app.DB.WithContext(r.Context()).Where("id = ? AND user_id = ?", id, userID).First(&row).Error; err != nil {
		httpx.Error(w, r, keyDBError(err))
		return
	}
	updates := map[string]any{}
	if in.Name != nil {
		name := strings.TrimSpace(*in.Name)
		if err := validateKeyName(name); err != nil {
			httpx.Error(w, r, err)
			return
		}
		updates["name"] = name
	}
	if in.PublicKey != nil {
		_, publicKey, fingerprint, err := normalizeKeyInput(row.Name, *in.PublicKey)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		var duplicate int64
		if err := m.app.DB.WithContext(r.Context()).Model(&store.SSHKey{}).
			Where("fingerprint = ? AND id <> ?", fingerprint, row.ID).Count(&duplicate).Error; err != nil {
			httpx.Error(w, r, errs.Internal(err))
			return
		}
		if duplicate > 0 {
			httpx.Error(w, r, errs.AlreadyExists("该公钥已被其他记录使用"))
			return
		}
		updates["public_key"], updates["fingerprint"] = publicKey, fingerprint
	}
	if err := m.app.DB.WithContext(r.Context()).Model(&store.SSHKey{}).
		Where("id = ? AND user_id = ?", id, userID).Updates(updates).Error; err != nil {
		httpx.Error(w, r, keyDBError(err))
		return
	}
	if err := m.app.DB.WithContext(r.Context()).First(&row, id).Error; err != nil {
		httpx.Error(w, r, keyDBError(err))
		return
	}
	httpx.OK(w, viewKey(&row))
}

func (m *Module) deleteKey(w http.ResponseWriter, r *http.Request) {
	userID, err := m.currentKeyUser(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	id, err := parseKeyID(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	result := m.app.DB.WithContext(r.Context()).Where("id = ? AND user_id = ?", id, userID).Delete(&store.SSHKey{})
	if result.Error != nil {
		httpx.Error(w, r, keyDBError(result.Error))
		return
	}
	if result.RowsAffected == 0 {
		httpx.Error(w, r, errs.NotFound("公钥不存在"))
		return
	}
	httpx.NoContent(w)
}

func (m *Module) currentKeyUser(r *http.Request) (uint, error) {
	id := auth.FromContext(r.Context())
	if id == nil || id.User == nil {
		return 0, errs.Unauthorized("请先登录")
	}
	// 公钥可提升 SSH 登录能力，限制为由交互式会话管理，避免普通 API Key
	// 通过未解释的 scope 语义间接修改 SSH 凭据。
	if id.Method == auth.MethodAPIKey {
		return 0, errs.Forbidden("API Key 不能管理 SSH 公钥")
	}
	return id.User.ID, nil
}

func parseKeyID(r *http.Request) (uint, error) {
	id, err := strconv.ParseUint(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id == 0 {
		return 0, errs.BadRequest("公钥 ID 无效")
	}
	return uint(id), nil
}

func normalizeKeyInput(name, raw string) (string, string, string, error) {
	name = strings.TrimSpace(name)
	if err := validateKeyName(name); err != nil {
		return "", "", "", err
	}
	pub, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(strings.TrimSpace(raw)))
	if err != nil || len(bytes.TrimSpace(rest)) != 0 {
		return "", "", "", errs.BadRequest("公钥格式无效，必须是一行 authorized_keys 公钥")
	}
	if len(options) != 0 {
		return "", "", "", errs.BadRequest("不允许在公钥中附加 SSH 选项")
	}
	if _, isCert := pub.(*ssh.Certificate); isCert {
		return "", "", "", errs.BadRequest("不允许上传 SSH 证书，请上传用户公钥")
	}
	canonical := string(ssh.MarshalAuthorizedKey(pub))
	return name, canonical, ssh.FingerprintSHA256(pub), nil
}

func validateKeyName(name string) error {
	if name == "" {
		return errs.BadRequest("公钥名称不能为空")
	}
	if err := vfs.ValidateName(name); err != nil {
		return err
	}
	return nil
}

func keyDBError(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return errs.NotFound("公钥不存在")
	}
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return errs.AlreadyExists("公钥已存在")
	}
	return errs.Internal(err)
}
