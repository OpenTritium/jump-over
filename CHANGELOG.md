# Changelog

格式参考 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)，版本号遵循 [语义化版本](https://semver.org/lang/zh-CN/)。

## [Unreleased]

### Added

- 交互式 `jump login` 可直接显示验证码，支持 Kitty Graphics、iTerm2、Sixel 和字符显示，可用 `--captcha-protocol` 手动选择。
- MCP 命令结果与 `watch` 可返回内联图像附件，同时保留正文、退出码和事件游标。

### Fixed

- `jump login` 可沿用已配置的服务器和用户名重新登录，恢复验证码或 MFA 时无需再次发送密码。认证失败后不再显示未验证会话的到期时间。
- `read` 省略操作 ID 时可找到首批事件之后的操作。`watch` 在目标操作结束时停止，即使过滤条件只显示输出。

## [0.1.2] - 2026-12-18

### Changed

- 收敛认证状态模型：移除始终与 Web 会话同步的 `api_authenticated` 字段及 `jump auth status` 的 `api:` 行。
- 收敛模型与存储接口：移除未被写入的 `session.expires_at`、未暴露给 CLI/MCP 的 `file request_id` 及其去重路径、未使用的 `store.IsNotFound` 与退出码常量。
- 合并重复实现：远程通道自动回退策略、KoKo 连接建立与 Cookie 组装、终端尺寸校验、事件终态判定、最近操作查询、HTTP 路由样板、RPC 健康检查与错误响应解码。
- 清理单次使用的小辅助函数（改为内联或使用标准库），KoKo 控制帧改用 `encoding/json` 编码。

### Fixed

- 修复非 socket-activation 启动路径（客户端自动拉起 daemon）在监听后删除刚创建的 socket 导致 `chmod` 失败退出的问题：陈旧 socket 改为在绑定前清理。

## [0.1.1] - 2026-12-18

### Added

- `jump fs put --recursive` / `jump fs get --recursive` 支持目录树传输（MCP `files` 的 `recursive=true` 同步生效）：上传把本地目录内容镜像到远端目标目录，下载把远端目录树写入本地目标目录，保留子目录结构；符号链接、设备文件等非普通条目与非法远端条目名显式拒绝；目标已存在时默认拒绝，`--overwrite` 才允许合并并替换同名文件。
- 递归传输的进度按所有文件的总大小累计（`total` / `transferred`）。

### Changed

- MCP `files` 工具在等待窗口内完成且状态为 `failed` / `cancelled` / `unknown` 的传输返回工具错误（包含操作 ID、状态与错误码），不再作为成功调用返回；仍处于 `running` 的传输句柄保持正常结果。
- `AMBIGUOUS_ACCOUNT` 报错文案明确提示可用账号 id 或名称选择账号。
- `files` 工具参数说明 `recursive` 与实际行为对齐：get/put 复制目录树，rm 删除非空目录。
- `jump fs get/put` 帮助文案标明目录需配合 `--recursive`。

### Removed

- 移除 `jump auth import` 命令及 `/v1/auth/import` 本地接口、`Manager.ImportLegacy` 与 `internal/jms/legacy.go`。
- 移除仅服务于旧配置导入的 Access Key 兼容路径：`access_key_id` / `access_key_secret` 存储字段、HMAC 签名请求逻辑与 `api_only` 认证状态分支。登录态统一通过 `jump login` 建立，并由 daemon 维护。

[0.1.2]: https://github.com/OpenTritium/jump-over/releases/tag/v0.1.2
[0.1.1]: https://github.com/OpenTritium/jump-over/releases/tag/v0.1.1
