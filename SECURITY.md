# 安全策略

## 报告漏洞

请通过 GitHub 仓库的 Security Advisories 私下报告安全问题，不要在公开 Issue 中粘贴凭据、利用脚本或未修复漏洞的细节。报告时请提供受影响版本、复现条件、影响范围和建议的修复方向。

## 部署安全

- 首次启动前设置强管理员密码，并在用户库初始化后确认没有残留测试账号。
- 对外提供服务时使用 HTTPS，将 `FB_BASE_URL` 设置为实际访问地址，并在 HTTPS 反向代理后设置 `FB_COOKIE_SECURE=true`。
- 妥善保存 `FB_SECURITY_MASTER_KEY` 或 `data_dir/master.key`，并与数据库一起备份。主密钥泄露会使已加密的设置和存储凭据失去保护。
- 限制 `/data`、`/state` 和上传临时目录的文件系统权限。不要让不可信用户直接修改服务使用的数据库或临时目录。
- 仅在明确配置的可信反向代理后信任 `X-Forwarded-For`，并在生产环境关闭 `allow_insecure_http`。
- 对外暴露 SFTP 和 WebDAV 时，使用防火墙或网络策略限制来源，并定期检查审计日志。
- 启用外部集成前确认其 TLS 配置和凭据管理方式，尤其是 OIDC、S3、SMTP 和 IMAP。
