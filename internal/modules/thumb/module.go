// Package thumb 提供受支持图片的安全缩略图接口。
package thumb

import (
	"bytes"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"

	"golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	"golang.org/x/image/webp"

	"filebrowser/internal/core"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/core/httpx"
)

// 缩略图输入与输出限制。
const (
	minSize              = 16
	maxSize              = 512
	defaultSize          = 160
	maxFileBytes         = 32 << 20
	maxPixels            = 40 << 20
	maxConcurrentDecodes = 2
)

type config struct {
	MaxFileBytes int64 `yaml:"max_file_bytes"`
	MaxPixels    int64 `yaml:"max_pixels"`
	MaxSize      int   `yaml:"max_size"`
}

var defaultConfig = config{MaxFileBytes: maxFileBytes, MaxPixels: maxPixels, MaxSize: maxSize}

type format struct {
	decode       func(io.Reader) (image.Image, error)
	decodeConfig func(io.Reader) (image.Config, error)
	output       outputFormat
}

// outputFormat 缩略图输出编码。
type outputFormat int

const (
	outputPNG outputFormat = iota
	outputJPEG
)

var formats = map[string]format{
	".png":  {decode: png.Decode, decodeConfig: png.DecodeConfig, output: outputPNG},
	".jpg":  {decode: jpeg.Decode, decodeConfig: jpeg.DecodeConfig, output: outputJPEG},
	".jpeg": {decode: jpeg.Decode, decodeConfig: jpeg.DecodeConfig, output: outputJPEG},
	".gif":  {decode: gif.Decode, decodeConfig: gif.DecodeConfig, output: outputPNG},
	".webp": {decode: webp.Decode, decodeConfig: webp.DecodeConfig, output: outputPNG},
	".bmp":  {decode: bmp.Decode, decodeConfig: bmp.DecodeConfig, output: outputPNG},
}

// Module 是缩略图功能模块。
type Module struct {
	cfg         config
	decodeSlots chan struct{}
}

// New 创建缩略图模块。
func New() core.Module {
	return &Module{cfg: defaultConfig, decodeSlots: make(chan struct{}, maxConcurrentDecodes)}
}

// Name 返回模块名。
func (m *Module) Name() string { return "thumb" }

// Init 注册 GET /thumb?path=&size=。
func (m *Module) Init(app *core.App) error {
	if app == nil || app.API == nil {
		return errs.Internal(nil)
	}
	cfg := m.cfg
	_, err := app.Cfg.Module(m.Name(), &cfg)
	if err != nil {
		return err
	}
	if cfg.MaxFileBytes <= 0 || cfg.MaxFileBytes > maxFileBytes {
		cfg.MaxFileBytes = defaultConfig.MaxFileBytes
	}
	if cfg.MaxPixels <= 0 || cfg.MaxPixels > maxPixels {
		cfg.MaxPixels = defaultConfig.MaxPixels
	}
	if cfg.MaxSize < minSize || cfg.MaxSize > maxSize {
		cfg.MaxSize = defaultConfig.MaxSize
	}
	m.cfg = cfg
	app.API.Get("/thumb", m.serve(app))
	return nil
}

func (m *Module) serve(app *core.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := m.handle(w, r, app); err != nil {
			httpx.Error(w, r, err)
		}
	}
}

func (m *Module) handle(w http.ResponseWriter, r *http.Request, app *core.App) error {
	size, err := parseSize(r.URL.Query().Get("size"), m.cfg.MaxSize)
	if err != nil {
		return err
	}
	p := r.URL.Query().Get("path")
	if p == "" {
		return errs.BadRequest("缺少 path 参数")
	}
	f, ok := formats[strings.ToLower(path.Ext(p))]
	if !ok {
		return errs.BadRequest("仅支持 png、jpeg、jpg、gif、webp、bmp 图片")
	}
	ufs, err := app.UserFS(r)
	if err != nil {
		return err
	}
	info, err := ufs.Stat(r.Context(), p)
	if err != nil {
		return err
	}
	if info.IsDir {
		return errs.BadRequest("不能为目录生成缩略图")
	}
	if info.Size <= 0 || info.Size > m.cfg.MaxFileBytes {
		return errs.New(http.StatusRequestEntityTooLarge, errs.CodeTooLarge, "源图片过大或为空")
	}
	out, err := m.render(f, info.Size, size, func() (io.ReadCloser, error) {
		return ufs.Open(r.Context(), p)
	})
	if err != nil {
		return err
	}

	h := w.Header()
	h.Set("Content-Type", contentType(f.output))
	h.Set("Content-Length", strconv.Itoa(out.Len()))
	h.Set("Cache-Control", "private, max-age=300, must-revalidate, no-store")
	h.Set("Pragma", "no-cache")
	h.Set("Expires", "0")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("Vary", "Cookie, Authorization")
	if _, err := w.Write(out.Bytes()); err != nil {
		return errs.Internal(err)
	}
	return nil
}

// render 限制图片读取、解码和缩放期间的内存占用，饱和时立即拒绝新请求。
func (m *Module) render(f format, sourceSize int64, size int, open func() (io.ReadCloser, error)) (*bytes.Buffer, error) {
	select {
	case m.decodeSlots <- struct{}{}:
		defer func() { <-m.decodeSlots }()
	default:
		return nil, errs.New(http.StatusServiceUnavailable, errs.CodeUnavailable, "缩略图生成繁忙，请稍后重试")
	}

	rc, err := open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()

	source := io.LimitReader(rc, m.cfg.MaxFileBytes+1)
	buf := bytes.NewBuffer(make([]byte, 0, min(sourceSize, 1<<20)))
	if _, err := io.Copy(buf, source); err != nil {
		return nil, err
	}
	if int64(buf.Len()) > m.cfg.MaxFileBytes {
		return nil, errs.New(http.StatusRequestEntityTooLarge, errs.CodeTooLarge, "源图片过大")
	}
	raw := buf.Bytes()
	cfg, err := f.decodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, errs.BadRequest("图片解码失败：%v", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > m.cfg.MaxPixels {
		return nil, errs.New(http.StatusRequestEntityTooLarge, errs.CodeTooLarge, "图片像素数过多")
	}
	img, err := f.decode(bytes.NewReader(raw))
	if err != nil {
		return nil, errs.BadRequest("图片解码失败：%v", err)
	}
	bounds := img.Bounds()
	if bounds.Dx() <= 0 || bounds.Dy() <= 0 || int64(bounds.Dx())*int64(bounds.Dy()) > m.cfg.MaxPixels {
		return nil, errs.New(http.StatusRequestEntityTooLarge, errs.CodeTooLarge, "图片像素数过多")
	}
	thumb := fit(img, size)
	out := bytes.NewBuffer(make([]byte, 0, 32<<10))
	if err := encode(out, thumb, f.output); err != nil {
		return nil, errs.Internal(err)
	}

	return out, nil
}

func parseSize(raw string, limit int) (int, error) {
	if raw == "" {
		return defaultSize, nil
	}
	size, err := strconv.Atoi(raw)
	if err != nil || size < minSize || size > limit {
		return 0, errs.BadRequest("size 必须为 %d 到 %d 之间的整数", minSize, limit)
	}
	return size, nil
}

// fit 按比例缩放到 size×size 以内，不放大小图；使用 Catmull-Rom 插值。
func fit(img image.Image, size int) image.Image {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= size && h <= size {
		return img
	}
	nw, nh := size, size
	if w >= h {
		nh = max(1, int(float64(h)*float64(size)/float64(w)+0.5))
	} else {
		nw = max(1, int(float64(w)*float64(size)/float64(h)+0.5))
	}
	dst := image.NewNRGBA(image.Rect(0, 0, nw, nh))
	draw.CatmullRom.Scale(dst, dst.Bounds(), img, b, draw.Src, nil)
	return dst
}

func encode(w io.Writer, img image.Image, f outputFormat) error {
	if f == outputJPEG {
		return jpeg.Encode(w, img, &jpeg.Options{Quality: 82})
	}
	return png.Encode(w, img)
}

func contentType(f outputFormat) string {
	if f == outputJPEG {
		return "image/jpeg"
	}
	return "image/png"
}
