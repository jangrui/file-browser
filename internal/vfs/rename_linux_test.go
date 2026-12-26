//go:build linux

package vfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"golang.org/x/sys/unix"

	"filebrowser/internal/core/errs"
)

func TestRenameNoReplaceUnsupportedFallbackBranches(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		name      string
		renameErr error
	}{
		{name: "EINVAL", renameErr: unix.EINVAL},
		{name: "EOPNOTSUPP", renameErr: unix.EOPNOTSUPP},
		{name: "ENOSYS", renameErr: unix.ENOSYS},
	} {
		t.Run("file_success_"+tc.name, func(t *testing.T) {
			var calls []string
			ops := renameOps{
				renameat2: func(_ int, _ string, _ int, _ string, flags uint) error {
					if flags != unix.RENAME_NOREPLACE {
						t.Fatalf("flags=%d, want RENAME_NOREPLACE", flags)
					}
					calls = append(calls, "renameat2")
					return tc.renameErr
				},
				fstatat: func(_ int, _ string, st *unix.Stat_t, flags int) error {
					if flags != unix.AT_SYMLINK_NOFOLLOW {
						t.Fatalf("fstatat flags=%d, want AT_SYMLINK_NOFOLLOW", flags)
					}
					st.Mode = unix.S_IFREG | 0o644
					calls = append(calls, "fstatat")
					return nil
				},
				linkat: func(_ int, oldName string, _ int, newName string, flags int) error {
					if flags != 0 || oldName != "src" || newName != "dst" {
						t.Fatalf("unexpected linkat args: %q -> %q flags=%d", oldName, newName, flags)
					}
					calls = append(calls, "linkat")
					return nil
				},
				unlinkat: func(_ int, name string, flags int) error {
					if flags != 0 || name != "src" {
						t.Fatalf("unexpected unlinkat args: %q flags=%d", name, flags)
					}
					calls = append(calls, "unlinkat")
					return nil
				},
				renameat: func(int, string, int, string) error {
					t.Fatal("non-directory fallback must not call renameat")
					return nil
				},
			}
			if err := renameNoReplaceWithOps(ctx, 1, "src", 2, "dst", ops); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			want := []string{"renameat2", "fstatat", "linkat", "unlinkat"}
			if !reflect.DeepEqual(calls, want) {
				t.Fatalf("calls=%v, want %v", calls, want)
			}
		})
	}

	t.Run("native_eexist_does_not_fallback", func(t *testing.T) {
		ops := renameOps{
			renameat2: func(int, string, int, string, uint) error { return unix.EEXIST },
			fstatat: func(int, string, *unix.Stat_t, int) error {
				t.Fatal("EEXIST must not trigger fallback")
				return nil
			},
		}
		err := renameNoReplaceWithOps(ctx, 1, "src", 2, "dst", ops)
		if !errs.IsCode(err, errs.CodeAlreadyExists) {
			t.Fatalf("err=%v, want already_exists", err)
		}
	})

	t.Run("native_success_does_not_fallback", func(t *testing.T) {
		ops := renameOps{
			renameat2: func(_ int, _ string, _ int, _ string, flags uint) error {
				if flags != unix.RENAME_NOREPLACE {
					t.Fatalf("flags=%d, want RENAME_NOREPLACE", flags)
				}
				return nil
			},
			fstatat: func(int, string, *unix.Stat_t, int) error {
				t.Fatal("success must not trigger fallback")
				return nil
			},
		}
		if err := renameNoReplaceWithOps(ctx, 1, "src", 2, "dst", ops); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("file_link_exists_keeps_source", func(t *testing.T) {
		ops := renameOps{
			renameat2: func(int, string, int, string, uint) error { return unix.EINVAL },
			fstatat: func(_ int, _ string, st *unix.Stat_t, _ int) error {
				st.Mode = unix.S_IFREG | 0o644
				return nil
			},
			linkat: func(int, string, int, string, int) error { return unix.EEXIST },
			unlinkat: func(int, string, int) error {
				t.Fatal("must not unlink source when target exists")
				return nil
			},
		}
		err := renameNoReplaceWithOps(ctx, 1, "src", 2, "dst", ops)
		if !errs.IsCode(err, errs.CodeAlreadyExists) {
			t.Fatalf("err=%v, want already_exists", err)
		}
	})

	t.Run("file_link_error_never_falls_back_to_overwrite", func(t *testing.T) {
		ops := renameOps{
			renameat2: func(int, string, int, string, uint) error { return unix.EINVAL },
			fstatat: func(_ int, _ string, st *unix.Stat_t, _ int) error {
				st.Mode = unix.S_IFREG | 0o644
				return nil
			},
			linkat: func(int, string, int, string, int) error { return unix.EPERM },
			renameat: func(int, string, int, string) error {
				t.Fatal("must not call renameat when linkat fails")
				return nil
			},
			unlinkat: func(int, string, int) error {
				t.Fatal("must not unlink source when linkat fails")
				return nil
			},
		}
		err := renameNoReplaceWithOps(ctx, 1, "src", 2, "dst", ops)
		if err == nil {
			t.Fatal("expected error when linkat returns EPERM")
		}
	})

	t.Run("file_unlink_error_rolls_back_target", func(t *testing.T) {
		var unlinked []string
		ops := renameOps{
			renameat2: func(int, string, int, string, uint) error { return unix.EINVAL },
			fstatat: func(_ int, _ string, st *unix.Stat_t, _ int) error {
				st.Mode = unix.S_IFREG | 0o644
				return nil
			},
			linkat: func(int, string, int, string, int) error { return nil },
			unlinkat: func(dirfd int, name string, _ int) error {
				unlinked = append(unlinked, name)
				if dirfd == 1 && name == "src" {
					return unix.EACCES
				}
				return nil
			},
		}
		err := renameNoReplaceWithOps(ctx, 1, "src", 2, "dst", ops)
		if err == nil {
			t.Fatal("expected error when unlinkat fails")
		}
		want := []string{"src", "dst"}
		if !reflect.DeepEqual(unlinked, want) {
			t.Fatalf("unlinked=%v, want %v", unlinked, want)
		}
	})

	t.Run("dir_success", func(t *testing.T) {
		var calls []string
		ops := renameOps{
			renameat2: func(int, string, int, string, uint) error {
				calls = append(calls, "renameat2")
				return unix.EINVAL
			},
			fstatat: func(dirfd int, name string, st *unix.Stat_t, flags int) error {
				if flags != unix.AT_SYMLINK_NOFOLLOW {
					t.Fatalf("fstatat flags=%d, want AT_SYMLINK_NOFOLLOW", flags)
				}
				if dirfd == 1 && name == "src" {
					calls = append(calls, "fstatat_src")
					st.Mode = unix.S_IFDIR | 0o755
					return nil
				}
				calls = append(calls, "fstatat_dst")
				return unix.ENOENT
			},
			renameat: func(oldfd int, oldName string, newfd int, newName string) error {
				if oldfd != 1 || oldName != "src" || newfd != 2 || newName != "dst" {
					t.Fatalf("unexpected renameat args")
				}
				calls = append(calls, "renameat")
				return nil
			},
		}
		if err := renameNoReplaceWithOps(ctx, 1, "src", 2, "dst", ops); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []string{"renameat2", "fstatat_src", "fstatat_dst", "renameat"}
		if !reflect.DeepEqual(calls, want) {
			t.Fatalf("calls=%v, want %v", calls, want)
		}
	})

	t.Run("dir_target_exists", func(t *testing.T) {
		ops := renameOps{
			renameat2: func(int, string, int, string, uint) error { return unix.EINVAL },
			fstatat: func(dirfd int, _ string, st *unix.Stat_t, _ int) error {
				if dirfd == 1 {
					st.Mode = unix.S_IFDIR | 0o755
				}
				return nil
			},
			renameat: func(int, string, int, string) error {
				t.Fatal("must not call renameat when destination exists")
				return nil
			},
		}
		err := renameNoReplaceWithOps(ctx, 1, "src", 2, "dst", ops)
		if !errs.IsCode(err, errs.CodeAlreadyExists) {
			t.Fatalf("err=%v, want already_exists", err)
		}
	})

	t.Run("dir_target_race_errors_map_to_already_exists", func(t *testing.T) {
		for _, raceErr := range []error{unix.EEXIST, unix.ENOTEMPTY, unix.ENOTDIR} {
			ops := renameOps{
				renameat2: func(int, string, int, string, uint) error { return unix.EINVAL },
				fstatat: func(dirfd int, _ string, st *unix.Stat_t, _ int) error {
					if dirfd == 1 {
						st.Mode = unix.S_IFDIR | 0o755
						return nil
					}
					return unix.ENOENT
				},
				renameat: func(int, string, int, string) error { return raceErr },
			}
			err := renameNoReplaceWithOps(ctx, 1, "src", 2, "dst", ops)
			if !errs.IsCode(err, errs.CodeAlreadyExists) {
				t.Fatalf("raceErr=%v -> err=%v, want already_exists", raceErr, err)
			}
		}
	})
}

func TestRenameNoReplaceFallbackOnRealFilesystem(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	dstDir := filepath.Join(tmp, "dst")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	srcFD, err := unix.Open(srcDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(srcFD)
	dstFD, err := unix.Open(dstDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(dstFD)

	// 强制触发回退分支（模拟 NFSv4.2 返回 EINVAL）
	forcedOps := defaultRenameOps
	forcedOps.renameat2 = func(int, string, int, string, uint) error { return unix.EINVAL }

	// 1. 普通文件：成功移动且不覆盖已有目标
	if err := os.WriteFile(filepath.Join(srcDir, "a.txt"), []byte("from-trash"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := renameNoReplaceWithOps(ctx, srcFD, "a.txt", dstFD, "a.txt", forcedOps); err != nil {
		t.Fatalf("fallback file restore failed: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dstDir, "a.txt")); err != nil || string(got) != "from-trash" {
		t.Fatalf("restored file=%q err=%v", got, err)
	}
	if _, err := os.Lstat(filepath.Join(srcDir, "a.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source file still exists: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "a.txt"), []byte("loser"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := renameNoReplaceWithOps(ctx, srcFD, "a.txt", dstFD, "a.txt", forcedOps); !errs.IsCode(err, errs.CodeAlreadyExists) {
		t.Fatalf("overwrite must fail with already_exists, got %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dstDir, "a.txt")); err != nil || string(got) != "from-trash" {
		t.Fatalf("winner corrupted: %q err=%v", got, err)
	}

	// 2. 符号链接（含悬空符号链接）：不跟随且不覆盖
	if err := os.Symlink("/nonexistent/target", filepath.Join(srcDir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := renameNoReplaceWithOps(ctx, srcFD, "link", dstFD, "link", forcedOps); err != nil {
		t.Fatalf("fallback symlink restore failed: %v", err)
	}
	if target, err := os.Readlink(filepath.Join(dstDir, "link")); err != nil || target != "/nonexistent/target" {
		t.Fatalf("symlink target=%q err=%v", target, err)
	}
	if err := os.Symlink("/other", filepath.Join(srcDir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := renameNoReplaceWithOps(ctx, srcFD, "link", dstFD, "link", forcedOps); !errs.IsCode(err, errs.CodeAlreadyExists) {
		t.Fatalf("symlink overwrite must fail with already_exists, got %v", err)
	}

	// 3. 目录：成功移动且不覆盖已有空目录
	if err := os.MkdirAll(filepath.Join(srcDir, "dir", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "dir", "nested", "f.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := renameNoReplaceWithOps(ctx, srcFD, "dir", dstFD, "dir", forcedOps); err != nil {
		t.Fatalf("fallback dir restore failed: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dstDir, "dir", "nested", "f.txt")); err != nil || string(got) != "ok" {
		t.Fatalf("restored dir file=%q err=%v", got, err)
	}
	if err := os.Mkdir(filepath.Join(srcDir, "empty-src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dstDir, "empty-dst"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := renameNoReplaceWithOps(ctx, srcFD, "empty-src", dstFD, "empty-dst", forcedOps); !errs.IsCode(err, errs.CodeAlreadyExists) {
		t.Fatalf("empty dir overwrite must fail with already_exists, got %v", err)
	}
}
