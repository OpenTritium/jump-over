# JumpOver

面向 agent 的 JumpServer 会话工具。一个 `jump` 程序提供 CLI、自动启动的本地 daemon 和 MCP stdio 服务。

CLI 调用结束后，daemon 继续持有远端 shell；终端、文件操作和可补读事件归属于明确的 session。远端空闲回收与最大连接时间遵循 JumpServer 策略。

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

运行环境为 Linux 或 macOS；本地通信使用受当前用户权限保护的 Unix socket。Linux 的“记住登录”使用 Secret Service，macOS 使用系统 Keychain。

## 登录

安装后执行：

```sh
jump login --base-url https://jump.example.com --username alice --remember
jump auth status
```

密码在本地隐藏输入；`--remember` 将密码交给系统凭据库，以便网页登录态失效后重新登录。有效登录态按服务器机制自动续期，遇到验证码、MFA 或被拒绝的密码时提示用户处理。系统凭据库不可用会明确报错，不把密码悄悄保存成明文。

自动化入口可用 `--password-stdin` 读取一行密码。不要把密码放进命令行参数、仓库、MCP 配置或模型对话。

`jump auth status` 报告当前 profile 的登录状态与到期时间；登录态失效时按提示在本地终端重新执行 `jump login`。

用 `--profile` 选择不同登录配置。`JUMPOVER_STATE_DIR` 或根参数 `--state-dir` 可切换独立的状态目录。

## 会话与命令

```sh
jump assets
jump open prod-web --account deploy
jump sessions
```

后续使用 `open` 返回的 `session_id`：

```sh
jump run s_example --wait 2s -- 'cd /srv/app && export APP_ENV=prod && pwd'
jump run s_example --wait 2s -- 'printf "%s\n" "$APP_ENV"'
jump status s_example
```

同一 shell 保留 `cd`、导出变量等状态。每条托管命令完成后重新确认实际目录、用户名和 UID。PTY 输出是合并的终端输出。

`run` 等待预算用尽时返回 `running` 与 `operation_id`；远端命令仍由 daemon 管理：

```sh
jump wait s_example o_example
jump read s_example --after 0
jump watch s_example --after 0
jump cancel s_example o_example
```

- `wait` 仅等待操作，不设定远端执行寿命。
- `read` 按游标补读事件；读取不会消耗其他观察者的输出。
- `watch` 持续输出 NDJSON，供宿主后台任务或 Monitor 使用。
- `input` 发送交互输入；`interrupt` 向前台终端发送 Ctrl-C。取消以远端实际完成记录为准。
- `request_id` 对重复提交去重；相同 ID 携带不同命令会被拒绝。

需要多个独立任务并行时创建不同 session。同一 shell 同时运行一个托管前台命令。

```sh
jump close s_example
```

服务器关闭、网络失联或 daemon 重启后，旧 session ID 不会被重新绑定到新 shell。旧的目录、环境变量和切换用户状态不会自动恢复。新会话返回 `context_reset` 提示以及重新确认的 `cwd`、用户和 UID。断线命令的结果可能为 `unknown`；先检查远端状态，再决定后续操作。后台进程可能仍然存在。

## 文件

文件通道按需建立，使用 session 绑定的登录账号；终端里的 `sudo/su`、`cd` 不会改变文件通道身份或路径范围。

```sh
jump fs ls s_example /
jump fs put s_example ./build.tar /build.tar
jump fs stat s_example /build.tar
jump fs get s_example /build.tar ./downloaded.tar
jump fs mv s_example /build.tar /build.saved.tar
jump fs rm s_example /build.saved.tar --confirm
jump fs put --recursive s_example ./dist /dist
jump fs get --recursive s_example /dist ./dist-copy
```

路径位于 JumpServer 提供的文件根目录中；该根目录可能映射到服务器的 `/tmp` 等位置。上传、下载默认拒绝覆盖，显式使用 `--overwrite` 才允许替换。目录只接受 `--recursive`：上传把本地目录内容镜像到远端目标目录，下载把远端目录树写入本地目标目录；已有目标目录默认拒绝写入，`--overwrite` 才允许合并并替换同名文件。删除目录还需要 `--recursive`。文件传输同样返回操作 ID、进度和完成事件。

原生 SSH/SFTP 与 KoKo 网页通道在连接建立阶段选择；已经派发的操作不会因切换通道而重新执行。

## Agent 接入

### 运行与目录

CLI、MCP 与宿主 agent 共用同一个本地 daemon；状态与运行文件按 XDG 目录约定分离：

| 内容 | 路径 |
| --- | --- |
| 状态（数据库、凭据、known_hosts、兜底日志） | `$XDG_STATE_HOME/jumpover`（默认 `~/.local/state/jumpover`） |
| 运行文件（控制 socket、启动锁） | `$XDG_RUNTIME_DIR/jumpover` |
| 覆盖目录 | `JUMPOVER_STATE_DIR`、`JUMPOVER_RUNTIME_DIR` 或根参数 `--state-dir` |

推荐由 systemd user unit 管理宿主 daemon（socket 激活，日志进 journal）：

```sh
just units                                            # 安装并启动 jumpover-daemon.socket
systemctl --user status jumpover-daemon.socket        # 查看状态
journalctl --user -u jumpover-daemon.service -f       # 查看日志
```

未安装 unit 时，CLI 与 MCP 会在首次调用时自动拉起前台 daemon；安装后优先通过 `systemctl --user start jumpover-daemon.socket` 按需启动。

### 统一入口

可执行命令的 agent 使用 CLI：默认输出 JSON，`watch` 输出 NDJSON。支持 MCP 的 agent 使用统一的 stdio 入口：

```sh
jump mcp serve
```

沙箱（如 Flatpak 应用）内通过宿主入口连接同一 daemon，沙箱内外共用会话：

```sh
flatpak-spawn --host jump mcp serve
```

在沙箱宿主（如 Magpie）的 MCP 配置中固定两个目录变量，避免继承沙箱内路径：

```json
{
  "command": "flatpak-spawn",
  "args": ["--host", "jump", "mcp", "serve"],
  "env": {
    "JUMPOVER_STATE_DIR": "/home/USER/.local/state/jumpover",
    "JUMPOVER_RUNTIME_DIR": "/run/user/UID"
  }
}
```

所有宿主共用 daemon 的 session 和操作状态。主动提醒通过 `watch` 接入宿主的后台通知能力；收到协议通知是否能唤醒模型由宿主决定。基础工作流始终可通过 `read`、`wait` 恢复。

密码和 MFA 在本地 CLI 中处理，MCP 工具不接收登录密码。

## 状态与保留

配置、凭据引用、数据库和已知主机密钥放在用户状态目录，目录权限为 `0700`，敏感状态文件为 `0600`。原生 SSH 首次连接记录主机密钥，后续密钥变化拒绝连接。

会话与操作记录使用 bbolt 持久化，事件按序保留并受配额限制。超过保留窗口的游标会报告明确缺口；daemon 重启保留历史记录，不伪装成恢复了原来的远端连接。
