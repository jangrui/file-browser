# HTTP API 说明

核心 API 位于 `/api/v1`。需要登录的路由使用会话、Bearer Token 或 API Key 认证，管理接口位于 `/api/v1/admin`。

## 响应格式

成功响应直接返回 JSON 数据。列表接口返回 `{ "items": [...], "total": n }`。失败响应返回对应 HTTP 状态码和：

```json
{"error":{"code":"snake_case_code","message":"可读的错误说明"}}
```

路径参数放在查询参数或请求体的 `path` 字段中。时间使用 RFC3339，大小使用字节整数。

## 会话与请求保护

Cookie 会话使用 HttpOnly Cookie。Cookie 认证的非 GET 请求必须携带 `X-Requested-With: XMLHttpRequest`，用于防止跨站请求伪造。通过反向代理部署时，只信任明确配置的代理来源。

## 文件保存与锁

`/fs/content` 的 `If-Match` 保存会在分布式锁内重新读取当前 ETag。锁名由 `Mount.StorageID` 与解析后的后端路径组合生成稳定哈希，因此同一存储路径被多个用户或多个实例访问时仍共享互斥。

该锁覆盖经过 HTTP API 的读取校验、写入和关闭过程。外部进程直接通过共享存储修改同一文件时不参与锁，因此无法保证 ETag 乐观锁或写入原子性。需要强一致的调用方应统一通过本服务写入，或在存储层提供额外协调。

## 上传与下载

- 小文件上传和文本读取受配置上限约束。
- 目录或多路径下载会先经 `UserFS` 完成权限和路径预检，再流式生成 ZIP。
- TUS 大文件上传完成后可能进入后台发布。客户端应在响应中检查 `publication_status` 和 `content_sha256`，确认文件已保存。
- 下载响应设置安全的内容处置头，主动内容不按同源页面执行。
