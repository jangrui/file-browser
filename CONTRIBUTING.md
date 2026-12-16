# 参与贡献

感谢你考虑为 File Browser 提交改进。Issue 和 Pull Request 都应聚焦具体问题，并附上可复现的步骤或测试结果。

## 开发环境

- Go 版本见 [go.mod](go.mod)。
- Node.js 版本见 [Dockerfile](Dockerfile)。
- 使用 npm 和 Make 构建前端与二进制。

首次检出后安装依赖并构建前端：

```sh
npm --prefix web ci
make web-build
```

## 常用检查

```sh
go test ./...
go vet ./...
npm --prefix web run build
make check
```

需要 Docker 的集成脚本和测试集群脚本位于 `scripts/`，用法见 [测试指南](docs/TESTING.md)。运行这些脚本前请确认目标环境是隔离的测试环境。

## 代码与文档约定

- Go 代码使用 `gofmt`，前端保持 TypeScript 严格检查。
- 文件访问统一经过 `App.UserFS`、`App.UserFSFor` 或 `vfs.UserFS`，不要绕过挂载、权限和配额检查。
- 新增用户提示和项目文档使用清晰、通用的表述。示例中的域名、IP、路径和账号使用保留值，例如 `example.com`、`example.test`、`192.0.2.0/24` 或 `198.51.100.0/24`。
- 不要在源码、测试、文档、截图或日志中写入真实生产地址、内网主机、个人账号、密钥或其他敏感信息。
- 修改命令示例、默认值或接口说明时，同时核对当前源码和相对链接。
- 新增模块时更新 `internal/modules/all/all.go`，并在架构文档或模块 README 中说明边界。

## Pull Request

提交前查看 `git diff --check` 和改动范围。说明变更目的、用户可见影响、实际运行的检查，以及未验证的外部依赖。涉及权限、上传、分享或存储边界时，请同时覆盖失败和拒绝路径。
