# 测试指南

首次检出先运行 `make web-build`，之后用 `make check`。CI 的完整门禁见 `.github/workflows/image.yml`。

`scripts/` 下的集成与集群脚本会创建容器、测试账号和测试数据，只在隔离环境运行，参数和环境变量见各脚本文件头。测试集群凭据放在 `.runtime/k3s/credentials.json`。

修改前端后用最新构建在浏览器里走一遍受影响的流程。

## 敏感词检查

仓库是公开的，`internal/archtest` 的 `TestNoSensitiveTerms` 按环境变量 `FB_SENSITIVE_TERMS`（每行一个词，不区分大小写）检查文件名和内容，未设置时跳过。禁词表本身不写进仓库。

本地复现时把词表放在仓库外的文件里：

```sh
FB_SENSITIVE_TERMS="$(cat ~/fb-sensitive-terms.txt)" go test ./internal/archtest -run TestNoSensitiveTerms -v
```

CI 从仓库 Secret `SENSITIVE_TERMS` 读取，未设置时构建失败；fork 和 Dependabot 的 PR 读不到 Secret，跳过该步骤，合并到 `master` 后仍会检查。更新词表用 `gh secret set SENSITIVE_TERMS < 词表文件`，整表覆盖。

## 需要外部环境的验证

以下集成模拟测试无法替代，交付时说明哪些没有验证：

- OIDC：首次登录、声明映射、用户组映射、登出和禁用。
- 共享存储：外部进程与服务同时访问时的 UID/GID、权限和配额行为。
- 对象存储：真实 S3 兼容服务的大文件上传、失败恢复和凭据保护。
- 反向代理与 TLS：大文件上传、超时、分片续传和 Cookie 安全策略。
- 高可用：PostgreSQL 与共享存储下的副本切换、任务恢复和锁租约。
- 外部集成：SMTP、IMAP、ICAP、WOPI、Webhook 和在线编辑器的完整流程。
