# Quota 模块边界

- `CheckWrite` 在打开写入器前检查用户和用户组配额，并通过数据库事务与分布式锁串行化配额快照更新。用户及其适用用户组都没有配置配额时，仍会校验账号状态和单文件上限，但不读取或拒绝过期统计快照。
- `GET /api/v1/quota` 返回当前用户及适用用户组的快照。`GET /api/v1/admin/quota` 返回管理视图。`POST /api/v1/admin/quota/rescan` 执行全量重算。
- 外部进程直接写入共享存储不会经过本应用，因此其变化只有在管理员成功执行重算后才会计入配额。启用配额的主体在统计过期时返回 `quota_stale`。未配置配额的主体不受统计过期影响。
- 多实例使用数据库租约和行级锁。SQLite 依赖单写者串行化，PostgreSQL 使用 `FOR UPDATE`。共享文件系统锁不作为配额依据。
- 写入 reservation 用于在异步 `upload` 事件结算前占用配额。默认 TTL 为 24 小时，管理员可通过 `PUT /api/v1/admin/quota/settings` 设置 `reservation_ttl`，底层设置键为 `quota.reservation_ttl`。慢于该 TTL 的上传会使相关配额行进入 stale 状态，随后需要管理员执行完整重算才能恢复。配置值应覆盖部署环境中最慢的上传。
- 管理员创建或更新用户、用户组后会发布 `config-change` 事件。Quota 模块会将该主体的快照标记为 stale，用户变更还会清理该用户的 reservation，避免新增配额沿用旧状态。管理员应在变更配额后执行一次重算。
- 用户主页的文件按主页归属统计，用户组空间按组根目录统计。公共、数据集和自定义空间按文件系统 UID/GID 归属到用户或用户组，无法解析所有者的文件不会被伪造归属。
- `quota.rescan` 扩展提供的接口为 `Rescan(context.Context) error`，供 events 等模块通过 `app.Service("quota.rescan")` 使用。
