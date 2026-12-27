package tasks

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"testing"
	"time"

	"filebrowser/internal/core"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

func TestCreateUnsupportedReturns501(t *testing.T) {
	app := newTaskApp(t)
	_, admin := createTestUser(t, app, "admin", "admin")
	module := New().(*Module)
	if err := module.Init(app); err != nil {
		t.Fatal(err)
	}
	server := newTestServer(app)
	defer server.Close()
	resp, out := jsonRequest(t, app, server, admin, http.MethodPost, "/api/v1/tasks",
		`{"type":"share_copy","sources":["/home/a"]}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotImplemented {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, jsonBody(out))
	}
	resp2, out2 := jsonRequest(t, app, server, admin, http.MethodPost, "/api/v1/tasks",
		`{"type":"unshare","sources":["/home/a/share"]}`)
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusNotImplemented {
		t.Fatalf("unshare status = %d, body = %s", resp2.StatusCode, jsonBody(out2))
	}
}

func TestTaskLifecycleAndIsolation(t *testing.T) {
	app := newTaskApp(t)
	user, identity := createTestUser(t, app, "member", "user")
	_, otherIdentity := createTestUser(t, app, "other", "user")
	module := New().(*Module)
	if err := module.Init(app); err != nil {
		t.Fatal(err)
	}
	ufs, err := app.UserFSFor(app.Context(), user, vfs.ReqMeta{Protocol: vfs.ProtoTask})
	if err != nil {
		t.Fatal(err)
	}
	home := mountPath(t, app, user, store.MountHome)
	src := path.Join(home, "src")
	dest := path.Join(home, "dest")
	if err := writeFile(t, ufs, path.Join(src, "a.txt"), "alpha"); err != nil {
		t.Fatal(err)
	}
	if err := writeFile(t, ufs, path.Join(src, "nested", "b.txt"), "beta"); err != nil {
		t.Fatal(err)
	}
	if err := ufs.MkdirAll(context.Background(), dest); err != nil {
		t.Fatal(err)
	}
	server := newTestServer(app)
	defer server.Close()
	resp, out := jsonRequest(t, app, server, identity, http.MethodPost, "/api/v1/tasks",
		fmt.Sprintf(`{"type":"copy","sources":[%q],"dest":%q}`, src, dest))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d, body = %s", resp.StatusCode, jsonBody(out))
	}
	taskID, _ := out["id"].(string)
	task := waitStatus(t, app, taskID, StatusCompleted)
	if task.Progress != 1 || task.Total != 1 {
		t.Fatalf("progress = %d/%d", task.Progress, task.Total)
	}
	if content(t, ufs, path.Join(dest, "a.txt")) != "alpha" {
		t.Fatal("复制内容不正确")
	}
	if content(t, ufs, path.Join(dest, "nested", "b.txt")) != "beta" {
		t.Fatal("递归复制内容不正确")
	}
	into, intoOut := jsonRequest(t, app, server, identity, http.MethodPost, "/api/v1/tasks",
		fmt.Sprintf(`{"type":"copy","sources":[%q],"dest":%q,"options":{"copy_to_directory":true}}`, path.Join(src, "a.txt"), path.Join(dest, "nested")))
	defer into.Body.Close()
	intoID, _ := intoOut["id"].(string)
	// 任务面板靠 target_directory 给出「打开目标目录」入口。
	if got := waitStatus(t, app, intoID, StatusCompleted).Result; !strings.Contains(got, `"target_directory":"`+path.Join(dest, "nested")+`"`) {
		t.Fatalf("复制到目录的结果缺少目标目录: %s", got)
	}
	otherResp, otherOut := jsonRequest(t, app, server, otherIdentity, http.MethodGet, "/api/v1/tasks/"+taskID, "")
	defer otherResp.Body.Close()
	if otherResp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-user get status = %d, body = %s", otherResp.StatusCode, jsonBody(otherOut))
	}
	otherResp2, otherOut2 := jsonRequest(t, app, server, otherIdentity, http.MethodDelete, "/api/v1/tasks/"+taskID, "")
	defer otherResp2.Body.Close()
	if otherResp2.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-user delete status = %d, body = %s", otherResp2.StatusCode, jsonBody(otherOut2))
	}
}

func TestRequiredTrashDoesNotDeleteWithoutInterceptor(t *testing.T) {
	app := newTaskApp(t)
	user, identity := createTestUser(t, app, "trash-required", "user")
	module := New().(*Module)
	if err := module.Init(app); err != nil {
		t.Fatal(err)
	}
	ufs := mustUserFS(t, app, user)
	source := path.Join(mountPath(t, app, user, store.MountHome), "keep.txt")
	if err := writeFile(t, ufs, source, "keep"); err != nil {
		t.Fatal(err)
	}
	server := newTestServer(app)
	defer server.Close()
	resp, out := jsonRequest(t, app, server, identity, http.MethodPost, "/api/v1/tasks",
		fmt.Sprintf(`{"type":"delete","sources":[%q],"options":{"require_trash":true}}`, source))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("创建删除任务失败 %d: %s", resp.StatusCode, jsonBody(out))
	}
	waitStatus(t, app, out["id"].(string), StatusFailed)
	if _, err := ufs.Stat(app.Context(), source); err != nil {
		t.Fatalf("要求回收站的任务没有保留来源文件: %v", err)
	}
	permanent, result := jsonRequest(t, app, server, identity, http.MethodPost, "/api/v1/tasks",
		fmt.Sprintf(`{"type":"delete","sources":[%q]}`, source))
	defer permanent.Body.Close()
	if permanent.StatusCode != http.StatusCreated {
		t.Fatalf("创建永久删除任务失败 %d: %s", permanent.StatusCode, jsonBody(result))
	}
	waitStatus(t, app, result["id"].(string), StatusCompleted)
	if _, err := ufs.Stat(app.Context(), source); !errs.IsCode(err, errs.CodeNotFound) {
		t.Fatalf("永久删除后来源文件仍可访问: %v", err)
	}
}

func TestReadOnlyDestinationRejected(t *testing.T) {
	app := newTaskApp(t)
	user, identity := createTestUser(t, app, "member", "user")
	module := New().(*Module)
	if err := module.Init(app); err != nil {
		t.Fatal(err)
	}
	src := path.Join(mountPath(t, app, user, store.MountHome), "source.txt")
	if err := writeFile(t, mustUserFS(t, app, user), src, "data"); err != nil {
		t.Fatal(err)
	}
	server := newTestServer(app)
	defer server.Close()
	resp, out := jsonRequest(t, app, server, identity, http.MethodPost, "/api/v1/tasks",
		fmt.Sprintf(`{"type":"copy","sources":[%q],"dest":"/public/denied.txt"}`, src))
	defer resp.Body.Close()
	taskID, _ := out["id"].(string)
	if taskID == "" {
		t.Fatalf("create status = %d, body = %s", resp.StatusCode, jsonBody(out))
	}
	task := waitStatus(t, app, taskID, StatusFailed)
	if !strings.Contains(task.Error, "read_only") && !strings.Contains(task.Error, "只读") && !strings.Contains(task.Error, "没有访问权限") {
		t.Fatalf("期望目标只读失败，实际 error = %s", task.Error)
	}
	directory, result := jsonRequest(t, app, server, identity, http.MethodPost, "/api/v1/tasks",
		fmt.Sprintf(`{"type":"copy","sources":[%q],"dest":"/public","options":{"copy_to_directory":true}}`, src))
	defer directory.Body.Close()
	if directory.StatusCode != http.StatusCreated {
		t.Fatalf("创建目录复制任务失败 %d: %s", directory.StatusCode, jsonBody(result))
	}
	failed := waitStatus(t, app, result["id"].(string), StatusFailed)
	if !strings.Contains(failed.Error, "只读") {
		t.Fatalf("期望目录复制因只读失败，实际 error = %s", failed.Error)
	}
}

func TestExtractRejectsZipSlipAndDeclaredBomb(t *testing.T) {
	app := newTaskApp(t)
	user, identity := createTestUser(t, app, "extract-member", "user")
	module := New().(*Module)
	if err := module.Init(app); err != nil {
		t.Fatal(err)
	}
	home := mountPath(t, app, user, store.MountHome)
	if err := writeFile(t, mustUserFS(t, app, user), path.Join(home, "slip.zip"), string(makeZip(t,
		zipEntry{name: "../escape.txt", body: "escape"},
	))); err != nil {
		t.Fatal(err)
	}
	server := newTestServer(app)
	defer server.Close()
	resp, out := jsonRequest(t, app, server, identity, http.MethodPost, "/api/v1/tasks",
		fmt.Sprintf(`{"type":"extract","sources":[%q],"dest":%q}`, path.Join(home, "slip.zip"), path.Join(home, "out")))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("创建 zip-slip 任务失败 %d: %s", resp.StatusCode, jsonBody(out))
	}
	taskID, _ := out["id"].(string)
	task := waitStatus(t, app, taskID, StatusFailed)
	if task.Error == "" {
		t.Fatal("zip-slip 任务没有错误信息")
	}
	if _, err := mustUserFS(t, app, user).Stat(app.Context(), path.Join(home, "escape.txt")); err == nil {
		t.Fatal("zip-slip 越界文件被写出")
	}

	if err := writeFile(t, mustUserFS(t, app, user), path.Join(home, "bomb.zip"), string(makeZip(t,
		zipEntry{name: "large.txt", body: strings.Repeat("x", 32)},
	))); err != nil {
		t.Fatal(err)
	}
	resp, out = jsonRequest(t, app, server, identity, http.MethodPost, "/api/v1/tasks",
		fmt.Sprintf(`{"type":"extract","sources":[%q],"dest":%q,"options":{"max_extract_bytes":8}}`,
			path.Join(home, "bomb.zip"), path.Join(home, "bomb-out")))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("创建解压炸弹任务失败 %d: %s", resp.StatusCode, jsonBody(out))
	}
	taskID, _ = out["id"].(string)
	task = waitStatus(t, app, taskID, StatusFailed)
	if !strings.Contains(task.Error, "大小") && !strings.Contains(task.Error, "bomb") {
		t.Fatalf("解压炸弹错误不明确: %s", task.Error)
	}
}

func TestArchivePathValidation(t *testing.T) {
	for _, name := range []string{"../escape", "a/../../escape", "/absolute", `C:\escape`, "a/./b", "a\\b"} {
		if err := safeEntryName(name, 0); err == nil || !errs.IsCode(err, errs.CodeInvalidPath) {
			t.Fatalf("路径 %q 未被拒绝: %v", name, err)
		}
	}
	if err := safeEntryName("symlink", fs.ModeSymlink); err == nil || !errs.IsCode(err, errs.CodeNotSupported) {
		t.Fatalf("符号链接未被拒绝: %v", err)
	}
	if err := safeEntryName("dir/file.txt", 0); err != nil {
		t.Fatalf("合法归档路径被拒绝: %v", err)
	}
}

type zipEntry struct {
	name string
	body string
}

func makeZip(t *testing.T, entries ...zipEntry) []byte {
	t.Helper()
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	for _, entry := range entries {
		w, err := zw.Create(entry.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(entry.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func mustUserFS(t *testing.T, app *core.App, user *store.User) vfs.UserFS {
	t.Helper()
	fs, err := app.UserFSFor(app.Context(), user, vfs.ReqMeta{Protocol: vfs.ProtoTask})
	if err != nil {
		t.Fatal(err)
	}
	return fs
}

func mountPath(t *testing.T, app *core.App, user *store.User, kind string) string {
	t.Helper()
	fsys := mustUserFS(t, app, user)
	mounts, err := fsys.Mounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, mount := range mounts {
		if mount.Kind == kind {
			return mount.Path
		}
	}
	t.Fatalf("找不到挂载类型 %s", kind)
	return ""
}

func writeFile(t *testing.T, ufs vfs.UserFS, path, content string) error {
	t.Helper()
	w, err := ufs.Create(context.Background(), path, vfs.CreateOptions{MkdirAll: true})
	if err != nil {
		return err
	}
	if _, err := w.Write([]byte(content)); err != nil {
		_ = w.Abort()
		return err
	}
	return w.Close()
}

func content(t *testing.T, ufs vfs.UserFS, path string) string {
	t.Helper()
	r, err := ufs.Open(context.Background(), path)
	if err != nil {
		t.Fatalf("打开 %s: %v", path, err)
	}
	defer r.Close()
	var b []byte
	buf := make([]byte, 1024)
	for {
		n, err := r.Read(buf)
		b = append(b, buf[:n]...)
		if err != nil {
			break
		}
	}
	return string(b)
}

func waitStatus(t *testing.T, app *core.App, id, status string) Task {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var task Task
		if err := app.DB.First(&task, "id = ?", id).Error; err == nil && task.Status == status {
			return task
		}
		time.Sleep(10 * time.Millisecond)
	}
	var task Task
	if err := app.DB.First(&task, "id = ?", id).Error; err == nil {
		t.Fatalf("任务状态 = %s, error = %s", task.Status, task.Error)
	}
	t.Fatalf("等待任务 %s 超时", id)
	return task
}

func TestMoveIntoExistingDirectory(t *testing.T) {
	app := newTaskApp(t)
	user, identity := createTestUser(t, app, "move-member", "user")
	module := New().(*Module)
	if err := module.Init(app); err != nil {
		t.Fatal(err)
	}
	ufs := mustUserFS(t, app, user)
	home := mountPath(t, app, user, store.MountHome)
	srcFile := path.Join(home, "note.txt")
	destDir := path.Join(home, "folder")
	if err := writeFile(t, ufs, srcFile, "moved-content"); err != nil {
		t.Fatal(err)
	}
	if err := ufs.MkdirAll(context.Background(), destDir); err != nil {
		t.Fatal(err)
	}
	server := newTestServer(app)
	defer server.Close()
	resp, out := jsonRequest(t, app, server, identity, http.MethodPost, "/api/v1/tasks",
		fmt.Sprintf(`{"type":"move","sources":[%q],"dest":%q}`, srcFile, destDir))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d, body = %s", resp.StatusCode, jsonBody(out))
	}
	taskID, _ := out["id"].(string)
	waitStatus(t, app, taskID, StatusCompleted)
	if content(t, ufs, path.Join(destDir, "note.txt")) != "moved-content" {
		t.Fatal("移动后目标文件内容不正确")
	}
	if _, err := ufs.Stat(app.Context(), srcFile); err == nil {
		t.Fatal("移动后源文件仍存在")
	}
}

func TestExtractLimitsOnlyTighten(t *testing.T) {
	capped := extractionLimits(taskOptions{
		MaxExtractBytes: defaultMaxExtractBytes + 1,
		MaxFiles:        defaultMaxFiles + 1,
		MaxRatio:        defaultMaxRatio + 1,
	})
	if capped != extractionLimits(taskOptions{}) {
		t.Fatalf("请求提高了解压上限: %+v", capped)
	}
	tight := extractionLimits(taskOptions{MaxExtractBytes: 16, MaxFiles: 2, MaxRatio: 2})
	scan := extractScan{extractLimits: tight, compressed: 8}
	for range 2 {
		if err := scan.add(8); err != nil {
			t.Fatalf("边界内的条目被拒绝: %v", err)
		}
	}
	if err := scan.add(0); !errs.IsCode(err, errs.CodeTooLarge) {
		t.Fatalf("超过条目上限时应停止: %v", err)
	}

	archive := bytes.NewReader(makeZip(t, zipEntry{name: "one.txt"}, zipEntry{name: "two.txt"}))
	if err := checkZIPDirectory(archive, archive.Size(), 2); err != nil {
		t.Fatalf("边界内的 ZIP 目录被拒绝: %v", err)
	}
	if err := checkZIPDirectory(archive, archive.Size(), 1); !errs.IsCode(err, errs.CodeTooLarge) {
		t.Fatalf("ZIP 预扫描应拒绝超过条目上限的归档: %v", err)
	}
}

func TestCompressPreservesEmptyDirectories(t *testing.T) {
	app := newTaskApp(t)
	user, identity := createTestUser(t, app, "archiver", "user")
	if err := New().Init(app); err != nil {
		t.Fatal(err)
	}
	ufs := mustUserFS(t, app, user)
	home := mountPath(t, app, user, store.MountHome)
	ctx := context.Background()
	source := path.Join(home, "source")
	emptyRoot := path.Join(home, "empty-root")
	for _, dirname := range []string{path.Join(source, "nested", "empty"), emptyRoot} {
		if err := ufs.MkdirAll(ctx, dirname); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeFile(t, ufs, path.Join(source, "file.txt"), "payload"); err != nil {
		t.Fatal(err)
	}
	server := newTestServer(app)
	defer server.Close()
	runTask := func(t *testing.T, body string) {
		t.Helper()
		resp, out := jsonRequest(t, app, server, identity, http.MethodPost, "/api/v1/tasks", body)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("start task: status = %d, body = %s", resp.StatusCode, jsonBody(out))
		}
		task := waitStatus(t, app, out["id"].(string), StatusCompleted)
		if task.Progress != task.Total {
			t.Fatalf("progress = %d/%d", task.Progress, task.Total)
		}
	}
	for _, format := range []string{"zip", "tar", "tar.gz"} {
		t.Run(format, func(t *testing.T) {
			archive := path.Join(home, "archive."+format)
			extracted := path.Join(home, "extracted-"+format)
			runTask(t, fmt.Sprintf(`{"type":"compress","sources":[%q,%q],"dest":%q}`, source, emptyRoot, archive))
			runTask(t, fmt.Sprintf(`{"type":"extract","sources":[%q],"dest":%q}`, archive, extracted))
			for _, dirname := range []string{"source/nested/empty", "empty-root"} {
				info, err := ufs.Stat(ctx, path.Join(extracted, dirname))
				if err != nil || !info.IsDir {
					t.Fatalf("missing empty directory %q: %v", dirname, err)
				}
			}
			if got := content(t, ufs, path.Join(extracted, "source", "file.txt")); got != "payload" {
				t.Fatalf("file contents = %q", got)
			}
		})
	}
}
