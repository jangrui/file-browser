package dataexchange

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"filebrowser/internal/core/errs"
	"filebrowser/internal/vfs"
)

type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelBody) Close() error { err := b.ReadCloser.Close(); b.cancel(); return err }

func (c *tusClient) do(ctx context.Context, method string, target *url.URL, apiKey string, headers map[string]string, body io.Reader) (*http.Response, error) {
	return c.doWithTimeout(ctx, method, target, apiKey, headers, body, 0)
}

func (c *tusClient) doWithTimeout(ctx context.Context, method string, target *url.URL, apiKey string, headers map[string]string, body io.Reader, requested time.Duration) (*http.Response, error) {
	timeout := requested
	if timeout <= 0 {
		timeout = c.module.app.Settings.Duration("dataexchange.request_timeout", 5*time.Minute)
	}
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	requestCtx, cancel := context.WithTimeout(ctx, timeout)
	req, err := http.NewRequestWithContext(requestCtx, method, target.String(), body)
	if err != nil {
		cancel()
		return nil, errs.Internal(err)
	}
	req.Header.Set("Tus-Resumable", "1.0.0")
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if value := headers["Content-Length"]; value != "" {
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil || n < 0 {
			cancel()
			return nil, errs.BadRequest("传输长度无效")
		}
		req.ContentLength = n
	}
	resp, err := c.module.client.Do(req)
	if err != nil {
		cancel()
		return nil, errs.New(http.StatusBadGateway, "remote_unavailable", "远端请求失败，请检查网络和目标配置")
	}
	resp.Body = &cancelBody{ReadCloser: resp.Body, cancel: cancel}
	if err := checkHTTPError(resp); err != nil {
		return nil, err
	}
	return resp, nil
}

func (c *tusClient) create(ctx context.Context, job *Job, key string, item *Item, length int64, sum [32]byte) (string, error) {
	u, err := targetURL(job.TargetBaseURL, "/api/v1/tus", c.module.allowHTTP())
	if err != nil {
		return "", err
	}
	resp, err := c.do(ctx, http.MethodPost, u, key, map[string]string{
		"Upload-Length":   strconv.FormatInt(length, 10),
		"Upload-Metadata": metadataHeader(itemSourceName(item), item.TargetPath) + ",no_replace " + base64.StdEncoding.EncodeToString([]byte("true")),
		"Upload-Checksum": checksumHeader(sum),
	}, nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.Header.Get("Upload-No-Replace") != "true" {
		return "", errs.NotSupported("目标文件服务未确认无覆盖发布能力")
	}
	location, err := targetURL(job.TargetBaseURL, resp.Header.Get("Location"), c.module.allowHTTP())
	if err != nil || location.RawQuery != "" || !strings.HasPrefix(location.Path, "/api/v1/tus/") {
		return "", errs.New(502, "remote_invalid", "远端上传位置无效")
	}
	id := strings.TrimPrefix(location.Path, "/api/v1/tus/")
	if len(id) < 16 || len(id) > 64 || strings.Trim(id, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-") != "" {
		return "", errs.New(502, "remote_invalid", "远端上传编号无效")
	}
	return id, nil
}

func (c *tusClient) ensureDirectory(ctx context.Context, job *Job, key, directory string) error {
	u, err := targetURL(job.TargetBaseURL, "/api/v1/fs/mkdir", c.module.allowHTTP())
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]string{"path": directory})
	resp, err := c.do(ctx, http.MethodPost, u, key, map[string]string{"Content-Type": "application/json"}, bytes.NewReader(body))
	if resp != nil {
		resp.Body.Close()
	}
	if err == nil {
		return nil
	}
	if !errs.IsCode(err, errs.CodeAlreadyExists) {
		return err
	}
	info, err := c.stat(ctx, job, key, directory)
	if err != nil {
		return err
	}
	if !info.IsDir {
		return errs.Conflict("远端目录位置已被文件占用")
	}
	return nil
}

func (c *tusClient) stat(ctx context.Context, job *Job, key, path string) (vfs.FileInfo, error) {
	var info vfs.FileInfo
	u, err := targetURL(job.TargetBaseURL, "/api/v1/fs/stat?path="+url.QueryEscape(path), c.module.allowHTTP())
	if err != nil {
		return info, err
	}
	resp, err := c.do(ctx, http.MethodGet, u, key, nil, nil)
	if err != nil {
		return info, err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&info); err != nil {
		return info, errs.New(502, "remote_invalid", "远端文件信息无效")
	}
	return info, nil
}

func (c *tusClient) head(ctx context.Context, job *Job, key, id string) (int64, bool, error) {
	u, err := targetURL(job.TargetBaseURL, "/api/v1/tus/"+url.PathEscape(id), c.module.allowHTTP())
	if err != nil {
		return 0, false, err
	}
	resp, err := c.do(ctx, http.MethodHead, u, key, nil, nil)
	if err != nil {
		return 0, false, err
	}
	defer resp.Body.Close()
	offset, err := strconv.ParseInt(resp.Header.Get("Upload-Offset"), 10, 64)
	if err != nil || offset < 0 {
		return 0, false, errs.New(502, "remote_invalid", "远端上传偏移无效")
	}
	return offset, resp.Header.Get("Upload-Complete") == "true", nil
}

func (c *tusClient) fetchStatus(ctx context.Context, job *Job, key string, item *Item) (*uploadState, error) {
	u, err := targetURL(job.TargetBaseURL, "/api/v1/tus/"+url.PathEscape(item.UploadID), c.module.allowHTTP())
	if err != nil {
		return nil, err
	}
	resp, err := c.do(ctx, http.MethodGet, u, key, nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var state uploadState
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&state); err != nil {
		return nil, errs.New(502, "remote_invalid", "远端上传状态无效")
	}
	state.ID = item.UploadID
	return &state, nil
}

func (c *tusClient) ensureUpload(ctx context.Context, job *Job, key string, item *Item, _ vfs.UserFS) (*uploadState, error) {
	if item.UploadID != "" && (item.UploadSize != item.Size || !strings.EqualFold(item.UploadSHA256, item.SHA256)) {
		state, err := c.discardUpload(ctx, job, key, item)
		if err != nil || state != nil {
			return state, err
		}
	}
	if item.UploadID != "" {
		offset, _, err := c.head(ctx, job, key, item.UploadID)
		if err == nil {
			if offset > item.Size {
				return nil, errs.Conflict("远端偏移超过源文件长度")
			}
			item.UploadOffset = offset
			if err := c.module.saveItem(ctx, item); err != nil {
				return nil, err
			}
			if offset == item.Size {
				return c.fetchStatus(ctx, job, key, item)
			}
			return &uploadState{ID: item.UploadID, Offset: offset}, nil
		}
		if !errs.IsCode(err, errs.CodeNotFound) {
			return nil, err
		}
		// 远端 TUS 记录过期后，已发布的版本仍可能存在；直接验证内容。
		sum, verifyErr := c.verifyByDownload(ctx, job, key, item)
		if verifyErr == nil && strings.EqualFold(sum, item.SHA256) {
			return &uploadState{ID: item.UploadID, Offset: item.Size, Published: true, ContentSHA256: sum}, nil
		}
	}
	sum, err := decodeSHA256(item.SHA256)
	if err != nil {
		return nil, err
	}
	id, err := c.create(ctx, job, key, item, item.Size, sum)
	if err != nil {
		return nil, err
	}
	item.UploadID, item.UploadOffset = id, 0
	item.UploadSHA256, item.UploadSize = item.SHA256, item.Size
	if err := c.module.saveItem(ctx, item); err != nil {
		return nil, err
	}
	return &uploadState{ID: id, Offset: 0}, nil
}

func (c *tusClient) discardUpload(ctx context.Context, job *Job, key string, item *Item) (*uploadState, error) {
	u, err := targetURL(job.TargetBaseURL, "/api/v1/tus/"+url.PathEscape(item.UploadID), c.module.allowHTTP())
	if err != nil {
		return nil, err
	}
	resp, err := c.do(ctx, http.MethodDelete, u, key, nil, nil)
	if resp != nil {
		resp.Body.Close()
	}
	if err == nil || errs.IsCode(err, errs.CodeNotFound) {
		item.UploadID, item.UploadOffset = "", 0
		item.UploadSHA256, item.UploadSize = "", 0
		return nil, c.module.saveItem(ctx, item)
	}
	if !errs.IsCode(err, errs.CodeConflict) && !errs.IsCode(err, errs.CodeAlreadyExists) {
		return nil, err
	}
	// 旧上传已经发布时不能覆盖同一版本路径。只有远端现有内容与当前源完全一致才能继续。
	sum, verifyErr := c.verifyByDownload(ctx, job, key, item)
	if verifyErr == nil && strings.EqualFold(sum, item.SHA256) {
		return &uploadState{ID: item.UploadID, Offset: item.Size, Complete: true, Published: true, ContentSHA256: sum}, nil
	}
	return nil, errs.PreconditionFailed("源文件在上传完成后发生变化，请新建执行以生成新版本")
}

func (c *tusClient) uploadRemaining(ctx context.Context, job *Job, key string, item *Item, ufs vfs.UserFS) (*uploadState, error) {
	reader, err := ufs.Open(ctx, item.SourcePath)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	if info := reader.Info(); info.Size != item.Size || !sameModTime(info.ModTime, item.ModTime) {
		return nil, errs.Conflict("源文件在传输前发生变化")
	}
	if item.UploadOffset < 0 || item.UploadOffset > item.Size {
		return nil, errs.Conflict("远端偏移超出源文件范围")
	}
	if _, err := reader.Seek(item.UploadOffset, io.SeekStart); err != nil {
		return nil, err
	}
	limiter := &rateLimiter{limit: job.RateLimit}
	chunk := job.ChunkSize
	if chunk < 64<<10 {
		chunk = 64 << 10
	}
	if chunk > 16<<20 {
		chunk = 16 << 20
	}
	buffer := make([]byte, int(chunk))
	for item.UploadOffset < item.Size {
		if err := c.module.ensureRunActive(ctx, item.RunID); err != nil {
			return nil, err
		}
		size := item.Size - item.UploadOffset
		if size > chunk {
			size = chunk
		}
		block := buffer[:int(size)]
		if _, err := io.ReadFull(reader, block); err != nil {
			return nil, errs.Conflict("源文件长度在传输中发生变化")
		}
		if err := limiter.wait(ctx, len(block)); err != nil {
			return nil, err
		}
		if err := c.uploadChunk(ctx, job, key, item, bytes.NewReader(block), int64(len(block))); err != nil {
			return nil, err
		}
	}
	timeout := c.module.app.Settings.Duration("dataexchange.publication_timeout", 2*time.Hour)
	if timeout <= 0 {
		timeout = 2 * time.Hour
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := c.module.ensureRunActive(ctx, item.RunID); err != nil {
			return nil, err
		}
		state, err := c.fetchStatus(ctx, job, key, item)
		if err != nil {
			return nil, err
		}
		if state.Published {
			return state, nil
		}
		if state.PublicationStatus == "failed" {
			// 远端可能已提交文件但未能提交回执；只接受当前内容完全一致的副本。
			sum, verifyErr := c.verifyByDownload(ctx, job, key, item)
			if verifyErr == nil && strings.EqualFold(sum, item.SHA256) {
				state.Published = true
				state.ContentSHA256 = sum
				return state, nil
			}
			return nil, errs.PreconditionFailed("远端文件发布失败，请检查执行记录后重试")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return nil, errs.New(502, "remote_unavailable", "等待远端文件发布超时，可稍后重试原执行")
}

func (c *tusClient) uploadChunk(ctx context.Context, job *Job, key string, item *Item, content io.Reader, size int64) error {
	if size < 0 || size > 16<<20 {
		return errs.TooLarge("归集分片超过允许大小")
	}
	block, err := io.ReadAll(io.LimitReader(content, size+1))
	if err != nil {
		return err
	}
	if int64(len(block)) != size {
		return errs.Conflict("源分片长度不一致")
	}
	start := item.UploadOffset
	u, err := targetURL(job.TargetBaseURL, "/api/v1/tus/"+url.PathEscape(item.UploadID), c.module.allowHTTP())
	if err != nil {
		return err
	}
	sum := sha256.Sum256(block)
	resp, err := c.do(ctx, http.MethodPatch, u, key, map[string]string{
		"Upload-Offset": strconv.FormatInt(start, 10), "Content-Type": "application/offset+octet-stream",
		"Content-Length": strconv.FormatInt(size, 10), "Upload-Checksum": checksumHeader(sum),
	}, bytes.NewReader(block))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	offset, err := strconv.ParseInt(resp.Header.Get("Upload-Offset"), 10, 64)
	if err != nil || offset != start+size {
		return errs.New(502, "remote_invalid", "远端确认的上传偏移不一致")
	}
	// 只持久化远端确认的偏移；网络失败后的重试先通过 HEAD 重新对齐。
	item.UploadOffset = offset
	return c.module.saveItem(ctx, item)
}

func (c *tusClient) verifyByDownload(ctx context.Context, job *Job, key string, item *Item) (string, error) {
	before, err := c.stat(ctx, job, key, item.TargetPath)
	if err != nil {
		return "", err
	}
	if before.IsDir || before.Size != item.Size {
		return "", errs.PreconditionFailed("远端文件长度不一致")
	}
	u, err := targetURL(job.TargetBaseURL, "/api/v1/fs/download?path="+url.QueryEscape(item.TargetPath), c.module.allowHTTP())
	if err != nil {
		return "", err
	}
	resp, err := c.do(ctx, http.MethodGet, u, key, nil, nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(resp.Body, item.Size+1))
	if err != nil {
		return "", err
	}
	if n != item.Size {
		return "", errs.PreconditionFailed("远端文件长度不一致")
	}
	after, err := c.stat(ctx, job, key, item.TargetPath)
	if err != nil {
		return "", err
	}
	if !sameFileVersion(before, after) {
		return "", errs.Conflict("远端文件在计算 SHA-256 时发生变化")
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (c *tusClient) hashPath(ctx context.Context, job *Job, key, pathValue string) (string, int64, error) {
	u, err := targetURL(job.TargetBaseURL, "/api/v1/fs/hash?path="+url.QueryEscape(pathValue), c.module.allowHTTP())
	if err != nil {
		return "", 0, err
	}
	timeout := c.module.app.Settings.Duration("dataexchange.hash_timeout", 2*time.Hour)
	resp, err := c.doWithTimeout(ctx, http.MethodGet, u, key, map[string]string{"Cache-Control": "no-cache"}, nil, timeout)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	var result struct {
		SHA256 string `json:"sha256"`
		Size   int64  `json:"size"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result); err != nil || result.Size < 0 {
		return "", 0, errs.New(502, "remote_invalid", "远端文件摘要无效")
	}
	if _, err := decodeSHA256(result.SHA256); err != nil {
		return "", 0, errs.New(502, "remote_invalid", "远端文件摘要算法无效")
	}
	return result.SHA256, result.Size, nil
}

func decodeSHA256(value string) ([32]byte, error) {
	var out [32]byte
	raw, err := hex.DecodeString(value)
	if err != nil || len(raw) != len(out) {
		return out, errs.PreconditionFailed("源文件 SHA-256 无效")
	}
	copy(out[:], raw)
	return out, nil
}
