// Package config 定义启动配置：YAML 文件 + FB_ 前缀环境变量覆盖。
//
// 环境变量名由 yaml 标签路径拼接而成，例如 server.http.listen → FB_SERVER_HTTP_LISTEN，
// data_dir → FB_DATA_DIR，db.dsn → FB_DB_DSN。切片类型用逗号分隔。
// Modules 段（各功能模块私有配置）不支持环境变量覆盖，模块应优先使用 SettingsStore。
package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config 启动配置。
type Config struct {
	DataDir  string         `yaml:"data_dir"`
	Server   ServerConfig   `yaml:"server"`
	SFTP     SFTPConfig     `yaml:"sftp"`
	WebDAV   WebDAVConfig   `yaml:"webdav"`
	DB       DBConfig       `yaml:"db"`
	Storage  StorageConfig  `yaml:"storage"`
	Upload   UploadConfig   `yaml:"upload"`
	FS       FSConfig       `yaml:"fs"`
	Auth     AuthConfig     `yaml:"auth"`
	Security SecurityConfig `yaml:"security"`
	Branding BrandingConfig `yaml:"branding"`
	Log      LogConfig      `yaml:"log"`
	// Modules 各功能模块的私有配置，键为模块名；用 (*Config).Module 解码。
	Modules map[string]any `yaml:"modules"`
}

// ServerConfig HTTP 服务配置。
type ServerConfig struct {
	HTTP HTTPConfig `yaml:"http"`
}

// HTTPConfig HTTP 监听配置。
type HTTPConfig struct {
	Listen         string        `yaml:"listen"`          // 如 ":8080"
	BaseURL        string        `yaml:"base_url"`        // 对外访问地址，如 https://files.example.com（用于生成链接、OIDC 回调）
	TLSCert        string        `yaml:"tls_cert"`        // 证书文件，留空则 HTTP
	TLSKey         string        `yaml:"tls_key"`         // 私钥文件
	TrustedProxies []string      `yaml:"trusted_proxies"` // 可信反向代理 CIDR，用于解析 X-Forwarded-For
	CookieSecure   string        `yaml:"cookie_secure"`   // auto|true|false
	ReadTimeout    time.Duration `yaml:"read_timeout"`    // 读取请求头超时
	ShutdownWait   time.Duration `yaml:"shutdown_wait"`   // 优雅退出等待时间
}

// SFTPConfig SFTP 服务配置（sftpd 模块使用）。
type SFTPConfig struct {
	Enabled  bool     `yaml:"enabled"`
	Listen   string   `yaml:"listen"`    // 如 ":2022"
	HostKeys []string `yaml:"host_keys"` // 主机私钥文件；为空则自动生成到 data_dir
}

// WebDAVConfig WebDAV 服务配置（webdav 模块使用）。
type WebDAVConfig struct {
	Enabled bool   `yaml:"enabled"`
	Listen  string `yaml:"listen"` // 独立端口；为空则挂在 HTTP 服务的 Prefix 下
	Prefix  string `yaml:"prefix"` // 默认 /dav
}

// DBConfig 数据库配置。
type DBConfig struct {
	Driver       string `yaml:"driver"` // sqlite|postgres
	DSN          string `yaml:"dsn"`    // sqlite 为文件路径（缺省 data_dir/filebrowser.db），postgres 为连接串
	MaxOpenConns int    `yaml:"max_open_conns"`
	MaxIdleConns int    `yaml:"max_idle_conns"`
	LogSQL       bool   `yaml:"log_sql"`
}

// StorageConfig 首次启动时自动创建的主存储与默认挂载。
type StorageConfig struct {
	Name          string `yaml:"name"`           // 主存储名，默认 primary
	Root          string `yaml:"root"`           // 本地/NFS 根目录，如 /data
	HomeTemplate  string `yaml:"home_template"`  // 默认 home/{username}
	GroupTemplate string `yaml:"group_template"` // 默认 groups/{group}
	PublicPath    string `yaml:"public_path"`    // 默认 public
	DatasetPath   string `yaml:"dataset_path"`   // 默认 datasets
}

// UploadConfig 上传/读取限制。
type UploadConfig struct {
	MaxFileSize  ByteSize `yaml:"max_file_size"`  // 单文件上限，0 不限，默认 20GB
	MaxTextSize  ByteSize `yaml:"max_text_size"`  // /fs/content 文本读写上限，默认 50MB
	ChunkSize    ByteSize `yaml:"chunk_size"`     // TUS 建议分片大小，默认 16MB
	TempDir      string   `yaml:"temp_dir"`       // 共享临时目录（TUS 分片），默认 data_dir/uploads
	MaxZipFiles  int      `yaml:"max_zip_files"`  // 打包下载最多文件数，默认 100000
	MaxTreeItems int      `yaml:"max_tree_items"` // /fs/tree 单层最多返回数，默认 5000
}

// FSConfig 文件系统行为配置。
type FSConfig struct {
	Umask       string `yaml:"umask"`        // 八进制，默认 0027（目录 0750 / 文件 0640）
	Chown       string `yaml:"chown"`        // auto|on|off：auto 表示仅当进程为 root 时 chown
	StrictNames bool   `yaml:"strict_names"` // 新建/重命名时启用严格命名规则（汉字、字母、数字、._-，不以 - . 开头）
	DefaultUID  int    `yaml:"default_uid"`  // 用户未设置 uid 时使用，0 表示不 chown
	DefaultGID  int    `yaml:"default_gid"`
}

// AuthConfig 认证配置。
type AuthConfig struct {
	SessionTTL time.Duration `yaml:"session_ttl"` // 会话有效期，默认 24h
	CookieName string        `yaml:"cookie_name"` // 默认 fb_token
}

// SecurityConfig 安全配置。
type SecurityConfig struct {
	// MasterKey 主密钥（base64 编码 32 字节）用于加密敏感设置；为空则首次启动生成到 data_dir/master.key。
	MasterKey string `yaml:"master_key"`
}

// BrandingConfig 品牌定制默认值（UI 可通过设置覆盖）。
type BrandingConfig struct {
	Name         string `yaml:"name"`
	LogoURL      string `yaml:"logo_url"`
	FaviconURL   string `yaml:"favicon_url"`
	PrimaryColor string `yaml:"primary_color"`
	Footer       string `yaml:"footer"`
	LoginNotice  string `yaml:"login_notice"`
	Subtitle     string `yaml:"subtitle"`
	LoginTitle   string `yaml:"login_title"`
	LoginDesc    string `yaml:"login_description"`
	DefaultTheme string `yaml:"default_theme"` // light|dark，留空跟随系统
}

// LogConfig 日志配置。
type LogConfig struct {
	Level  string `yaml:"level"`  // debug|info|warn|error
	Format string `yaml:"format"` // json|text
}

// Default 返回默认配置。
func Default() *Config {
	return &Config{
		DataDir: "./data",
		Server: ServerConfig{HTTP: HTTPConfig{
			Listen: ":8080", CookieSecure: "auto",
			ReadTimeout: 30 * time.Second, ShutdownWait: 15 * time.Second,
		}},
		SFTP:   SFTPConfig{Listen: ":2022"},
		WebDAV: WebDAVConfig{Prefix: "/dav"},
		DB:     DBConfig{Driver: "sqlite", MaxOpenConns: 20, MaxIdleConns: 5},
		Storage: StorageConfig{
			Name: "primary", Root: "/data",
			HomeTemplate: "home/{username}", GroupTemplate: "groups/{group}",
			PublicPath: "public", DatasetPath: "datasets",
		},
		Upload: UploadConfig{
			MaxFileSize: 20 * GB, MaxTextSize: 50 * MB, ChunkSize: 16 * MB,
			MaxZipFiles: 100000, MaxTreeItems: 5000,
		},
		FS:       FSConfig{Umask: "0027", Chown: "auto", StrictNames: true},
		Auth:     AuthConfig{SessionTTL: 24 * time.Hour, CookieName: "fb_token"},
		Branding: BrandingConfig{Name: "FileBrowser"},
		Log:      LogConfig{Level: "info", Format: "json"},
	}
}

// Load 读取 YAML（path 为空则仅使用默认值），再应用 FB_ 环境变量覆盖，最后补全派生字段并校验。
func Load(path string) (*Config, error) {
	cfg := Default()
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("读取配置文件失败: %w", err)
		}
		decoder := yaml.NewDecoder(strings.NewReader(string(b)))
		decoder.KnownFields(true)
		if err := decoder.Decode(cfg); err != nil {
			return nil, fmt.Errorf("解析配置文件失败: %w", err)
		}
	}
	if err := ApplyEnv(cfg, os.Environ()); err != nil {
		return nil, err
	}
	if err := cfg.Normalize(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Normalize 补全派生字段并校验。
func (c *Config) Normalize() error {
	if c.Upload.MaxFileSize < 0 || c.Upload.MaxTextSize < 0 || c.Upload.ChunkSize < 0 {
		return fmt.Errorf("上传与文本大小限制不能为负数")
	}
	if c.Server.HTTP.TLSCert == "" != (c.Server.HTTP.TLSKey == "") {
		return fmt.Errorf("server.http.tls_cert 与 tls_key 必须同时配置")
	}
	if c.Server.HTTP.BaseURL != "" {
		u, err := url.Parse(c.Server.HTTP.BaseURL)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("server.http.base_url 必须为有效的 HTTP(S) 访问地址")
		}
		c.Server.HTTP.BaseURL = strings.TrimRight(c.Server.HTTP.BaseURL, "/")
	}
	if c.FS.Chown != "" && c.FS.Chown != "auto" && c.FS.Chown != "on" && c.FS.Chown != "off" {
		return fmt.Errorf("fs.chown 必须为 auto、on 或 off")
	}
	if c.DataDir == "" {
		c.DataDir = "./data"
	}
	abs, err := filepath.Abs(c.DataDir)
	if err != nil {
		return err
	}
	c.DataDir = abs
	if c.DB.Driver == "" {
		c.DB.Driver = "sqlite"
	}
	switch c.DB.Driver {
	case "sqlite":
		if c.DB.DSN == "" {
			c.DB.DSN = filepath.Join(c.DataDir, "filebrowser.db")
		}
	case "postgres":
		if c.DB.DSN == "" {
			return fmt.Errorf("db.driver=postgres 时必须配置 db.dsn")
		}
	default:
		return fmt.Errorf("不支持的数据库驱动: %s", c.DB.Driver)
	}
	if c.Upload.TempDir == "" {
		c.Upload.TempDir = filepath.Join(c.DataDir, "uploads")
	}
	if _, err := c.FS.UmaskValue(); err != nil {
		return err
	}
	if c.Auth.SessionTTL <= 0 {
		c.Auth.SessionTTL = 24 * time.Hour
	}
	if c.Auth.CookieName == "" {
		c.Auth.CookieName = "fb_token"
	}
	if c.WebDAV.Prefix == "" {
		c.WebDAV.Prefix = "/dav"
	}
	if c.Storage.Name == "" {
		c.Storage.Name = "primary"
	}
	if c.Server.HTTP.ShutdownWait <= 0 {
		c.Server.HTTP.ShutdownWait = 15 * time.Second
	}
	return nil
}

// UmaskValue 解析 umask。
func (f FSConfig) UmaskValue() (os.FileMode, error) {
	s := f.Umask
	if s == "" {
		s = "0027"
	}
	v, err := strconv.ParseUint(s, 8, 32)
	if err != nil || v > 0o777 {
		return 0, fmt.Errorf("fs.umask 格式错误: %q", f.Umask)
	}
	return os.FileMode(v), nil
}

// Module 把 modules.<name> 段解码到 out（结构体字段使用 yaml 标签）；段不存在时返回 false。
func (c *Config) Module(name string, out any) (bool, error) {
	raw, ok := c.Modules[name]
	if !ok || raw == nil {
		return false, nil
	}
	b, err := yaml.Marshal(raw)
	if err != nil {
		return true, err
	}
	return true, yaml.Unmarshal(b, out)
}

// ByteSize 字节数，YAML/环境变量中可写作 1024、"512KB"、"20GB"、"1.5GiB"。
type ByteSize int64

// 常用单位。
const (
	KB ByteSize = 1 << 10
	MB ByteSize = 1 << 20
	GB ByteSize = 1 << 30
	TB ByteSize = 1 << 40
)

// UnmarshalYAML 支持数字与带单位字符串。
func (b *ByteSize) UnmarshalYAML(n *yaml.Node) error {
	v, err := ParseByteSize(n.Value)
	if err != nil {
		return err
	}
	*b = v
	return nil
}

// ParseByteSize 解析字节大小。
func ParseByteSize(s string) (ByteSize, error) {
	s = strings.TrimSpace(strings.ToUpper(s))
	if s == "" {
		return 0, nil
	}
	mult := ByteSize(1)
	for _, u := range []struct {
		suf string
		m   ByteSize
	}{{"TIB", TB}, {"GIB", GB}, {"MIB", MB}, {"KIB", KB}, {"TB", TB}, {"GB", GB}, {"MB", MB}, {"KB", KB}, {"T", TB}, {"G", GB}, {"M", MB}, {"K", KB}, {"B", 1}} {
		if strings.HasSuffix(s, u.suf) {
			mult = u.m
			s = strings.TrimSpace(strings.TrimSuffix(s, u.suf))
			break
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f < 0 {
		return 0, fmt.Errorf("无效的大小: %q", s)
	}
	return ByteSize(f * float64(mult)), nil
}

// ApplyEnv 应用 FB_ 前缀的环境变量覆盖（environ 形如 os.Environ()）。
func ApplyEnv(cfg *Config, environ []string) error {
	env := map[string]string{}
	for _, kv := range environ {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(k, "FB_") {
			env[k] = v
		}
	}
	if len(env) == 0 {
		return nil
	}
	return applyEnv(reflect.ValueOf(cfg).Elem(), "FB", env)
}

var (
	durationType = reflect.TypeOf(time.Duration(0))
	byteSizeType = reflect.TypeOf(ByteSize(0))
)

func applyEnv(v reflect.Value, prefix string, env map[string]string) error {
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := strings.Split(f.Tag.Get("yaml"), ",")[0]
		if tag == "" || tag == "-" || tag == "modules" {
			continue
		}
		name := prefix + "_" + strings.ToUpper(tag)
		fv := v.Field(i)
		if fv.Kind() == reflect.Struct {
			if err := applyEnv(fv, name, env); err != nil {
				return err
			}
			continue
		}
		raw, ok := env[name]
		if !ok {
			continue
		}
		if err := setValue(fv, raw); err != nil {
			return fmt.Errorf("环境变量 %s 无效: %w", name, err)
		}
	}
	return nil
}

func setValue(fv reflect.Value, raw string) error {
	switch {
	case fv.Type() == durationType:
		d, err := time.ParseDuration(raw)
		if err != nil {
			return err
		}
		fv.SetInt(int64(d))
		return nil
	case fv.Type() == byteSizeType:
		b, err := ParseByteSize(raw)
		if err != nil {
			return err
		}
		fv.SetInt(int64(b))
		return nil
	}
	switch fv.Kind() {
	case reflect.String:
		fv.SetString(raw)
	case reflect.Bool:
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return err
		}
		fv.SetBool(b)
	case reflect.Int, reflect.Int64, reflect.Int32:
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return err
		}
		fv.SetInt(n)
	case reflect.Slice:
		if fv.Type().Elem().Kind() != reflect.String {
			return fmt.Errorf("不支持的切片类型")
		}
		var parts []string
		for _, p := range strings.Split(raw, ",") {
			if p = strings.TrimSpace(p); p != "" {
				parts = append(parts, p)
			}
		}
		fv.Set(reflect.ValueOf(parts))
	default:
		return fmt.Errorf("不支持的字段类型 %s", fv.Kind())
	}
	return nil
}
