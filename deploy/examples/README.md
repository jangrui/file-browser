# 配置示例

| 文件 | 场景 |
| --- | --- |
| `values-site-a.yaml` | 启用 HTTPS Ingress 与 NFS 存储的单实例或双副本部署 |
| `values-site-b.yaml` | 第二个独立实例的配置示例，便于对照多实例部署 |
| `values-loadbalancer.yaml` | 通过 LoadBalancer 暴露服务并通过 `standard` StorageClass 申请 PVC 的示例 |

示例中的域名、`192.0.2.x` 地址、`/export/files` 路径、TLS Secret 和数据库 Secret 均为占位值，部署前必须替换。`values-loadbalancer.yaml` 中的 `standard` 也是占位 StorageClass，请按集群实际配置修改。

前置条件由部署环境准备，包括可达的 OIDC 提供方、PostgreSQL 实例与连接串、文件和状态存储、TLS 证书 Secret，以及 DNS 与 Ingress Controller。示例不创建这些外部服务，也不包含密码或数据库连接串。

```sh
helm upgrade --install filebrowser deploy/helm/filebrowser \
  --namespace filebrowser --create-namespace \
  -f deploy/examples/values-site-a.yaml \
  --set image.repository=registry.example.com/file-browser --set image.tag=v1.0.0
```

每个实例使用独立的数据库和主密钥，并访问本地可达的身份源和存储。`FB_ADMIN_PASSWORD` 仅在首次且无用户时生效，完成初始化后可从 Secret 中移除。
