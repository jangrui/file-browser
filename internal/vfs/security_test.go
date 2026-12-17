package vfs_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filebrowser/internal/core"
	"filebrowser/internal/core/coretest"
	"filebrowser/internal/core/errs"
	"filebrowser/internal/store"
	"filebrowser/internal/vfs"
)

func TestMountAndScopeBoundaries(t *testing.T) {
	app := coretest.New(t)
	ctx := context.Background()
	alice := createUser(t, app, "alice")
	bob := createUser(t, app, "bob")
	aliceFS := app.VFS.For(ctx, vfs.NewPrincipal(alice, nil), vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	bobFS := app.VFS.For(ctx, vfs.NewPrincipal(bob, nil), vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	aliceVirtualHome := "/home/" + alice.Username
	bobVirtualHome := "/home/" + bob.Username

	writeText(t, bobFS, bobVirtualHome+"/secret.txt", "bob-secret")
	writeText(t, aliceFS, aliceVirtualHome+"/shared/inside.txt", "inside")
	writeText(t, aliceFS, aliceVirtualHome+"/secret.txt", "alice-secret")
	writeText(t, aliceFS, aliceVirtualHome+"/real.txt", "real")

	aliceHome := filepath.Join(app.Cfg.Storage.Root, "home", alice.Username)
	if err := os.Symlink("../bob/secret.txt", filepath.Join(aliceHome, "cross-home")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../public", filepath.Join(aliceHome, "cross-public")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real.txt", filepath.Join(aliceHome, "inside-link")); err != nil {
		t.Fatal(err)
	}

	if _, err := aliceFS.Open(ctx, aliceVirtualHome+"/cross-home"); err == nil {
		t.Fatal("home 内符号链接必须不能跨到其他 home")
	}
	if _, err := aliceFS.Open(ctx, aliceVirtualHome+"/cross-public"); err == nil {
		t.Fatal("home 内符号链接必须不能跨到 public")
	}
	readAndClose(t, aliceFS, aliceVirtualHome+"/inside-link", "real")

	if err := os.WriteFile(filepath.Join(app.Cfg.Storage.Root, "public", "bob-public.txt"), []byte("admin-only"), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := aliceFS.Open(ctx, "/public/bob-public.txt"); err != nil {
		t.Fatalf("普通用户应可读 public: %v", err)
	}
	resolved, err := aliceFS.Resolve(ctx, aliceVirtualHome+"/secret.txt")
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Mount.Root != filepath.ToSlash(filepath.Join("home", alice.Username)) ||
		resolved.BackendPath != filepath.ToSlash(filepath.Join("home", alice.Username, "secret.txt")) {
		t.Fatalf("Mount.Root/BackendPath 契约改变: root=%q backend=%q", resolved.Mount.Root, resolved.BackendPath)
	}
	if _, err := resolved.Mount.Backend.Open(ctx, "home/bob/secret.txt"); err == nil {
		t.Fatal("Mount.Backend 本身必须是受限边界")
	}
	if resolved.Mount.StorageBackend == nil {
		t.Fatal("受信模块所需的 StorageBackend 缺失")
	}

	shared := filepath.Join(aliceHome, "shared")
	if err := os.Symlink("../secret.txt", filepath.Join(shared, "leak")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(shared, "nested"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shared, "nested", "ok.txt"), []byte("ok"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nested/ok.txt", filepath.Join(shared, "ok-link")); err != nil {
		t.Fatal(err)
	}
	scopeFS := app.VFS.For(ctx, scopedPrincipal(alice, aliceVirtualHome+"/shared", vfs.PermAll, false), vfs.ReqMeta{Protocol: vfs.ProtoShare})
	if _, err := scopeFS.Open(ctx, "/leak"); err == nil {
		t.Fatal("share Scope 符号链接必须不能逃出分享子树")
	}
	readAndClose(t, scopeFS, "/ok-link", "ok")
	if _, err := scopeFS.Open(ctx, "/../secret.txt"); err == nil {
		t.Fatal("Scope 路径必须拒绝 ..")
	}

	if _, err := aliceFS.Create(ctx, "/public/user-write.txt", vfs.CreateOptions{}); !errs.IsCode(err, errs.CodeReadOnly) {
		t.Fatalf("public 必须只读，实际 %v", err)
	}
	scopedAdmin := scopedPrincipal(alice, "/public", vfs.PermAll, true)
	scopedAdmin.Role = store.RoleAdmin
	adminScopeFS := app.VFS.For(ctx, scopedAdmin, vfs.ReqMeta{Protocol: vfs.ProtoShare})
	if _, err := adminScopeFS.Create(ctx, "/admin-write.txt", vfs.CreateOptions{}); !errs.IsCode(err, errs.CodeReadOnly) && !errs.IsCode(err, errs.CodePermissionDenied) {
		t.Fatalf("scoped admin 不能绕过只读挂载，实际 %v", err)
	}
	if err := aliceFS.RemoveAll(ctx, "/public"); !errs.IsCode(err, errs.CodeForbidden) {
		t.Fatalf("挂载根目录不可删除，实际 %v", err)
	}
	if err := scopeFS.RemoveAll(ctx, "/"); !errs.IsCode(err, errs.CodeForbidden) {
		t.Fatalf("Scope 根目录不可删除，实际 %v", err)
	}
}

func TestGroupModesAndHomeDefaults(t *testing.T) {
	app := coretest.New(t)
	ctx := context.Background()
	user := createUser(t, app, "group-member")
	virtualHome := "/home/" + user.Username
	p := vfs.NewPrincipal(user, []store.Membership{{
		GroupID: 7, Name: "team", GID: 4242,
	}})
	ufs := app.VFS.For(ctx, p, vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	if err := ufs.Mkdir(ctx, "/groups/team/sub"); err != nil {
		t.Fatal(err)
	}
	writeText(t, ufs, "/groups/team/sub/report.txt", "shared")

	groupRoot := filepath.Join(app.Cfg.Storage.Root, "groups", "team")
	groupInfo, err := os.Stat(groupRoot)
	if err != nil {
		t.Fatal(err)
	}
	assertMode(t, groupInfo.Mode(), 0o770, true)
	subInfo, err := os.Stat(filepath.Join(groupRoot, "sub"))
	if err != nil {
		t.Fatal(err)
	}
	assertMode(t, subInfo.Mode(), 0o770, true)
	fileInfo, err := os.Stat(filepath.Join(groupRoot, "sub", "report.txt"))
	if err != nil {
		t.Fatal(err)
	}
	assertMode(t, fileInfo.Mode(), 0o660, false)

	homeInfo, err := os.Stat(filepath.Join(app.Cfg.Storage.Root, "home", user.Username))
	if err != nil {
		t.Fatal(err)
	}
	assertMode(t, homeInfo.Mode(), 0o750, false)
	writeText(t, ufs, virtualHome+"/private.txt", "private")
	homeFile, err := os.Stat(filepath.Join(app.Cfg.Storage.Root, "home", user.Username, "private.txt"))
	if err != nil {
		t.Fatal(err)
	}
	assertMode(t, homeFile.Mode(), 0o640, false)

	publicInfo, err := os.Stat(filepath.Join(app.Cfg.Storage.Root, "public"))
	if err != nil {
		t.Fatal(err)
	}
	assertMode(t, publicInfo.Mode(), 0o750, false)
}

func TestCreateStagingAndValidators(t *testing.T) {
	app := coretest.New(t)
	ctx := context.Background()
	user := createUser(t, app, "uploader")
	ufs := app.VFS.For(ctx, vfs.NewPrincipal(user, nil), vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	virtualHome := "/home/" + user.Username
	writeText(t, ufs, virtualHome+"/report.txt", "old")

	var seen int
	app.VFS.AddUploadValidator(func(_ context.Context, candidate vfs.UploadCandidate) error {
		seen++
		if candidate.Principal == nil {
			t.Fatalf("候选元数据不正确: %+v", candidate)
		}
		r, err := candidate.Open(ctx)
		if err != nil {
			return err
		}
		defer r.Close()
		data, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		switch string(data) {
		case "new":
			if candidate.Size != 3 || candidate.VirtualPath != virtualHome+"/report.txt" || !candidate.Overwrite {
				t.Fatalf("覆盖候选元数据不正确: %+v", candidate)
			}
			return errs.Rejected("ICAP 检出威胁")
		case "good":
			if candidate.Size != 4 || candidate.VirtualPath != virtualHome+"/good.txt" || candidate.Overwrite {
				t.Fatalf("新文件候选元数据不正确: %+v", candidate)
			}
			return nil
		default:
			t.Fatalf("候选内容=%q", data)
			return nil
		}
	})

	w, err := ufs.Create(ctx, virtualHome+"/report.txt", vfs.CreateOptions{Overwrite: true, Size: 3})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("new")); err != nil {
		t.Fatal(err)
	}
	if _, err := ufs.Stat(ctx, virtualHome+"/report.txt"); err != nil {
		t.Fatalf("old target should remain visible during stage: %v", err)
	}
	list, err := ufs.ReadDir(ctx, virtualHome)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range list {
		if strings.HasPrefix(item.Name, ".filebrowser-upload-") {
			t.Fatalf("暂存文件不应出现在 list: %s", item.Name)
		}
	}
	if err := w.Close(); !errs.IsCode(err, errs.CodeRejected) {
		t.Fatalf("validator 错误应原样返回，实际 %v", err)
	}
	if seen != 1 {
		t.Fatalf("validator 调用次数=%d", seen)
	}
	readAndClose(t, ufs, virtualHome+"/report.txt", "old")
	assertNoStages(t, filepath.Join(app.Cfg.Storage.Root, "home", user.Username))

	app.VFS.AddUploadValidator(vfs.UploadValidatorFunc(func(_ context.Context, candidate vfs.UploadCandidate) error {
		r, err := candidate.Open(context.Background())
		if err != nil {
			return err
		}
		defer r.Close()
		data, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		if string(data) != "good" {
			return errors.New("内容不匹配")
		}
		return nil
	}))
	w, err = ufs.Create(ctx, virtualHome+"/good.txt", vfs.CreateOptions{Size: 4})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("good")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("校验通过后应发布: %v", err)
	}
	readAndClose(t, ufs, virtualHome+"/good.txt", "good")
	assertNoStages(t, filepath.Join(app.Cfg.Storage.Root, "home", user.Username))
}

func TestCreateValidatorCannotOpenTargetOrRetargetStage(t *testing.T) {
	app := coretest.New(t)
	ctx := context.Background()
	user := createUser(t, app, "validator-boundary")
	ufs := app.VFS.For(ctx, vfs.NewPrincipal(user, nil), vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	home := "/home/" + user.Username
	writeText(t, ufs, home+"/target.txt", "old")
	app.VFS.AddUploadValidator(func(_ context.Context, candidate vfs.UploadCandidate) error {
		if _, err := ufs.Open(context.Background(), candidate.VirtualPath); err != nil {
			t.Fatalf("目标旧文件应保持可见: %v", err)
		}
		if candidate.Open == nil {
			t.Fatal("validator 缺少候选流")
		}
		return nil
	})
	w, err := ufs.Create(ctx, home+"/target.txt", vfs.CreateOptions{Overwrite: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("new")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	readAndClose(t, ufs, home+"/target.txt", "new")
}

func TestOpenWriterFailsClosedWhenUploadValidationEnabled(t *testing.T) {
	app := coretest.New(t)
	ctx := context.Background()
	user := createUser(t, app, "writer-user")
	ufs := app.VFS.For(ctx, vfs.NewPrincipal(user, nil), vfs.ReqMeta{Protocol: vfs.ProtoSFTP})
	called := false
	app.VFS.AddUploadValidator(func(context.Context, vfs.UploadCandidate) error {
		called = true
		return errs.Rejected("must not run")
	})
	name := "/home/" + user.Username + "/sftp.txt"
	if _, err := ufs.OpenWriter(ctx, name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0); !errs.IsCode(err, errs.CodeNotSupported) {
		t.Fatalf("启用的 validator 必须让 OpenWriter fail closed，实际 %v", err)
	}
	if called {
		t.Fatal("fail closed 时不应执行 validator")
	}
	if _, err := os.Stat(filepath.Join(app.Cfg.Storage.Root, "home", user.Username, "sftp.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("OpenWriter 拒绝时不能创建目标，实际 %v", err)
	}
}

func TestOpenWriterAllowedWhenValidationExplicitlyDisabled(t *testing.T) {
	app := coretest.New(t)
	ctx := context.Background()
	user := createUser(t, app, "disabled-writer")
	ufs := app.VFS.For(ctx, vfs.NewPrincipal(user, nil), vfs.ReqMeta{Protocol: vfs.ProtoSFTP})
	app.VFS.AddUploadValidator(disabledUploadValidator{})
	name := "/home/" + user.Username + "/sftp.txt"
	w, err := ufs.OpenWriter(ctx, name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		t.Fatalf("明确禁用 validator 时 OpenWriter 应正常: %v", err)
	}
	if _, err := w.Write([]byte("disabled")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	readAndClose(t, ufs, name, "disabled")
}

func TestZeroByteQuotaAndCreatedFileCleanup(t *testing.T) {
	app := coretest.New(t)
	ctx := context.Background()
	user := createUser(t, app, "quota-user")
	virtualHome := "/home/" + user.Username
	app.VFS.SetQuotaChecker(zeroByteQuota{})
	ufs := app.VFS.For(ctx, vfs.NewPrincipal(user, nil), vfs.ReqMeta{Protocol: vfs.ProtoHTTP})

	w, err := ufs.Create(ctx, virtualHome+"/empty.txt", vfs.CreateOptions{Size: 0})
	if err != nil {
		t.Fatalf("零字节文件应在 0 限额下允许: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := ufs.Stat(ctx, virtualHome+"/empty.txt")
	if err != nil || info.Size != 0 {
		t.Fatalf("零字节文件状态 err=%v info=%+v", err, info)
	}

	w, err = ufs.Create(ctx, virtualHome+"/rejected.txt", vfs.CreateOptions{Size: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("x")); !errs.IsCode(err, errs.CodeQuotaExceeded) {
		t.Fatalf("写入应被配额拒绝，实际 %v", err)
	}
	if err := w.Close(); !errs.IsCode(err, errs.CodeQuotaExceeded) {
		t.Fatalf("Close 应保留首次写入错误，实际 %v", err)
	}
	if _, err := ufs.Stat(ctx, virtualHome+"/rejected.txt"); !errs.IsCode(err, errs.CodeNotFound) {
		t.Fatalf("失败的新文件必须清理，实际 %v", err)
	}
	assertNoStages(t, filepath.Join(app.Cfg.Storage.Root, "home", user.Username))
}

func TestCopyRechecksNestedMountAndRollsBack(t *testing.T) {
	app := coretest.New(t)
	ctx := context.Background()
	user := createUser(t, app, "copy-user")
	ufs := app.VFS.For(ctx, vfs.NewPrincipal(user, nil), vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	virtualHome := "/home/" + user.Username
	writeText(t, ufs, virtualHome+"/source/00-first.txt", "first")
	writeText(t, ufs, virtualHome+"/source/zz-blocked/file.txt", "blocked")

	storage, err := app.Store.PrimaryStorage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := app.VFS.Backend(ctx, storage.ID)
	if err != nil {
		t.Fatal(err)
	}
	nestedRoot := filepath.Join("test-nested", user.Username)
	if err := os.MkdirAll(filepath.Join(app.Cfg.Storage.Root, nestedRoot), 0o750); err != nil {
		t.Fatal(err)
	}
	app.VFS.AddMountResolver("security-test", func(context.Context, *vfs.Principal) ([]vfs.MountView, error) {
		return []vfs.MountView{{
			Key:      "home/" + user.Username + "/dest/zz-blocked",
			Kind:     store.MountCustom,
			Root:     filepath.ToSlash(nestedRoot),
			Backend:  raw,
			ReadOnly: true,
		}}, nil
	})
	ufs = app.VFS.For(ctx, vfs.NewPrincipal(user, nil), vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	nested, err := ufs.Resolve(ctx, virtualHome+"/dest/zz-blocked")
	if err != nil || nested.Mount == nil || !nested.Mount.ReadOnly {
		t.Fatalf("嵌套挂载解析失败: resolved=%+v err=%v", nested, err)
	}

	err = ufs.Copy(ctx, virtualHome+"/source", virtualHome+"/dest", vfs.CopyOptions{})
	if !errs.IsCode(err, errs.CodeReadOnly) && !errs.IsCode(err, errs.CodePermissionDenied) && !errs.IsCode(err, errs.CodeForbidden) {
		t.Fatalf("嵌套只读挂载必须阻止 Copy，实际 %v", err)
	}
	if _, err := os.Stat(filepath.Join(app.Cfg.Storage.Root, "home", user.Username, "dest")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Copy 失败后必须回滚新建目标，实际 %v", err)
	}
}

func TestCopyUsesUploadValidators(t *testing.T) {
	app := coretest.New(t)
	ctx := context.Background()
	user := createUser(t, app, "copy-validator")
	ufs := app.VFS.For(ctx, vfs.NewPrincipal(user, nil), vfs.ReqMeta{Protocol: vfs.ProtoTask})
	home := "/home/" + user.Username
	writeText(t, ufs, home+"/source.txt", "copy-content")
	called := false
	app.VFS.AddUploadValidator(func(_ context.Context, candidate vfs.UploadCandidate) error {
		called = true
		r, err := candidate.Open(context.Background())
		if err != nil {
			return err
		}
		defer r.Close()
		data, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		if string(data) != "copy-content" {
			t.Fatalf("Copy 候选内容=%q", data)
		}
		return nil
	})
	app.VFS.AddUploadValidator(disabledUploadValidator{})
	if _, err := ufs.OpenWriter(ctx, home+"/blocked.txt", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0); !errs.IsCode(err, errs.CodeNotSupported) {
		t.Fatalf("启用与禁用 validator 混合时 OpenWriter 必须 fail closed，实际 %v", err)
	}
	if err := ufs.Copy(ctx, home+"/source.txt", home+"/dest.txt", vfs.CopyOptions{}); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("Copy 必须通过 Create 上传候选检查")
	}
}

func TestLocalRejectsStagingNamesWithoutTrustedContext(t *testing.T) {
	app := coretest.New(t)
	ctx := context.Background()
	user := createUser(t, app, "stage-guard")
	ufs := app.VFS.For(ctx, vfs.NewPrincipal(user, nil), vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	home := "/home/" + user.Username
	writeText(t, ufs, home+"/visible.txt", "visible")

	resolved, err := ufs.Resolve(ctx, home+"/visible.txt")
	if err != nil {
		t.Fatal(err)
	}
	raw := resolved.Mount.StorageBackend
	if raw == nil {
		t.Fatal("缺少 storage backend")
	}
	stage := filepath.ToSlash(filepath.Join(filepath.Dir(resolved.BackendPath), ".filebrowser-upload-forged"))
	if _, err := raw.OpenWriter(ctx, stage, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0); !errs.IsCode(err, errs.CodeForbidden) {
		t.Fatalf("raw Local.OpenWriter 必须拒绝隐藏 stage，实际 %v", err)
	}
	if _, err := raw.Stat(ctx, stage); !errs.IsCode(err, errs.CodeForbidden) {
		t.Fatalf("raw Local.Stat 必须拒绝隐藏 stage，实际 %v", err)
	}
	upperStage := filepath.ToSlash(filepath.Join(filepath.Dir(resolved.BackendPath), ".FILEBROWSER-UPLOAD-forged"))
	if _, err := raw.OpenWriter(ctx, upperStage, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0); !errs.IsCode(err, errs.CodeForbidden) {
		t.Fatalf("大小写变体 stage 也必须拒绝，实际 %v", err)
	}
	if _, err := raw.ReadDir(ctx, filepath.ToSlash(filepath.Dir(resolved.BackendPath))); err != nil {
		t.Fatalf("普通目录读取失败: %v", err)
	}
}

func TestRestoreFromTrashRevalidatesTargetAndIsNoReplace(t *testing.T) {
	app := coretest.New(t)
	ctx := context.Background()
	alice := createUser(t, app, "restore-alice")
	bob := createUser(t, app, "restore-bob")
	aliceFS := app.VFS.For(ctx, vfs.NewPrincipal(alice, nil), vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	bobFS := app.VFS.For(ctx, vfs.NewPrincipal(bob, nil), vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	aliceHome := "/home/" + alice.Username
	bobHome := "/home/" + bob.Username
	writeText(t, aliceFS, aliceHome+"/report.txt", "report")
	writeText(t, bobFS, bobHome+"/secret.txt", "bob-secret")

	storage, err := app.Store.PrimaryStorage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := app.VFS.Backend(ctx, storage.ID)
	if err != nil {
		t.Fatal(err)
	}
	trashDir := filepath.ToSlash(filepath.Join(".fb-trash", "1", "restore-test"))
	if err := raw.MkdirAll(ctx, trashDir); err != nil {
		t.Fatal(err)
	}
	source := filepath.ToSlash(filepath.Join(trashDir, "report.txt"))
	if err := raw.Rename(ctx, filepath.ToSlash(filepath.Join("home", alice.Username, "report.txt")), source); err != nil {
		t.Fatal(err)
	}
	resolved, err := aliceFS.Resolve(ctx, aliceHome+"/report.txt")
	if err != nil {
		t.Fatal(err)
	}
	mountRoot := resolved.Mount.Root
	req := vfs.TrashRestoreRequest{
		Principal: vfs.NewPrincipal(alice, nil), Meta: vfs.ReqMeta{Protocol: vfs.ProtoHTTP},
		StorageID: storage.ID, MountKey: resolved.Mount.Key, MountRoot: mountRoot,
		Source: source, VirtualPath: aliceHome + "/report.txt",
	}
	if err := app.VFS.RestoreFromTrash(ctx, req); err != nil {
		t.Fatalf("合法恢复失败: %v", err)
	}
	readAndClose(t, aliceFS, aliceHome+"/report.txt", "report")

	if err := raw.Rename(ctx, filepath.ToSlash(filepath.Join("home", alice.Username, "report.txt")), source); err != nil {
		t.Fatal(err)
	}
	writeText(t, aliceFS, aliceHome+"/report.txt", "winner")
	if err := app.VFS.RestoreFromTrash(ctx, req); !errs.IsCode(err, errs.CodeAlreadyExists) {
		t.Fatalf("恢复不得覆盖已存在目标，实际 %v", err)
	}
	readAndClose(t, aliceFS, aliceHome+"/report.txt", "winner")

	crossReq := req
	crossReq.VirtualPath = bobHome + "/stolen.txt"
	if err := app.VFS.RestoreFromTrash(ctx, crossReq); !errs.IsCode(err, errs.CodeForbidden) && !errs.IsCode(err, errs.CodeNotFound) {
		t.Fatalf("恢复不得跨挂载绑定，实际 %v", err)
	}
	if _, err := bobFS.Stat(ctx, bobHome+"/stolen.txt"); !errs.IsCode(err, errs.CodeNotFound) {
		t.Fatalf("跨用户恢复留下目标: %v", err)
	}
	scoped := scopedPrincipal(alice, aliceHome+"/scope", vfs.PermAll, false)
	scopedReq := req
	scopedReq.Principal = scoped
	scopedReq.VirtualPath = "/escape.txt"
	if err := app.VFS.RestoreFromTrash(ctx, scopedReq); !errs.IsCode(err, errs.CodeForbidden) && !errs.IsCode(err, errs.CodeNotFound) {
		t.Fatalf("Scope 恢复不得回到 Scope 外，实际 %v", err)
	}

	admin := *alice
	admin.ID = alice.ID + bob.ID + 1000
	admin.Username = "restore-admin"
	admin.Role = store.RoleAdmin
	adminReq := req
	adminReq.Principal = vfs.NewPrincipal(&admin, nil)
	adminReq.Owner = vfs.NewPrincipal(alice, nil)
	if err := app.VFS.RestoreFromTrash(ctx, adminReq); !errs.IsCode(err, errs.CodeAlreadyExists) {
		t.Fatalf("管理员应仅能按原属主边界执行恢复，实际 %v", err)
	}
}

type disabledUploadValidator struct{}

func (disabledUploadValidator) UploadValidationEnabled() bool { return false }
func (disabledUploadValidator) ValidateUpload(context.Context, vfs.UploadCandidate) error {
	panic("disabled validator must not run")
}

type zeroByteQuota struct{}

func (zeroByteQuota) CheckWrite(_ context.Context, req vfs.QuotaRequest) (int64, error) {
	return 0, nil
}

func createUser(t *testing.T, app *core.App, username string) *store.User {
	t.Helper()
	user := &store.User{Username: username, Role: store.RoleUser, Status: store.StatusActive, Permissions: "*"}
	if err := app.Store.CreateUser(context.Background(), user); err != nil {
		t.Fatal(err)
	}
	return user
}

func scopedPrincipal(user *store.User, root string, perms vfs.Perm, readOnly bool) *vfs.Principal {
	p := vfs.NewPrincipal(user, nil)
	p.Scope = &vfs.Scope{Root: root, Perms: perms, ReadOnly: readOnly, ShareID: "test-share"}
	return p
}

func writeText(t *testing.T, ufs vfs.UserFS, name, content string) {
	t.Helper()
	w, err := ufs.Create(context.Background(), name, vfs.CreateOptions{Overwrite: true, Size: int64(len(content)), MkdirAll: true})
	if err != nil {
		t.Fatalf("创建 %s: %v", name, err)
	}
	if _, err := w.Write([]byte(content)); err != nil {
		t.Fatalf("写入 %s: %v", name, err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("关闭 %s: %v", name, err)
	}
}

func readAndClose(t *testing.T, ufs vfs.UserFS, name, want string) {
	t.Helper()
	r, err := ufs.Open(context.Background(), name)
	if err != nil {
		t.Fatalf("打开 %s: %v", name, err)
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, []byte(want)) {
		t.Fatalf("%s 内容=%q want=%q", name, data, want)
	}
}

func assertNoStages(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".filebrowser-upload-") {
			t.Fatalf("暂存文件残留: %s", entry.Name())
		}
	}
}

func assertMode(t *testing.T, got fs.FileMode, perm fs.FileMode, setgid bool) {
	t.Helper()
	if got.Perm() != perm {
		t.Fatalf("mode=%v want=%04o", got, perm)
	}
	if (got&fs.ModeSetgid != 0) != setgid {
		t.Fatalf("setgid=%v want=%v mode=%v", got&fs.ModeSetgid != 0, setgid, got)
	}
}

type partialDeleteBackend struct {
	vfs.Backend
	root      string
	failPath  string
	deleteErr error
}

func (b *partialDeleteBackend) Capabilities() vfs.Caps {
	return vfs.Caps{}
}

func (b *partialDeleteBackend) PublishNoReplace(_ context.Context, from, to string) error {
	from = filepath.Join(b.root, from)
	if err := os.Link(from, filepath.Join(b.root, to)); err != nil {
		return err
	}
	return os.Remove(from)
}

func (b *partialDeleteBackend) RemoveAll(ctx context.Context, name string) error {
	if name != b.failPath {
		return b.Backend.RemoveAll(ctx, name)
	}
	if err := b.Backend.Remove(ctx, name+"/first.txt"); err != nil {
		return err
	}
	return b.deleteErr
}

func TestRenamePreservesCompleteCopyAfterPartialSourceDelete(t *testing.T) {
	app := coretest.New(t)
	ctx := context.Background()
	user := createUser(t, app, "rename")
	storage, err := app.Store.PrimaryStorage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := app.VFS.Backend(ctx, storage.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.MkdirAll(ctx, "rename-test"); err != nil {
		t.Fatal(err)
	}
	backend := &partialDeleteBackend{
		Backend: raw, root: app.Cfg.Storage.Root, failPath: "rename-test/source", deleteErr: errors.New("injected partial source deletion"),
	}
	app.VFS.AddMountResolver("rename-test", func(context.Context, *vfs.Principal) ([]vfs.MountView, error) {
		return []vfs.MountView{{Key: "rename-test", Kind: store.MountCustom, Root: ".", Backend: backend}}, nil
	})
	ufs := app.VFS.For(ctx, vfs.NewPrincipal(user, nil), vfs.ReqMeta{Protocol: vfs.ProtoHTTP})
	const source = "/rename-test/rename-test/source"
	const target = "/rename-test/rename-test/target"
	writeText(t, ufs, source+"/first.txt", "first")
	writeText(t, ufs, source+"/nested/second.txt", "second")

	err = ufs.Rename(ctx, source, target)
	if !errors.Is(err, backend.deleteErr) {
		t.Fatalf("rename error = %v, want injected delete error", err)
	}
	if _, err := ufs.Stat(ctx, source+"/first.txt"); !errs.IsCode(err, errs.CodeNotFound) {
		t.Fatalf("first source file should have been deleted, got %v", err)
	}
	readAndClose(t, ufs, source+"/nested/second.txt", "second")
	readAndClose(t, ufs, target+"/first.txt", "first")
	readAndClose(t, ufs, target+"/nested/second.txt", "second")
	if response := errs.As(err); !strings.Contains(response.Message, source) || !strings.Contains(response.Message, target) {
		t.Fatalf("rename error should identify both paths, got %q", response.Message)
	}
	if err := ufs.Rename(ctx, source, target); !errs.IsCode(err, errs.CodeAlreadyExists) {
		t.Fatalf("retry should preserve the completed destination, got %v", err)
	}
}
