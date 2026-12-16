// Package pgp 使用 ProtonMail go-crypto/openpgp 对 VFS 文件执行真实加解密。
package pgp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"filebrowser/internal/core"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
	"filebrowser/internal/vfs"
)

// ServiceTransform 是事件模块使用的扩展键。
const ServiceTransform = "pgp.transform"

var errPGPPassphrase = errors.New("PGP 口令错误")

// KeyRecord 保存公钥及可选的加密私钥引用。
type KeyRecord struct {
	ID        uint      `gorm:"primaryKey" json:"id"`
	Name      string    `gorm:"size:128;uniqueIndex;not null" json:"name"`
	PublicKey string    `gorm:"type:text;not null" json:"public_key"`
	IsDefault bool      `json:"is_default"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type operationRequest struct {
	Operation   string `json:"operation"`
	Path        string `json:"path"`
	Destination string `json:"destination"`
	Key         string `json:"key"`
	Passphrase  string `json:"passphrase,omitempty"`
}

type createKeyRequest struct {
	Name       string `json:"name"`
	PublicKey  string `json:"public_key"`
	PrivateKey string `json:"private_key,omitempty"`
	Passphrase string `json:"passphrase,omitempty"`
	IsDefault  bool   `json:"is_default"`
}

type generateRequest struct {
	Name       string `json:"name"`
	Email      string `json:"email"`
	Passphrase string `json:"passphrase"`
}

// Module 是 PGP 加解密模块。
type Module struct {
	app *core.App
}

// New 返回 PGP 模块。
func New() core.Module { return &Module{} }

// Name 实现 core.Module。
func (m *Module) Name() string { return "pgp" }

// Init 迁移密钥表、注册扩展与 API。
func (m *Module) Init(app *core.App) error {
	m.app = app
	if err := app.Migrate(&KeyRecord{}); err != nil {
		return err
	}
	app.Provide(ServiceTransform, m)
	app.API.Post("/pgp/encrypt", m.handleEncrypt)
	app.API.Post("/pgp/decrypt", m.handleDecrypt)
	app.Admin.Route("/pgp/keys", func(r chi.Router) {
		r.Get("/", m.listKeys)
		r.Post("/", m.createKey)
		r.Post("/generate", m.generateKey)
		r.Get("/{id}", m.getKey)
		r.Delete("/{id}", m.deleteKey)
	})
	return nil
}

// Transform 实现事件动作扩展；加密使用公钥，解密使用私钥或口令。
func (m *Module) Transform(ctx context.Context, userID uint, operation, source, destination, key string) error {
	user, err := m.app.Store.GetUser(ctx, userID)
	if err != nil {
		return err
	}
	fs, err := m.app.UserFSFor(ctx, user, vfs.ReqMeta{Protocol: vfs.ProtoTask})
	if err != nil {
		return err
	}
	switch operation {
	case "encrypt", "pgp_encrypt":
		_, err := m.encrypt(ctx, fs, source, destination, key, true)
		return err
	case "decrypt", "pgp_decrypt":
		_, err := m.decrypt(ctx, fs, source, destination, key, "")
		return err
	default:
		return errs.BadRequest("PGP 操作只能是 encrypt 或 decrypt")
	}
}

func (m *Module) handleEncrypt(w http.ResponseWriter, r *http.Request) {
	m.handleOperation(w, r, "encrypt")
}

func (m *Module) handleDecrypt(w http.ResponseWriter, r *http.Request) {
	m.handleOperation(w, r, "decrypt")
}

func (m *Module) handleOperation(w http.ResponseWriter, r *http.Request, operation string) {
	var req operationRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, r, err)
		return
	}
	fs, err := m.app.UserFS(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if operation == "encrypt" {
		result, err := m.encrypt(r.Context(), fs, req.Path, req.Destination, req.Key, true)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		httpx.OK(w, result)
		return
	}
	result, err := m.decrypt(r.Context(), fs, req.Path, req.Destination, req.Key, req.Passphrase)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.OK(w, result)
}

func (m *Module) encrypt(ctx context.Context, fs vfs.UserFS, source, destination, keyName string, armored bool) (map[string]any, error) {
	if source == "" {
		return nil, errs.BadRequest("缺少源文件路径")
	}
	key, err := m.publicKey(ctx, keyName)
	if err != nil {
		return nil, err
	}
	if destination == "" {
		destination = source + ".pgp"
	}
	info, err := fs.Stat(ctx, source)
	if err != nil {
		return nil, err
	}
	if info.IsDir {
		return nil, errs.BadRequest("PGP 加密只支持单个文件")
	}
	reader, err := fs.Open(ctx, source)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	writer, err := fs.Create(ctx, destination, vfs.CreateOptions{Overwrite: false, Size: -1})
	if err != nil {
		return nil, err
	}
	var output io.Writer = writer
	var armorWriter io.WriteCloser
	if armored {
		armorWriter, err = armor.Encode(writer, openpgp.MessageType, nil)
		if err != nil {
			_ = writer.Abort()
			return nil, err
		}
		output = armorWriter
	}
	plainWriter, err := openpgp.Encrypt(output, []*openpgp.Entity{key}, nil, &openpgp.FileHints{FileName: path.Base(source), IsBinary: true}, &packet.Config{})
	if err != nil {
		_ = writer.Abort()
		return nil, errs.New(500, "pgp_failed", "初始化 PGP 加密失败：%v", err)
	}
	if _, err := vfs.CopyStream(ctx, plainWriter, reader, nil); err != nil {
		_ = plainWriter.Close()
		_ = writer.Abort()
		return nil, err
	}
	if err := plainWriter.Close(); err != nil {
		_ = writer.Abort()
		return nil, errs.New(500, "pgp_failed", "完成 PGP 加密失败：%v", err)
	}
	if armorWriter != nil {
		if err := armorWriter.Close(); err != nil {
			_ = writer.Abort()
			return nil, errs.New(500, "pgp_failed", "完成 PGP 封装失败：%v", err)
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return map[string]any{"path": destination, "operation": "encrypt"}, nil
}

func (m *Module) decrypt(ctx context.Context, fs vfs.UserFS, source, destination, keyName, requestPassphrase string) (map[string]any, error) {
	if source == "" {
		return nil, errs.BadRequest("缺少加密文件路径")
	}
	if destination == "" {
		destination = strings.TrimSuffix(source, ".pgp")
		if destination == source || destination == "" {
			return nil, errs.BadRequest("无法推导解密目标路径，请显式指定")
		}
	}
	reader, err := fs.Open(ctx, source)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	keyring := openpgp.EntityList{}
	var storedPassphrase string
	if keyName != "" || requestPassphrase == "" {
		entities, passphrase, err := m.secretKey(ctx, keyName)
		if err != nil {
			return nil, err
		}
		keyring = entities
		storedPassphrase = passphrase
	}
	passphrase := requestPassphrase
	if passphrase == "" {
		passphrase = storedPassphrase
	}
	prompt := func(keys []openpgp.Key, symmetric bool) ([]byte, error) {
		if passphrase == "" {
			return nil, errs.BadRequest("PGP 私钥或对称消息需要口令")
		}
		attemptedKey := false
		for i := range keys {
			if keys[i].PrivateKey == nil {
				continue
			}
			attemptedKey = true
			if err := keys[i].PrivateKey.Decrypt([]byte(passphrase)); err == nil {
				// 候选密钥会留在 keyring 中；返回 nil 让 ReadMessage
				// 使用已解锁密钥，而不是继续把它当作错误口令重试。
				return nil, nil
			}
		}
		if symmetric && !attemptedKey {
			return []byte(passphrase), nil
		}
		return nil, errPGPPassphrase
	}
	var messageReader io.Reader = reader
	if block, armorErr := armor.Decode(reader); armorErr == nil && block.Type == openpgp.MessageType {
		messageReader = block.Body
	} else if _, seekErr := reader.Seek(0, io.SeekStart); seekErr != nil {
		return nil, errs.BadRequest("PGP 密文无法回退读取：%v", seekErr)
	}
	message, err := openpgp.ReadMessage(messageReader, keyring, prompt, &packet.Config{})
	if err != nil {
		return nil, errs.BadRequest("读取 PGP 密文或解锁私钥失败：%v", err)
	}
	stage, err := decryptStagePath(destination)
	if err != nil {
		return nil, err
	}
	writer, err := fs.Create(ctx, stage, vfs.CreateOptions{Overwrite: false, Size: -1})
	if err != nil {
		return nil, err
	}
	if _, err := vfs.CopyStream(ctx, writer, message.UnverifiedBody, nil); err != nil {
		_ = writer.Abort()
		_ = fs.Remove(context.WithoutCancel(ctx), stage)
		if errors.Is(err, errPGPPassphrase) {
			return nil, errs.BadRequest("PGP 私钥或对称消息口令错误")
		}
		return nil, errs.New(500, "pgp_failed", "写入解密暂存结果失败：%v", err)
	}
	if message.IsSigned && message.SignatureError != nil {
		_ = writer.Abort()
		_ = fs.Remove(context.WithoutCancel(ctx), stage)
		return nil, errs.Rejected("PGP 签名校验失败：%v", message.SignatureError)
	}
	if err := writer.Close(); err != nil {
		_ = fs.Remove(context.WithoutCancel(ctx), stage)
		return nil, err
	}
	if _, err := fs.Stat(ctx, destination); err == nil {
		_ = fs.Remove(context.WithoutCancel(ctx), stage)
		return nil, errs.AlreadyExists("解密目标已存在")
	}
	if err := fs.Rename(ctx, stage, destination); err != nil {
		_ = fs.Remove(context.WithoutCancel(ctx), stage)
		return nil, err
	}
	return map[string]any{"path": destination, "operation": "decrypt"}, nil
}

func decryptStagePath(destination string) (string, error) {
	clean := path.Clean(destination)
	if clean == "." || !strings.HasPrefix(clean, "/") {
		return "", errs.BadRequest("解密目标必须是虚拟绝对路径")
	}
	return path.Join(path.Dir(clean), ".pgp-decrypt-"+uuid.NewString()), nil
}

func (m *Module) publicKey(ctx context.Context, name string) (*openpgp.Entity, error) {
	row, err := m.key(ctx, name)
	if err != nil {
		return nil, err
	}
	entities, err := openpgp.ReadArmoredKeyRing(strings.NewReader(row.PublicKey))
	if err != nil || len(entities) == 0 {
		return nil, errs.BadRequest("公钥无效")
	}
	return entities[0], nil
}

func (m *Module) secretKey(ctx context.Context, name string) (openpgp.EntityList, string, error) {
	row, err := m.key(ctx, name)
	if err != nil {
		return nil, "", err
	}
	secret, ok, err := m.app.Settings.Secret("pgp.private." + row.Name)
	if err != nil {
		return nil, "", err
	}
	if !ok {
		return nil, "", errs.New(503, "pgp_key_unavailable", "密钥 %s 未配置私钥", row.Name)
	}
	entities, err := openpgp.ReadArmoredKeyRing(strings.NewReader(secret))
	if err != nil || len(entities) == 0 {
		return nil, "", errs.BadRequest("私钥无效")
	}
	passphrase, _, err := m.app.Settings.Secret("pgp.passphrase." + row.Name)
	if err != nil {
		return nil, "", err
	}
	return entities, passphrase, nil
}

func (m *Module) key(ctx context.Context, name string) (KeyRecord, error) {
	var row KeyRecord
	tx := m.app.DB.WithContext(ctx).Model(&KeyRecord{})
	if name != "" {
		tx = tx.Where("name = ?", name)
	} else {
		tx = tx.Where("is_default = ?", true)
	}
	if err := tx.Order("id").First(&row).Error; err != nil {
		return row, errs.NotFound("PGP 密钥不存在")
	}
	return row, nil
}

func normalizePublicKey(raw string) (string, error) {
	entities, err := openpgp.ReadArmoredKeyRing(strings.NewReader(strings.TrimSpace(raw)))
	if err != nil || len(entities) == 0 {
		return "", errs.BadRequest("PGP 公钥无效")
	}
	for _, entity := range entities {
		if entity.PrimaryKey == nil {
			return "", errs.BadRequest("PGP 公钥缺少主密钥")
		}
	}
	var out bytes.Buffer
	if err := serializeArmoredPublic(&out, entities); err != nil {
		return "", errs.BadRequest("PGP 公钥无法标准化：%v", err)
	}
	return out.String(), nil
}

func serializeArmoredPublic(out io.Writer, entities openpgp.EntityList) error {
	armorWriter, err := armor.Encode(out, openpgp.PublicKeyType, nil)
	if err != nil {
		return err
	}
	for _, entity := range entities {
		if err := entity.Serialize(armorWriter); err != nil {
			_ = armorWriter.Close()
			return err
		}
	}
	return armorWriter.Close()
}

func protectPrivateKey(raw, passphrase string, requireProtection bool) (string, error) {
	if requireProtection && len(passphrase) < 8 {
		return "", errs.BadRequest("导入私钥时必须提供至少 8 个字符的口令")
	}
	entities, err := openpgp.ReadArmoredKeyRing(strings.NewReader(strings.TrimSpace(raw)))
	if err != nil || len(entities) == 0 {
		return "", errs.BadRequest("PGP 私钥无效")
	}
	hasPrivate := false
	hasEncrypted := false
	for _, entity := range entities {
		if entity.PrimaryKey == nil {
			return "", errs.BadRequest("PGP 私钥缺少主密钥")
		}
		if entity.PrivateKey != nil && !entity.PrivateKey.Dummy() {
			hasPrivate = true
			hasEncrypted = hasEncrypted || entity.PrivateKey.Encrypted
		}
		for _, subkey := range entity.Subkeys {
			if subkey.PrivateKey != nil && !subkey.PrivateKey.Dummy() {
				hasPrivate = true
				hasEncrypted = hasEncrypted || subkey.PrivateKey.Encrypted
			}
		}
	}
	if !hasPrivate {
		return "", errs.BadRequest("提供的私钥不包含私钥材料")
	}
	if hasEncrypted {
		for _, entity := range entities {
			if err := entity.DecryptPrivateKeys([]byte(passphrase)); err != nil {
				return "", errs.BadRequest("PGP 私钥口令错误或私钥已损坏")
			}
		}
	}
	for _, entity := range entities {
		if err := entity.EncryptPrivateKeys([]byte(passphrase), &packet.Config{}); err != nil {
			return "", errs.New(500, "pgp_failed", "保护 PGP 私钥失败：%v", err)
		}
	}
	var out bytes.Buffer
	armorWriter, err := armor.Encode(&out, openpgp.PrivateKeyType, nil)
	if err != nil {
		return "", errs.Internal(err)
	}
	for _, entity := range entities {
		if err := entity.SerializePrivateWithoutSigning(armorWriter, &packet.Config{}); err != nil {
			_ = armorWriter.Close()
			return "", errs.Internal(err)
		}
	}
	if err := armorWriter.Close(); err != nil {
		return "", errs.Internal(err)
	}
	return out.String(), nil
}

func keysMatch(publicKey, privateKey string) bool {
	publicEntities, err := openpgp.ReadArmoredKeyRing(strings.NewReader(publicKey))
	if err != nil {
		return false
	}
	privateEntities, err := openpgp.ReadArmoredKeyRing(strings.NewReader(privateKey))
	if err != nil {
		return false
	}
	public := make(map[string]struct{}, len(publicEntities))
	private := make(map[string]struct{}, len(privateEntities))
	for _, entity := range publicEntities {
		if entity.PrimaryKey != nil {
			public[string(entity.PrimaryKey.Fingerprint)] = struct{}{}
		}
	}
	for _, entity := range privateEntities {
		if entity.PrimaryKey != nil {
			private[string(entity.PrimaryKey.Fingerprint)] = struct{}{}
		}
	}
	if len(public) == 0 || len(private) == 0 {
		return false
	}
	for fingerprint := range public {
		if _, ok := private[fingerprint]; !ok {
			return false
		}
	}
	return true
}

func (m *Module) savePrivateKey(ctx context.Context, name, privateKey, passphrase string) error {
	if err := m.app.Settings.SetSecret(ctx, "pgp.private."+name, privateKey); err != nil {
		return errs.New(502, "pgp_key_unavailable", "加密保存 PGP 私钥失败：%v", err)
	}
	if err := m.app.Settings.SetSecret(ctx, "pgp.passphrase."+name, passphrase); err != nil {
		_ = m.app.Settings.Delete(ctx, "pgp.private."+name)
		return errs.New(502, "pgp_key_unavailable", "加密保存 PGP 口令失败：%v", err)
	}
	return nil
}

func (m *Module) listKeys(w http.ResponseWriter, r *http.Request) {
	var rows []KeyRecord
	page := httpx.ParsePage(r)
	tx := m.app.DB.WithContext(r.Context()).Model(&KeyRecord{}).Order("id desc")
	var total int64
	if err := tx.Count(&total).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := tx.Limit(page.Limit()).Offset(page.Offset()).Find(&rows).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.OK(w, httpx.NewList(rows, total))
}

func (m *Module) createKey(w http.ResponseWriter, r *http.Request) {
	var req createKeyRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, r, err)
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		httpx.Error(w, r, errs.BadRequest("密钥名称不能为空"))
		return
	}
	publicKey, err := normalizePublicKey(req.PublicKey)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	privateKey := ""
	if strings.TrimSpace(req.PrivateKey) != "" {
		privateKey, err = protectPrivateKey(req.PrivateKey, req.Passphrase, true)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		if !keysMatch(publicKey, privateKey) {
			httpx.Error(w, r, errs.BadRequest("PGP 公钥与私钥不匹配"))
			return
		}
	} else if req.Passphrase != "" {
		httpx.Error(w, r, errs.BadRequest("未提供私钥时不能设置 PGP 口令"))
		return
	}
	row := KeyRecord{Name: req.Name, PublicKey: publicKey, IsDefault: req.IsDefault}
	if err := m.app.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		if row.IsDefault {
			if err := tx.Model(&KeyRecord{}).Where("is_default = ?", true).Update("is_default", false).Error; err != nil {
				return err
			}
		}
		return tx.Create(&row).Error
	}); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if privateKey != "" {
		if err := m.savePrivateKey(r.Context(), row.Name, privateKey, req.Passphrase); err != nil {
			_ = m.app.DB.WithContext(r.Context()).Delete(&row).Error
			httpx.Error(w, r, err)
			return
		}
	}
	httpx.Created(w, row)
}

func (m *Module) generateKey(w http.ResponseWriter, r *http.Request) {
	var req generateRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, r, err)
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || strings.ContainsAny(req.Name, "()<>/\x00") {
		httpx.Error(w, r, errs.BadRequest("密钥名称无效"))
		return
	}
	if len(req.Passphrase) < 8 {
		httpx.Error(w, r, errs.BadRequest("生成私钥时必须提供至少 8 个字符的口令"))
		return
	}
	entity, err := openpgp.NewEntity(req.Name, "FileBrowser", req.Email, &packet.Config{})
	if err != nil {
		httpx.Error(w, r, errs.New(500, "pgp_failed", "生成 PGP 密钥失败：%v", err))
		return
	}
	if err := entity.EncryptPrivateKeys([]byte(req.Passphrase), &packet.Config{}); err != nil {
		httpx.Error(w, r, errs.New(500, "pgp_failed", "加密生成私钥失败：%v", err))
		return
	}
	var public, private bytes.Buffer
	if err := serializeArmoredPublic(&public, openpgp.EntityList{entity}); err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	privateWriter, err := armor.Encode(&private, openpgp.PrivateKeyType, nil)
	if err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	if err := entity.SerializePrivateWithoutSigning(privateWriter, &packet.Config{}); err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	if err := privateWriter.Close(); err != nil {
		httpx.Error(w, r, errs.Internal(err))
		return
	}
	row := KeyRecord{Name: req.Name, PublicKey: public.String(), CreatedAt: time.Now().UTC()}
	if err := m.app.DB.WithContext(r.Context()).Create(&row).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := m.savePrivateKey(r.Context(), req.Name, private.String(), req.Passphrase); err != nil {
		_ = m.app.DB.WithContext(r.Context()).Delete(&row).Error
		httpx.Error(w, r, err)
		return
	}
	httpx.Created(w, map[string]any{"key": row, "private_key": private.String()})
}

func (m *Module) getKey(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseUint(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id == 0 {
		httpx.Error(w, r, errs.BadRequest("密钥 ID 无效"))
		return
	}
	var row KeyRecord
	if err := m.app.DB.WithContext(r.Context()).First(&row, uint(id)).Error; err != nil {
		httpx.Error(w, r, errs.NotFound("PGP 密钥不存在"))
		return
	}
	httpx.OK(w, row)
}

func (m *Module) deleteKey(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseUint(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id == 0 {
		httpx.Error(w, r, errs.BadRequest("密钥 ID 无效"))
		return
	}
	var row KeyRecord
	if err := m.app.DB.WithContext(r.Context()).First(&row, uint(id)).Error; err != nil {
		httpx.Error(w, r, errs.NotFound("密钥不存在"))
		return
	}
	res := m.app.DB.WithContext(r.Context()).Delete(&KeyRecord{}, uint(id))
	if res.Error != nil {
		httpx.Error(w, r, res.Error)
		return
	}
	if res.RowsAffected == 0 {
		httpx.Error(w, r, errs.NotFound("密钥不存在"))
		return
	}
	_ = m.app.Settings.Delete(r.Context(), "pgp.private."+row.Name)
	_ = m.app.Settings.Delete(r.Context(), "pgp.passphrase."+row.Name)
	httpx.NoContent(w)
}
