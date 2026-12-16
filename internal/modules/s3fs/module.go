// Package s3fs 实现基于 minio-go 的 S3 兼容存储后端。
package s3fs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/s3utils"

	"filebrowser/internal/core"
	"filebrowser/internal/core/settings"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

// Module 注册 S3 存储后端工厂。
type Module struct{}

// New 创建 S3 模块。
func New() core.Module { return &Module{} }

// Name 返回模块名。
func (*Module) Name() string { return "s3fs" }

// Init 注册 s3 后端工厂。
func (m *Module) Init(app *core.App) error {
	if app == nil || app.VFS == nil || app.Settings == nil {
		return errors.New("S3 模块依赖未初始化")
	}
	app.VFS.RegisterBackendFactory(store.StorageS3, factory(app.Settings, nil))
	app.SetFeature("s3fs", true)
	return nil
}

type storageConfig struct {
	Endpoint        string `json:"endpoint"`
	Bucket          string `json:"bucket"`
	Region          string `json:"region,omitempty"`
	Prefix          string `json:"prefix,omitempty"`
	UseSSL          bool   `json:"use_ssl,omitempty"`
	AccessKeyRef    string `json:"access_key_ref"`
	SecretKeyRef    string `json:"secret_key_ref"`
	SessionTokenRef string `json:"session_token_ref,omitempty"`
}

type resolvedConfig struct {
	endpoint     string
	bucket       string
	region       string
	prefix       string
	useSSL       bool
	accessKey    string
	secretKey    string
	sessionToken string
}

// EndpointConfig 是真实端点测试使用的连接参数。凭据由调用方通过环境变量提供，
// 不写入 Storage 配置；常规路径仍只从 Settings AES-GCM 密文引用读取凭据。
type EndpointConfig struct {
	Endpoint     string
	Bucket       string
	Region       string
	Prefix       string
	UseSSL       bool
	AccessKey    string
	SecretKey    string
	SessionToken string
	Transport    http.RoundTripper
}

// OpenEndpoint 根据显式传入的端点配置创建后端，供可选真实服务集成测试使用。
// 该入口不读取设置库，也不能替代正式部署的密文引用校验。
func OpenEndpoint(cfg EndpointConfig, opts vfs.BackendOptions) (vfs.Backend, error) {
	cfg.Endpoint = strings.TrimSpace(cfg.Endpoint)
	cfg.Bucket = strings.TrimSpace(cfg.Bucket)
	cfg.Region = strings.TrimSpace(cfg.Region)
	if cfg.Endpoint == "" || cfg.Bucket == "" {
		return nil, errors.New("S3 endpoint 和 bucket 不能为空")
	}
	if strings.Contains(cfg.Endpoint, "://") || strings.ContainsAny(cfg.Endpoint, "/?#\\") {
		return nil, errors.New("S3 endpoint 必须是不含协议、路径和查询参数的主机名")
	}
	u, err := url.Parse("//" + cfg.Endpoint)
	if err != nil || u.Host == "" || u.Host != cfg.Endpoint || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("S3 endpoint 格式无效")
	}
	if err := s3utils.CheckValidBucketName(cfg.Bucket); err != nil {
		return nil, fmt.Errorf("S3 bucket 无效: %w", err)
	}
	if cfg.AccessKey == "" || cfg.SecretKey == "" {
		return nil, errors.New("S3 access key 和 secret key 不能为空")
	}
	prefix, err := normalizePrefix(cfg.Prefix)
	if err != nil {
		return nil, err
	}
	client, err := minio.New(cfg.Endpoint, &minio.Options{
		Creds:     credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, cfg.SessionToken),
		Secure:    cfg.UseSSL,
		Region:    cfg.Region,
		Transport: cfg.Transport,
	})
	if err != nil {
		return nil, fmt.Errorf("初始化 S3 客户端失败: %w", err)
	}
	client.SetAppInfo("filebrowser", core.Version)
	return newBackend(&minioAPI{client: client}, cfg.Bucket, prefix, opts), nil
}

func factory(ss *settings.Store, transportOverride http.RoundTripper) vfs.BackendFactory {
	return func(ctx context.Context, st store.Storage, opts vfs.BackendOptions) (vfs.Backend, error) {
		cfg, err := decodeConfig(st.Config, ss, st.ID)
		if err != nil {
			return nil, err
		}
		return OpenEndpoint(EndpointConfig{
			Endpoint: cfg.endpoint, Bucket: cfg.bucket, Region: cfg.region, Prefix: cfg.prefix,
			UseSSL: cfg.useSSL, AccessKey: cfg.accessKey, SecretKey: cfg.secretKey,
			SessionToken: cfg.sessionToken, Transport: transportOverride,
		}, opts)
	}
}

func decodeConfig(raw store.JSON, ss *settings.Store, storageID uint) (resolvedConfig, error) {
	var cfg storageConfig
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return resolvedConfig{}, fmt.Errorf("S3 config 无效: %w", err)
	}
	if err := ensureJSONEOF(dec); err != nil {
		return resolvedConfig{}, err
	}
	cfg.Endpoint = strings.TrimSpace(cfg.Endpoint)
	cfg.Bucket = strings.TrimSpace(cfg.Bucket)
	cfg.Region = strings.TrimSpace(cfg.Region)
	if cfg.Endpoint == "" || cfg.Bucket == "" {
		return resolvedConfig{}, errors.New("S3 endpoint 和 bucket 不能为空")
	}
	if strings.Contains(cfg.Endpoint, "://") || strings.ContainsAny(cfg.Endpoint, "/?#\\") {
		return resolvedConfig{}, errors.New("S3 endpoint 必须是不含协议、路径和查询参数的主机名")
	}
	u, err := url.Parse("//" + cfg.Endpoint)
	if err != nil || u.Host == "" || u.Host != cfg.Endpoint || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return resolvedConfig{}, errors.New("S3 endpoint 格式无效")
	}
	if err := s3utils.CheckValidBucketName(cfg.Bucket); err != nil {
		return resolvedConfig{}, fmt.Errorf("S3 bucket 无效: %w", err)
	}
	prefix, err := normalizePrefix(cfg.Prefix)
	if err != nil {
		return resolvedConfig{}, err
	}
	if cfg.AccessKeyRef == "" || cfg.SecretKeyRef == "" {
		return resolvedConfig{}, errors.New("S3 access_key_ref 和 secret_key_ref 不能为空")
	}
	access, err := readSecretRef(ss, storageID, "access_key", cfg.AccessKeyRef)
	if err != nil {
		return resolvedConfig{}, err
	}
	secret, err := readSecretRef(ss, storageID, "secret_key", cfg.SecretKeyRef)
	if err != nil {
		return resolvedConfig{}, err
	}
	token := ""
	if cfg.SessionTokenRef != "" {
		token, err = readSecretRef(ss, storageID, "session_token", cfg.SessionTokenRef)
		if err != nil {
			return resolvedConfig{}, err
		}
	}
	return resolvedConfig{
		endpoint: cfg.Endpoint, bucket: cfg.Bucket, region: cfg.Region, prefix: prefix,
		useSSL: cfg.UseSSL, accessKey: access, secretKey: secret, sessionToken: token,
	}, nil
}

func ensureJSONEOF(dec *json.Decoder) error {
	var extra any
	err := dec.Decode(&extra)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err == nil {
		return errors.New("S3 config 只能包含一个 JSON 对象")
	}
	return fmt.Errorf("S3 config 尾部内容无效: %w", err)
}

func readSecretRef(ss *settings.Store, storageID uint, field, ref string) (string, error) {
	if ss == nil {
		return "", errors.New("设置存储不可用")
	}
	expected := "storage." + strconv.FormatUint(uint64(storageID), 10) + "." + field
	if ref != expected {
		return "", fmt.Errorf("%s_ref 必须为 %s", field, expected)
	}
	if !ss.IsSecret(ref) {
		return "", fmt.Errorf("%s_ref 未引用 AES-GCM 密文设置", field)
	}
	value, ok, err := ss.Secret(ref)
	if err != nil {
		return "", fmt.Errorf("读取 %s 密文失败: %w", field, err)
	}
	if !ok || value == "" {
		return "", fmt.Errorf("%s_ref 引用的密文不存在", field)
	}
	return value, nil
}

func normalizePrefix(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if !utf8.ValidString(raw) || len(raw) > vfs.MaxPathLen {
		return "", errors.New("S3 prefix 无效或过长")
	}
	if strings.HasPrefix(raw, "/") || strings.ContainsAny(raw, "\\\x00") {
		return "", errors.New("S3 prefix 必须是安全的桶内相对路径")
	}
	parts := strings.Split(strings.TrimSuffix(raw, "/"), "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", errors.New("S3 prefix 不能包含空段、. 或 ..")
		}
		if err := vfs.ValidateName(part); err != nil {
			return "", fmt.Errorf("S3 prefix 无效: %w", err)
		}
	}
	return strings.Join(parts, "/") + "/", nil
}
