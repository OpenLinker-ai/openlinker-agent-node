# 把 Agent Node 装成后台服务

English: [background-service.md](./background-service.md)

`openlinker-agent-node service` 把 Node 装成当前用户的后台服务：macOS 上是
LaunchAgent，Linux 上是 systemd 用户单元。Windows 不支持，在那里任何 `service`
子命令都会报"not supported"，不写任何文件。

装成服务只改变进程由谁启动、由谁保活。Node 的身份、凭据、登记的特性、数据目录、
spool 和会话目录都不变，也不会自动升级。一个进程仍然只服务一个 Agent：多个 Agent
就装多个服务，各有自己的名字、环境文件和数据目录。

## 命令

```text
openlinker-agent-node service install --name <名> --env-file <文件>
openlinker-agent-node service status [--name <名>] [--json]
openlinker-agent-node service restart --name <名>
openlinker-agent-node service uninstall --name <名> [--purge-env]
openlinker-agent-node service run --name <名>
```

`<名>` 为 1 到 32 个小写字母、数字或连字符，首尾必须是字母或数字。`service run`
由服务单元调用，一般不需要手动执行。其他任何参数都按用法错误处理，不启动任何东西。

## 环境文件

配置仍然只用环境变量，写在一个文件里，用 `--env-file` 传入：

```text
# 每行一个 NAME=value
OPENLINKER_URL=https://openlinker.example
OPENLINKER_AGENT_ID=22222222-2222-4222-8222-222222222222
OPENLINKER_AGENT_TOKEN=ol_agent_xxx
OPENLINKER_AGENT_NODE_DATA_DIR=/Users/me/.local/state/openlinker-agent-node/claude-review
OPENLINKER_AGENT_NODE_ADAPTER=claude
OPENLINKER_AGENT_NODE_CLAUDE_BIN=/Users/me/.local/bin/claude
```

- 空行和以 `#` 开头的行会被忽略。
- 第一个 `=` 之后的内容原样作为取值。不要加引号，也不要写 `export`：带引号的取值、
  重复的变量名、变量名两侧有空格、控制字符都会被拒绝，报错只说行号，不回显取值。
- `OPENLINKER_AGENT_NODE_DATA_DIR` 必须设置，而且是绝对路径。
- 文件里可以写 `PATH` 和其他非 Node 的变量（例如 `ANTHROPIC_API_KEY`）。

`install` 把这个文件逐字节复制成 `service.env`。以后要改配置，改 `service.env` 再执行
`service restart`。

## `install` 做什么

1. 用与 `--check-config` 相同的校验检查环境文件。校验只看环境文件和你的主目录，
   安装时所在终端里 export 的变量不属于服务，不参与校验。
2. 解析数据目录路径里的符号链接，与已装的服务比对，相同就拒绝。同名服务已装也拒绝。
3. 写入 `service.env`（目录 `0700`、文件 `0600`）和服务单元，让服务管理器启动它。
4. 最多等 30 秒，只认这一次启动的结果：

   | 启动的 Node 报告 | 结果 |
   | --- | --- |
   | 已退出（配置错误、数据目录被占用、平台拒绝发现请求等） | 失败。停止服务，确认已停止后移除单元，并打印原因 |
   | 已持有数据目录的锁，并且已连上平台 | 成功："installed and connected to the platform" |
   | 已持锁，但在时限内没有连上平台 | 成功并提示："has not connected to the platform yet"。Node 会继续重试，用 `service status` 查看 |
   | 时限内既没退出也没持锁 | 失败，同样回滚 |

   回滚时如果确认不了服务已经停止，单元文件会保留，错误信息里会说明；等服务管理器
   恢复后执行 `service uninstall`。
5. 安装失败时保留 `service.env`，与默认的 `uninstall` 相同。

"持锁"指 SDK 自己对数据目录加的单进程锁。`service run` 一上来先打开 SDK 的存储，
再把同一个存储交给 Worker，所以数据目录正被前台 Node 占用时，哪怕平台很慢或连不上，
安装也会失败。打开存储会让 Worker 的会话代次前进一格，即使随后没连上平台也是如此；
Worker 身份和尚未确认的记录都保留。

安装时的握手用到服务目录里两个短暂存在的文件：`start-request`（这一次启动的标识，
由第一个 `service run` 读走）和 `start-<标识>.json`（它的进展）。更早或更晚的启动留下的
标记带的是别的标识，不会被当成这一次的。`install` 结束时会删掉这两个文件。

## 服务实际运行的是什么

单元执行 `<本程序> service run --name <名>`。它读取 `service.env`，写进自己的环境，
之后与不带参数启动完全相同。

- `service.env` 里的变量优先。服务管理器碰巧传进来、而 `service.env` 没有设置的
  `OPENLINKER_*` 变量会被丢弃，所以实际运行的配置就是 `install` 校验过的那一份。
- 工作目录是你的主目录。请显式设置 `OPENLINKER_AGENT_NODE_CWD` 或 Provider 的工作区，
  不要依赖它。
- 单元的 `PATH` 是 `/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin`，不是终端里的那个。
  Provider 或命令的可执行文件不是绝对路径、在服务的 `PATH` 里又找不到时，`install`
  会给出警告。请写绝对路径，或者在环境文件里设置 `PATH`。
- 登录时启动；崩溃或以非零状态退出后自动重启。正常停止（`SIGTERM`，退出码 0）不重启。
- 服务管理器等待正常停止的时间是 25 秒，比 Node 自己 15 秒的停机上限长。
- 单元里记录的是执行 `install` 的那个程序的路径。升级时替换该文件，再执行
  `service restart`。不会自动升级；改变登记的特性集合仍要走受控升级或重新登记。

### 文件位置

| | macOS | Linux |
| --- | --- | --- |
| 服务目录 | `~/Library/Application Support/openlinker-agent-node/services/<名>/` | `${XDG_CONFIG_HOME:-~/.config}/openlinker-agent-node/services/<名>/` |
| 单元 | `~/Library/LaunchAgents/ai.openlinker.agent-node.<名>.plist` | `${XDG_CONFIG_HOME:-~/.config}/systemd/user/openlinker-agent-node-<名>.service` |
| 日志 | `~/Library/Logs/openlinker-agent-node/<名>.log` | `journalctl --user -u openlinker-agent-node-<名>.service` |

服务目录里有 `service.env` 和 `status.json`（运行中的 Node 最近一次报告的状态）。
`service.env` 里可能有长期有效的 Agent Token 和模型 API key：不要放宽它的权限，
它的备份也按密钥对待。

### macOS

LaunchAgent 属于图形登录会话（`gui/<uid>`）：登录时启动，而不是开机时启动；
没有登录桌面、只通过 SSH 执行 `install` 会在服务管理器那一步失败。日志文件不会自动轮转。

### Linux

systemd 用户单元在你最后一个会话结束时停止，开机也不会自动启动，除非开启了 linger。
`install` 会检查；没开或者查不出来时，打印开启的命令：

```bash
loginctl enable-linger "$USER"
```

Node 不会替你执行这条命令。

## `status`

`status` 显示单元状态、进程号、是否已连上平台、上次退出的原因、日志位置和环境文件，
并注明"共用同一个登录状态目录的实例默认串行，一次只跑一个 Run"。`--json` 输出同样的
字段；不带 `--name` 时列出全部实例。

`connected` 的含义是：服务管理器当前运行的那个进程报告过"Runtime 会话已就绪"。
每次启动只报告一次；之后网络短暂中断、SDK 正在恢复时，它不会变化。

## 共用登录目录的实例

开启原生隔离的 Codex、Claude Node，如果共用同一个 Provider 登录目录（同一个 `HOME`），
它们之间一次只放行一个 Run。等待中的 Run 占着自己的并发名额，等待时间算在超时里。
详见[原生会话隔离](./native-session-isolation.zh-CN.md)。

设置 `OPENLINKER_AGENT_NODE_HOST_AUTH_WAIT_STATUS_EVENT=true` 后，等待中的 Run 会多发
一个 `run.status.changed` 事件：
`{"provider":"<codex|claude>","status":"provider_waiting_host_lock","phase":"provider_waiting_host_lock"}`。
事件里没有路径，也没有身份。默认关闭，关闭时事件流与增加这个变量之前完全相同。

## `uninstall`

`uninstall` 停止服务，等服务管理器确认已停止，再移除单元。它保留 `service.env`，
任何情况下都不碰数据目录。加 `--purge-env` 才删除 `service.env` 和服务目录。
macOS 上的日志文件保留。

## 验收

`scripts/test-service-acceptance.sh` 会安装真实的用户服务，所以只在一次性的 CI 运行器上
运行：`CI=true` 和 `OPENLINKER_TEST_SERVICE_ACCEPTANCE=install-real-user-service`
没有同时设置时拒绝执行。它接在已经运行 `scripts/test-native-session-isolation.sh` 的
macOS 和 Ubuntu 任务里，使用锁定版本的官方 Claude 客户端、锁定版本的沙箱运行时和本机的
模型夹具，不使用任何账号或真实凭据。先对假的服务管理器、再对真实的服务管理器检查：

- 安装，并从服务环境里经真实的 Provider 客户端完成一个 Run；
- 杀掉进程后自动恢复，Worker 身份不变；
- 共用登录目录的两个实例串行，只有打开了开关的实例发出等待状态事件；
- 第二个实例指向同一个数据目录被拒绝；
- 数据目录被前台进程占着时安装失败并回滚；
- 卸载后 `service.env` 和数据目录都在，`--purge-env` 只删 `service.env`。

不需要 Provider 客户端的同一套流程可以在任何一次性的机器或容器上运行：同样设置这两个变量，执行
`go test -run '^TestServiceAcceptanceWithHTTPBackend$' ./cmd/openlinker-agent-node`，
它会安装使用 HTTP 适配器的真实服务，并要求 `RUNNER_TEMP` 指向一个用来放被安装程序的目录。
这两个测试都不要在自己日常使用的机器上运行。

有两件事在托管运行器上做不了，宣布某个环境验收通过之前需要在真实机器上人工检查并留记录：

1. **登录时启动。** 安装服务，重启或者注销后重新登录，用 `service status` 确认 Node
   在没有任何手动操作的情况下已经运行并连上平台。记录系统版本、Node 版本、`status` 的
   输出，以及从登录到"已连接"的时间。
2. **Linux 的 linger。** 在真实的 Linux 主机上开启 linger，退出所有会话，从另一个账号
   或者重启后确认单元仍在运行、Agent 可以访问。再在关闭 linger 的情况下重复一次，
   记录单元在退出登录时停止。
