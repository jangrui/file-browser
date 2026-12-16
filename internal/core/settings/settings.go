// Package settings 实现 SettingsStore：数据库 KV 配置（管理端 UI 可改），带类型化读写、
// 变更订阅与敏感值 AES-GCM 加密。core.SettingsStore 是 *settings.Store 的别名。
//
// 键命名约定：<模块名>.<配置项>，如 "security.max_login_failures"、"smtp.password"。
// 普通值以 JSON 编码存储；敏感值（SetSecret）以主密钥 AES-GCM 加密后存储，读取用 Secret。
package settings

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"filebrowser/internal/store"
)

const encPrefix = "enc:v1:"

// Entry 设置项（对外展示时敏感值被掩码）。
type Entry struct {
	Key       string          `json:"key"`
	Value     json.RawMessage `json:"value"`
	Secret    bool            `json:"secret"`
	UpdatedAt time.Time       `json:"updated_at"`
}

// Store 设置存储。读操作走内存缓存，写操作直写数据库并通知订阅者。
type Store struct {
	db   *gorm.DB
	aead cipher.AEAD

	mu    sync.RWMutex
	cache map[string]store.Setting

	subMu  sync.RWMutex
	subs   map[int]sub
	nextID int
}

type sub struct {
	prefix string
	fn     func(key string)
}

// New 创建设置存储并加载缓存；masterKey 必须为 32 字节。
func New(ctx context.Context, db *gorm.DB, masterKey []byte) (*Store, error) {
	if len(masterKey) != 32 {
		return nil, errors.New("主密钥长度必须为 32 字节")
	}
	blk, err := aes.NewCipher(masterKey)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	s := &Store{db: db, aead: aead, cache: map[string]store.Setting{}, subs: map[int]sub{}}
	if _, err := s.load(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// LoadMasterKey 读取主密钥：configured（base64）非空时使用之；否则读取 dataDir/master.key，不存在则生成（0600）。
func LoadMasterKey(configured, dataDir string) ([]byte, error) {
	if configured != "" {
		k, err := base64.StdEncoding.DecodeString(strings.TrimSpace(configured))
		if err != nil || len(k) != 32 {
			return nil, errors.New("security.master_key 必须是 base64 编码的 32 字节")
		}
		return k, nil
	}
	p := filepath.Join(dataDir, "master.key")
	if b, err := os.ReadFile(p); err == nil {
		k, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
		if err != nil || len(k) != 32 {
			return nil, fmt.Errorf("主密钥文件 %s 格式错误", p)
		}
		return k, nil
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return nil, err
	}
	// 先完整写入临时文件，再用不覆盖目标的硬链接发布，避免多实例覆盖密钥或读到半写文件。
	f, err := os.CreateTemp(dataDir, ".master-key-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString(base64.StdEncoding.EncodeToString(k) + "\n"); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	if err := os.Link(f.Name(), p); err != nil {
		if os.IsExist(err) {
			return LoadMasterKey("", dataDir)
		}
		return nil, fmt.Errorf("原子保存主密钥失败（也可配置 security.master_key）: %w", err)
	}
	return k, nil
}

func (s *Store) load(ctx context.Context) (map[string]store.Setting, error) {
	var rows []store.Setting
	if err := s.db.WithContext(ctx).Find(&rows).Error; err != nil {
		return nil, err
	}
	m := make(map[string]store.Setting, len(rows))
	for _, r := range rows {
		m[r.Key] = r
	}
	s.mu.Lock()
	old := s.cache
	s.cache = m
	s.mu.Unlock()
	return old, nil
}

// Reload 从数据库重新加载并对发生变化的键触发通知（多副本近实时同步，由 cluster 模块定期调用）。
func (s *Store) Reload(ctx context.Context) error {
	old, err := s.load(ctx)
	if err != nil {
		return err
	}
	s.mu.RLock()
	cur := s.cache
	var changed []string
	for k, v := range cur {
		if o, ok := old[k]; !ok || o.Value != v.Value {
			changed = append(changed, k)
		}
	}
	for k := range old {
		if _, ok := cur[k]; !ok {
			changed = append(changed, k)
		}
	}
	s.mu.RUnlock()
	for _, k := range changed {
		s.notify(k)
	}
	return nil
}

// Raw 返回原始 JSON 值（敏感值返回 ok=false，请用 Secret）。
func (s *Store) Raw(key string) (json.RawMessage, bool) {
	s.mu.RLock()
	r, ok := s.cache[key]
	s.mu.RUnlock()
	if !ok || r.Secret {
		return nil, false
	}
	return json.RawMessage(r.Value), true
}

// Has 是否存在该键。
func (s *Store) Has(key string) bool {
	s.mu.RLock()
	_, ok := s.cache[key]
	s.mu.RUnlock()
	return ok
}

// JSON 把值解码到 out；不存在时返回 (false, nil)。
func (s *Store) JSON(key string, out any) (bool, error) {
	raw, ok := s.Raw(key)
	if !ok {
		return false, nil
	}
	return true, json.Unmarshal(raw, out)
}

// String 读取字符串，不存在返回 def。
func (s *Store) String(key, def string) string {
	var v string
	if ok, err := s.JSON(key, &v); !ok || err != nil {
		return def
	}
	return v
}

// Int 读取整数。
func (s *Store) Int(key string, def int) int {
	return int(s.Int64(key, int64(def)))
}

// Int64 读取 int64（兼容字符串形式的数字）。
func (s *Store) Int64(key string, def int64) int64 {
	raw, ok := s.Raw(key)
	if !ok {
		return def
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil {
		return n
	}
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		if n, err := strconv.ParseInt(str, 10, 64); err == nil {
			return n
		}
	}
	return def
}

// Bool 读取布尔值。
func (s *Store) Bool(key string, def bool) bool {
	var v bool
	if ok, err := s.JSON(key, &v); !ok || err != nil {
		return def
	}
	return v
}

// Duration 读取时长（JSON 字符串 "1h30m" 或整数秒）。
func (s *Store) Duration(key string, def time.Duration) time.Duration {
	raw, ok := s.Raw(key)
	if !ok {
		return def
	}
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		if d, err := time.ParseDuration(str); err == nil {
			return d
		}
		return def
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil {
		return time.Duration(n) * time.Second
	}
	return def
}

// Set 以 JSON 编码保存值并通知订阅者。
func (s *Store) Set(ctx context.Context, key string, value any) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return s.put(ctx, store.Setting{Key: key, Value: string(b)})
}

// SetRaw 保存原始 JSON。
func (s *Store) SetRaw(ctx context.Context, key string, raw json.RawMessage) error {
	if !json.Valid(raw) {
		return errors.New("无效的 JSON 值")
	}
	return s.put(ctx, store.Setting{Key: key, Value: string(raw)})
}

// SetSecret 加密保存敏感值（如 S3 SK、OIDC secret、SMTP 密码）。
func (s *Store) SetSecret(ctx context.Context, key, plain string) error {
	enc, err := s.Encrypt([]byte(plain))
	if err != nil {
		return err
	}
	return s.put(ctx, store.Setting{Key: key, Value: enc, Secret: true})
}

// Secret 读取并解密敏感值；不存在返回 ok=false。
func (s *Store) Secret(key string) (string, bool, error) {
	s.mu.RLock()
	r, ok := s.cache[key]
	s.mu.RUnlock()
	if !ok {
		return "", false, nil
	}
	if !r.Secret {
		var v string
		err := json.Unmarshal([]byte(r.Value), &v)
		return v, true, err
	}
	b, err := s.Decrypt(r.Value)
	if err != nil {
		return "", true, err
	}
	return string(b), true, nil
}

// IsSecret 判断键是否为敏感值。
func (s *Store) IsSecret(key string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cache[key].Secret
}

// Delete 删除设置项。
func (s *Store) Delete(ctx context.Context, key string) error {
	if err := s.db.WithContext(ctx).Delete(&store.Setting{}, "key = ?", key).Error; err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.cache, key)
	s.mu.Unlock()
	s.notify(key)
	return nil
}

// List 列出给定前缀的设置（敏感值以 "******" 掩码）。
func (s *Store) List(prefix string) []Entry {
	s.mu.RLock()
	out := make([]Entry, 0, len(s.cache))
	for k, r := range s.cache {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		e := Entry{Key: k, Secret: r.Secret, UpdatedAt: r.UpdatedAt}
		if r.Secret {
			e.Value = json.RawMessage(`"******"`)
		} else {
			e.Value = json.RawMessage(r.Value)
		}
		out = append(out, e)
	}
	s.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// Subscribe 订阅以 prefix 开头的键的变更（同步回调，请勿阻塞）；返回取消函数。
func (s *Store) Subscribe(prefix string, fn func(key string)) (cancel func()) {
	s.subMu.Lock()
	s.nextID++
	id := s.nextID
	s.subs[id] = sub{prefix: prefix, fn: fn}
	s.subMu.Unlock()
	return func() {
		s.subMu.Lock()
		delete(s.subs, id)
		s.subMu.Unlock()
	}
}

func (s *Store) put(ctx context.Context, row store.Setting) error {
	row.UpdatedAt = time.Now().UTC()
	err := s.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "key"}},
		DoUpdates: clause.AssignmentColumns([]string{"value", "secret", "updated_at"}),
	}).Create(&row).Error
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.cache[row.Key] = row
	s.mu.Unlock()
	s.notify(row.Key)
	return nil
}

func (s *Store) notify(key string) {
	s.subMu.RLock()
	var fns []func(string)
	for _, sb := range s.subs {
		if strings.HasPrefix(key, sb.prefix) {
			fns = append(fns, sb.fn)
		}
	}
	s.subMu.RUnlock()
	for _, fn := range fns {
		func() {
			defer func() { _ = recover() }()
			fn(key)
		}()
	}
}

// Encrypt 使用主密钥 AES-GCM 加密，返回带版本前缀的 base64 文本。供存储配置等其他敏感字段复用。
func (s *Store) Encrypt(plain []byte) (string, error) {
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	ct := s.aead.Seal(nonce, nonce, plain, nil)
	return encPrefix + base64.StdEncoding.EncodeToString(ct), nil
}

// Decrypt 解密 Encrypt 的输出。
func (s *Store) Decrypt(enc string) ([]byte, error) {
	if !strings.HasPrefix(enc, encPrefix) {
		return nil, errors.New("密文格式不正确")
	}
	b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(enc, encPrefix))
	if err != nil {
		return nil, err
	}
	ns := s.aead.NonceSize()
	if len(b) < ns {
		return nil, errors.New("密文过短")
	}
	return s.aead.Open(nil, b[:ns], b[ns:], nil)
}

// IsEncrypted 判断字符串是否为 Encrypt 的输出。
func IsEncrypted(v string) bool { return strings.HasPrefix(v, encPrefix) }
