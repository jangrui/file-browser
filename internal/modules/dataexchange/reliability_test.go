package dataexchange

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"filebrowser/internal/core/errs"
	"filebrowser/internal/httpapi"
	"filebrowser/internal/modules/apikey"
	"filebrowser/internal/modules/trash"
	"filebrowser/internal/modules/tus"
	"filebrowser/internal/vfs"
)

type exchangePair struct {
	source *fixture
	target *fixture
	job    Job
	posts  *atomic.Int32
	key    string
	clock  *atomic.Int64
}

func preparePair(t *testing.T, content string, transform func(http.Handler) http.Handler) *exchangePair {
	t.Helper()
	source, target := newFixture(t), newFixture(t)
	clock := &atomic.Int64{}
	clock.Store(time.Now().UTC().UnixNano())
	source.module.now = func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	source.app.Register(apikey.New())
	source.app.Register(trash.New())
	source.app.Register(httpapi.New())
	target.app.Register(apikey.New())
	target.app.Register(tus.New())
	target.app.Register(httpapi.New())
	if err := source.app.Init(); err != nil {
		t.Fatal(err)
	}
	if err := target.app.Init(); err != nil {
		t.Fatal(err)
	}
	if err := source.app.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := target.app.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	root := createSource(t, source, "dataset.bin", content)
	key := createTargetAPIKey(t, target, target.app, target.user)
	counter := &atomic.Int32{}
	var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/tus" {
			counter.Add(1)
		}
		target.router.ServeHTTP(w, r)
	})
	if transform != nil {
		handler = transform(handler)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(func() {
		_ = source.app.Stop(context.Background())
		_ = target.app.Stop(context.Background())
		server.Close()
	})
	for _, setting := range []struct {
		key   string
		value any
	}{
		{"dataexchange.allow_http", true},
		{"dataexchange.allowed_cidrs", []string{"127.0.0.1/32"}},
		{"dataexchange.allowed_hosts", []string{"127.0.0.1"}},
	} {
		if err := source.app.Settings.Set(context.Background(), setting.key, setting.value); err != nil {
			t.Fatal(err)
		}
	}
	chunk := int64(64 << 10)
	payload, _ := json.Marshal(jobRequest{Name: "reliable", Enabled: boolPtr(true), SourceUserID: source.user.ID, SourceRoot: root,
		TargetBaseURL: server.URL, TargetRoot: "/home/" + target.user.Username + "/archive", APIKey: &key, ChunkSize: &chunk})
	response := source.request(t, http.MethodPost, "/api/v1/admin/data-exchange/jobs", source.token(t, source.admin), string(payload), nil)
	if response.Code != http.StatusCreated {
		t.Fatalf("创建任务 %d %s", response.Code, response.Body.String())
	}
	var job Job
	if err := json.Unmarshal(response.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	return &exchangePair{source: source, target: target, job: job, posts: counter, key: key, clock: clock}
}

func runPair(t *testing.T, pair *exchangePair) Run {
	t.Helper()
	run, err := pair.source.module.CreateRun(context.Background(), pair.job.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	return waitRun(t, pair.source.app, run.ID)
}
func itemsFor(t *testing.T, f *fixture, runID uint) []Item {
	t.Helper()
	var items []Item
	if err := f.app.DB.Where("run_id = ?", runID).Order("id").Find(&items).Error; err != nil {
		t.Fatal(err)
	}
	return items
}
func userFS(t *testing.T, f *fixture) vfs.UserFS {
	t.Helper()
	ufs, err := f.app.UserFSFor(context.Background(), f.user, vfs.ReqMeta{Protocol: vfs.ProtoTask})
	if err != nil {
		t.Fatal(err)
	}
	return ufs
}
func readPath(t *testing.T, f *fixture, path string) string {
	t.Helper()
	reader, err := userFS(t, f).Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	body, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}
func replaceSource(t *testing.T, p *exchangePair, body string) {
	t.Helper()
	path := p.job.SourceRoot + "/dataset.bin"
	writer, err := userFS(t, p.source).Create(context.Background(), path, vfs.CreateOptions{Overwrite: true, Size: int64(len(body))})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(writer, body); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
}

func replaceTarget(t *testing.T, p *exchangePair, pathValue, body string) {
	t.Helper()
	writer, err := userFS(t, p.target).Create(context.Background(), pathValue, vfs.CreateOptions{Overwrite: true, Size: int64(len(body))})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(writer, body); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestIncrementalMultiChunkKeepsPreviousVersions(t *testing.T) {
	original := strings.Repeat("data-", 40000) + "tail"
	p := preparePair(t, original, nil)
	first := runPair(t, p)
	if first.Status != StatusSucceeded {
		t.Fatalf("首次归集 %+v %+v", first, itemsFor(t, p.source, first.ID))
	}
	items := itemsFor(t, p.source, first.ID)
	if len(items) != 1 || !items[0].Verified || p.posts.Load() != 1 {
		t.Fatalf("首次回执异常: %+v", items)
	}
	if got := readPath(t, p.target, items[0].TargetPath); got != original {
		t.Fatal("跨分片内容不一致")
	}
	// NFS 属性缓存可能在两次扫描间给出不同的纳秒 mtime；内容摘要相同仍应复用。
	var sourcePath string
	if err := filepath.WalkDir(p.source.app.Cfg.Storage.Root, func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && entry.Name() == "dataset.bin" {
			sourcePath = path
		}
		return err
	}); err != nil || sourcePath == "" {
		t.Fatalf("定位测试源文件: %q %v", sourcePath, err)
	}
	changedTime := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(sourcePath, changedTime, changedTime); err != nil {
		t.Fatal(err)
	}
	second := runPair(t, p)
	reused := itemsFor(t, p.source, second.ID)
	if second.Status != StatusSucceeded || len(reused) != 1 || reused[0].TargetPath != items[0].TargetPath || p.posts.Load() != 1 {
		t.Fatalf("未变化文件发生重复上传: %+v %+v posts=%d", second, reused, p.posts.Load())
	}
	replaceSource(t, p, "changed-data")
	third := runPair(t, p)
	changed := itemsFor(t, p.source, third.ID)
	if third.Status != StatusSucceeded || len(changed) != 1 || changed[0].TargetPath == items[0].TargetPath || p.posts.Load() != 2 {
		t.Fatalf("变化文件未创建新版本: %+v", changed)
	}
	if readPath(t, p.target, items[0].TargetPath) != original || readPath(t, p.target, changed[0].TargetPath) != "changed-data" {
		t.Fatal("归档版本内容不一致")
	}
	// 删除来源不会镜像删除远端历史。
	if err := userFS(t, p.source).Remove(context.Background(), p.job.SourceRoot+"/dataset.bin"); err != nil {
		t.Fatal(err)
	}
	fourth := runPair(t, p)
	if fourth.Status != StatusSucceeded || readPath(t, p.target, items[0].TargetPath) != original {
		t.Fatal("源删除影响远端版本")
	}
}

func TestIncrementalRejectsTamperedRemoteVersion(t *testing.T) {
	original := strings.Repeat("archive-", 12000)
	p := preparePair(t, original, nil)
	first := runPair(t, p)
	firstItems := itemsFor(t, p.source, first.ID)
	if first.Status != StatusSucceeded || len(firstItems) != 1 || p.posts.Load() != 1 {
		t.Fatalf("首次归集异常: %+v %+v", first, firstItems)
	}
	tampered := strings.Repeat("X", len(original))
	replaceTarget(t, p, firstItems[0].TargetPath, tampered)
	second := runPair(t, p)
	secondItems := itemsFor(t, p.source, second.ID)
	if second.Status != StatusSucceeded || len(secondItems) != 1 || secondItems[0].TargetPath == firstItems[0].TargetPath || p.posts.Load() != 2 {
		t.Fatalf("远端同长度篡改后错误复用: %+v %+v posts=%d", second, secondItems, p.posts.Load())
	}
	if got := readPath(t, p.target, secondItems[0].TargetPath); got != original {
		t.Fatal("新版本未恢复源内容")
	}
}

func TestStalePartialUploadIsReplacedWhenSourceChanges(t *testing.T) {
	original := strings.Repeat("A", 150000)
	changed := strings.Repeat("B", 150000)
	p := preparePair(t, original, nil)
	ufs := userFS(t, p.source)
	info, err := ufs.Stat(context.Background(), p.job.SourceRoot+"/dataset.bin")
	if err != nil {
		t.Fatal(err)
	}
	run := Run{JobID: p.job.ID, JobRevision: p.job.Revision, Status: StatusPending, ManifestReady: true, TotalItems: 1, VersionDir: p.job.TargetRoot + "/" + versionName("partial", time.Now(), p.job.ID)}
	if err := p.source.app.DB.Create(&run).Error; err != nil {
		t.Fatal(err)
	}
	item := Item{RunID: run.ID, JobID: p.job.ID, SourcePath: p.job.SourceRoot + "/dataset.bin", RelativePath: "dataset.bin",
		TargetPath: run.VersionDir + "/dataset.bin", TargetDir: run.VersionDir, Size: info.Size, ModTime: info.ModTime, SHA256: hashContent(original), Status: StatusPending}
	if err := p.source.app.DB.Create(&item).Error; err != nil {
		t.Fatal(err)
	}
	client := &tusClient{module: p.source.module}
	if err := client.ensureDirectory(context.Background(), &p.job, p.key, item.TargetDir); err != nil {
		t.Fatal(err)
	}
	sum, err := decodeSHA256(item.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	oldID, err := client.create(context.Background(), &p.job, p.key, &item, item.Size, sum)
	if err != nil {
		t.Fatal(err)
	}
	item.UploadID, item.UploadSHA256, item.UploadSize = oldID, item.SHA256, item.Size
	if err := p.source.module.saveItem(context.Background(), &item); err != nil {
		t.Fatal(err)
	}
	if err := client.uploadChunk(context.Background(), &p.job, p.key, &item, strings.NewReader(original[:64<<10]), 64<<10); err != nil {
		t.Fatal(err)
	}
	replaceSource(t, p, changed)
	if err := p.source.module.executeRun(context.Background(), run.ID); err != nil {
		t.Fatal(err)
	}
	finished := waitRun(t, p.source.app, run.ID)
	items := itemsFor(t, p.source, run.ID)
	if finished.Status != StatusSucceeded || len(items) != 1 || items[0].UploadID == oldID || p.posts.Load() != 2 {
		t.Fatalf("旧上传未按新源摘要重建: %+v %+v posts=%d", finished, items, p.posts.Load())
	}
	if readPath(t, p.target, items[0].TargetPath) != changed {
		t.Fatal("重建后的上传内容不是新源")
	}
}

func TestPublishedUploadWithChangedSourceFailsSafely(t *testing.T) {
	original := strings.Repeat("old-", 3000)
	changed := strings.Repeat("new-", 3000)
	p := preparePair(t, original, nil)
	ufs := userFS(t, p.source)
	info, err := ufs.Stat(context.Background(), p.job.SourceRoot+"/dataset.bin")
	if err != nil {
		t.Fatal(err)
	}
	run := Run{JobID: p.job.ID, JobRevision: p.job.Revision, Status: StatusPending, ManifestReady: true, TotalItems: 1, VersionDir: p.job.TargetRoot + "/" + versionName("published-change", time.Now(), p.job.ID)}
	if err := p.source.app.DB.Create(&run).Error; err != nil {
		t.Fatal(err)
	}
	item := Item{RunID: run.ID, JobID: p.job.ID, SourcePath: p.job.SourceRoot + "/dataset.bin", RelativePath: "dataset.bin",
		TargetPath: run.VersionDir + "/dataset.bin", TargetDir: run.VersionDir, Size: info.Size, ModTime: info.ModTime, SHA256: hashContent(original), Status: StatusPending}
	if err := p.source.app.DB.Create(&item).Error; err != nil {
		t.Fatal(err)
	}
	client := &tusClient{module: p.source.module}
	if err := client.ensureDirectory(context.Background(), &p.job, p.key, item.TargetDir); err != nil {
		t.Fatal(err)
	}
	sum, err := decodeSHA256(item.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	id, err := client.create(context.Background(), &p.job, p.key, &item, item.Size, sum)
	if err != nil {
		t.Fatal(err)
	}
	item.UploadID, item.UploadSHA256, item.UploadSize = id, item.SHA256, item.Size
	if err := p.source.module.saveItem(context.Background(), &item); err != nil {
		t.Fatal(err)
	}
	if err := client.uploadChunk(context.Background(), &p.job, p.key, &item, strings.NewReader(original), item.Size); err != nil {
		t.Fatal(err)
	}
	state, err := client.fetchStatus(context.Background(), &p.job, p.key, &item)
	if err != nil || !state.Published {
		t.Fatalf("准备已发布旧上传失败: %+v %v", state, err)
	}
	replaceSource(t, p, changed)
	if err := p.source.module.executeRun(context.Background(), run.ID); err != nil {
		t.Fatal(err)
	}
	finished := waitRun(t, p.source.app, run.ID)
	items := itemsFor(t, p.source, run.ID)
	if finished.Status != StatusFailed || len(items) != 1 || items[0].Verified || p.posts.Load() != 1 {
		t.Fatalf("已发布旧上传在源变化后不应被当作新内容成功: %+v %+v posts=%d", finished, items, p.posts.Load())
	}
	if readPath(t, p.source, item.SourcePath) != changed || readPath(t, p.target, item.TargetPath) != original {
		t.Fatal("失败路径改写了源或旧归档")
	}
}

func TestRecoverManifestResumesConfirmedUploadWithoutDuplicateItems(t *testing.T) {
	body := strings.Repeat("recover-", 20000)
	p := preparePair(t, body, nil)
	ufs := userFS(t, p.source)
	info, err := ufs.Stat(context.Background(), p.job.SourceRoot+"/dataset.bin")
	if err != nil {
		t.Fatal(err)
	}
	run := Run{JobID: p.job.ID, JobRevision: p.job.Revision, Status: StatusPending, ManifestReady: true, TotalItems: 1, VersionDir: p.job.TargetRoot + "/" + versionName("resume", time.Now(), p.job.ID)}
	if err := p.source.app.DB.Create(&run).Error; err != nil {
		t.Fatal(err)
	}
	item := Item{RunID: run.ID, JobID: p.job.ID, SourcePath: p.job.SourceRoot + "/dataset.bin", RelativePath: "dataset.bin",
		TargetPath: run.VersionDir + "/dataset.bin", TargetDir: run.VersionDir, Size: info.Size, ModTime: info.ModTime, SHA256: hashContent(body), Status: StatusUploading}
	if err := p.source.app.DB.Create(&item).Error; err != nil {
		t.Fatal(err)
	}
	client := &tusClient{module: p.source.module}
	if err := client.ensureDirectory(context.Background(), &p.job, p.key, item.TargetDir); err != nil {
		t.Fatal(err)
	}
	sum, err := decodeSHA256(item.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	id, err := client.create(context.Background(), &p.job, p.key, &item, item.Size, sum)
	if err != nil {
		t.Fatal(err)
	}
	item.UploadID = id
	item.UploadSHA256, item.UploadSize = item.SHA256, item.Size
	if err := p.source.module.saveItem(context.Background(), &item); err != nil {
		t.Fatal(err)
	}
	if err := client.uploadChunk(context.Background(), &p.job, p.key, &item, strings.NewReader(body[:64<<10]), 64<<10); err != nil {
		t.Fatal(err)
	}
	if err := p.source.module.recoverRuns(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := p.source.module.recoverRuns(context.Background()); err != nil {
		t.Fatal(err)
	}
	finished := waitRun(t, p.source.app, run.ID)
	items := itemsFor(t, p.source, run.ID)
	if finished.Status != StatusSucceeded || len(items) != 1 || items[0].UploadID != id || p.posts.Load() != 1 {
		t.Fatalf("恢复重复清单或上传: %+v %+v", finished, items)
	}
	if readPath(t, p.target, item.TargetPath) != body {
		t.Fatal("恢复内容不一致")
	}
}

func TestBadHashFailsAndCannotCleanSource(t *testing.T) {
	transform := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/tus/") {
				rec := httptest.NewRecorder()
				next.ServeHTTP(rec, r)
				var state map[string]any
				if rec.Code == 200 && json.Unmarshal(rec.Body.Bytes(), &state) == nil && state["published"] == true {
					state["content_sha256"] = strings.Repeat("0", 64)
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(state)
					return
				}
				for key, values := range rec.Header() {
					w.Header()[key] = values
				}
				w.WriteHeader(rec.Code)
				_, _ = w.Write(rec.Body.Bytes())
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	p := preparePair(t, "keep source", transform)
	run := runPair(t, p)
	if run.Status != StatusFailed {
		t.Fatalf("错误哈希不应成功: %+v", run)
	}
	if readPath(t, p.source, p.job.SourceRoot+"/dataset.bin") != "keep source" {
		t.Fatal("未验证文件被删除")
	}
}

func TestRetentionRechecksAndRecyclesOnlyAfterDeadline(t *testing.T) {
	p := preparePair(t, "retained", nil)
	if err := p.source.app.DB.Model(&Job{}).Where("id = ?", p.job.ID).
		Updates(map[string]any{"cleanup_enabled": true, "retention_days": 1}).Error; err != nil {
		t.Fatal(err)
	}
	p.job.CleanupEnabled, p.job.RetentionDays = true, 1
	first := runPair(t, p)
	if first.Status != StatusSucceeded || readPath(t, p.source, p.job.SourceRoot+"/dataset.bin") != "retained" {
		t.Fatalf("保留期内不应回收: %+v", first)
	}
	future := time.Now().UTC().Add(48 * time.Hour)
	p.clock.Store(future.UnixNano())
	second := runPair(t, p)
	if second.Status != StatusSucceeded || second.DeletedItems != 1 || p.posts.Load() != 1 {
		t.Fatalf("到期未复用并回收: %+v", second)
	}
	if _, err := userFS(t, p.source).Stat(context.Background(), p.job.SourceRoot+"/dataset.bin"); !errs.IsCode(err, errs.CodeNotFound) {
		t.Fatalf("来源仍存在: %v", err)
	}
	var entries []trash.Entry
	if err := p.source.app.DB.Find(&entries).Error; err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("回收未进入回收站: %+v", entries)
	}
	restore, _ := json.Marshal(map[string]any{"ids": []string{entries[0].ID}})
	rec := p.source.request(t, http.MethodPost, "/api/v1/trash/restore", p.source.token(t, p.source.user), string(restore), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("回收后无法恢复: %d %s", rec.Code, rec.Body.String())
	}
	if readPath(t, p.source, p.job.SourceRoot+"/dataset.bin") != "retained" {
		t.Fatal("恢复内容不一致")
	}
}

func TestCleanupRejectsChangedArchiveAndChangedSource(t *testing.T) {
	p := preparePair(t, "original", nil)
	run := runPair(t, p)
	items := itemsFor(t, p.source, run.ID)
	if run.Status != StatusSucceeded || len(items) != 1 {
		t.Fatal("准备归档失败")
	}
	item := items[0]
	p.job.CleanupEnabled = true
	writer, err := userFS(t, p.target).Create(context.Background(), item.TargetPath, vfs.CreateOptions{Overwrite: true, Size: 8})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(writer, "modified")
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := p.source.module.cleanupAfterVerify(context.Background(), userFS(t, p.source), &p.job, &item); err == nil {
		t.Fatal("归档副本改变后仍回收来源")
	}
	if readPath(t, p.source, item.SourcePath) != "original" {
		t.Fatal("源文件丢失")
	}
	// 重新写回已知归档后，源内容变更即使保留 size/mtime 也必须拒绝。
	writer, err = userFS(t, p.target).Create(context.Background(), item.TargetPath, vfs.CreateOptions{Overwrite: true, Size: 8})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(writer, "original")
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	replaceSource(t, p, "new-data")
	if err := userFS(t, p.source).Chtimes(context.Background(), item.SourcePath, item.ModTime, item.ModTime); err != nil {
		t.Fatal(err)
	}
	if err := p.source.module.cleanupAfterVerify(context.Background(), userFS(t, p.source), &p.job, &item); err == nil {
		t.Fatal("源哈希改变后仍回收")
	}
	if readPath(t, p.source, item.SourcePath) != "new-data" {
		t.Fatal("新数据被移除")
	}
}

func TestActiveQueueAndCanceledStateAreNotOverwritten(t *testing.T) {
	p := preparePair(t, "queued", nil)
	run := Run{JobID: p.job.ID, JobRevision: p.job.Revision, Status: StatusPending, VersionDir: p.job.TargetRoot + "/" + versionName("queue", time.Now(), p.job.ID)}
	if err := p.source.app.DB.Create(&run).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := p.source.module.CreateRun(context.Background(), p.job.ID, false); err == nil {
		t.Fatal("重复入队未拒绝")
	}
	if err := p.source.module.withIdleJob(context.Background(), p.job.ID, func(context.Context) error { return nil }); err == nil {
		t.Fatal("执行中允许修改配置")
	}
	if err := p.source.app.DB.Model(&Run{}).Where("id = ?", run.ID).Update("status", StatusCanceled).Error; err != nil {
		t.Fatal(err)
	}
	if err := p.source.module.finishRun(context.Background(), run.ID); err == nil {
		t.Fatal("取消执行不应完成")
	}
	var current Run
	if err := p.source.app.DB.First(&current, run.ID).Error; err != nil {
		t.Fatal(err)
	}
	if current.Status != StatusCanceled {
		t.Fatalf("取消状态被覆盖: %+v", current)
	}
}

func TestRetryFailedRunKeepsUploadIDAndConfirmedOffset(t *testing.T) {
	var patches atomic.Int32
	var fail atomic.Bool
	fail.Store(true)
	transform := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPatch {
				number := patches.Add(1)
				if number == 2 && fail.Load() {
					http.Error(w, "temporary outage", http.StatusBadGateway)
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
	body := strings.Repeat("retry-", 40000)
	p := preparePair(t, body, transform)
	first := runPair(t, p)
	items := itemsFor(t, p.source, first.ID)
	if first.Status != StatusFailed || len(items) != 1 || items[0].UploadID == "" || items[0].UploadOffset != 64<<10 {
		t.Fatalf("中断状态未持久化: %+v %+v", first, items)
	}
	oldID := items[0].UploadID
	fail.Store(false)
	deadline := time.Now().Add(2 * time.Second)
	queued := false
	for time.Now().Before(deadline) {
		response := p.source.request(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/data-exchange/runs/%d/retry", first.ID), p.source.token(t, p.source.admin), "", nil)
		if response.Code == http.StatusOK {
			queued = true
			break
		}
		if response.Code != http.StatusConflict {
			t.Fatalf("重试失败 %d %s", response.Code, response.Body.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !queued {
		t.Fatal("原执行未能重新入队")
	}
	resumed := waitRun(t, p.source.app, first.ID)
	items = itemsFor(t, p.source, first.ID)
	if resumed.Status != StatusSucceeded || len(items) != 1 || items[0].UploadID != oldID || p.posts.Load() != 1 {
		t.Fatalf("重试未复用断点: %+v %+v", resumed, items)
	}
	if readPath(t, p.target, items[0].TargetPath) != body {
		t.Fatal("断点重试内容不一致")
	}
}

func TestRecordIDsRejectSQLFragments(t *testing.T) {
	f := newFixture(t)
	for _, path := range []string{"/api/v1/admin/data-exchange/jobs/1%20OR%201=1", "/api/v1/admin/data-exchange/runs/not-a-number"} {
		response := f.request(t, http.MethodGet, path, f.token(t, f.admin), "", nil)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("非法编号应拒绝: %s %d", path, response.Code)
		}
	}
}
