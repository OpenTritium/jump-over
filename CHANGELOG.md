# Changelog

格式参考 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)，版本号遵循 [语义化版本](https://semver.org/lang/zh-CN/)。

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

[0.1.1]: https://github.com/OpenTritium/jump-over/releases/tag/v0.1.1
