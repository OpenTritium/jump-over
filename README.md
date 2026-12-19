# JumpOver

面向 agent 的 JumpServer 会话工具。`jump spawn` 为宿主提供独立的 stdio MCP 会话，`jump daemon` 常驻后台，直接为 HTTP MCP 客户端和本机 CLI 提供共享会话。

选择模式决定了谁持有远端连接。两种模式都支持连续执行命令、文件操作和按游标补读事件。远端空闲回收与最大连接时间遵循 JumpServer 策略。

## 安装

安装 [Go](https://go.dev/dl/) 后，可直接编译并安装为全局工具：

```sh
go install github.com/OpenTritium/jump-over/cmd/jump@latest
```

重复执行同一条命令即可升级，无需下载 release 二进制。安装目录为 `GOBIN`，未设置时使用 `$(go env GOPATH)/bin`；将该目录加入 `PATH`。

从本地源码安装使用 `just install`，或执行 `CGO_ENABLED=0 go install ./cmd/jump`。

## 构建与开发

使用 Go **1.27.5**，编译器和依赖版本固定在 `go.mod`。

```sh
CGO_ENABLED=0 go build -trimpath -o bin/jump ./cmd/jump
```

开发命令使用 [just](https://just.systems/)：

```sh
just tools      # 安装固定版本的 golangci-lint，校验发行包摘要
just fmt        # gofumpt + goimports
just lint       # 正确性、错误处理、HTTP 资源与 context 检查
just test       # race detector 与行为测试
just check      # 格式检查、lint、测试、编译
```

运行环境为 Linux 或 macOS。Linux 的“记住登录”使用 Secret Service，macOS 使用系统 Keychain。

## 登录

在运行 JumpOver 的机器上登录。只使用 `spawn` 时可以直接登录。使用共享会话时，先运行 `jump daemon` 或安装下方的 systemd 用户服务。

```sh
jump login --base-url https://jump.example.com --username alice --remember
jump auth status
```

密码在本地隐藏输入；`--remember` 将密码交给系统凭据库，以便网页登录态失效后重新登录。有效登录态按服务器机制自动续期，遇到验证码、MFA 或被拒绝的密码时提示用户处理。系统凭据库不可用会明确报错，不把密码悄悄保存成明文。

自动化入口可用 `--password-stdin` 读取一行密码。不要把密码放进命令行参数、仓库、MCP 配置或模型对话。

已有 profile 直接运行 `jump login`。登录仍有效时返回当前状态，失效时沿用已有服务器和用户名并提示输入密码。daemon 运行时可以跨 CLI 调用继续验证码或 MFA。单独使用 `spawn` 时，请在同一次本地登录中完成验证。`jump login --validate` 只报告状态，不提示输入。`jump auth status` 只在登录已验证且服务器提供到期时间时显示 `expires_at`。

验证码图片和提示显示在本地交互终端，stdout 保留给命令结果。默认根据终端环境选择 Kitty Graphics、iTerm2 内联图片或 Sixel。其他常规终端和多路复用器默认用字符显示。可用 `jump login --captcha-protocol=kitty` 指定协议，选项为 `auto`、`kitty`、`iterm2`、`sixel`、`text` 和 `none`。选择 `none`、终端为 `dumb` 或图片无法解码时，提示会保留文件路径。

用 `--profile` 选择不同登录配置。`JUMPOVER_STATE_DIR` 或根参数 `--state-dir` 可切换独立的状态目录。

## 会话与命令

CLI 的会话命令连接本机常驻的 `jump daemon`，与 HTTP 客户端共用会话。`spawn` 的私有会话仅能通过启动它的宿主访问。

```sh
jump assets
jump open prod-web --account deploy
jump sessions
```

后续使用 `open` 返回的 `session_id`。只有一个活动会话时，CLI 和 MCP 都可用 `-` 代替 ID。范围限于当前 `spawn` 或所连接的 `daemon`，已关闭的会话不参与选择。

```sh
jump run s_example --wait 2s -- 'cd /srv/app && export APP_ENV=prod && pwd'
jump run s_example --wait 2s -- 'printf "%s\n" "$APP_ENV"'
jump status s_example
```

同一 shell 保留 `cd`、导出变量等状态。每条托管命令完成后重新确认实际目录、用户名和 UID。PTY 输出是合并的终端输出。

`run` 等待预算用尽时返回 `running` 与 `operation_id`；远端命令仍由 daemon 管理：

```sh
jump wait s_example o_example
jump read s_example o_example
jump watch s_example --after 0
jump cancel s_example o_example
```

- `wait` 仅等待操作，不设定远端执行寿命。
- `read` 查询指定操作，省略操作 ID 时返回最近一次操作。
- `watch` 按游标补读并持续输出 NDJSON，供宿主后台任务或 Monitor 使用。`--until-operation` 在目标操作结束时停止，即使显示过滤器排除了结束事件。
- `input` 发送交互输入；`interrupt` 向前台终端发送 Ctrl-C。取消以远端实际完成记录为准。
- `request_id` 对重复提交去重；相同 ID 携带不同命令会被拒绝。
- 交互式 Bash 会话会把单行命令直接作为真实输入行发送，JumpServer 的命令过滤、黑名单和审计能看到原始命令；多行命令仍使用兼容包装。命中 JumpServer 命令拒绝规则时返回 `COMMAND_FORBIDDEN`；命中风险确认提示时取消并返回 `COMMAND_CONFIRMATION_REQUIRED`；命中命令复核时默认取消并返回 `COMMAND_REVIEW_REQUIRED`，显式使用 `--confirm-review`（MCP: `confirm_review=true`）才会提交审核并等待审批结果。

需要多个独立任务并行时创建不同 session。同一 shell 同时运行一个托管前台命令。

```sh
jump close s_example
```

服务器关闭、网络失联或 daemon 重启后，旧 session ID 不会被重新绑定到新 shell。旧的目录、环境变量和切换用户状态不会自动恢复。新会话返回 `context_reset` 提示以及重新确认的 `cwd`、用户和 UID。断线命令的结果可能为 `unknown`；先检查远端状态，再决定后续操作。后台进程可能仍然存在。

## 文件

文件通道按需建立，使用 session 绑定的登录账号；终端里的 `sudo/su`、`cd` 不会改变文件通道身份或路径范围。

```sh
jump fs ls s_example /
jump fs ls --recursive s_example /srv
jump fs put s_example ./build.tar /build.tar
jump fs stat s_example /build.tar
jump fs get s_example /build.tar ./downloaded.tar
jump fs mv s_example /build.tar /build.saved.tar
jump fs rm s_example /build.saved.tar --confirm
jump fs put --recursive s_example ./dist /dist
jump fs get --recursive s_example /dist ./dist-copy
```

路径位于 JumpServer 提供的文件根目录中；该根目录可能映射到服务器的 `/tmp` 等位置。上传、下载默认拒绝覆盖，显式使用 `--overwrite` 才允许替换。上传先写入同目录临时文件，校验大小后再发布；覆盖已有文件时先保留备份并在失败时恢复，避免中断或取消丢掉原文件。下载在本地落盘后保留远端权限位和修改时间。`ls --recursive` 返回所有后代条目而不跟随符号链接；`stat` 与目录列表会包含符号链接的 `link_target`。目录 `get`/`put` 只接受 `--recursive`：上传把本地目录内容镜像到远端目标目录，下载把远端目录树写入本地目标目录；已有目标目录默认拒绝写入，`--overwrite` 才允许合并并替换同名文件。删除任何目录（包括空目录）都需要 `--recursive`。`mv` 默认拒绝已存在的目标；`--overwrite` 仅在通道支持原子替换时生效，否则明确报错。本地和远端符号链接都会被拒绝，不会跟随链接读写或递归删除。文件传输同样返回操作 ID、进度和完成事件。

文件操作会先检查 JumpServer 返回的协议与账号动作权限：`get` 需要 `download`，`put`/`mkdir`/`mv` 需要 `upload`，`rm` 需要 `delete`；缺失时直接返回 `PERMISSION_DENIED`。空闲的 SFTP 通道断开后，`ls`/`stat` 和 `get` 会重开通道重试一次；写操作不会自动重放，避免重复修改远端状态。

原生 SSH/SFTP 与 KoKo 网页通道在连接建立阶段选择；已经派发的操作不会因切换通道而重新执行。

## Agent 接入

| 启动命令 | MCP 连接 | 会话范围 | 断开客户端后 |
| --- | --- | --- | --- |
| `jump spawn` | stdio | 当前宿主启动的单个进程 | 关闭远端连接并丢弃本次历史 |
| `jump daemon` | Streamable HTTP | 同一 daemon 的各个客户端和本机 CLI | 远端连接继续由 daemon 持有，历史保留 |

### spawn 随宿主运行

把下面的配置交给支持 stdio 的宿主。宿主负责启动进程并保持标准输入打开，无需 systemd、监听端口或 MCP 令牌。

```json
{
  "command": "jump",
  "args": ["spawn"]
}
```

宿主关闭输入管道或退出后，`spawn` 回收 SSH、Web 终端和文件通道。重新启动或另开一个 `spawn` 会得到独立的空会话列表。远端自行脱离终端的后台任务仍可能存在。

`spawn` 读取本地登录配置。登录过期时，在同一用户和状态目录下运行 `jump login`，已有宿主下一次访问会读取新配置。保存密码、自动重新登录和交互式验证由本地登录命令或常驻 daemon 处理。

### daemon 持续运行

直接运行 `jump daemon`，或在 Linux 宿主机的源码目录执行以下命令，由 systemd 用户实例管理一个常驻服务。

```sh
just install
just units
jump login
```

daemon 在首次启动时创建私有令牌文件，后续启动沿用该令牌。默认值如下。

| 内容 | 路径 |
| --- | --- |
| 登录配置、known_hosts、daemon 的数据库与 `mcp.token` | `$XDG_STATE_HOME/jumpover`（默认 `~/.local/state/jumpover`） |
| CLI 控制 socket、进程锁、spawn 临时数据 | `$XDG_RUNTIME_DIR/jumpover` |
| 覆盖目录 | `JUMPOVER_STATE_DIR`、`JUMPOVER_RUNTIME_DIR` 或根参数 `--state-dir` |

MCP 客户端直接连接 daemon 的 `/mcp`。CLI 通过同一进程的私有 Unix socket 访问会话和登录接口，登录接口只在本机 socket 上提供。使用 `jump daemon --listen=127.0.0.1:18766 --token-file=/path/to/token` 可以指定其他回环端口和已有的私密令牌文件。

在 Magpie 等客户端中选择 Streamable HTTP，填入以下地址和请求头。将 `<token>` 替换为宿主机 `~/.local/state/jumpover/mcp.token` 的单行内容，保留 `Bearer ` 前缀。Flatpak 客户端只需能访问宿主机回环网络，无需配置启动命令和目录变量。

```json
{
  "transport": "http",
  "url": "http://127.0.0.1:18765/mcp",
  "headers": {
    "Authorization": "Bearer <token>"
  }
}
```

令牌授予该用户的全部 MCP 工具权限，包括执行远端命令和读写文件。文件权限设为 `0600`，自备令牌应为至少 32 个字符的随机 Bearer 令牌。更换令牌后重启 `jumpover-daemon.service` 并同步更新客户端。HTTP 只接受回环地址，Host 必须匹配监听地址或同端口的 `localhost`，有 Origin 时须与请求同源。

```sh
systemctl --user status jumpover-daemon.service
journalctl --user -u jumpover-daemon.service -f
```

已有 stdio 客户端将启动命令改为 `jump spawn`。从旧的 socket 激活部署升级时，先确认会话可以关闭，再停用原有的 `jumpover-daemon.socket` 和已安装的 `jumpover-mcp.socket`、`jumpover-mcp.service`，随后运行 `just units`。停止或重启 daemon 会关闭它持有的连接，客户端重连后可以查看历史。

### 会话与输出

CLI 默认输出 JSON，`watch` 输出 NDJSON。主动提醒通过 `watch` 接入宿主的后台通知能力。会话记录保留期间可通过 `read`、`wait` 补读结果。

`run`、`read`、`wait`、`cancel` 和 `watch` 会将远端程序直接输出的 Kitty Graphics、iTerm2 内联图片及 Sixel 图像作为 MCP 图片附件返回。正文用 `[image 1]` 等标记保留位置，重复图片共用一个附件。远端程序需发送图像数据，单独打印路径或请求读取终端所在机器上的文件不会触发下载。

每次回复最多附带 8 张不同图片，合计最多 4 MiB。单帧上限为 6 MiB，每张图片最多 8,388,608 像素，宽高各不超过 8192。`watch` 在同一批事件内拼接分片。遇到跨批分片，可在结束后按操作 ID 调用 `read`。若命令预览中仍有图片协议标记，MCP 会尝试从保留的事件中恢复总计不超过 6 MiB 的命令输出。历史已回收或超出限制时保留原预览。

密码和 MFA 在本地 CLI 中处理，MCP 工具不接收登录密码。

## 状态与保留

配置、凭据引用、数据库和已知主机密钥放在用户状态目录，目录权限为 `0700`，敏感状态文件为 `0600`。原生 SSH 首次连接记录主机密钥，后续密钥变化拒绝连接。

daemon 使用 bbolt 持久化会话与操作记录。`spawn` 只保留当前进程的临时记录。事件按序保留并受配额限制。超过保留窗口的游标会报告明确缺口。daemon 重启保留历史记录，原来的远端连接无法恢复。
