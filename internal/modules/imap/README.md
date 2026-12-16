# 邮件附件入库

管理 API：`GET/POST /api/v1/admin/imap/accounts`、`PUT/DELETE /accounts/{id}`、`POST /accounts/{id}/run`、`GET /api/v1/admin/imap/runs`。手动运行返回 202 与任务记录。

配置字段包括 `name`、`host`、`port`、`tls_mode`（`tls` 或 `starttls`）、`username`、密码、`user_id`、`destination`、`mailbox`、`enabled`、`interval_seconds`、`max_message_bytes`、`max_attachments` 和 `allowed_senders`。更新时密码留空表示保留原值。服务强制验证 TLS 证书，不支持明文 IMAP。

邮箱密码使用主密钥加密保存。附件写入时使用目标用户当前权限，保存到 `destination/mail-账号ID-UIDVALIDITY-UID/`。同名附件会被拒绝。重试时验证已存在文件的 SHA-256，不覆盖已修改的文件。成功入库后标记已读并推进游标，失败时保留游标。每轮最多处理 16 封邮件，默认单邮件上限 25 MiB、最多 32 个附件。单账号通过数据库租约互斥，单实例最多并行导入两项。

`allowed_senders` 只匹配邮件的 From 字段，不能验证发件人身份。自动轮询受 `enabled` 控制，关闭后仍可手动运行。修改主机、账号或邮箱目录时应新建配置，以保留独立的邮件游标。使用前需要配置真实邮箱并完成联调。
