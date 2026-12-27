# 部署与运维

本文说明 File Browser 的存储布局、数据库、密钥、部署方式、身份接入和常见运维边界。

## 存储与密钥

| 路径 | 内容 | 部署要求 |
| --- | --- | --- |
| `/data` | 个人、用户组、公共和数据集文件 | 持久存储。外部系统共用时保持数字 UID/GID 一致 |
| `/state` | SQLite、主密钥、SFTP 主机密钥 | 单机使用持久本地磁盘。多副本使用 PostgreSQL 并共享主密钥 |
| `/uploads` | TUS 临时分片 | 多副本挂载同一共享目录，容量覆盖待发布文件和写入余量 |
| `/etc/filebrowser/config.yml` | 启动配置 | 只读挂载，敏感值通过环境变量或 Secret 注入 |

`FB_SECURITY_MASTER_KEY` 是 base64 编码的 32 字节主密钥。留空时，服务会在首次启动生成 `data_dir/master.key`。主密钥丢失后无法解密已保存的存储凭据、OIDC secret 和邮箱密码，因此数据库与主密钥需要配套备份。

备份 SQLite 时使用一致性备份或停机检查点，不要只复制运行中的主数据库文件而遗漏 WAL。SQLite WAL 依赖可靠的文件锁和本地 I/O，不适合放在共享网络文件系统或多副本部署中。多副本部署使用 PostgreSQL，设置相同主密钥，并让所有副本共享文件存储和上传暂存目录。

## 启动与健康检查

使用 `filebrowser serve --config /etc/filebrowser/config.yml` 启动服务。首次启动且数据库中没有任何用户时，可以通过 `FB_ADMIN_USERNAME` 和 `FB_ADMIN_PASSWORD` 初始化管理员。初始化完成后不会覆盖已有账号。后续可使用 `filebrowser admin create` 增加管理员，命令必须读取与服务相同的数据库配置。

- `GET /healthz` 检查数据库可用性。
- `GET /readyz` 用于进程存活探测。

Kubernetes 部署中，Helm 将数据库相关探针作为就绪检查，避免数据库短暂不可用时触发循环重启。

## Docker Compose

在仓库根目录执行：

```sh
cp deploy/.env.example deploy/.env
# 设置首次管理员凭据、持久化路径和访问地址
docker build -t file-browser:local .
docker compose --env-file deploy/.env -f deploy/docker-compose.yml up -d
```

Compose 默认只绑定本机 8080 和 2022 端口。外部访问可通过 `FB_BIND_ADDRESS`、反向代理和 TLS 配置。对外访问地址由 `FB_BASE_URL` 设置，HTTPS 部署可将 `FB_COOKIE_SECURE` 设置为 `true`。

## Kubernetes 与 Helm

```sh
helm upgrade --install filebrowser deploy/helm/filebrowser \
  --namespace filebrowser --create-namespace \
  -f deploy/examples/values-site-a.yaml \
  --set image.repository=registry.example.com/file-browser --set image.tag=v1.0.0
```

`deploy/examples/` 提供 Ingress、NFS、LoadBalancer 和多实例部署样例。样例中的域名、地址、路径和 Secret 名称均为占位值，部署前需要替换。

如果通过 Ingress 或反向代理提供服务，请求体上限、读写超时和缓冲策略应与服务配置匹配。TUS 分片上传超过阈值后会进入后台发布，客户端必须轮询 `publication_status`，不能把最后一个分片的 204 响应视为文件已经保存。临时目录应至少容纳待发布文件、目标写入和系统余量。

Helm 网络策略默认关闭。启用后，入站规则按命名空间、Pod 或 CIDR 选择来源，出站规则显式放行 DNS、PostgreSQL、OIDC 或其他依赖。未配置规则时默认拒绝流量。

## 反向代理与 HTTPS

- 将 `FB_BASE_URL` 或 `server.http.base_url` 设置为实际外部地址。
- 在 HTTPS 反向代理后，将 Cookie 安全策略设置为 `auto` 或 `true`。
- Compose 示例与 Helm Chart 的 `trusted_proxies` 默认为空，此时按直连地址识别客户端。经反向代理部署时，仅配置服务实际看到的代理源 IP 或代理专用 CIDR，并核验访问控制、限流和审计使用的客户端 IP。配置入口见[部署说明](../deploy/README.md#网络策略)。
- 仅在隔离测试环境使用私网 HTTP 开关。正式部署始终使用 HTTPS。

## OIDC 单点登录

1. 在身份提供方创建 OIDC 应用，登记回调地址 `/api/v1/auth/oidc/<provider>/callback`。
2. 在管理界面或管理 API 中配置 issuer、client ID、client secret 或 PKCE、scope 和声明映射。
3. 将用户名、邮箱、UID/GID、用户组、角色和配额映射到对应声明。默认按 provider 与 subject 关联外部身份。
4. 配置允许登录的用户组和自动开户策略，确认管理员角色不会由普通声明自动提升。
5. 使用测试账号核对首次登录、用户组映射、登出、禁用和会话失效。

## 文件属主与权限

服务在具备 `CAP_CHOWN` 权限时可以为新建文件和目录设置数字 UID/GID。目录默认权限为 0750，文件默认权限为 0640，可通过 `umask` 调整。非 root 运行时会跳过属主设置并在启动日志中提示。

如果其他进程直接访问同一共享存储，应确保双方使用一致的数字 UID/GID 和目录权限。服务内针对文本保存的 ETag 锁只覆盖经过本服务的操作，外部进程直接修改文件时不参与该锁。

## 配额

配额统计覆盖经过本服务写入的个人目录和用户组目录。外部进程直接写入共享存储不会经过配额检查，只有管理员执行配额重算后才会更新统计。启用配额的账号若统计过期，服务会拒绝写入并提示重新计算。

## 协议和外部集成

- **WebDAV**：默认位于 `/dav`。Basic 认证必须配合 TLS。启用 MFA 时，客户端可通过 `X-FileBrowser-OTP` 提供一次性验证码，或使用完成 MFA 后的 Bearer 会话。
- **SFTP**：启用后在配置端口提供 SFTP 子系统，不提供 shell、exec 或 rsync-over-SSH。SSH 主机密钥可配置或自动生成到数据目录。
- **ICAP**：在发布前检查候选内容。启用后，服务不可用、扫描拒绝或不支持的保护写入模式都会导致写入失败。
- **WOPI**：对接 Collabora Online 或兼容编辑器，浏览器协同需要单独部署和验证。
- **邮件附件入库**：只支持 TLS 或 STARTTLS 的 IMAP。`allowed_senders` 只匹配邮件的 From 字段，不能验证发件人身份。同名附件被拒绝，已修改的文件不会被覆盖。更换主机、账号或邮箱目录时新建配置，以保留独立的邮件游标。
- **SMTP/IMAP 与 Webhook**：需要部署者提供可达的外部服务，并在启用前确认 TLS 和凭据配置。

## 备份、升级与故障处理

- 定期备份数据库、主密钥和必要配置。文件存储按部署环境选择快照或副本策略。
- 升级前停止接收新任务或安排维护窗口，等待运行中的上传、压缩、解压和数据归集任务结束。
- 多副本环境可滚动替换副本，但新旧版本必须使用兼容的数据库迁移和任务格式。
- 配置变更后检查 `/healthz`、应用日志和任务状态。涉及权限、配额或存储凭据的变更应在验证后再恢复对外服务。
