// Package icap 实现可配置的 ICAP RESPMOD 客户端、事后扫描和候选上传流预发布阻断。
package icap

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"filebrowser/internal/core"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
	"filebrowser/internal/vfs"
)

// ServiceScan 是事件模块和主代理使用的统一扩展键。
const ServiceScan = "icap.scan"

// ScanRecord 是扫描运行记录。
type ScanRecord struct {
	ID          uint      `gorm:"primaryKey" json:"id"`
	UserID      uint      `gorm:"index" json:"user_id"`
	VirtualPath string    `gorm:"type:text" json:"virtual_path"`
	Mode        string    `gorm:"size:16" json:"mode"`
	Result      string    `gorm:"size:16" json:"result"`
	Detail      string    `gorm:"type:text" json:"detail"`
	CreatedAt   time.Time `json:"created_at"`
}

// Result 是 RESPMOD 的判定结果。
type Result struct {
	Clean    bool   `json:"clean"`
	Detail   string `json:"detail"`
	Body     []byte `json:"-"`
	Modified bool   `json:"modified"`
}

type settings struct {
	Enabled        bool   `json:"enabled"`
	URL            string `json:"url"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	MaxBytes       int64  `json:"max_bytes"`
	PreviewBytes   int64  `json:"preview_bytes"`
	BlockOnError   bool   `json:"block_on_error"`
	RequireClean   bool   `json:"require_clean"`
}

// Module 是 ICAP 客户端模块。
type Module struct {
	app  *core.App
	mu   sync.RWMutex
	cfg  settings
	dial func(ctx context.Context, network, address string) (net.Conn, error)
}

// New 返回 ICAP 模块。
func New() core.Module { return &Module{} }

// Name 实现 core.Module。
func (m *Module) Name() string { return "icap" }

// Init 迁移记录、注册设置订阅、事后扫描扩展与可用的候选流预发布校验器。
func (m *Module) Init(app *core.App) error {
	m.app = app
	if err := app.Migrate(&ScanRecord{}); err != nil {
		return err
	}
	if err := m.reload(); err != nil {
		return err
	}
	app.Provide(ServiceScan, m)
	app.Settings.Subscribe("icap.", func(string) { _ = m.reload() })
	app.VFS.AddUploadValidator(m)
	app.Admin.Get("/icap/scans", m.listScans)
	app.Admin.Get("/icap/settings", m.getSettings)
	app.Admin.Put("/icap/settings", m.putSettings)
	return nil
}

// UploadValidationEnabled 允许 VFS 在需要阻断无法预扫描的写入模式时读取动态策略。
func (m *Module) UploadValidationEnabled() bool { return m.config().Enabled }

func (m *Module) ValidateUpload(ctx context.Context, candidate vfs.UploadCandidate) error {
	return m.validateCandidate(ctx, candidate)
}

// Scan 实现事后扫描：读取已发布文件并发送完整内容给 RESPMOD。
func (m *Module) Scan(ctx context.Context, userID uint, virtualPath string) (bool, string, error) {
	cfg := m.config()
	if !cfg.Enabled {
		return false, "ICAP 未启用", errs.New(503, "icap_unavailable", "ICAP 未启用，拒绝执行扫描")
	}
	user, err := m.app.Store.GetUser(ctx, userID)
	if err != nil {
		return false, "无法加载扫描主体", err
	}
	fs, err := m.app.UserFSFor(ctx, user, vfs.ReqMeta{Protocol: vfs.ProtoTask})
	if err != nil {
		return false, "无法获取 UserFS", err
	}
	info, err := fs.Stat(ctx, virtualPath)
	if err != nil {
		return false, "无法读取文件元数据", err
	}
	if info.IsDir {
		return false, "目录不支持 RESPMOD", errs.BadRequest("ICAP 扫描目标不是文件")
	}
	if cfg.MaxBytes > 0 && info.Size > cfg.MaxBytes {
		return false, "文件超过扫描大小上限", errs.TooLarge("文件超过 ICAP 扫描大小上限")
	}
	reader, err := fs.Open(ctx, virtualPath)
	if err != nil {
		return false, "无法读取文件", err
	}
	defer reader.Close()
	limit := m.readLimit(cfg)
	body, err := io.ReadAll(io.LimitReader(reader, limit))
	if err != nil {
		return false, "读取文件失败", err
	}
	if int64(len(body)) >= limit {
		m.record(ctx, userID, virtualPath, "post", "error", "扫描内容超过大小上限")
		return false, "文件超过 ICAP 扫描大小上限", errs.TooLarge("文件超过 ICAP 扫描大小上限")
	}
	result, err := m.scanBody(ctx, cfg, virtualPath, body, nil)
	if err != nil {
		m.record(ctx, userID, virtualPath, "post", "error", err.Error())
		detail := "ICAP 服务不可用：" + err.Error()
		return false, detail, errs.New(503, "icap_unavailable", "ICAP 服务不可用，拒绝判定为安全")
	}
	status := "clean"
	if !result.Clean {
		status = "infected"
	}
	m.record(ctx, userID, virtualPath, "post", status, result.Detail)
	return result.Clean, result.Detail, nil
}

// validateCandidate 是 VFS 候选流扩展可用时的发布前阻断；候选流必须可读且 RESPMOD 判定通过。
func (m *Module) validateCandidate(ctx context.Context, candidate vfs.UploadCandidate) error {
	cfg := m.config()
	if !cfg.Enabled {
		return nil
	}
	if candidate.Principal == nil || candidate.Principal.UserID == 0 || candidate.Open == nil {
		return errs.New(503, "icap_unavailable", "VFS 未提供可读上传候选流，拒绝发布")
	}
	cfgLimit := m.readLimit(cfg)
	if cfg.MaxBytes > 0 && candidate.Size > cfg.MaxBytes {
		return errs.TooLarge("上传候选文件超过 ICAP 扫描大小上限")
	}
	reader, err := candidate.Open(ctx)
	if err != nil {
		return errs.New(503, "icap_unavailable", "无法读取上传候选流，拒绝发布：%v", err)
	}
	defer reader.Close()
	body, err := io.ReadAll(io.LimitReader(reader, cfgLimit))
	if err != nil {
		return errs.New(503, "icap_unavailable", "读取上传候选流失败，拒绝发布：%v", err)
	}
	if int64(len(body)) >= cfgLimit {
		return errs.TooLarge("上传候选流超过 ICAP 扫描大小上限，拒绝发布")
	}
	virtualPath := candidate.VirtualPath
	result, err := m.scanBody(ctx, cfg, virtualPath, body, nil)
	if err != nil {
		m.record(ctx, candidate.Principal.UserID, virtualPath, "pre", "error", err.Error())
		return errs.New(503, "icap_unavailable", "ICAP RESPMOD 未就绪，拒绝发布：%v", err)
	}
	status := "clean"
	if !result.Clean {
		status = "infected"
	}
	m.record(ctx, candidate.Principal.UserID, virtualPath, "pre", status, result.Detail)
	if !result.Clean {
		return errs.Rejected("ICAP 判定上传内容不安全：%s", result.Detail)
	}
	return nil
}

func (m *Module) readLimit(cfg settings) int64 {
	limit := cfg.MaxBytes
	if limit <= 0 {
		limit = 32 << 20
	}
	return limit + 1
}

func (m *Module) scanBody(ctx context.Context, cfg settings, virtualPath string, body []byte, dial func(context.Context, string, string) (net.Conn, error)) (Result, error) {
	if !cfg.Enabled {
		return Result{Clean: true, Detail: "ICAP 未启用"}, nil
	}
	if strings.TrimSpace(cfg.URL) == "" {
		return Result{}, errors.New("icap.url 未配置")
	}
	u, err := url.Parse(cfg.URL)
	if err != nil || (u.Scheme != "icap" && u.Scheme != "icaps") || u.Host == "" {
		return Result{}, errors.New("icap.url 必须为 icap:// 或 icaps:// URL")
	}
	preview := cfg.PreviewBytes
	if preview < 0 {
		preview = 0
	}
	if preview > int64(len(body)) {
		preview = int64(len(body))
	}
	request, err := buildRESPMOD(u, virtualPath, body, preview)
	if err != nil {
		return Result{}, err
	}
	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	scanCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	dialFn := dial
	if dialFn == nil {
		m.mu.RLock()
		dialFn = m.dial
		m.mu.RUnlock()
	}
	if dialFn == nil {
		dialer := &net.Dialer{Timeout: timeout}
		dialFn = dialer.DialContext
	}
	port := u.Port()
	if port == "" {
		if u.Scheme == "icaps" {
			port = "11344"
		} else {
			port = "1344"
		}
	}
	conn, err := dialFn(scanCtx, "tcp", net.JoinHostPort(u.Hostname(), port))
	if err != nil {
		return Result{}, err
	}
	if u.Scheme == "icaps" {
		tlsConn := tls.Client(conn, &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12})
		if err := tlsConn.HandshakeContext(scanCtx); err != nil {
			_ = conn.Close()
			return Result{}, err
		}
		conn = tlsConn
	}
	defer conn.Close()
	if deadline, ok := scanCtx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if _, err := conn.Write(request); err != nil {
		return Result{}, err
	}
	return readICAPResponse(bufio.NewReader(conn), body, cfg.RequireClean)
}

// buildRESPMOD 生成带 encapsulated 分块头的 ICAP 1.0 RESPMOD 请求。
func buildRESPMOD(u *url.URL, virtualPath string, body []byte, preview int64) ([]byte, error) {
	service := u.EscapedPath()
	if service == "" {
		service = "/"
	}
	requestHeader := []byte("GET / HTTP/1.1\r\nHost: filebrowser\r\n\r\n")
	responseHeader := []byte("HTTP/1.1 200 OK\r\nContent-Type: application/octet-stream\r\n" +
		"Content-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n")
	header := &bytes.Buffer{}
	header.WriteString("RESPMOD " + service + " ICAP/1.0\r\n")
	header.WriteString("Host: " + u.Host + "\r\n")
	header.WriteString("Allow: 204\r\n")
	header.WriteString("Preview: " + strconv.FormatInt(preview, 10) + "\r\n")
	resHeaderOffset := len(requestHeader)
	resBodyOffset := resHeaderOffset + len(responseHeader)
	header.WriteString("Encapsulated: req-hdr=0, res-hdr=" + strconv.Itoa(resHeaderOffset) + ", res-body=" + strconv.Itoa(resBodyOffset) + "\r\n\r\n")
	header.Write(requestHeader)
	header.Write(responseHeader)
	header.WriteString(strconv.FormatInt(int64(len(body)), 16) + "\r\n")
	header.Write(body)
	header.WriteString("\r\n0\r\n\r\n")
	return header.Bytes(), nil
}

func readICAPResponse(rd *bufio.Reader, body []byte, requireClean bool) (Result, error) {
	tp := textproto.NewReader(rd)
	line, err := tp.ReadLine()
	if err != nil {
		return Result{}, err
	}
	fields := strings.Fields(line)
	if len(fields) < 2 || !strings.EqualFold(fields[0], "ICAP/1.0") {
		return Result{}, errors.New("ICAP 响应状态行无效")
	}
	status, err := strconv.Atoi(fields[1])
	if err != nil {
		return Result{}, errors.New("ICAP 响应状态码无效")
	}
	if status == 204 {
		return Result{Clean: true, Detail: "ICAP 204 未修改"}, nil
	}
	if status < 200 || status > 299 {
		return Result{}, fmt.Errorf("ICAP 返回 %d", status)
	}
	mime, err := tp.ReadMIMEHeader()
	if err != nil {
		return Result{}, err
	}
	headers := map[string]string{}
	for key, values := range mime {
		if len(values) > 0 {
			headers[strings.ToLower(key)] = strings.Join(values, ",")
		}
	}
	for _, key := range []string{"x-infection-found", "x-virus-id", "x-blocked-reason"} {
		if value := headers[key]; value != "" && !strings.Contains(strings.ToLower(value), "clean") {
			return Result{Clean: false, Detail: "ICAP 标记：" + key + "=" + value}, nil
		}
	}
	if value := headers["x-icap-result"]; value != "" {
		lower := strings.ToLower(value)
		if !strings.Contains(lower, "clean") && !strings.Contains(lower, "allow") && !strings.Contains(lower, "ok") {
			return Result{Clean: false, Detail: "ICAP 结果：" + value}, nil
		}
	}
	encapsulated := headers["encapsulated"]
	if encapsulated == "" || !strings.Contains(encapsulated, "res-body=") {
		if requireClean {
			return Result{}, errors.New("ICAP 响应缺少 res-body，无法确认扫描结果")
		}
		return Result{Clean: true, Detail: "ICAP 未返回可判定响应体"}, nil
	}
	content, err := readChunked(rd, int64(len(body))+4096)
	if err != nil {
		return Result{}, err
	}
	modified := !bytes.Equal(content, body)
	if modified || bytes.Contains(bytes.ToLower(content), []byte("virus")) || bytes.Contains(bytes.ToLower(content), []byte("infected")) {
		return Result{Clean: false, Detail: "RESPMOD 返回处置内容或威胁标记", Body: content, Modified: modified}, nil
	}
	return Result{Clean: true, Detail: "RESPMOD 判定通过", Body: content, Modified: modified}, nil
}

func readChunked(rd *bufio.Reader, limit int64) ([]byte, error) {
	var out bytes.Buffer
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if idx := strings.IndexByte(line, ';'); idx >= 0 {
			line = line[:idx]
		}
		size, err := strconv.ParseInt(strings.TrimSpace(line), 16, 64)
		if err != nil || size < 0 {
			return nil, errors.New("ICAP chunk 大小无效")
		}
		if size == 0 {
			_, _ = rd.ReadString('\n')
			return out.Bytes(), nil
		}
		if int64(out.Len())+size > limit {
			return nil, errors.New("ICAP 响应超过限制")
		}
		chunk := make([]byte, size)
		if _, err := io.ReadFull(rd, chunk); err != nil {
			return nil, err
		}
		out.Write(chunk)
		crlf, err := rd.ReadString('\n')
		if err != nil || strings.TrimSpace(crlf) != "" {
			return nil, errors.New("ICAP chunk 结尾无效")
		}
	}
}

func (m *Module) config() settings {
	m.mu.RLock()
	cfg := m.cfg
	m.mu.RUnlock()
	return cfg
}

func (m *Module) reload() error {
	cfg := settings{TimeoutSeconds: 15, MaxBytes: 32 << 20, PreviewBytes: 0, BlockOnError: true, RequireClean: true}
	_, err := m.app.Settings.JSON("icap.settings", &cfg)
	if err != nil {
		return err
	}
	if cfg.Enabled && strings.TrimSpace(cfg.URL) == "" {
		return errors.New("icap.settings.enabled=true 时必须配置 icap.settings.url")
	}
	if cfg.BlockOnError || cfg.RequireClean {
		// 配置缺省 JSON 不含字段时无法区分 false 与未设置，启用时强制安全默认值。
		cfg.BlockOnError = true
		cfg.RequireClean = true
	}
	m.mu.Lock()
	m.cfg = cfg
	m.mu.Unlock()
	return nil
}

func (m *Module) record(ctx context.Context, userID uint, virtualPath, mode, result, detail string) {
	row := ScanRecord{UserID: userID, VirtualPath: virtualPath, Mode: mode, Result: result, Detail: detail, CreatedAt: time.Now().UTC()}
	_ = m.app.DB.WithContext(ctx).Create(&row).Error
}

func (m *Module) listScans(w http.ResponseWriter, r *http.Request) {
	page := httpx.ParsePage(r)
	tx := m.app.DB.WithContext(r.Context()).Model(&ScanRecord{}).Order("id desc")
	var total int64
	if err := tx.Count(&total).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	var rows []ScanRecord
	if err := tx.Limit(page.Limit()).Offset(page.Offset()).Find(&rows).Error; err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.OK(w, httpx.NewList(rows, total))
}

func (m *Module) getSettings(w http.ResponseWriter, r *http.Request) {
	httpx.OK(w, m.config())
}

func (m *Module) putSettings(w http.ResponseWriter, r *http.Request) {
	var next settings
	if err := httpx.DecodeJSON(r, &next); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if next.Enabled {
		u, err := url.Parse(next.URL)
		if err != nil || (u.Scheme != "icap" && u.Scheme != "icaps") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			httpx.Error(w, r, errs.BadRequest("启用 ICAP 时必须配置 icap:// 或 icaps://host[:port]/service"))
			return
		}
	}
	if next.TimeoutSeconds == 0 {
		next.TimeoutSeconds = 15
	}
	if next.TimeoutSeconds < 1 || next.TimeoutSeconds > 300 {
		httpx.Error(w, r, errs.BadRequest("ICAP 超时必须在 1 到 300 秒之间"))
		return
	}
	if next.MaxBytes == 0 {
		next.MaxBytes = 32 << 20
	}
	if next.MaxBytes < 1 || next.MaxBytes > 1<<30 {
		httpx.Error(w, r, errs.BadRequest("ICAP 扫描上限必须在 1 字节到 1 GiB 之间"))
		return
	}
	if next.PreviewBytes < 0 || next.PreviewBytes > next.MaxBytes {
		httpx.Error(w, r, errs.BadRequest("ICAP Preview 必须在 0 字节到扫描上限之间"))
		return
	}
	next.BlockOnError = true
	next.RequireClean = true
	if err := m.app.Settings.Set(r.Context(), "icap.settings", next); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := m.reload(); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.OK(w, m.config())
}

func (m *Module) setConfigForTest(cfg settings, dial func(context.Context, string, string) (net.Conn, error)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cfg.MaxBytes == 0 {
		cfg.MaxBytes = 32 << 20
	}
	if cfg.TimeoutSeconds == 0 {
		cfg.TimeoutSeconds = 15
	}
	m.cfg, m.dial = cfg, dial
}

func (m *Module) cleanup(ctx context.Context) (int64, error) {
	res := m.app.DB.WithContext(ctx).Where("created_at < ?", time.Now().UTC().AddDate(0, 0, -30)).Delete(&ScanRecord{})
	if errors.Is(res.Error, gorm.ErrRecordNotFound) {
		return 0, nil
	}
	return res.RowsAffected, res.Error
}
