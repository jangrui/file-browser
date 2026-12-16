# 测试指南

File Browser 的自动测试覆盖构建、身份认证、路径隔离、文件操作、权限边界、上传、任务、分享、协议和内容处理。外部服务集成需要真实环境验证。

## 基础检查

首次检出后构建前端资源：

```sh
make web-build
```

常用检查命令：

```sh
go test ./...
go vet ./...
npm --prefix web run build
make check
```

`make check` 会运行 `go vet`、全量 Go 测试、前端生产构建、Helm lint 和 Compose 配置检查。

## 文档和静态检查

修改文档时核对相对链接和示例命令，并运行：

```sh
git diff --check
```

修改 Go 代码后运行 `gofmt`。修改前端代码后运行 `npm --prefix web run build`，并使用最新构建验证受影响的浏览器流程。

## 容器与后端集成

以下脚本会创建临时容器、测试账号或测试数据，请在隔离环境运行。

| 脚本 | 检查内容 | 环境变量 |
| --- | --- | --- |
| `scripts/test_container.py` | 实际应用镜像、HTTP 文件流程和容器内 POSIX 属主 | `FB_TEST_IMAGE` |
| `scripts/test_postgres.py` | 一次性 PostgreSQL 中的多实例上传和任务状态 | Docker |
| `scripts/test_s3.py` | 一次性 RustFS 中的 S3 流式上传、Range、重命名和发布 | `FB_TEST_S3_IMAGE` |

例如：

```sh
FB_TEST_IMAGE=file-browser:local python3 scripts/test_container.py
python3 scripts/test_postgres.py
python3 scripts/test_s3.py
```

## 协议与测试集群脚本

这些脚本面向隔离的测试集群，默认凭据文件位于 `.runtime/k3s/credentials.json`，不要提交到仓库。

- `scripts/test_k3s.py`：通过 TUS 验证大文件传输、跨副本续传和完整性。
- `scripts/test_k3s_exchange.py`：验证源实例与目标实例之间的文件归集、版本和校验回执，使用 `--help` 查看参数。
- `scripts/probe_protocols.go`：验证 SFTP 和 WebDAV 的读写与权限边界，需要传入 `--base-url`、`--sftp` 和 `--credentials`。
- `scripts/test_browser_k3s.js`：使用 Playwright 验证登录、文件操作和界面流程，通过 `FB_K3S_BASE_URL` 指定测试端点。
- `scripts/configure_authentik.py`：为隔离测试环境创建 Authentik 测试应用和用户组，需要传入 `--app-url` 和凭据文件。

## 需要外部环境的验证

以下集成无法由模拟测试完全替代：

- OIDC：真实身份提供方的首次登录、声明映射、用户组映射、登出和禁用。
- 共享存储：外部进程与服务同时访问同一目录时的 UID/GID、权限和配额行为。
- 对象存储：真实 S3 兼容服务的大文件上传、失败恢复和凭据保护。
- 反向代理与 TLS：大文件上传、超时、分片续传和 Cookie 安全策略。
- 高可用：PostgreSQL 与共享存储下的副本切换、任务恢复和锁租约。
- 外部集成：SMTP、IMAP、ICAP、WOPI、Webhook 和在线编辑器的完整流程。
