# 架构说明

File Browser 是一个可自托管的文件管理服务。后端使用 Go 构建为单一二进制，前端使用 React 和 TypeScript 开发并嵌入二进制。服务提供浏览器工作台、HTTP API、TUS 断点续传、SFTP、WebDAV、分享、事件规则、内容处理和多副本协作能力。

## 设计原则

- **统一访问边界**：所有协议和后台任务通过 `UserFS` 访问用户文件，集中执行路径解析、权限、配额、事件和暂存发布规则。
- **模块化扩展**：功能模块通过 `core.Module` 注册，使用事件总线、设置存储、数据库锁和扩展点协作。
- **默认安全**：本地存储使用 `os.Root` 限制路径访问，上传先进入暂存区并完成校验，再以原子方式发布，禁止静默覆盖。
- **可单机运行，也可多副本部署**：单机可使用 SQLite，多副本使用 PostgreSQL、共享文件存储和共享上传暂存目录。

## 技术栈

| 层 | 选型 |
| --- | --- |
| 后端 | Go，模块名 `filebrowser` |
| HTTP | `github.com/go-chi/chi/v5` |
| 数据库 | GORM，SQLite 或 PostgreSQL |
| SFTP / WebDAV | `golang.org/x/crypto/ssh`、`github.com/pkg/sftp`、`golang.org/x/net/webdav` |
| 身份认证 | OIDC、本地账号、JWT 会话、TOTP、API Key |
| 对象存储 | `github.com/minio/minio-go/v7` |
| 压缩与归档 | 标准库与 `github.com/klauspost/compress` |
| 前端 | React 18、TypeScript、Vite、Ant Design、zustand、tus-js-client、CodeMirror |

具体版本以 `go.mod`、`web/package.json` 和 `Dockerfile` 为准。

## 目录结构

```text
cmd/filebrowser/                    服务入口、版本信息和管理员命令
internal/core/                   应用生命周期、配置、模块注册、事件总线、设置和错误
internal/store/                  数据库模型、迁移、分布式锁和基础查询
internal/auth/                   密码、本地登录、JWT 会话和外部身份绑定
internal/httpapi/                核心 HTTP API、认证中间件、文件读写和管理接口
internal/vfs/                    存储后端接口、本地存储、挂载解析、权限和 UserFS
internal/modules/                按功能拆分的模块
  tus/                           断点续传与后台发布
  tasks/                         复制、移动、删除、压缩、解压等后台任务
  s3fs/                          S3 兼容存储后端
  share/                         公开链接、账号共享与授权范围
  search/                        文件名搜索与最近路径
  trash/                         回收站
  quota/                         用户和用户组配额
  security/                      登录保护、IP 规则和限流
  oidc/                          OIDC 单点登录
  mfa/                           TOTP 与恢复码
  apikey/                        API Key
  audit/                         审计日志
  events/                        事件规则、动作和运行记录
  icap/                          ICAP 内容检查
  pgp/                           PGP 加解密
  wopi/                          WOPI Host
  imap/                          邮件附件入库
  sftpd/                         SFTP 服务
  webdav/                        WebDAV 服务
  cluster/                       节点心跳与配置同步
  dataexchange/                  跨实例文件归集与校验
web/                             React 前端工程
web/src/api/client.ts            前端 HTTP 请求封装
deploy/                          Compose、环境变量模板、Helm Chart 和示例配置
docs/                            架构、功能、运维与测试文档
scripts/                         本地预览、集成测试和联调脚本
```

## 领域模型

- **User**：账号标识、显示名、邮箱、密码哈希、角色、状态、数字 UID/GID、所属用户组、配额和权限位。
- **Group**：用户组，包含名称、显示名、GID、配额、成员关系和可选的管理员权限。
- **Storage**：存储后端实例，类型可以是 `local` 或 `s3`，配置中的敏感字段通过主密钥加密保存。
- **Mount**：用户可见的虚拟空间。按类型分为个人目录 `home`、用户组目录 `group`、公共目录 `public`、数据集 `dataset` 和自定义目录 `custom`。
- **虚拟路径**：统一格式为 `/<mount_key>/<rel...>`，例如 `/home/alice/docs` 或 `/groups/team/report.pdf`。多存储时，非主存储的挂载键使用 `<kind>@<storage_name>`。

## 核心接口

### 应用与模块

```go
type Module interface {
    Name() string
    Init(app *App) error
}

type App struct {
    Cfg      *Config
    DB       *gorm.DB
    Store    *store.Store
    VFS      *vfs.Manager
    Auth     *auth.Service
    Bus      *EventBus
    Settings *SettingsStore
    Locker   Locker
    Router   chi.Router
    Public   chi.Router
    API      chi.Router
    Admin    chi.Router
}
```

`Init` 用于注册路由、迁移模型、订阅事件和注册扩展点。需要常驻运行或延时启动的工作通过 `OnStart` 注册，并由应用生命周期统一取消和等待退出。

### 存储后端

```go
type Backend interface {
    Stat(ctx context.Context, name string) (FileInfo, error)
    ReadDir(ctx context.Context, name string) ([]FileInfo, error)
    Open(ctx context.Context, name string) (io.ReadSeekCloser, error)
    OpenWriter(ctx context.Context, name string, flag int, offset int64) (io.WriteCloser, error)
    Mkdir(ctx context.Context, name string) error
    MkdirAll(ctx context.Context, name string) error
    Remove(ctx context.Context, name string) error
    RemoveAll(ctx context.Context, name string) error
    Rename(ctx context.Context, oldname, newname string) error
    Chown(ctx context.Context, name string, uid, gid int) error
    Chtimes(ctx context.Context, name string, atime, mtime time.Time) error
    Capabilities() Caps
    Close() error
}
```

可选能力通过小接口声明，例如 `RealPather`、`Chmodder` 和 `NoReplacePublisher`。存储后端实现必须拒绝越出自身根目录的路径。

### UserFS

`UserFS` 是面向已认证主体的统一文件入口。它负责把虚拟路径解析为挂载和后端路径，并集中执行以下检查：

1. 路径清洗、符号链接边界和访问范围限制。
2. 挂载只读状态、用户权限位和受限主体的 Scope 限制。
3. 配额检查、事件发布和删除拦截。
4. 上传暂存、内容校验和无覆盖发布。
5. 在具备权限时设置文件属主和 POSIX 权限。

文件操作包括 `Stat`、`ReadDir`、`Open`、`Create`、`OpenWriter`、`Mkdir`、`MkdirAll`、`Remove`、`RemoveAll`、`Rename`、`Copy`、`Chown` 和 `Chtimes`。所有协议适配器都必须通过 `UserFS` 访问用户文件。

## 模块协作

- **事件总线**：同步 `pre-*` 钩子可以拒绝操作，异步事件用于审计、通知、搜索更新和自动化动作。
- **设置存储**：运行时配置保存在数据库，敏感值使用 AES-GCM 加密。普通设置支持变更通知。
- **分布式锁与租约**：数据库锁用于任务租约、配额更新、TUS 发布和 WebDAV 锁等需要跨副本互斥的场景。
- **扩展点**：模块通过 `App.Service` 暴露可选服务，其他模块通过接口调用，避免直接依赖具体实现。

## HTTP API 约定

- API 前缀为 `/api/v1`。成功响应直接返回 JSON 数据，列表响应为 `{ "items": [...], "total": n }`。
- 失败响应使用对应 HTTP 状态码和 `{ "error": { "code": "snake_case", "message": "可读说明" } }`。
- 认证方式包括 HttpOnly Cookie 会话、`Authorization: Bearer <token>` 和 `X-API-Key`。Cookie 认证的非 GET 请求必须携带 `X-Requested-With: XMLHttpRequest`。
- 文件路径放在查询参数或请求体中的 `path` 字段。时间使用 RFC3339，大小使用字节整数。
- 上传使用 multipart 或 TUS。异步发布完成后，调用方通过 `publication_status` 和 `content_sha256` 确认结果。

完整端点和模块 API 示意见 `internal/httpapi/README.md` 和各模块源码。

## 安全模型

- 本地存储使用 `os.Root`，配合路径清洗拒绝 `..` 和符号链接逃逸。
- 密码使用 Argon2id 哈希。JWT 密钥在首次启动时随机生成并持久化。
- S3 凭据、OIDC secret、SMTP 和 IMAP 密码等敏感配置使用主密钥加密。
- 上传和归档解压执行大小、文件数、路径和配额检查，防止压缩炸弹和路径穿越。
- 分享链接使用高熵随机令牌，可设置密码、过期时间、IP 规则、下载次数、邮箱验证和访问范围。
- 下载响应设置安全的 `Content-Disposition` 和 `X-Content-Type-Options: nosniff`。HTML、SVG 等主动内容默认不作为同源页面执行。
- 审计记录不可通过普通管理员接口删除，仅按保留策略清理。

## 多副本与升级

- 多副本部署使用 PostgreSQL，并共享 `/data`、`/uploads` 和相同的主密钥。
- 数据库锁和租约保证同一任务只被执行一次，并允许新的副本回收过期任务。
- 上传状态保存在数据库中，分片文件保存在共享临时目录，因此一个副本中断后可以由其他副本继续。
- 升级前备份数据库、主密钥和共享存储。涉及任务租约的升级应等待运行中任务结束或按运维文档执行停机升级。

## 添加模块

1. 在 `internal/modules/<name>` 中实现 `core.Module`。
2. 在 `Init` 中迁移模型并注册路由或扩展点，在 `OnStart` 中启动后台任务。
3. 通过 `App.UserFS` 访问用户文件，通过 `App.Settings` 读取可配置项。
4. 在 `internal/modules/all/all.go` 注册模块，并补充测试和文档。
