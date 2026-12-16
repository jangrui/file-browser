# File Browser 维护指南

## 开始工作

- 在仓库根目录运行 `git status --short --branch`，保留工作区已有改动。
- 按任务阅读 [架构说明](docs/ARCHITECTURE.md) 和对应实现。修改命令示例、默认值或接口说明时，以当前源码为准。
- 新增用户提示和项目文档保持通用、清晰。Go 改动使用 `gofmt`，前端保持 TypeScript 严格检查。
- 不要提交真实站点名称、内网地址、个人账号、凭据、构建产物或本地运行数据。

## 代码入口

| 路径 | 用途 |
| --- | --- |
| `cmd/filebrowser` | 服务、版本和管理员命令 |
| `internal/core`、`internal/store` | 应用生命周期、配置、数据库和分布式锁 |
| `internal/auth`、`internal/httpapi` | 身份认证、会话和核心 HTTP API |
| `internal/vfs` | 虚拟文件系统、挂载解析和权限检查 |
| `internal/modules` | 上传、搜索、任务、分享、回收站和协议集成 |
| `web/src`、`deploy` | React 界面、Compose 配置和 Helm Chart |

## 实现约束

- 用户文件访问通过 `App.UserFS`、`App.UserFSFor` 或 `vfs.UserFS`。虚拟路径由 `UserFS.Resolve` 解析，保留挂载、受限访问范围和只读权限检查。
- 写入保留暂存和校验流程，无覆盖发布使用原子操作。修改上传、权限、分享或其他访问边界时，验证失败和拒绝路径。
- 模块通过核心扩展点和事件总线交互。新增模块时更新 `internal/modules/all/all.go`，前端请求沿用 `web/src/api/client.ts`。
- 多副本路径沿用数据库锁和共享暂存的约定。测试凭据通过临时环境变量或本地文件注入，日志和文档使用脱敏样例。

## 构建与预览

工具链版本以 `go.mod` 和 `Dockerfile` 为准。在仓库根目录执行以下命令。

```sh
make build
python3 scripts/dev_preview.py
```

`make build` 构建 `web/dist`，再将前端嵌入 Go 二进制。本地预览监听 `127.0.0.1:8480`，预览凭据由脚本生成到 `.runtime/preview/`，不要提交到仓库。

## 按改动验证

| 改动范围 | 验证命令 |
| --- | --- |
| 文档 | 核对相对链接和示例命令，运行 `git diff --check` |
| Go | 首次检出先运行 `make web-build`，再运行 `go test ./...` 和 `go vet ./...` |
| 前端 | 依赖安装后运行 `npm --prefix web run build`，用最新构建验证受影响的浏览器流程 |
| 部署 | `docker compose -f deploy/docker-compose.yml config --quiet`、`helm lint deploy/helm/filebrowser` |
| 综合 | 首次检出先运行 `make web-build`，再运行 `make check` |

需要 Docker 的集成测试见 [测试指南](docs/TESTING.md)。交付时记录实际运行的检查和未覆盖的外部依赖。
