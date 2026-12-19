# Changelog

格式参考 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)，版本号遵循 [语义化版本](https://semver.org/lang/zh-CN/)。

## [Unreleased]

### Added

- SSH/SFTP 权限预检：`session_open` 检查 `ssh` 协议与 `connect` 动作；文件操作检查 `sftp` 协议并按 `get→download`、`put/mkdir/mv→upload`、`rm→delete` 校验账号动作，缺失时返回带账号、资产、协议/动作的 `PERMISSION_DENIED`。
- 交互式 Bash 会话使用 `PROMPT_COMMAND` 帧直接发送单行命令，使 JumpServer/KoKo 的命令过滤与审计看到真实命令；多行命令保持兼容包装。识别 KoKo 命令拒绝、风险确认和命令复核提示：拒绝返回 `COMMAND_FORBIDDEN`，风险确认取消并返回 `COMMAND_CONFIRMATION_REQUIRED`，复核默认取消并返回 `COMMAND_REVIEW_REQUIRED`；`run --confirm-review` / MCP `confirm_review=true` 可提交复核并等待审批结果。
- `jump fs ls --recursive` / MCP `files action=ls recursive=true` 递归列举后代，不跟随符号链接；`stat` 与列表返回 `link_target`，原生 SFTP 返回 `permissions`。
- 原生 SSH 终端发送 OpenSSH `keepalive` 活性探测，失联时及时关闭并暴露为 EOF；SFTP 通道丢失后对 `ls`/`stat`/`get` 自动重开通道重试一次，写操作不自动重放。

### Fixed

- `jump open --timeout` 现在真正限制打开会话的等待时间；此前该参数只解析未生效。
- `jump --json=false fs stat` 与其他文件列表统一输出可读表格，不再退化为 JSON。
- MCP `run`、`wait`、`files` 的 `wait_ms` / `timeout_ms` 显式传 `0` 时立即返回操作句柄，与 CLI 和 `read` 语义一致；省略时仍使用默认等待预算。
- KoKo Web SFTP 正确解析 elFinder `read`/`write` 数值标志并映射 `alias` 为 `link_target`，修复真实 JumpServer v4.10.13 上 Web SFTP 报 “non-JSON response” 的问题；响应解码失败时错误包含 HTTP 状态与响应片段便于排查。

### Removed

- 移除未使用的本地 CLI 控制接口 `GET /v1/sessions/{id}/events`；事件补读统一使用 `watch` 与 `Engine.Events`。

### Changed

- SFTP 上传改为同目录临时文件暂存，校验大小后再发布；`overwrite=true` 使用备份交换并在失败时恢复原文件，避免覆盖上传中断或取消造成原文件丢失。原生 SFTP 与 KoKo Web SFTP 同步生效。
- 下载在本地落盘时保留远端权限位与修改时间；递归下载按最深优先应用目录权限与时间。
- JumpServer API 错误响应会附带短错误详情；命中工单/审批/复核语义时返回 `APPROVAL_REQUIRED`。

## [0.2.0] - 2026-12-19

### Added

- 交互式 `jump login` 可直接显示验证码，支持 Kitty Graphics、iTerm2、Sixel 和字符显示，可用 `--captcha-protocol` 手动选择。
- MCP 命令结果与 `watch` 可返回内联图像附件，同时保留正文、退出码和事件游标。
- 新增 `jump spawn`，通过 stdio 提供宿主私有的 MCP 会话。宿主断开时关闭远端连接、丢弃临时历史。独立登录无需后台服务。
- `jump daemon` 直接提供带 Bearer 令牌认证的本机 Streamable HTTP MCP，客户端和 CLI 可共享会话，客户端退出后连接继续保留。

### Changed

- 移除 `jump mcp serve`。stdio 客户端改用 `jump spawn`。`just units` 只启用一个常驻的 `jumpover-daemon.service`，从旧部署升级时请先停用 socket 激活。

### Fixed

- `jump login` 可沿用已配置的服务器和用户名重新登录，恢复验证码或 MFA 时无需再次发送密码。认证失败后不再显示未验证会话的到期时间。
- 已认证 profile 上执行 `jump login --remember` 时改用干净的 Cookie jar 完成重新验证，不再因登录页 302 报 `SERVER_ERROR`；失败时保留原有会话。
- `read` 省略操作 ID 时可找到首批事件之后的操作。`watch` 在目标操作结束时停止，即使过滤条件只显示输出。
- MCP 的 `session="-"` 可选中当前进程唯一的活动会话。有多个活动会话时须明确指定 ID。
- `transport=web` 的 KoKo WebSocket URL 正确保留端点路径；握手失败时直接报告 HTTP 状态而不跟随登录重定向。
- SFTP 文件操作通过 `Lstat` 与 `ReadLink` 检测符号链接，拒绝通过链接读取、写入、重命名或删除目标；递归上传先校验本地树再创建远端目录，单文件上传也拒绝本地符号链接。
- `files rm` 删除目录缺少 `recursive=true` 时返回 `INVALID_ARGUMENT` 并说明原因；`files mv` 接入 `overwrite` 语义，`files mkdir` 对已存在目录返回 `ALREADY_EXISTS`。
- `cancel` 返回仍在运行的操作时附带异步等待提示；`watch` 与文件工具的 MCP 说明明确历史游标、异步取消、目录递归和退出码语义。
- 会话命令派发不再持会话状态锁等待终端写入，避免远端 PTY 背压阻塞输出读取。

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

[0.2.0]: https://github.com/OpenTritium/jump-over/releases/tag/v0.2.0
[0.1.2]: https://github.com/OpenTritium/jump-over/releases/tag/v0.1.2
[0.1.1]: https://github.com/OpenTritium/jump-over/releases/tag/v0.1.1
