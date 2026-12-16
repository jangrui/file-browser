# File Browser

File Browser 是一个可自托管的网页文件管理器。个人可以在浏览器中整理、预览、搜索和传输文件，团队可以通过用户组空间和分享链接协作。服务支持本地目录、网络文件系统（NFS）和兼容 S3 的对象存储。

## 主要功能

- 浏览与搜索：列表、网格、目录树、最近路径和当前目录递归搜索。
- 预览与编辑：文本编辑、图片、音频和视频预览，支持浏览器可读的常见格式。
- 传输与整理：上传文件和文件夹、TUS 断点续传、复制、移动、删除、压缩、解压和后台任务。
- 共享与恢复：用户组空间、账号共享、公开链接、密码与有效期，以及受支持存储上的回收站恢复。
- 账号与权限：本地账号、OpenID Connect（OIDC）单点登录、TOTP、API Key、用户级权限、配额和审计。
- 协议与集成：SFTP、WebDAV、事件规则、Webhook、邮件附件入库、WOPI 在线编辑和内容检查接口。

完整能力与已知限制见 [功能清单](docs/FEATURES.md)。

## 快速开始

### Docker Compose

在仓库根目录复制环境变量模板并设置管理员密码。

```sh
cp -n deploy/.env.example deploy/.env
docker build -t file-browser:local .
docker compose --env-file deploy/.env -f deploy/docker-compose.yml up -d
```

启动后访问 `http://localhost:8080`。初始管理员仅在用户库为空时创建，账号默认为 `admin`，可通过 `FB_ADMIN_USERNAME` 修改。如使用外部镜像仓库，可在 `deploy/.env` 中设置 `IMAGE`。

### 从源码构建

构建需要 Go、Node.js、npm 和 Make。版本要求以 [go.mod](go.mod) 和 [Dockerfile](Dockerfile) 为准，前端资源会嵌入二进制。

```sh
make build
FB_SERVER_HTTP_BASE_URL=http://localhost:8080 \
  FB_ADMIN_PASSWORD='<strong-password>' \
  bin/filebrowser serve \
  --listen 127.0.0.1:8080 \
  --data-dir ./runtime/state \
  --storage-root ./runtime/files
```

如需为已有数据库增加管理员，可运行 `bin/filebrowser admin create --help`，并使用与服务相同的数据库配置。

## 部署与配置

| 场景 | 配置入口 |
| --- | --- |
| 单机 | [Compose 配置](deploy/docker-compose.yml)与[环境变量模板](deploy/.env.example) |
| Kubernetes | [Helm Chart](deploy/helm/filebrowser)与[默认值](deploy/helm/filebrowser/values.yaml) |
| 二进制 | 使用 `serve --config <文件>` 加载 [YAML 配置](deploy/config.yml) |

配置按默认值、YAML、`FB_` 环境变量、命令行参数的顺序覆盖。反向代理部署时，将 `FB_BASE_URL` 或 `server.http.base_url` 设置为实际的 HTTPS 地址。OIDC 提供方需要登记回调地址，格式为 `https://files.example.com/api/v1/auth/oidc/<provider>/callback`。

SQLite 适合单机部署，数据库应存放在本地磁盘。多副本部署使用 PostgreSQL、相同的主密钥、共享文件存储和共享上传暂存目录。备份应用状态时，一并保留数据库和用于加密配置的主密钥。

## 文档

- [架构说明](docs/ARCHITECTURE.md)
- [功能清单](docs/FEATURES.md)
- [部署与运维](docs/OPERATIONS.md)
- [测试指南](docs/TESTING.md)
- [参与贡献](CONTRIBUTING.md)
- [安全策略](SECURITY.md)

## 许可证

本项目采用 [MIT License](LICENSE)。
