# JumpOver Issue Log

针对 JumpServer MCP(`mcp__magpie_jumpserver__*`)的实测问题记录。
测试环境:JumpServer `http://192.168.100.56:50080`,资产 `4090`(192.168.100.56),账号 `4090-ai`,transport `native`。
测试日期:2026-12-18。格式:**ID / 状态 / 严重度 / 位置 / 现象 / 复现 / 影响 / 建议**。

## 测试结论(先看这里)

核心链路**可靠可用**:会话生命周期(open/run/wait/read/status/close)、cwd/env 跨 run 持久化、单文件 SFTP(mkdir/ls/stat/put/get/mv/rm + 覆盖与 rm 保护)、交互 `input`(喂给交互式 `read` 成功)、`interrupt`/`cancel`(exit_code 130 / state cancelled)、错误路径(坏资产/坏会话/坏操作均返回清晰的 `NOT_FOUND`)。

共记录 **4 个问题**:2 个功能缺陷(J1/J2)、1 个宿主侧缓存不一致(J3)、1 个误报并顺带改进文案(J4)。J1/J2 已在 `v0.1.1` 修复;J3 非本仓库缺陷;J4 复核后关闭。

---

## J1 — `files put/get --recursive` 对目录完全失效

- **状态**:fixed(v0.1.1)
- **严重度**:中(功能与文档宣称不符,传输能力缺一半)
- **位置**:`jumpserver__files`(action=`put`/`get` + `--recursive`),引擎 `internal/engine/files.go`,CLI `internal/cli/fs.go`
- **现象**:CLI 帮助写明 "Recurse into directories for get/put/rm",但目录作为源时失败:
  - put 目录:`{"error":{"code":"INVALID_ARGUMENT","message":"upload source must be a regular file"},"state":"failed"}`
  - get 目录:`{"error":{"code":"INVALID_ARGUMENT","message":"download source must be a regular file"},"state":"failed"}`
- **复现**:
  1. 本地 `mkdir -p /tmp/jo_rsrc/sub && echo a > /tmp/jo_rsrc/a.txt && echo b > /tmp/jo_rsrc/sub/b.txt`
  2. 远端 `files mkdir /tmp/jo_rdir`
  3. `files put --path /tmp/jo_rdir --local-path /tmp/jo_rsrc --recursive` → 上报 failed
  4. `files get --path /tmp/jo_rdir --local-path /tmp/jo_rdst --recursive` → 上报 failed,本地无产物
- **修复**:
  - 引擎实现递归目录 put/get:目录内容镜像到目标目录(保留子目录结构、空目录);本地遍历先收集再传输,提前计算 `total`;符号链接/特殊文件与非法远端条目名显式拒绝;目标已存在默认拒绝,`--overwrite` 才合并替换。
  - CLI `jump fs get/put` 增加 `--recursive`;MCP `files` schema 文案与行为对齐;README 更新目录传输语义。
  - 新增引擎测试:`TestRecursivePutAndGetMirrorDirectoryTree`、`TestDirectoryTransferGuards`、`TestRecursiveDownloadRejectsUnsafeRemoteNames`;CLI 测试 `TestFsRecursiveFlagParsing`。

## J2 — `files` 传输失败时 CLI exit code 为 0(错误埋进 JSON)

- **状态**:fixed(v0.1.1)
- **严重度**:中(破坏所有依赖 exit code 的自动化/管道)
- **位置**:MCP `files` 工具(`internal/mcpserve/tools.go`)与调用包装层
- **现象**:操作 `state:"failed"` 时进程退出码为 0;参数校验类错误(如 `NOT_FOUND`、`rm requires confirm=true`)退出码才是 1。
- **复现**:`files get --path /tmp/<不存在的目录> --local-path /tmp/x --recursive`;输出含 `"state":"failed"`,但 `echo $?` → `0`
- **复核**:JumpOver 自带 CLI `jump fs get` 失败时已返回 exit 4(实测 `jump_cli_exit=4`);exit 0 来自 MCP 包装层在工具调用成功时一律返回 0。
- **修复**:MCP `files` 工具在等待窗口内完成且状态为 `failed`/`cancelled`/`unknown` 的传输现在返回工具错误(包含操作 ID、状态与错误码),包装层据此返回非零退出码;仍在 `running` 的传输句柄保持正常结果。新增 `TestFilesTransferFailureIsToolError`。

## J3 — 系统提示宣传的 `jms_*` 工具家族实际不存在(9/9 缺失)

- **状态**:closed — 非本仓库缺陷(宿主侧缓存不一致)
- **严重度**:低(不影响核心功能,但误导调用方、浪费排障时间)
- **位置**:宿主 MCP 目录/会话提示 vs `jumpserver` 服务器实际注册表
- **现象**:提示宣称存在 `jms_paths`、`jms_status`、`jms_terminal_usage_guide`、`jms_profile`、`jms_list_assets`、`jms_get_asset`、`jms_list_nodes`、`jms_list_connect_methods`、`jms_get_asset_access`;逐一探测全部返回 `unknown tool (-32602)`。
- **复核**:JumpOver `internal/mcpserve/tools.go` 实际注册的 14 个工具(`assets`、`auth_status`、`session_open`、`session_list`、`session_status`、`session_close`、`run`、`input`、`interrupt`、`read`、`wait`、`cancel`、`files`、`watch`)与服务器 instructions 一致,仓库内无任何 `jms_*` 引用;宿主 magpie 的 `mcp-hub-servers.json` 缓存条目也已指向 JumpOver 工具列表。`jms_*` 描述是宿主会话中残留的旧 JumpServer MCP 目录信息。
- **建议**:重启宿主/新开会话刷新 MCP 目录缓存即可;JumpOver 代码无需改动。

## J4 — `session_open` 多账号资产报错要求先知道 account id

- **状态**:closed — 误报,已改进报错文案(v0.1.1)
- **严重度**:低
- **位置**:`internal/jms/api.go` `Manager.Resolve`
- **现象**:一资产多账号且未指定账号时报 `AMBIGUOUS_ACCOUNT`,列出候选 `name / username (id)`。
- **复核**:`--account` 实际同时匹配账号 id、alias、name、username;实测 `session_open --asset f3cdeaa4-… --account 4090-ai` 成功开会话(原报告"仅接受 id"不成立)。`AMBIGUOUS_ACCOUNT` 文案已改为 `choose an account by id or name: ...`;新增 `TestResolveAccountByIDOrName` 覆盖按 id/name/username 选择与歧义报错。

---

## 附:已验证正常的部分(不作为 issue)

| 能力 | 结果 |
|---|---|
| `auth_status` | API 认证有效,`state: api_only`(web 登录过期,不影响 API/会话功能) |
| `assets` | 5 台资产正常列出 |
| 会话生命周期 | open → run → wait(有界)→ read → interrupt → cancel → close 全通 |
| 长命令 | `run` 15s 等待预算后返回 `running` + operation_id,`wait --timeout-ms` 恢复等待,输出/退出码正确 |
| 持久化 | `cd`/`export` 跨 run 保留,context 校验正确 |
| SFTP 单文件 | mkdir/ls/stat/put/get/mv/rm 全通,内容逐字节一致;覆盖需 `--overwrite`(ALREADY_EXISTS 提示),rm 需 `--confirm`,目录 rm 需 `--recursive`,报错文案均清晰 |
| 路径安全 | `--path /tmp/../../etc` 被拒:`remote path must not contain '..' components` |
| 交互 | `input --data X --newline` 成功喂给远端交互式 `read` |
| 错误路径 | 坏资产/坏会话/坏 operation 均 `NOT_FOUND` + 明确文案 |
