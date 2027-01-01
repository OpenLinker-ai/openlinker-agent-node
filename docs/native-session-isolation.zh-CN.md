# 原生会话隔离

**实验性，Codex、Claude Code 和 ACP Agent 默认开启，支持 macOS 与 Linux。**
每个会话有自己的文件；任务运行的程序碰不到其他会话、凭据、其他程序和网络。主要内容：

- [认证与工具的边界](#认证与工具的边界)，以及[任务仍然能看到什么](#任务仍然能看到什么)
- [资源限额](#资源限额)和[旧会话清理](#旧会话清理)
- [配置](#配置)，含每个系统要求的客户端版本
- [启动时检查什么](#启动时检查什么)

ACP Agent（例如 Gemini CLI）的隔离方式不同：整个 Agent 在 Node 自己的沙箱里运行，需要一把
从不进入沙箱的 API key，见[Agent 适配统一规范](agent-adapter-standard.zh-CN.md#acp-agent-怎样隔离)。
下面关于限额、清理和启动检查的内容对它同样适用。

Codex 和 Claude Code 继续使用这台电脑上的登录。
请先用运行 Node 的同一系统用户，按官方方式登录或配置客户端。
开启 `SESSION_ISOLATION=native` 不需要在每个沙箱重新登录，也不强制提供新的
`CODEX_API_KEY` / `ANTHROPIC_API_KEY`。Node 不读取、复制、刷新或代理订阅 token。

## 认证与工具的边界

官方客户端是可信宿主进程，继续负责自己的认证；模型控制的工具单独受限制：

- Codex 使用命名文件权限配置和系统沙箱，工具使用私有 HOME 与精简环境。
  新建及恢复 thread 都不再传旧的 sandbox 覆盖参数，避免覆盖精确文件权限。
  明确关闭客户端内执行的 `view_image` 和主机配置的 `notify` 命令，即使用户配置开启它们。
- Claude 保留原来的 HOME / CLAUDE_CONFIG_DIR，使用 `--safe-mode --restricted`，
  不使用会跳过订阅认证的 `--bare`。**本地工具默认只开 Bash**；显式配置才能开启
  Read/Edit/Write/Glob/Grep，它们受客户端权限检查，不在 OS 沙箱中。
  Bash 使用客户端系统沙箱，要求初始化成功、禁止排除命令和无沙箱重试。
  命令环境始终禁用凭据：macOS 另开全局子进程清理，Linux 使用常规 Bash 沙箱的
  credential deny 规则和 PID/proc 命名空间。Claude 2.1.259 的全局清理开关会额外
  放宽 Linux 可写目录，本模式在 Linux 明确关闭该开关。
  `CLAUDE_CODE_TMPDIR` 也设为本轮私有临时目录，避免命令收尾记录使用公共 `/tmp/claude-<uid>`。
  在 macOS 上，私有路径太长时 Claude Code 会不作提示地改用这个公共路径。Node 自己的目录足够短；
  [`SESSION_TEMP_ROOT`](#配置) 太长时会拒绝启动。
- 在 macOS 上，两个公共临时目录 `/tmp` 和 `/var/tmp` 都对工具关闭，每个会话有自己的临时目录。
- 任务留在工作目录里的东西不会在沙箱外启动程序。命令可以在那里留下一个 Git 仓库，由仓库的设置指定要启动的程序。
  Node 不在这个工作目录里运行 Git；客户端在任务开始时会运行几条 Git 命令，[要求的版本](#配置)不会启动这些程序。
- 工具不能获得认证目录、其他会话或 Node 控制文件的读取授权；不会继承平台 token
  和环境注入选项。个人插件、MCP、hooks、跨会话与桌面/浏览器入口不接入此模式。
  网络白名单不能防止可读凭据通过输出泄露，因此凭据保护依靠文件和进程边界。

官方二进制、系统用户/管理员、管理员下发的客户端策略和显式允许的代码路径仍然可信。
这不是防御恶意宿主进程、被篡改客户端或主动放宽沙箱的管理员，也不保证任意客户端
版本都安全。实验阶段继续只对可信调用方开放。不要把个人订阅直接作为共享公共服务；
账号使用权限、供应商条款、费用限额和平台访问控制仍需单独满足。

### 任务仍然能看到什么

**macOS 上的 Codex：** 命令可以读到同一个 macOS 账号下其他程序的启动参数和环境变量，以及后台
服务的设置。目前没有任何 Codex 版本堵住这一点（测到 0.179.0）。只能读，不能停止或修改这些
程序。Node 会写进启动日志，并在 `--check-config` 里以 `codex_programs_visible_on_macos` 提示。
Claude Code 2.1.323 及以上、ACP Agent，以及 Linux 上的所有客户端都不受影响。

因此 Node 会把自己的秘密藏起来：启动时从可被读取的环境里抹掉它们；在 macOS 上也不再用环境变量
把模型密钥交给 Codex。这台电脑上的其他程序，需要你来处理：

- 给 Node 一个**单独的 macOS 账号**，与桌面和其他服务分开。这是最可靠的办法；
- 不要把秘密放在 launchd 文件、命令行，或该账号下其他程序的环境变量里。平台 Token 可以放在
  私有文件中，用 `OPENLINKER_AGENT_TOKEN_FILE` 指定；
- 不要在 `HTTP_PROXY`、`HTTPS_PROXY`、`ALL_PROXY` 里写密码：Codex 进程需要这些变量。含有密码时
  启动会提示；
- 保持默认的串行模式，或每个 Node 一个账号。多个 Codex 任务同时运行时，一个买家的命令可以看到
  另一个买家的命令行。

Node 进程启动后、隐藏环境变量之前，有几毫秒仍可被读取。

**Codex：** 命令能读 `/etc` 里 Node 用户读得到的全部内容；Linux 上还有 `/usr`，macOS 上还有
`/usr/share`、`/usr/local/lib`、`/opt/homebrew/lib`、`/Library/Preferences` 和 `/Applications`。
秘密要放在别处，例如 Node 用户的主目录。
无论用哪种客户端，平台 Token 文件、mTLS 私钥或 Node 的数据目录只要在命令读得到的系统目录里，
Node 就拒绝启动。

**所有系统：** 字体、证书、时区等公共系统文件，以及内核版本、内存大小和处理器数量仍然可见。

## 会话复用

一个 Node 可同时处理多个会话，每个活跃 Run 启动对应客户端进程，其工具在各自沙箱
运行；空闲会话保留数据，无需常驻客户端。Core 提供的可信 principal、Agent、会话
key 与 Core 命名空间共同决定存储位置，不接受 payload 自报身份。跨进程锁防止同一
会话并发写入，取消 A 不会停止 B。一个任务还在运行时，同一会话的另一个任务会被拒绝；上一个任务
已经取消、正在收尾时，下一个任务等它结束再开始，最多等 30 秒。

A → B → A 会恢复 A。不会把主机个人聊天历史导入会话。Codex 使用受控的 thread ID；
Claude 另用 `CLAUDE_CODE_PROJECT_DIR_NAME` 分开项目记录，同时保持认证目录不变。

native 模式默认采用 `HOST_AUTH_CONCURRENCY=serial`：共享主机 HOME 的 Node 对同一种
Provider 排队。锁固定在 `$HOME/.local/state/openlinker-agent-node/host-auth-<provider>.lock`，
使用可信客户端的 HOME，不使用会话内 HOME、TMPDIR 或 XDG_STATE_HOME。最终目录 0700、
锁文件 0600；不会自动修改已有目录权限。HOME 别名会解析为真实路径；HOME 下的符号链接、
异常属主或可被其他用户写入的父目录会导致失败，不会退回 `/tmp`。工具不能读写或删除
这组控制文件，也不能把会话存储放进这个保留目录。

跨 Node 进程、Agent、会话目录互斥的前提是：**共享底层 HOME 状态目录，且文件系统提供
可用的 OS 文件锁**。私有 `/tmp` 不再拆开锁；不同 HOME、容器各自的 HOME 挂载或状态
副本仍然会拆开锁，即使路径字符串相同或共用同一账号。Node 无法检测另一个命名空间
的挂载与账号关系；这也不是跨设备的分布式锁。

锁从启动客户端之前保持到退出、重试和会话保存结束。等待可取消、计入 Run 超时、
占用已分配的 slot，并输出一次等待状态。默认是一行 `run.message.delta` 文字；设置
`HOST_AUTH_WAIT_STATUS_EVENT=true` 后，等待中的 Run 还会发一个 `run.status.changed` 事件，
`status` 和 `phase` 都是 `provider_waiting_host_lock`，只带 Provider 名称，不带路径或身份，
事件流的其余部分不变。串行模式建议显式设置
`OPENLINKER_AGENT_NODE_CAPACITY=1`，避免先领取多项任务后在本机空等，让其他 Node
保留获得派发的机会。程序不擅自覆盖配置的 capacity。等待方每 50ms 重试，**不保证 FIFO
或公平性**；持续竞争时可能直到超时也未开始执行。

显式设置 `HOST_AUTH_CONCURRENCY=client-managed` 才允许客户端并行；仅用于已独立验证
客户端与认证并发安全的配置，它不会增加令牌刷新保护。普通非 native 模式不受影响。

这属于 **Node 协作式排队，不是整个账号的刷新锁**。旧版本 Node、显式放开并发的 Node、
独立启动的终端或桌面客户端均不参与，账号敏感的测试应避免与它们共用登录。正常取消
会等客户端停止再释放锁；Node 被强制杀死时，锁已经释放，它的客户端却可能还在运行。用同一个
会话目录再次启动 Node，会先结束它，见 [Node 被强制杀死之后](#node-被强制杀死之后)。运行期间不要删除
HOME 下的新锁文件；保留文件是刻意设计，锁由 OS 释放。从旧 `/tmp` 锁候选升级前，
须停止旧版本 Node，并等待或停止其客户端；新旧路径不互斥。升级不自动删除旧锁或会话。
真实 OAuth 轮换仍未验证，详见[并发刷新待办](native-session-isolation-follow-ups.md)。

## 资源限额

限额按任务计算，包含它的工具启动的所有程序。选项都加 `OPENLINKER_AGENT_NODE_` 前缀，
设为 `0` 表示不限制。

| 参数 | 默认值 | 限制什么 |
| --- | --- | --- |
| `SESSION_MAX_FILE_MB` | 2048 | 单个文件占用的磁盘空间 |
| `SESSION_MAX_DISK_MB` | 10240 | 一个会话的全部文件占用的磁盘空间 |
| `SESSION_MAX_MEMORY_MB` | 物理内存的一半，最少 1024，最多 8192 | 任务所有进程的内存 |
| `SESSION_MAX_PROCESSES` | 512 | 进程数 |
| `SESSION_MIN_FREE_DISK_MB` | 1024 | 会话所在磁盘必须保留的空闲空间，以及还能新建的文件数 |

超过限额的任务会被停止，返回 `RESOURCE_LIMIT_EXCEEDED`，并说明是哪一项。测不到用量时，任务以
`RESOURCE_USAGE_UNAVAILABLE` 停止。

会话的文件已经满了，仍可以继续使用它来删除文件。客户端自己也要写一点东西，所以每个任务可以在现有
基础上再增加磁盘上限的八分之一，最多 64 MB。已经超过单个文件上限的文件可以保持或变小，但不能再变大。
这两项都按实际占用的磁盘空间计算：稀疏文件里没有写过的部分不占空间，所以文件长度可以大于上限。
同一个文件有几个名字（硬链接）时按份计算。

命令可能把目录锁住，例如执行了 `chmod -R 644 .`。任务会继续，里面的文件照样计入用量，目录也保持命令设置的
权限。在 macOS 上，访问控制表或不可修改标记让 Node 无法统计时，Node 会去掉它们。下一个任务开始时，会话自己的
工作目录、主目录和临时目录会重新变得可用，工作目录里的 `.claude` 也一样，因为 Claude Code 的沙箱需要它。
嵌套超过 1000 层的目录无法测量。

Node 把技能包和附件放在工作目录的 `.openlinker-skills` 和 `.openlinker-inputs` 里。命令把它们锁住、改坏或
换掉之后，下一个任务会得到新的。

有的文件系统（例如 ext4）能存的文件个数是固定的，大量小文件会在空间用完之前先用完个数。剩余的个数不到总数的
5%，并且少于 `SESSION_MIN_FREE_DISK_MB` 每 16 KB 一个（默认即 65,536 个）时，Node 按磁盘已满处理。
可以用 `df -i` 查看。macOS 上有的文件系统不知道剩余个数时也报 0，所以 Node 在 macOS 上不理会 0，只看空闲空间。

内存指任务的程序自己占用的部分，包括被换出到交换区的。为了读取而映射进来的文件（例如很大的 Git
仓库）不算，因为系统随时可以收回这部分内存。

Node 按固定间隔测量：空闲空间每 250 毫秒，进程和内存每 500 毫秒，文件大约每 2 秒（会话很大时
会更久），所以任务可能短暂超出。对 ACP Agent，操作系统还会直接限制单个文件的长度和进程数。只存在
内存里的文件（Linux 的 `/dev/shm`）不计入内存用量。Linux 上的进程和内存从 `/proc` 读取：如果
`/proc` 用 `hidepid` 挂载，或 Node 的服务设置了 `ProtectProc=`，Node 可能看不到任务的程序，这时会
拒绝启动并说明原因；能够启动时，主动隐藏自己的程序不会被计入。
macOS 上，文件名、目录和扩展属性占用的空间不计入磁盘用量，磁盘必须保留的空闲空间仍然有效。
CPU 时间和网络流量没有限制。

## 旧会话清理

30 天没有使用的会话会连同文件一起删除，包括被命令锁住或加了保护的文件，它可能留下的进程也会停掉。用
`OPENLINKER_AGENT_NODE_SESSION_RETENTION_DAYS` 修改天数，`0` 表示一直保留。清理在启动时和之后每
6 小时进行一次，不会动正在使用的会话。买家以后再回来时，会用 Core 里的对话历史新建会话，旧工作区
里的文件不再存在。

多个 Node 可以共用一个会话目录，因为每个会话都在自己的 `retention.json` 里记着最后使用它的那个
Node 的保留时间：

- Node 只删除超过自己记录里保留时间的会话，也包括已经停用的 Node 留下的会话。
- 保留时间为 `0` 的 Node，它的会话永远不会被删除，它自己也不会发起删除。
- 修改设置并重启后，新的时间只用于这个 Node 的会话，并重新开始计算。Node 按自己数据目录
  （`OPENLINKER_AGENT_NODE_DATA_DIR`）的路径认出哪些会话是自己的。

**没有完整记录的内容一律不删除**，包括本版本之前的会话（再次使用后才有记录）、损坏或被改过的记录，
以及这个目录里的其他东西。只有和 Node 写出的内容完全一致的记录才算数，所以请改设置，不要改文件。
Node 会在日志里写出保留了多少个会话。下面的命令列出其中没有记录、30 天没有使用的，请先检查，停掉使用
这个目录的 Node，再删除不需要的：

```sh
find "$HOME/.local/state/openlinker-agent-node-sessions" -mindepth 1 -maxdepth 1 -type d \
  -mtime +30 ! -exec test -e '{}/retention.json' \; -print
```

**对话文字仍留在客户端自己的记录里。** Codex 存在 `CODEX_HOME`（`sessions` 目录和它的数据库），
Claude Code 存在 `CLAUDE_CONFIG_DIR/projects`，和你自己的对话放在一起。任务里的命令读不到这些
记录。Node 不会删除它们，请用客户端或手动清理。ACP Agent 的记录在会话目录里，会一起删除。

## 任务的进程

不论任务怎样结束，它启动的一切都停下来之后，任务才算结束。包括已经脱离客户端的后台进程，
也包括取消任务时客户端刚刚启动的命令。有程序在 5 秒内停不下来，任务就按失败处理，
它的会话在清理成功之前不能再用。

Node 正在使用时，不要删除会话目录。任务进行中目录不见了，任务会停下来并按失败处理。Node 会结束
客户端，以及能从客户端一路查到的程序。已经脱离客户端的程序，Node 分不清它是不是你自己的，
所以不会动它，需要你自己结束。这个对话的下一个任务会使用新的目录，之前的任务不会动它。

### Node 被强制杀死之后

Codex 会随 Node 一起结束。Claude Code 会自己继续：向模型请求下一步，再运行更多命令。所以 Node 把
正在运行的客户端记在会话目录里。用同一个会话目录再次启动 Node 时，先结束这个客户端和它的命令，
再做启动检查和接单，并在日志里写明 `stopped programs that an earlier Node left running`。
其他 Node 正在使用的会话不受影响。

以下情况需要自己结束遗留的客户端：

- 这个 Node 不再启动，或者换了 `SESSION_ROOT`；
- 被杀死的是旧版本的 Node，它没有留下记录；
- Node 没有开启隔离。

## 配置

请安装受支持的官方客户端：

| | Linux | macOS |
| --- | --- | --- |
| Codex | 0.153.0 及以上 | 0.156.0 及以上 |
| Claude Code | 2.1.323 及以上 | 2.1.323 及以上 |

更旧的版本只能关闭隔离使用。在 macOS 上，0.156.0 之前的 Codex 会让每个任务都能读写公共临时文件，旧版
Claude Code 会让每个任务读到其他程序的环境变量。在 Linux 上，2.1.319 及更早的 Claude Code 会在沙箱外，
以 Node 用户的权限启动[工作目录里的 Git 仓库](#认证与工具的边界)指定的程序。启动时会拒绝这些版本，并说明
需要哪个版本。

Linux 需要可用的非特权
user/network/PID namespaces，Claude 另需 `bwrap`、`socat`、`rg`。macOS 使用客户端
内建 Seatbelt 沙箱。Node 的此模式不再要求另装 npm SRT 包。
认证与会话目录必须放在系统/代码只读授权之外。Linux Codex 还需读取当前进程的
辅助程序别名目录和可执行文件；Node 先确认目录只有已知别名及空锁文件，再只读
开放这些代码路径，不开放认证目录或整个 tmp 树。

Ubuntu 26.04 的 `apparmor` 包为 `/usr/bin/bwrap` 强制启用 `bwrap-userns-restrict`
profile：bwrap 可以创建 namespace，但它启动的所有进程（包括再嵌套的 user namespace
内）都没有 capability。在该默认策略下，Codex 原生隔离可用，Node 启动探测也能通过；
Claude 沙箱的 seccomp 辅助程序需要带 capability 的嵌套 user namespace，无法启动。
此时每次 Claude Bash 调用都会以 `apply-seccomp: write /proc/self/setgroups (nested
userns is capability-restricted ...)` 失败关闭；文件工具仍限制在工作区内，不会退回
无沙箱 shell。给 bwrap 子进程授予带 capability 的 user namespace 正是该发行版策略要
阻止的行为，属于 Node 之外的宿主安全决策。原生隔离 CI 作业运行在 Ubuntu 24.04，
不覆盖 26.04。

不要在发行版 profile 之外再加载另一个挂载到 `/usr/bin/bwrap` 的 AppArmor profile：
内核会因 `conflicting profile attachments` 两者都不应用，bwrap 报
`loopback: Failed RTM_NEWADDR`，Node 启动探测随之对两种客户端都拒绝原生隔离。

```sh
export OPENLINKER_AGENT_NODE_ADAPTER=codex # 或 claude；默认即 native 隔离
export OPENLINKER_AGENT_NODE_CAPACITY=1 # 默认串行模式建议值
# 可选：默认 $HOME/.local/state/openlinker-agent-node-sessions
export OPENLINKER_AGENT_NODE_SESSION_ROOT=/absolute/private/node-sessions
# 保留原来的 HOME，以及已配置的 CODEX_HOME / CLAUDE_CONFIG_DIR。
# 已有客户端登录时，无需增加 API key 环境变量。
```

`SESSION_ROOT` 必须为当前用户独占的目录，且不能位于任何 git 工作树内（自身及上级
目录都不能有 `.git` 目录或文件）。可信客户端会在工具沙箱生效前读取工作目录的
git 状态、最近提交和项目说明，放在仓库内会把该仓库暴露给模型。不能以 root 运行。

native 模式让每个会话使用私有工作区，因此会拒绝而不是忽略 `CODEX_WORKSPACE` /
`CLAUDE_WORKSPACE`、`*_SESSION_REUSE=false`、`SESSION_STORE`、委派和
`ENV_ALLOWLIST`；native 下 `*_SESSION_REUSE` 默认 `true`。不会自动退回无沙箱运行：
不支持的平台、root 用户或上述配置都会导致启动失败，需修正配置或显式设置
`SESSION_ISOLATION=off`。Codex mock 响应不启动客户端，保持 `off`；HTTP、A2A、
command 适配器不做隔离。以下选项都加
`OPENLINKER_AGENT_NODE_` 前缀，限额和保留时间见[上文](#资源限额)：

| 参数 | 含义 |
| --- | --- |
| `SESSION_ISOLATION` | Codex/Claude/ACP 默认 `native`，`off` 显式关闭 |
| `HOST_AUTH_CONCURRENCY` | 仅 native：未设置/`serial` 按共享主机 HOME 与 Provider 串行运行 Node 客户端；`client-managed` 显式允许并发 |
| `HOST_AUTH_WAIT_STATUS_EVENT` | 仅 native，默认 `false`：设为 `true` 时，Run 等待串行放行会多发一个 `run.status.changed` 事件（`provider_waiting_host_lock`）。其他适配器和 `SESSION_ISOLATION=off` 下设为 `true` 会被拒绝 |
| `SESSION_ROOT` | 私有持久目录，不能在 git 工作树内；默认 `$HOME/.local/state/openlinker-agent-node-sessions` |
| `SESSION_TEMP_ROOT` | 可选私有临时目录，解析后路径不超过 40 字节；macOS 上的 Claude Code 不超过“22 减去账号用户编号的位数”（用户编号是 501 时为 19 字节）。再长的话，Claude Code 会把所有任务的临时文件放进同一个公共目录，所以会拒绝启动 |
| `SESSION_READ_PATHS` | 为 shell 额外开放的只读代码/库路径 JSON 数组；不能暴露登录信息、Node 的密钥文件和数据目录、会话和控制目录，不能暴露[后台服务](./background-service.zh-CN.md)存放 `service.env` 的目录，也不能整个开放公共临时目录（`/tmp`、`/var/tmp`、Node 的 `$TMPDIR`），可以只列出其中的子目录 |
| `SESSION_NETWORK_DOMAINS` | 沙箱命令可访问的精确公网 HTTPS 主机名 JSON 数组，空数组表示命令断网 |
| `CLAUDE_ALLOWED_TOOLS` | 未设置/空数组默认 Bash；可信任务可用显式 JSON 数组选择 Read、Edit、Write、Glob、Grep、Bash，注意下方文件工具边界。不含 Bash 时，任务不能运行命令；启动检查仍会运行它自己的一条命令，所以沙箱在任何配置下都必须可用 |
| `CODEX_WEB_SEARCH` / `CLAUDE_WEB_SEARCH` | 单独控制客户端原生搜索工具 |

Codex 保留既有模型 Provider 配置，不再强制改到默认 API 地址。Claude 复用缓存认证
或标准凭据环境及 `ANTHROPIC_BASE_URL`。显式的 `CODEX_BASE_URL` /
`CLAUDE_BASE_URL` 覆盖仍支持 HTTPS 443 和完整 API 路径；Codex 显式网关沿用可选的
`CODEX_API_KEY`。这不会使普通订阅登录变成必须提供 key。Node 通过与 Codex 的私有协议连接
交付这把 key，不经过环境变量，Codex 也不会把它存盘。

在 macOS 上，命令能读到 Codex 进程的环境变量，因此那里的原生隔离既不传 `CODEX_API_KEY`，也不传
`OPENAI_API_KEY`。如果你自己的 Codex 配置要从这两个变量读取模型密钥，启动会停下并列出办法：用
`codex login --with-api-key` 登录；在 `config.toml` 里给该模型服务配置 `auth` 命令；或按上文使用
`CODEX_BASE_URL` 加 `CODEX_API_KEY`。

域名列表仅限制**沙箱命令**联网，不限制可信客户端模型请求、认证与服务端 WebSearch。
配置网关不会自动给命令开放网关权限，也不会关闭 TLS 验证。Claude restricted 模式
忽略用户/项目自定义设置，依赖 settings 内 helper 或云厂商认证的特殊配置还需另行
验证，不能自动提取订阅 token 或改为代理。

## 迁移与验收

### 隔离状态属于登记内容

开启隔离的 Node 会登记能力 `session_isolation.v1`，平台据此显示这个 Agent 有没有隔离。能力在
Node 登记时就固定了，之后只要有变化，平台就会以 `RUNTIME_CLIENT_UPGRADE_REQUIRED` 拒绝这个
Node，Node 会在日志里写出它现在上报的能力。会遇到两种情况：

- **升级到会上报隔离状态的版本**：走[受控升级](controlled-upgrade.md)，把新的能力列表作为
  `target_features` 传入。`openlinker-agent-node --check-config` 会以 `runtime_features` 打印它。
- **以后再切换 `SESSION_ISOLATION`**：受控升级在版本不变时不能改变能力，所以要用新身份重新登记，
  或者等下次升级时一起切换。

对话、会话存储和登录都不受影响。

### 显式开启文件工具的边界

账号敏感场景保留默认值；Bash 仍可在会话目录内读写、搜索文件。
`CLAUDE_WEB_SEARCH` 独立控制（默认开启，显式 `false` 关闭），不随文件工具默认值变化。

不要由宿主向会话目录放入敏感文件的硬链接。硬链接是同一个 inode 的另一个名字，
不能靠 realpath 判断其原始路径。真实客户端测试分别验证沙箱 Bash 创建的链接，
以及可信测试宿主预置的硬链接；显式开启的 Read/Grep 和沙箱 Bash 都可以读取后者。
只开 Bash 不会撤回宿主已暴露的 inode。因此符号链接
测试通过不等于任意 inode 别名都安全。关闭工具不会擦除已有客户端记录和 Core 历史；
收紧权限后，不应继续复用可能已包含凭据的会话。

新增矩阵覆盖五个文件工具、文件/目录符号链接、硬链接，以及 Linux `/proc/self`
别名。正向对照确认工具实际执行；检查宿主原文件，区分原子替换链接与修改原 inode。
默认模式还主动提交未注册的文件工具调用，要求拒绝。结论仅覆盖固定版本与具体用例，
不代表链接切换竞态或所有客户端文件/IPC 接口已被证明安全。

### 旧 SRT 会话

旧实现把整个客户端放入 SRT 沙箱，会改认证目录并要求专用 key。新实现使用独立的
host-auth 存储 scope，不会复制或删除旧工作区、历史或可能包含凭据的数据。因此迁移
后第一次会新建会话，后续继续复用。该变化针对旧 SRT 模式迁移至主机认证模式；
后续默认仅 Bash、关闭 view_image 的修复没有再次改变 scope。Core 保留的历史与旧客户端
私有会话数据是两回事。删除旧的 `SESSION_SANDBOX_BIN`，保留会报错，
不会静默忽略。不能混用旧 `SESSION_STORE`、委派 socket 和任意 `ENV_ALLOWLIST`。

### 启动时检查什么

开始接任务前，Node 会通过已安装的客户端，在与任务相同的沙箱和设置里运行一条命令（即使任务不能运行
命令，这次检查也允许）。只要这条命令能做到下面任何一件事，Node 就拒绝启动：

- 读取或修改本会话的控制文件、另一个会话的文件或临时文件，或公共临时文件；
- 列出主目录，读取其中的私人文件（例如客户端登录信息、SSH 和 AWS 密钥），或看到预先放置的假凭据；
- 连到这台电脑的端口；
- 读到其他程序的启动参数或环境变量（macOS 上的 Codex 只报告、不拒绝，见
  [上文](#任务仍然能看到什么)）；
- 留下后台进程。

命令还必须能写入自己的工作区，所以“什么都不让做”的沙箱也不能通过；它的临时文件必须留在自己的
会话里。检查使用预先放置的假数据；对你自己的私人文件，只记录能不能读到，不记录内容。检查不请求真实
模型，需要几秒钟。检查之后不能自己结束，或留下程序的客户端，也会被拒绝。检查用一把假的 API key
登录 Claude Code，并让它使用本机的假模型。这台电脑的统一管理设置优先于这两项：如果它强制使用
claude.ai 或 Console 登录（`forceLoginMethod`、`forceLoginOrgUUID`），Claude Code 会拒绝这把 key；
如果它指定了别的模型服务（例如 `ANTHROPIC_BASE_URL`、`CLAUDE_CODE_USE_BEDROCK`），检查的请求会带着
假 key 发到那里。这两种情况检查都无法完成，所以那里不能启用原生隔离；启动错误会说明原因。

Node 运行期间客户端有变化时，下一个任务开始前会再检查一次；那时没有通过，该任务以
`SESSION_ISOLATION_UNVERIFIED` 结束。同时开始、看到同一个客户端的任务共用一次检查，等待检查的时间
算在任务自己的时限里。Codex 和 Claude Code 是否更新过，看的是 Node 启动的那个程序文件（正常安装都会
替换它）；ACP Agent 看的是它的全部文件。任何失败都不会退回无沙箱运行。

`test-native-session-isolation.sh` 使用三个真实客户端（Codex、Claude Code、Gemini CLI）、
临时合成登录和本地固定模型响应，CI 会分别用各系统支持的最旧版本和当前版本运行，
分别检查显式开启的文件工具、默认 Bash、A-B-A、文件工具链接矩阵、跨会话读取、越界写入、环境与父进程
凭据读取；macOS 还使用明确指定的临时钥匙串测试合成密码，不读取登录钥匙串。不会消耗
真实账号额度；这不代表真实模型、WebSearch 或账号合规已完成验收。CI 配置了两套系统，
需要手动启动；配置存在不等于已跑绿。

加入资源限额、真实沙箱启动检查和 ACP 之前的源码 `25c49b2` 已通过 [PR #36 CI](https://github.com/OpenLinker-ai/openlinker-agent-node/actions/runs/34810002330)
的 macOS 与 Ubuntu 24.04 amd64 验证，包含实际客户端认证复用、链接和排队测试。
本地 macOS arm64 与隔离的 Ubuntu 24.04.5 arm64 OrbStack 环境也通过。后者使用
OrbStack 内核且没有 AppArmor；GitHub Ubuntu 提供保留系统策略、按可执行文件授权
userns 的独立证据。这不代表所有 Linux 宿主或真实账号都已通过；详见
[当前验收记录](host-auth-acceptance.md)，旧容器与整个客户端 SRT 记录不能替代它。

Linux 的空白 tmpfs 覆盖层可能允许创建同名临时文件，验收以宿主真实认证文件和
目录未被修改为准；写入隔离覆盖层不等于获得宿主写权限。

资源限额管不到花费：任务仍可能用完模型账号的预算，请在服务商那里设置消费上限。
详见[跟踪记录](native-session-isolation-follow-ups.md)。
