# Agent 适配统一规范

English: [agent-adapter-standard.md](agent-adapter-standard.md)

Codex、Claude Code，以及所有支持
[Agent Client Protocol](https://agentclientprotocol.com)（ACP）的 Agent（例如 Gemini CLI），
在 Agent Node 里遵守同一套规则。本页说明这些规则、怎样接入 Gemini CLI，以及怎样描述
另一个 ACP Agent。

| 你有什么 | `OPENLINKER_AGENT_NODE_ADAPTER` |
| --- | --- |
| Codex | `codex` |
| Claude Code | `claude` |
| Gemini CLI，或其他能用 ACP 参数启动的 Agent | `acp` |
| 一个服务、命令或远程 A2A Agent | `http`、`command`、`a2a` |

`http`、`command`、`a2a` 调用的是 Node 管不到的程序，下面关于隔离、限额和错误码的规则
对它们不适用。

## 所有适配器共同遵守的规则

1. **看能力，不看名字。** Node 代码从不判断自己在运行哪个 Agent。Agent 需要什么，写在它的
   定义文件里；它会什么，以它启动时声明的为准。Node 代码里出现 Agent 名字，
   `scripts/check-adapter-boundaries.mjs` 就会报错。
2. **身份只来自 Core。** 买家、Agent 和会话共同决定私有存储的位置，任务内容里的字段不能
   选择或改变它。
3. **试过才算就绪。** 开启隔离后，启动时会在真实的工具沙箱里运行一条真实命令；只要能碰到
   其他会话、凭据、公共临时文件或本机网络，就拒绝启动。ACP Agent 还必须能打开一个一次性会话；
   声明支持关闭会话的，还必须能关闭它。检查从不使用卖家的模型账号：检查期间发给模型的请求一律
   被拒绝，Agent 不能依赖它们。关闭隔离时怎样检查，见[下文](#关闭隔离)。Node 运行期间客户端被
   更新的，下一个任务开始前会重新检查。
4. **订单结束就彻底结束。** 无论成功、失败、超时还是取消，Node 都会停掉这个任务的所有进程。
   开启隔离时，脱离主进程的后台进程也能通过沙箱找到；Node 被强制杀死后，再次启动会先结束它
   留下的程序。关闭隔离时只能沿着父子关系查找，父进程先结束的程序可能逃过；关闭隔离的 Codex 和
   Claude 与以前的版本相同，只结束客户端所在的进程组。从订单取消或答复的那一刻起，不再批准
   任何工具请求。任务还没交给 Agent 订单就结束的，不会再交出去；取消通知也不会比任务先到。
   还在等同一会话上一单的订单，被取消或超时后也会马上结束。
5. **结果格式相同。** `handled_by`、`summary`、`session_isolation`、
   `<适配器>_session_reuse`、`<适配器>_session_resumed`、`<适配器>_session_recovered`
   和进度事件，在每个适配器里含义都一样。答案是 Agent 的最终消息，不含它在工具调用之间写的文字。
   Node 按顺序存进度，全部存完才交结果。读取 Agent 的输出从不等进度存完，所以磁盘慢不会让任务失败。
   被取消、到时或超过限额的任务跳过还没开始存的进度，等正在存的那一条存完就结束。已经有 4096 条在等时，
   新的进度不再保存。
6. **错误码相同**，见下表，开启和关闭隔离都一样。失败说明里不出现卖家的内容：Node 设置里的密钥、
   环境变量里的密钥（变量名含 key、token、secret、password 或 credential）、网址里的用户名和密码、
   模型服务的地址，以及主目录、工作目录、会话目录和临时目录的路径，先换成 `[key]`、`[model service]`、
   `~` 这样的占位，再截短。Agent 的原话和 Node 自己的错误都这样处理，超过 64 KB 的文字只用开头的部分。
   客户端自己保存的登录内容 Node 不知道，也就认不出来；转义过的网址和路径、和后面的字连在一起的
   主机名、主机名背后的 IP 地址，也不保证认得出来。
7. **限额相同**：文件、磁盘、内存、进程数和保留时间，见
   [原生会话隔离](native-session-isolation.zh-CN.md#资源限额)。
8. **一套共用测试。** `pkg/adapters/conformance_test.go` 和 `supervision_test.go` 对每个可以隔离的
   适配器运行同样的用例。结果、错误、进度、取消、时限和身份在开启和关闭隔离时各跑一遍；启动检查和
   资源限额只在开启隔离时才有。新适配器必须加入。只与某个客户端有关的内容（例如它自己沙箱的设置）
   另有测试。

### 错误码

| 错误码 | 含义 |
| --- | --- |
| `PROVIDER_AUTH_FAILED` | Agent 没有登录，登录或密钥被拒绝，或登录过程失败 |
| `PROVIDER_USAGE_LIMITED` | 达到频率、用量或消费上限 |
| `PROVIDER_UNREACHABLE` | 模型服务连不上或过载 |
| `PROVIDER_UNRESPONSIVE` | Agent 2 分钟内没有完成启动；Codex 只在开启隔离时有这个时限 |
| `PROVIDER_PROTOCOL_ERROR` | Agent 违反协议（例如同一个任务答复两次），或发出了定义文件不允许的模型请求 |
| `PROVIDER_INCOMPLETE` | Agent 结束了，但没有给出完整答案 |
| `MCP_TOOLS_UNAVAILABLE` | 给 Agent 选好的工具没有送到 Agent |
| `RESOURCE_LIMIT_EXCEEDED` | 任务超过这个 Agent 的限额，被停止 |
| `RESOURCE_USAGE_UNAVAILABLE` | 测不到资源用量，任务被停止 |
| `SESSION_ISOLATION_UNVERIFIED` | 客户端更新后，沙箱没能再次通过检查 |

超时和崩溃仍然是 Node 错误（`AGENT_NODE_ERROR`），与以前一样。

## 接入 Gemini CLI

```bash
npm install -g @google/gemini-cli   # 0.74.1 或更新版本

OPENLINKER_AGENT_NODE_ADAPTER=acp
OPENLINKER_AGENT_NODE_ACP_AGENT=gemini
OPENLINKER_AGENT_NODE_ACP_API_KEY_FILE=/home/node/private/gemini-key   # 权限 0600
OPENLINKER_AGENT_NODE_ACP_MODEL=gemini-3.8-flash                       # 可选
```

隔离默认开启，并且需要 **Gemini API key**：存在 `~/.gemini` 里的 Google 登录留在沙箱外面，
Agent 用不到。也可以不用文件，改为在 Node 的环境里设置 `GEMINI_API_KEY`；两个都设置会报错。
启动服务前，请用同样的环境运行 `openlinker-agent-node --check-config`。

| 设置（前缀 `OPENLINKER_AGENT_NODE_`） | 含义 |
| --- | --- |
| `ACP_AGENT` | 内置定义：`gemini` |
| `ACP_AGENT_FILE` | 自己写的定义文件的绝对路径，不能与 `ACP_AGENT` 同时使用 |
| `ACP_API_KEY_FILE` | 存放模型密钥的私有文件 |
| `ACP_MODEL` | 传给 Agent 的模型；不设置时由 Agent 自己选 |
| `ACP_BASE_URL` | 模型服务的地址，代替定义里的那个（HTTPS，或本机的 HTTP） |
| `ACP_BIN` | 代替定义里的命令来启动的程序 |
| `ACP_MAX_MODEL_REQUESTS` | 一个任务最多可以发出的模型请求数，默认 1000，0 表示不限；仅隔离模式 |
| `ACP_PERMISSION` | 仅关闭隔离时使用：Agent 在使用工具前询问时，`reject`（默认）拒绝，`allow` 同意 |
| `ACP_WORKSPACE`、`ACP_SESSION_STORE` | 仅关闭隔离时使用 |
| `ACP_SESSION_REUSE` | 隔离模式固定为 `true`；关闭隔离时默认 `false` |

`SESSION_ROOT`、`SESSION_READ_PATHS`、各项限额和 `TIMEOUT_MS` 的用法与 Codex、Claude 相同。
`WEB_SEARCH`、`ALLOWED_TOOLS`、`HOST_AUTH_CONCURRENCY`、`HOST_AUTH_WAIT_STATUS_EVENT=true`、
`SESSION_NETWORK_DOMAINS` 对 ACP Agent 没有作用，设置了会直接报错，不会悄悄忽略。

## ACP Agent 怎样隔离

Codex 和 Claude 自带工具沙箱，所以 Node 信任官方客户端，只限制它的工具。ACP Agent 没有这种
保证，所以 Node 把**整个 Agent**放进自己的沙箱。

| | Codex、Claude Code | ACP Agent |
| --- | --- | --- |
| 谁在沙箱里 | 工具 | Agent 和它的工具 |
| 用谁的沙箱 | 客户端自带的，由 Node 配置并检查 | Node 自己的：macOS 用 Seatbelt，Linux 用 bubblewrap |
| 怎样访问模型 | 客户端使用这台电脑上的登录或密钥 | Agent 拿到一个沙箱内的地址，和一把只对当前任务有效的密钥 |
| 真实模型密钥 | 客户端知道，工具看不到 | 从不进入沙箱 |
| 并行任务 | 默认一次一个，保护共用的登录 | 不限制，因为不共用登录 |

在 Agent 和模型服务之间，Node 只转发定义文件里列出的请求。它会补上真实密钥，拒绝跳转、其他
地址和其他凭据，并统计请求数。任务结束，这把临时密钥就失效。除此之外，Agent 连不到任何网络。

macOS 不需要另外安装什么。Linux 需要 `bwrap` 和 `socat`，以及可用的非特权用户命名空间。

## 描述另一个 ACP Agent

```json
{
  "id": "my-agent",
  "name": "My Agent",
  "command": "my-agent",
  "args": ["acp"],
  "model_args": ["--model", "{model}"],
  "version_args": ["--version"],
  "minimum_version": "1.4.0",
  "install_hint": "npm install -g my-agent",
  "model_access": {
    "api_key_env": "MY_AGENT_KEY",
    "base_url_env": "MY_AGENT_BASE_URL",
    "upstream": "https://api.example.com/v1",
    "auth_header": "Authorization",
    "auth_scheme": "Bearer",
    "routes": [{"method": "POST", "path": "/chat/completions"}]
  }
}
```

| 字段 | 含义 |
| --- | --- |
| `id`、`name` | 小写标识，以及提示信息里显示的名字 |
| `command`、`args` | 程序名或绝对路径，以及用标准输入输出启动 ACP 的参数 |
| `model_args` | 选择模型的参数，`{model}` 出现一次 |
| `version_args`、`minimum_version`、`install_hint` | 启动时的版本检查，和提示里的安装建议 |
| `auth_method_id` | 有些 Agent 要先选登录方式才能开会话，在这里指定 |
| `env` | 固定的环境变量 |
| `isolated_env` | 只在 Node 沙箱里设置的环境变量 |
| `model_access` | Agent 怎样找到模型服务。隔离模式必填 |
| `model_access.auth_errors`、`usage_errors` | 服务不用 401、403、402、429 表示时，用来识别“密钥被拒绝”和“达到上限”的文字。Node 在服务的答复和 Agent 报告的错误里查找它们 |
| `model_access.routes` | 允许的模型请求，相对于 `upstream`；`*` 代表一个标识 |

文件不能被其他用户写入，出现未知字段会报错。用 `OPENLINKER_AGENT_NODE_ACP_AGENT_FILE`
指定这个文件。如果 Agent 不能通过环境变量更换模型服务地址，就无法这样隔离，只能在
`SESSION_ISOLATION=off` 下运行。

## 关闭隔离

`SESSION_ISOLATION=off` 时，Agent 在 `ACP_WORKSPACE` 里启动，使用这台电脑上的登录；设置了
模型密钥时，使用这把密钥，模型服务的地址会和密钥一起交给 Agent。如果你在 Gemini CLI 自己的设置里
选过登录方式，以那个选择为准，密钥排在后面。

这时 Node 看不到模型服务的答复，只能根据 Agent 报告的错误判断：用作错误码的 HTTP 状态，或者
`auth_errors`、`usage_errors` 里列出的文字。有的 Agent 自己出错时也用状态 500，所以提示的最后总是
附上 Agent 的原话。

Agent 在使用工具前来询问时，由 `ACP_PERMISSION` 回答：`reject`（默认）是不同意，`allow` 是同意。
每次回答只对这一次有效，Node 从不给永久许可。**`reject` 不是沙箱。** Agent 不询问就使用的工具，它拦
不住；哪些工具需要询问，由 Agent 自己的设置决定。设为 `allow` 时，每个买家都能以 Node 用户的权限使用
这些工具。关闭隔离时，请只接入你信任的 Agent 和买家。

启动时，Node 会检查版本，并让 Agent 打开一个会话。这次检查不能用到你的账号，所以检查期间 Agent 看到
的主目录是空的，也拿不到 `ENV_ALLOWLIST` 里的变量；正式任务使用你真实的主目录和变量。如果 Agent 使用
自己的登录，Node 不会让它打开会话，因为这一步就可能用到那个账号；Node 会把这件事写进日志。没有登录
的话，第一个任务会以 `PROVIDER_AUTH_FAILED` 失败。

主目录是空的，有这些影响和限制：

- 离开你的主目录就启动不了的程序，通不过检查，例如 volta、asdf、mise 这些版本管理工具的启动脚本。请把
  `ACP_BIN` 指向程序本身；如果它用 Node.js 运行，还要把真正的 `node` 所在目录放在 `PATH` 最前面。Agent
  启动时需要的设置，写进定义文件的 `env`。
- `npx` 这类命令每次启动 Node 都会重新下载。请改为安装 Agent。
- 检查期间 Agent 用的是默认设置。Gemini CLI 可能会发送一次匿名使用统计，即使你关掉了它。
- 检查换掉的是 `HOME`，在 Windows 上还有用户目录的几个变量。Agent 用别的办法找到的登录，例如系统钥匙串
  里的，仍然看得到。

关闭隔离时，在 OpenLinker 页面选择的工具和 `DELEGATION_TARGETS` 也需要 `ACP_PERMISSION=allow`，
因为 ACP 协议不保证提供可以据此授权的工具来源信息。另外，Gemini CLI 在不受信任的文件夹里会忽略
所有 MCP 工具。在沙箱里，Node 会替它设置信任；关闭隔离时需要你自己设置，例如
`GEMINI_CLI_TRUST_WORKSPACE=true`，并加上
`OPENLINKER_AGENT_NODE_ENV_ALLOWLIST=GEMINI_CLI_TRUST_WORKSPACE`。两者缺一，选了工具的任务
会以 `MCP_TOOLS_UNAVAILABLE` 失败。

## 已知限制

- 任务里的图片和文件，只会以链接形式交给 ACP Agent。
- Agent 支持加载或恢复会话时，对话会接着进行；不支持时，Node 会把之前的消息重新发一遍。
  `acp_session_reuse` 说明是哪一种情况。
- Node 接收的单条协议消息最大 32 MiB，答案最大 4 MiB。
- Gemini CLI 会自己重试失败的模型请求。服务一直不可用时，任务大约三分半钟后失败。它重试
  一个中途断开的回答时，部分文字可能出现两次。
- 在 macOS 上，沙箱里的 Agent 不能打开终端设备、不能监听本机端口，也不能使用 POSIX 共享内存。
  要用 Xcode 的命令行工具，请设置
  `OPENLINKER_AGENT_NODE_SESSION_READ_PATHS='["/Library/Developer/CommandLineTools"]'`。
- 在 Linux 上，只有 Agent 本身装在 `/usr/local`，或 `SESSION_READ_PATHS` 列出它时，Agent 才能
  看到 `/usr/local`。
