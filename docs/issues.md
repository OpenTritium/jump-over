# JumpOver Issue Log

> 历史实测记录（2026-12-18/19），行号锚点可能随重构变化；J1–J20 的修复均已随 `v0.2.0` 发布，状态以各条目为准。

针对 JumpServer MCP(`mcp__magpie_jumpserver__*`)的实测问题记录。
测试环境:JumpServer `http://192.168.100.56:50080`,资产 `4090`(192.168.100.56),账号 `4090-ai`,transport `native`。
首轮测试日期为 2026-12-18。J5–J8 使用隔离的本地登录、终端和 MCP 环境复现。J9–J19 于 2026-12-19 登录恢复后通过 daemon 模式直连 MCP 实测；写入测试仅使用 `/tmp` 下的临时目录，J13 的符号链接目标均为测试自建的 `/tmp` 文件/目录（另有一次指向 `/etc/passwd` 的只读验证，副本已删除）。J20 于 2026-12-19 在真实交互式 `jump login --remember` 流程中复现。

## 测试结论(先看这里)

核心链路**可靠可用**:会话生命周期(open/run/wait/read/status/close)、cwd/env 跨 run 持久化、单文件 SFTP(mkdir/ls/stat/put/get/mv/rm + 覆盖与 rm 保护)、交互 `input`(喂给交互式 `read` 成功)、`interrupt`/`cancel`(exit_code 130 / state cancelled)、错误路径(坏资产/坏会话/坏操作均返回清晰的 `NOT_FOUND`)。

J1/J2 已在 `v0.1.1` 修复，J3 属于宿主缓存问题，J4 复核后关闭。J5–J11、J13–J20 已修复并随 `v0.2.0` 发布；J12 为预期行为，仅补充工具说明。J18 的本地持锁写 terminal 风险已消除，JumpServer 网关侧背压延迟未在本次复测。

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

## J5 — 终端图像输出需要用户自行定位图片文件

- **状态**　已修复（v0.2.0）
- **复现**　在登录验证码阶段，旧版只提示打开文件。让命令在文字中输出 Kitty Graphics、iTerm2 内联图片或 Sixel 时，MCP 只返回包含控制序列的文本。
- **修复**　交互式 `jump login` 自动选择终端图像协议，也可用 `--captcha-protocol` 指定。常规终端可以直接查看字符图。MCP 将远端内联图像作为附件返回，保留文字和操作状态。`watch` 在同一批内合并分片，命令预览截断时可从保留事件恢复图像。
- **边界**　只接收内联图像数据。不会按远端给出的文件名打开本机文件，也不会向 MCP 提交登录凭据。

## J6 — 登录过期后按提示执行 `jump login` 仍无法输入密码

- **状态**　已修复（v0.2.0）
- **复现**　已有 profile 的网页登录过期且未保存密码。执行 `jump login` 再次得到 `AUTH_REQUIRED`。登录被拒后，`auth_status` 仍可能显示将来的到期时间。
- **修复**　沿用 profile 中的服务器和用户名，在本地终端明确提示输入密码。待处理的验证码或 MFA 可直接继续。仅已验证登录显示到期时间，被拒的保存密码保持暂停，直到本地登录成功。

## J7 — 长会话中 `read` 默认读到旧命令

- **状态**　已修复（v0.2.0）
- **复现**　会话已有超过 100 条事件时运行一条新命令，省略操作 ID 读取结果，旧版只检查首批事件。
- **修复**　CLI 与 MCP 都按事件游标查询最近的操作，避免把旧输出或旧图片当成当前结果。

## J8 — `watch` 仅订阅输出时错过停止条件

- **状态**　已修复（v0.2.0）
- **复现**　同时指定 `types=operation.output` 与 `until_operation`。旧版会跳过目标操作的结束事件，继续收取后续命令的输出。
- **修复**　结束条件独立于显示过滤器。MCP 的 `last_cursor` 包含已处理但未显示的结束事件。

## J9 — `files rm` 删除空目录返回 `CONFIRM_REQUIRED`，但实测要求的是 `recursive=true`

- **状态**:fixed
- **严重度**:中(错误码与真实原因不符，schema 行为描述不准确)
- **位置**:MCP `files` 工具 `internal/mcpserve/tools.go:104`、`internal/engine/files.go:77`、`internal/remote/native_transport.go:354`、`internal/remote/web_files.go:349`
- **现象**:对空目录调用 `files {action:"rm", path:"/tmp/jo-friction.fuA4Ahy5", confirm:true}` 返回:
  `CONFIRM_REQUIRED: remote path /tmp/jo-friction.fuA4Ahy5 is a directory; set recursive=true to delete its contents`
  - 已传 `confirm=true`，错误码却仍是 `CONFIRM_REQUIRED`。
  - 目录为空，文案却说 "delete its contents"。
  - schema 写的是 `rm: delete a non-empty directory`，但实现对任意目录都要求 `recursive=true`；传 `confirm:true, recursive:true` 后删除成功。
- **复现**:在活动会话中 `d=$(mktemp -d /tmp/jo-friction.XXXXXXXX)`，先 `files rm confirm=true`，再 `files rm confirm=true recursive=true`。
- **影响**:模型看到 `CONFIRM_REQUIRED` 可能只补 `confirm` 而再次失败，且不知道空目录也必须设置递归。
- **建议**:schema 改为“删除目录需要 `recursive=true`，可删除非空目录及其内容”；目录分支使用独立错误码或 `INVALID_ARGUMENT`，不要复用 `CONFIRM_REQUIRED`。
- **修复**:native/web 删除分支在目录缺少 `recursive=true` 时改为返回 `INVALID_ARGUMENT`，文案明确空目录同样需要递归；MCP schema 与 CLI 帮助同步改为“删除任意目录都需要 recursive”。新增引擎与真实 SFTP 测试。

## J10 — `cancel` 立即返回 `running`，马上执行下一条命令会短暂命中 `SESSION_BUSY`

- **状态**:fixed
- **严重度**:低(异步取消本身合理，但缺少提示)
- **位置**:MCP `cancel` 工具描述 `internal/mcpserve/tools.go:299`、`internal/engine/engine.go` `Engine.Cancel`
- **现象**:`run sleep 30 wait_ms=100` 返回 `running` 后调用 `cancel`，返回的操作仍是 `state:"running"`；紧接着调用 `run` 收到 `SESSION_BUSY: session ... is running o_...; wait, send interactive input, or interrupt it`。随后 `read wait_ms=3000` 返回 `state:"cancelled"`、`exit_code:130`，会话恢复可用。
- **影响**:调用方容易把 `SESSION_BUSY` 当成取消失败或会话故障，模型也可能立即重复执行命令。
- **建议**:在 `cancel` 返回的操作 `notice` 或工具描述中明确：取消是异步请求，需用 `wait`/`read` 等到终态后再复用会话。不要默认阻塞等待，避免远端卡死时取消工具本身无法返回。
- **修复**:`Engine.Cancel` 返回仍未终态的操作时写入异步等待 `Notice`；MCP `cancel` 描述同步说明需 `read`/`wait` 到终态后再复用会话。保持不阻塞取消。

## J11 — `watch` 使用 `until_operation` 时默认从历史游标 0 重放旧输出

- **状态**:fixed
- **严重度**:低(设计为收集最近事件，但工具描述引导了高噪声用法)
- **位置**:MCP `watch` 工具描述 `internal/mcpserve/tools.go:345`、`internal/engine/events.go` `Engine.Watch`
- **现象**:会话已有 3 条已完成命令，再调用 `watch {until_operation:"o_latest", types:"operation.output"}`（未传 `after`），返回事件包含前 3 条命令的输出，直到目标操作结束后才停止。
- **原因**:`after` 默认为 0；`until_operation` 只控制停止时机，不过滤目标操作之前的事件，`types` 也只过滤事件类型。
- **影响**:长会话中按工具描述“用 `until_operation` 等待后台任务”会带回大量旧输出，消耗上下文或误判输出属于目标任务。
- **建议**:工具描述明确：等待单个操作优先用 `read`/`wait`；使用 `watch` 跟随特定任务时应带上已知 `after` 游标，并说明 `until_operation` 不会限制事件来源。
- **修复**:保持默认重放行为以兼容历史观察，更新 MCP `watch` 工具及 `after`/`types`/`until_operation` 字段说明，并同步 CLI `jump watch` 帮助。

## J12 — 远端命令非零退出以正常 MCP 结果返回（预期行为，建议补充说明）

- **状态**:closed — 预期行为，仅补充文档建议
- **严重度**:低
- **位置**:MCP `run` 返回的 `model.Operation`
- **现象**:`run sh -c 'exit 7'` 返回正常 MCP 工具结果，字段为 `state:"failed"`、`exit_code:7`，CLI 则返回非零退出状态；MCP 调用方需要检查 `state`/`exit_code` 才能区分命令成功与否。
- **建议**:在 `run`/`read`/`wait` 的工具说明中明确非零退出通过操作字段表达，不依赖 MCP `isError`。

## J13 — SFTP 文件操作跟随远端符号链接，可读写/删除 `sftp_root` 之外的目标

- **状态**:fixed
- **严重度**:高(文件通道声明的虚拟 root 边界失效，存在误改/误删风险)
- **位置**:`internal/remote/native_transport.go:185` `List`、`:202` `Stat`、`:238` `Write`、`:335` `Remove`；递归遍历 `internal/engine/files.go:432` `collectRemoteTree`；web 传输需要同样核查
- **现象**:在远端 `/tmp/jo-fr.RFVvdHrF/uploaded/` 中创建指向 `/etc/passwd` 的符号链接 `leak` 后：
  - `files ls` 将 `leak` 报告为普通文件，mode `-rw-r--r--`、size 3295；
  - `files get --recursive` 成功完成，下载的本地 `leak` 为 3295 字节（副本已删除）；
  - 在自建的 `/tmp/jo-sym.waDy7iLp` 中，`link.txt -> target.txt` 时 `files put overwrite=true path=/tmp/.../link.txt` 把 `target.txt` 内容改写为 `PAYLOAD`；
  - `linkdir -> targetdir` 时 `files rm path=.../linkdir confirm=true recursive=true` 删除了 `targetdir/marker`（`dir-missing`）；
  - 对照：`rm link.txt` 只删除链接本身，`target.txt` 仍存在，文件链接与目录链接行为不一致。
- **原因**:native 路径通过 `ReadDirContext`/`Stat`/`Write`/`RemoveAll` 直接操作；`collectRemoteTree` 只检查条目名和 `child.Directory`，不检查符号链接，model `FileInfo` 没有显式 symlink 标记。服务端返回的目标类型掩盖了链接本身。
- **建议**:在 `List`/`Stat` 中暴露或使用 `Lstat` 检测符号链接；`collectRemoteTree` 遇到 symlink（文件或目录）直接以明确的 `INVALID_ARGUMENT` 拒绝，不递归进入；`Write`/`Remove` 在任何写入或删除前对目标路径做 `Lstat`/拒绝 symlink，禁止通过链接修改 `sftp_root` 之外的目标。补充本地及真实 SFTP 的 symlink 回归测试。
- **修复**:`FileInfo` 新增 `Symlink` 标记；native 传输在路径组件、读写、重命名和递归删除前同时检查 `Lstat` 与 `ReadLink`（实测该 JumpServer 的 `Lstat`/目录列表返回链接目标元数据，但 `ReadLink` 可正确识别链接），遇到符号链接返回 `INVALID_ARGUMENT`；递归下载/删除在修改前校验整棵树；web 传输识别 elFinder symlink MIME 并同样拒绝。进程内 SFTP 测试覆盖文件链接、目录链接、嵌套链接和断链写入；真实 JumpServer 已实测文件/目录链接的列表、读取、写入和删除拒绝。

## J14 — `files mv` 忽略 `overwrite=true`，报错却提示 “or overwrite explicitly”

- **状态**:fixed
- **严重度**:中(功能契约不一致，调用方无法按提示完成覆盖)
- **位置**:MCP schema `internal/mcpserve/tools.go:103`、`internal/engine/files.go:70` `case "mv"`、`internal/remote/native_transport.go:300` `Rename`（`:317` 错误文案）、`internal/remote/web_files.go` `Rename`
- **现象**:目标已存在时调用 `files {action:"mv", path:".../src", destination:".../dst", overwrite:true}` 返回:
  `ALREADY_EXISTS: rename destination .../dst exists; remove it first or overwrite explicitly`
  `src` 仍存在、`dst` 保持原内容。`files` schema 的 `overwrite` 字段描述为“allow replacing an existing file”，`nativeFiles.Rename` 注释还写着 with overwrite 使用 POSIX rename，但函数签名没有 overwrite 参数，engine 的 `mv` 分支也直接忽略了 `request.Overwrite`。
- **建议**:明确 `mv` 的语义。如果要支持覆盖，传入 overwrite 并在服务端支持 `posix-rename` 时原子替换、不支持时显式拒绝或安全降级；否则删除错误文案中的 “or overwrite explicitly” 并把 schema 的 overwrite 限定为 `put/get`。同步清理 `Rename` 的过时注释并补测试。
- **修复**:`Files.Rename` 增加 overwrite 参数，engine 与 CLI `jump fs mv --overwrite` 透传；native 在目标存在时使用 `posix-rename` 原子替换，缺少扩展或服务端拒绝时返回明确 `NATIVE_UNAVAILABLE`（当前 JumpServer 虽声明扩展但实测拒绝覆盖并保留原目标；客户端已改为明确报错而不是原始 SFTP failure）；web 传输明确拒绝原子覆盖。无 overwrite 时的报错改为“set overwrite=true to replace it”，补引擎与本地 SFTP 测试。

## J15 — 递归上传本地符号链接失败前，已经在远端创建目标目录

- **状态**:fixed
- **严重度**:低(失败操作留下部分远端状态)
- **位置**:`internal/engine/files.go:199` `uploadDirectory`、`:232` `collectUploadTree`、`:283` `prepareRemoteRoot`
- **现象**:本地目录 `/tmp/.../link-upload` 内含 `leak -> /etc/passwd`，调用 `files put recursive=true` 到新目标 `/tmp/jo-links.../tree` 时返回:
  `INVALID_ARGUMENT: upload source .../leak is not a regular file or directory`
  但随后 `ls` 远端父目录显示 `tree` 已经存在（空目录）。上传流程先 `prepareRemoteRoot` 创建目标目录，再 `collectUploadTree` 校验本地树。
- **影响**:被拒绝的请求仍改变远端；同类地把检查放在写入过程中时，后续条目失败也可能留下部分上传结果。
- **建议**:先完整校验本地树（以及必要的远端冲突预检），再创建目录或写入远端；若远端创建后失败，清理本次新建的空目录/部分文件。增加失败后远端状态断言。
- **修复**:`uploadDirectory` 先执行 `collectUploadTree` 完成整棵本地树校验，再调用 `prepareRemoteRoot`；若根目录由本次请求创建而后续失败，会清理该根目录；回归测试确认包含符号链接的递归上传失败后远端目标不存在。

## J16 — 单文件上传跟随本地符号链接，和递归上传的拒绝行为不一致

- **状态**:fixed
- **严重度**:低(本地用户本来可读取目标，但和文档/递归规则不一致)
- **位置**:`internal/engine/files.go` `upload`（`os.Stat` 跟随链接）、`:232` `collectUploadTree`（`WalkDir`/`Info` 拒绝符号链接）
- **现象**:本地 `link-single.txt -> single.txt`，`files put path=.../single local_path=/tmp/.../link-single.txt` 返回 `completed`、transferred 7，远端 `stat` 为普通文件 `-rw-rw-r--`；而把同一符号链接放进目录递归上传会被 `INVALID_ARGUMENT` 拒绝。J1 修复说明写的是符号链接显式拒绝。
- **建议**:顶层单文件也用 `os.Lstat`，拒绝符号链接或明确记录“单文件跟随链接”的例外并保证文档一致；增加单文件 symlink 回归测试。
- **修复**:`Engine.upload` 改用 `os.Lstat` 并在读取前拒绝符号链接，单文件与递归上传行为统一。

## J17 — `transport=web` 在当前 JumpServer 上 WebSocket 握手返回 200，无法建立会话

- **状态**:fixed
- **严重度**:中(显式选择的 web 传输不可用；auto/native 正常)
- **位置**:`internal/remote/web_terminal.go:148` `/koko/ws/terminal/` 端点、`internal/remote/web_terminal.go:58` `dialKoKo`
- **现象**:`session_open {asset:"4090", account:"4090-ai", transport:"web"}` 已成功获取连接 token，但随后失败:
  `open KoKo websocket: failed to WebSocket dial: expected handshake response status code 101 but got 200`
  未创建出 session；native 和 auto 都正常。
- **建议**:核对此 JumpServer 版本的 KoKo WebSocket 路径/子协议和部署前缀；确认是否应从服务端能力信息选择端点，并在错误里区分“端点返回普通 HTTP 页面（可能路径或版本不匹配）”和网络不可达。若部署确实不支持 KoKo，应在 transport=web 时给出明确的能力提示。
- **修复**:根因是本仓库 `kokoWebSocketURL` 把包含路径的 endpoint 整段当作 query，丢弃 `/koko/ws/terminal/` 路径，请求落到根路径后被重定向到登录页并跟随返回 200。现改为解析 endpoint 的 path/query 并与 base path 合并；握手客户端禁止跟随重定向，非 101 响应返回包含 HTTP 状态与排查提示的 `NATIVE_UNAVAILABLE`。已用当前 JumpServer 实测 `OpenTerminal(web)` 成功建立会话。

## J18 — 大量终端输出后紧接着执行下一条命令出现秒级延迟（远端网关背压待确认）

- **状态**:fixed — 本地持锁写 terminal 风险已修复；网关级背压未复测
- **严重度**:中(显著影响交互/自动化延迟)
- **位置**:`internal/engine/engine.go:219` `submit`（`:252` 在 `managed.mu` 锁内写 terminal）、`internal/remote/native_transport.go` `nativeTerminal.Write`
- **现象**:在当前 JumpServer 上先执行输出 N 字节的命令，再立即执行下一条命令，`run` 的调用耗时和 remote 命令实际开始时间随 N 增大:
  - 8192 字节：下一条 `run` 约 526 ms；16384 字节：约 1363 ms；32768 字节：约 4605 ms。
  - 下一条命令是 `date +%s.%N`，返回时间显示远端真正执行只用了数毫秒，时间差发生在命令被发送/开始执行之前。
  - 使用相同二进制和隔离的本地 SSH/paramiko fixture 测试 8192/32768 字节输出，下一条命令约 42/43 ms，无异常。
- **风险**:`submit` 在持 `managed.mu` 期间调用 `terminal.Write`；若远端 SSH 流控阻塞写入，`readTerminal` 也会因等待同一把锁停止读取终端输出，可能放大延迟甚至形成背压死锁。
- **建议**:确认 JumpServer/网关是否对大量 PTY 输出做限速；同时把 terminal 写入移出 `managed.mu` 或单独加写锁/队列，避免阻塞输出读取和事件持久化。增加大输出后紧接命令的集成测试。
- **修复**:`Engine.submit` 在完成状态登记后释放 `managed.mu` 再写 terminal，`readTerminal` 可在写入阻塞时继续读取输出；`nativeTerminal.Write` 串行化单次写入。新增阻塞写入测试确认写 terminal 期间会话锁可获取。JumpServer 网关自身背压属于外部因素，未在本次复测。

## J19 — `files mkdir` 对已存在目录返回成功（与 put/mv 的 `ALREADY_EXISTS` 不一致）

- **状态**:fixed
- **严重度**:低(不会破坏数据，但调用方无法区分新建与已存在)
- **位置**:`internal/remote/native_transport.go:283` `Mkdir`、`internal/remote/web_files.go` `Mkdir`
- **现象**:对已存在的 `/tmp/jo-fr...` 调用 `files {action:"mkdir", path:"..."}` 返回成功，未给出 `ALREADY_EXISTS`；同场景的 `put` 和 `mv` 都会明确返回 `ALREADY_EXISTS`。仓库内 `localFiles.Mkdir` 使用 `os.Mkdir`，本地语义会报 EEXIST。
- **建议**:确认是否要把 remote `mkdir` 统一为幂等语义；若不希望幂等，先 `Stat`/`Lstat` 并拒绝已存在目录，或至少在 schema/文档中写明幂等行为，避免跨 transport 不一致。
- **修复**:不依赖 JumpServer 的幂等实现，native/web 的 `Mkdir` 在创建前通过 `Lstat`/目录项查询预检，已存在（含符号链接）返回 `ALREADY_EXISTS`；本地 fixture 与真实 SFTP 测试通过。

## J20 — 已认证状态下执行 `jump login --remember` 返回 `SERVER_ERROR: server returned HTTP 302 for /core/auth/login/`

- **状态**:fixed
- **严重度**:中(阻止用户给当前有效登录补存 Keyring 密码，导致自动重新登录无法启用)
- **位置**:`internal/jms/login.go:64-70` 初始登录页 GET 只接受 `200`；`internal/cli/auth.go:51-100` 在 `remembered:false` 时进入完整登录；`internal/jms/jms.go:430-457` 持久化响应 Cookie
- **现象**:
  1. 先执行 `jump login`，交互输入密码/验证码后成功，返回 `state:"authenticated"`、`remembered:false`、`expires_at` 正确。
  2. 紧接着执行 `jump login --base-url http://192.168.100.56:50080 --username qinlongchuan --remember`，输入密码后立即失败:
     `jump: SERVER_ERROR: server returned HTTP 302 for /core/auth/login/`
     未能保存密码，`remembered` 仍为 `false`。
- **原因**:第一次登录成功后 daemon/profile 已持有有效的 JumpServer 会话 Cookie。第二次带 `--remember` 时，CLI 因为 `remembered:false` 不会走“已认证且无需登录”的快捷分支，而是继续走完整登录；`loginLocked` 用带有效 Cookie 的 HTTP 客户端请求登录页 `GET /core/auth/login/`，JumpServer 对该已登录会话返回 `302` 跳转，但代码要求登录页必须返回 `200`，于是经 `statusError` 报成 `SERVER_ERROR`。
- **影响**:用户无法在不先退出当前会话的情况下开启 `--remember`；按提示重新登录会被误导为服务器 302 错误，自动重新登录能力无法启用。
- **绕过方式**:先清除当前登录态，再用显式参数重新建立 profile:
  ```sh
  jump auth logout
  jump login --base-url http://192.168.100.56:50080 --username qinlongchuan --remember
  ```
  注意 `auth logout` 会删除 profile，所以第二条必须带 `--base-url` 和 `--username`；代价是当前会话被注销并需要重新输入密码和验证码。
- **建议修复**:重新登录不要复用已认证 Cookie 发送登录页请求。使用独立的干净 Cookie jar/临时候选 profile 完成验证码、MFA 和密码校验，全部成功后再把新 Cookie 和 Keyring 密码原子替换到当前 profile；如果用户输错密码或取消挑战，不破坏原有有效会话。为“已认证 profile 上执行 `jump login --remember`”及“重新登录失败保留原会话”补回归测试。
- **修复**:每次登录尝试使用独立的无 Cookie 临时候选 profile 完成验证码、MFA 和密码校验，成功后替换当前 profile 的 Cookie jar 并保存 Keyring 密码；密码错误或取消挑战时丢弃尝试并保留原会话。新增已验证状态下 `--remember` 成功与失败保留会话两组回归测试。

---

## 附录：首轮实测记录

| 能力 | 结果 |
|---|---|
| `auth_status` | 首轮使用的 `api_only` 已在 v0.1.1 移除，当前版本使用网页登录态。 |
| `assets` | 5 台资产正常列出 |
| 会话生命周期 | open → run → wait(有界)→ read → interrupt → cancel → close 全通 |
| 长命令 | `run` 15s 等待预算后返回 `running` + operation_id,`wait --timeout-ms` 恢复等待,输出/退出码正确 |
| 持久化 | `cd`/`export` 跨 run 保留,context 校验正确 |
| SFTP 单文件 | mkdir/ls/stat/put/get/mv/rm 全通,内容逐字节一致;覆盖需 `--overwrite`(ALREADY_EXISTS 提示),rm 需 `--confirm`,目录 rm 需 `--recursive`;目录删除的错误码/文案问题见 J9 |
| 路径安全 | `--path /tmp/../../etc` 被拒:`remote path must not contain '..' components` |
| 交互 | `input --data X --newline` 成功喂给远端交互式 `read` |
| 错误路径 | 坏资产/坏会话/坏 operation 均 `NOT_FOUND` + 明确文案 |
