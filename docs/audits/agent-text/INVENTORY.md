# 智能体文本盘点

基线 `298fd73`。仓库没有 skills、cursor 规则和 `CLAUDE.md`。

分类代号：

- **删**：重复代码、类型、配置或另一份文档。
- **机**：可以由机制保证。括号外写明承担者。
- **判**：代码和检查表达不了的判断或运维事实。

## 清单

| 文件 | 字节 | 读者 | 删 | 机 | 判 |
| --- | ---: | --- | ---: | ---: | ---: |
| `AGENTS.md` | 2734 | 智能体 | 5 | 8 | 5 |
| `CONTRIBUTING.md` | 1717 | 贡献者与智能体 | 3 | 4 | 2 |
| `docs/ARCHITECTURE.md` | 9759 | 智能体与开发者 | 9 | 3 | 2 |
| `docs/TESTING.md` | 2924 | 智能体与开发者 | 3 | 1 | 3 |
| `internal/httpapi/README.md` | 1747 | 智能体与开发者 | 1 | 1 | 1 |
| `internal/modules/quota/README.md` | 1936 | 智能体与部署者 | 1 | 0 | 1 |
| `internal/modules/imap/README.md` | 1321 | 智能体与部署者 | 1 | 0 | 1 |
| `README.md` | 3318 | 使用者 | 1 | 1 | 1 |
| `SECURITY.md` | 1211 | 部署者与报告人 | 0 | 0 | 1 |
| `docs/FEATURES.md` | 3092 | 使用者 | 0 | 0 | 1 |
| `docs/OPERATIONS.md` | 6759 | 部署者 | 1 | 0 | 1 |
| `deploy/README.md` | 3120 | 部署者 | 0 | 1 | 1 |
| `deploy/examples/README.md` | 1307 | 部署者 | 0 | 0 | 1 |

13 份合计 40945 字节。计数是下文明细表中归入该类的行数，一行是一条陈述或一组同类陈述；标“删或机”的行两类各计一次。

## `AGENTS.md`

| 陈述 | 类 | 依据或承担者 |
| --- | --- | --- |
| 开始前运行 `git status`，保留已有改动 | 删 | 智能体运行时自带的行为 |
| 按任务阅读架构说明和实现，以源码为准 | 删 | 通用做法 |
| 提示和文档保持通用清晰 | 判 | |
| Go 使用 `gofmt` | 机 | `TestGofmt` |
| 前端保持 TypeScript 严格检查 | 机 | `TestTypeScriptStaysStrict` 与 `tsc -b` |
| 不提交真实站点名、内网地址、账号、凭据 | 机 | Gitleaks 与 `TestNoPrivateAddressesInDocsAndDeploy`，站点名和账号仍靠判断 |
| 不提交构建产物和运行数据 | 机 | `.gitignore` |
| 代码入口表 | 删 | 目录名和包注释 |
| 文件访问经 `UserFS` | 机 | `TestUserFilesGoThroughUserFS` 与 `vfs/types.go` 包注释 |
| `UserFS.Resolve` 保留挂载、范围和只读检查 | 删 | 类型与实现 |
| 写入保留暂存和校验，无覆盖发布原子 | 判 | |
| 改访问边界时验证拒绝路径 | 判 | |
| 模块经扩展点和事件总线交互 | 机 | `TestModulesDoNotImportEachOther` |
| 新增模块更新 `all.go` | 机 | `TestEveryModuleIsRegistered` |
| 前端请求沿用 `api/client.ts` | 机 | `TestFrontendRequestsGoThroughClient` |
| 多副本沿用数据库锁和共享暂存 | 判 | |
| 测试凭据经临时环境变量注入，日志脱敏 | 判 | 并入凭据一条 |
| 构建预览命令与验证命令表 | 删 | `Makefile` 与 CI 工作流 |

## `CONTRIBUTING.md`

| 陈述 | 类 | 依据或承担者 |
| --- | --- | --- |
| 改动聚焦，附复现步骤 | 判 | |
| Go 和 Node 版本位置 | 删 | `TestToolchainVersionsAgree` |
| 安装与常用检查命令 | 删 | `Makefile` |
| 集成脚本需隔离环境 | 删 | `docs/TESTING.md` 已有 |
| `gofmt`、TypeScript 严格、`UserFS`、模块注册 | 机 | `internal/archtest` |
| 示例使用保留地址，不写内网主机 | 机 | `TestNoPrivateAddressesInDocsAndDeploy` |
| 改命令和接口时核对源码与链接 | 机 | 链接部分由 `TestMarkdownRelativeLinks` |
| 提交前 `git diff --check` | 机 | CI 步骤 |
| PR 说明目的、影响、检查和未验证项 | 判 | |

## `docs/ARCHITECTURE.md`

| 段落 | 类 | 依据或承担者 |
| --- | --- | --- |
| 概述、技术栈 | 删 | `README.md`、`go.mod`、`package.json` |
| 设计原则之统一访问边界 | 机 | `TestUserFilesGoThroughUserFS` |
| 默认安全与多副本原则 | 判 | |
| 目录结构 | 删 | 已过时，漏了 `thumb` 模块 |
| 领域模型 | 删 | `internal/store/models.go` |
| `Module` 与 `App` 定义 | 删 | `internal/core/app.go`，抄本漏了 `Log` 字段 |
| `Backend` 接口 | 删 | `internal/vfs/types.go`，含同样的注释 |
| `UserFS` 职责与方法列表 | 删 | `vfs` 包注释与接口 |
| 事件总线、设置、锁、扩展点 | 删 | `bus`、`settings`、`store.Locker`、`App.Provide` 的类型和注释 |
| 响应与错误格式 | 机 | `httpx.List`、`errs.Error`、`TestResponsesUseHTTPX` |
| 认证方式与 CSRF 头 | 删 | 认证中间件及其测试 |
| 安全模型 | 删 | 实现与测试；审计不可删一条为判 |
| 升级前备份、任务租约停机升级 | 判 | `docs/OPERATIONS.md` 已有 |
| 添加模块四步 | 机 | `TestEveryModuleIsRegistered` |

## `docs/TESTING.md`

| 段落 | 类 | 依据或承担者 |
| --- | --- | --- |
| 基础与静态检查命令 | 删 | `Makefile` 与 CI |
| 首次检出先 `make web-build` | 判 | 顺序依赖 |
| 修改 Go 后 `gofmt`，链接核对 | 机 | `internal/archtest` |
| 容器与后端脚本表 | 删 | 各脚本文件头 |
| 测试集群脚本与参数 | 删 | 脚本的 `--help` 和文件头 |
| 需要真实环境的集成清单 | 判 | 代码无法表达 |
| 隔离环境运行 | 判 | |

## 模块与 HTTP 说明

| 陈述 | 类 | 依据或承担者 |
| --- | --- | --- |
| HTTP API：前缀、响应格式、CSRF、上传下载 | 删或机 | `httpx`、中间件测试、`TestResponsesUseHTTPX` |
| HTTP API：内容锁不约束外部进程直写 | 判 | 运维事实，`docs/OPERATIONS.md` 已有 |
| 配额：接口清单、锁实现 | 删 | `quota/handlers.go`、`check.go` |
| 配额：统计过期、预留 TTL、配置变更后重算 | 判 | 运维事实 |
| IMAP：接口、字段、默认上限 | 删 | `imap/module.go`、`engine.go` |
| IMAP：发件人白名单不能验证身份，改邮箱应新建配置 | 判 | 运维事实 |

## 使用者与部署者文档

这六份不参与消融。可机制化的部分只做了相对链接和内网地址检查，其余删重只处理过时内容。

| 文件与段落 | 类 | 依据或处理 |
| --- | --- | --- |
| `README.md` 功能介绍 | 判 | 产品定位 |
| `README.md` 快速开始、配置覆盖顺序 | 删 | 与配置实现和 Compose 重复，作为使用者入口保留 |
| `README.md` 文档链接 | 机 | `TestMarkdownRelativeLinks` |
| `SECURITY.md` 漏洞报告与部署安全 | 判 | 保留原文 |
| `docs/FEATURES.md` 能力与已知边界 | 判 | 保留原文 |
| `docs/OPERATIONS.md` 存储、密钥、备份、升级、代理 | 判 | 保留，接收 IMAP 运维事实 |
| `docs/OPERATIONS.md` 健康检查与启动命令 | 删 | 与 `cmd/filebrowser` 和 Helm 值重复，部署者需要，保留 |
| `deploy/README.md` 部署步骤与网络策略 | 判 | 保留原文 |
| `deploy/examples/README.md` 占位值与前置条件 | 判 | 保留原文 |
| `deploy/` 样例地址使用保留网段 | 机 | `TestNoPrivateAddressesInDocsAndDeploy` |
