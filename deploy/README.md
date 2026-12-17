# 部署文件

| 文件 | 用途 |
| --- | --- |
| `docker-compose.yml` | 单机启动，挂载配置、`/data`、`/state` 和 `/uploads`，包含健康检查与日志轮转，可通过环境变量接入外部 PostgreSQL |
| `config.yml` | 与核心配置字段对应的 YAML 示例，不包含密码 |
| `.env.example` | 单机环境变量模板，密码、DSN、主密钥和存储路径由部署者提供 |
| `helm/filebrowser/` | Kubernetes Helm Chart，支持 NFS/PVC、共享临时目录、外部数据库 Secret、Ingress、探针和网络策略 |
| `examples/` | 多实例、Ingress 与 LoadBalancer 的 values 示例，全部使用保留域名和示例地址 |

## 单机启动

在仓库根目录执行。

```sh
cp deploy/.env.example deploy/.env
# 编辑 deploy/.env，设置 FB_ADMIN_PASSWORD、FB_BASE_URL 等
docker build -t file-browser:local .
docker compose --env-file deploy/.env -f deploy/docker-compose.yml up -d
```

可以通过 `IMAGE` 指定已有镜像仓库和标签。仓库中的 GitHub Actions 工作流会在非 Pull Request 事件中构建并推送与当前仓库同名的 GHCR 镜像。部署时建议固定版本标签或镜像摘要。

## Helm 部署

Helm Chart 不会创建外部 PostgreSQL、NFS 导出、TLS 证书或 OIDC 应用。部署前请准备镜像仓库、存储、数据库和证书 Secret。

```sh
helm upgrade --install filebrowser deploy/helm/filebrowser \
  --namespace filebrowser --create-namespace \
  -f deploy/examples/values-site-a.yaml \
  --set image.repository=registry.example.com/file-browser --set image.tag=v1.0.0
```

私有镜像仓库需要创建拉取凭据，并通过 `imagePullSecrets` 引用。示例清单和参数说明见 [examples/README.md](examples/README.md)。

镜像默认以 root 启动以保留 `CAP_CHOWN`，从而按用户 uid/gid 设置共享存储上的文件属主。`FB_ADMIN_PASSWORD` 仅在首次启动且没有用户时用于创建管理员。`security.master_key` 可通过 `FB_SECURITY_MASTER_KEY` 注入，留空时首次启动会生成到 `/state/master.key`。

镜像由仓库根目录的 `Dockerfile` 构建，前端资源嵌入单一二进制，支持 Linux amd64 和 arm64。完整部署说明见 [运维手册](../docs/OPERATIONS.md)。

## 网络策略

Compose 示例和 Helm Chart 默认不信任任何反向代理。需要识别转发的客户端 IP 时，在 Compose 挂载的 `config.yml` 中设置 `server.http.trusted_proxies`，或通过 Helm 的 `-f` 参数加载部署专用 values 文件并设置 `config.server.http.trusted_proxies`。仅填写 File Browser 实际看到的代理源 IP 或代理专用网段。使用代理的已有部署升级时，应核对覆盖值及依赖客户端 IP 的访问规则。

`networkPolicy.enabled` 默认关闭。启用后，入站规则按 `networkPolicy.ingress.http` 和 `networkPolicy.ingress.sftp` 中的 `namespaces`、`pods` 或 `cidrs` 配置，`cidrs` 不能与 selector 混用。出站规则按 `networkPolicy.egress` 显式放行 DNS、PostgreSQL、OIDC 或 `extra` 目标。空规则默认拒绝，配置前请确认所有依赖都已加入白名单。
