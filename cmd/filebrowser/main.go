// Command filebrowser 提供 File Browser 服务、版本信息和管理员命令。
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"filebrowser/internal/auth"
	"filebrowser/internal/core"
	"filebrowser/internal/core/config"
	"filebrowser/internal/core/httpx"
	"filebrowser/internal/httpapi"
	"filebrowser/internal/modules/all"
	"filebrowser/internal/store"
	"filebrowser/web"
	"net/http"
)

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "filebrowser:", err)
		os.Exit(1)
	}
}

func run(args []string, in io.Reader, out io.Writer) error {
	command := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		command, args = args[0], args[1:]
	}
	if command == "version" {
		fmt.Fprintln(out, core.Version)
		return nil
	}
	if command == "help" {
		usage(out)
		return nil
	}
	if command == "admin" {
		if len(args) == 0 || args[0] != "create" {
			return errors.New("用法: filebrowser admin create --username admin --password-stdin [--config config.yaml]")
		}
		args = args[1:]
	} else if command != "serve" {
		return fmt.Errorf("未知命令 %q，运行 filebrowser help 查看用法", command)
	}
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(out)
	cfgPath := flags.String("config", "", "YAML 配置路径")
	dataDir := flags.String("data-dir", "", "应用数据目录")
	storageRoot := flags.String("storage-root", "", "共享文件存储根目录")
	listen := flags.String("listen", "", "HTTP 监听地址")
	username := flags.String("username", "admin", "管理员用户名")
	passwordStdin := flags.Bool("password-stdin", false, "从标准输入读取一行密码")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("多余参数: %s", strings.Join(flags.Args(), " "))
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if *dataDir != "" {
		cfg.DataDir = *dataDir
		if cfg.DB.Driver == "sqlite" && *cfgPath == "" && os.Getenv("FB_DB_DSN") == "" {
			cfg.DB.DSN = ""
		}
		if *cfgPath == "" && os.Getenv("FB_UPLOAD_TEMP_DIR") == "" {
			cfg.Upload.TempDir = ""
		}
	}
	if *storageRoot != "" {
		cfg.Storage.Root = *storageRoot
	}
	if *listen != "" {
		cfg.Server.HTTP.Listen = *listen
	}
	if err := cfg.Normalize(); err != nil {
		return err
	}
	level := slog.LevelInfo
	if err := level.UnmarshalText([]byte(cfg.Log.Level)); err != nil {
		return fmt.Errorf("日志级别无效: %w", err)
	}
	opts := &slog.HandlerOptions{Level: level}
	if cfg.Log.Format == "text" {
		slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, opts)))
	} else {
		slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, opts)))
	}
	a, err := core.New(context.Background(), cfg)
	if err != nil {
		return err
	}
	if command == "admin" {
		defer closeApp(a)
		pw := os.Getenv("FB_ADMIN_PASSWORD")
		if *passwordStdin {
			scanner := bufio.NewScanner(io.LimitReader(in, 4097))
			if !scanner.Scan() {
				return errors.New("未读取到密码")
			}
			pw = scanner.Text()
		}
		if pw == "" {
			return errors.New("请设置 FB_ADMIN_PASSWORD 或使用 --password-stdin；不提供默认密码")
		}
		if err := createAdmin(a, *username, pw); err != nil {
			return err
		}
		fmt.Fprintf(out, "管理员 %s 已创建。\n", *username)
		return nil
	}
	if pw := os.Getenv("FB_ADMIN_PASSWORD"); pw != "" {
		_, err := a.Locker.WithLock(context.Background(), "admin.bootstrap", 30*time.Second, func(ctx context.Context) error {
			n, err := a.Store.CountUsers(ctx)
			if err != nil {
				return err
			}
			if n != 0 {
				return nil
			}
			name := os.Getenv("FB_ADMIN_USERNAME")
			if name == "" {
				name = "admin"
			}
			if err := createAdmin(a, name, pw); err != nil {
				return err
			}
			a.Log.Info("已初始化管理员", "username", name)
			return nil
		})
		if err != nil {
			closeApp(a)
			return err
		}
	}
	a.Register(httpapi.New())
	a.Register(all.Modules()...)
	if err := a.Init(); err != nil {
		closeApp(a)
		return err
	}
	a.Router.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := a.DB.WithContext(r.Context()).Exec("SELECT 1").Error; err != nil {
			httpx.JSON(w, 503, map[string]string{"status": "unavailable"})
			return
		}
		if audit, ok := a.Service("audit"); ok {
			if health, ok := audit.(interface{ Healthy() bool }); ok && !health.Healthy() {
				httpx.JSON(w, 503, map[string]string{"status": "unavailable"})
				return
			}
		}
		httpx.OK(w, map[string]string{"status": "ok"})
	})
	a.Router.Get("/readyz", func(w http.ResponseWriter, r *http.Request) { httpx.OK(w, map[string]string{"status": "ready"}) })
	a.Router.Handle("/*", web.Handler())
	return a.Run(context.Background())
}

func createAdmin(a *core.App, username, password string) error {
	if err := auth.ValidateUsername(username); err != nil {
		return err
	}
	if err := auth.ValidatePasswordStrength(password, auth.MinPasswordLen); err != nil {
		return err
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		return err
	}
	return a.Store.CreateUser(context.Background(), &store.User{Username: username, DisplayName: username, PasswordHash: hash, Role: store.RoleAdmin, Status: store.StatusActive, Source: store.SourceLocal, Permissions: "*"})
}

func closeApp(a *core.App) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.Stop(ctx); err != nil {
		slog.Warn("关闭应用失败", "error", err)
	}
}

func usage(w io.Writer) {
	fmt.Fprintln(w, `FileBrowser 文件管理服务

filebrowser serve [--config config.yaml] [--data-dir ./data] [--storage-root /data] [--listen :8080]
filebrowser admin create --username admin --password-stdin [--config config.yaml]
filebrowser version

配置可用 FB_ 前缀环境变量覆盖。首次启动可通过 FB_ADMIN_PASSWORD 初始化管理员。`)
}
