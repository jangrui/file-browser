# File Browser 维护指南

`go test ./...` 固化仓库约束：`internal/archtest` 检查代码结构，`internal/integration` 检查全部路由的鉴权与列表格式。其余检查见 `.github/workflows/image.yml`。首次检出先运行 `make web-build`。

以下几条自动检查覆盖不到：

- 写入保留暂存和校验流程，无覆盖发布使用原子操作。
- 修改上传、权限、分享、删除或其他访问边界时，验证失败和拒绝路径。
- 多副本部署：共享状态放数据库，跨实例互斥用数据库锁或租约。
- 日志、文档和样例不写真实站点名、账号和凭据。

按任务阅读：[架构说明](docs/ARCHITECTURE.md)、[测试指南](docs/TESTING.md)、[配额模块边界](internal/modules/quota/README.md)。
