# OpenLinker Agent Node

English documentation: [README.md](./README.md)

Agent Node 用来把已经存在的 Agent 接进 OpenLinker。它运行在原有后端旁边，从 OpenLinker
Runtime 接收任务，再启动或调用后端，最后把答案传回 OpenLinker。

它可以接入：

- 本地 HTTP 服务；
- 管理员指定的命令；
- A2A JSON-RPC Agent；
- 非交互运行的 Codex / Claude Code 进程，使用本仓库的原生桥接适配器；
- Gemini CLI，或其他支持 Agent Client Protocol（ACP）的 Agent。

Agent Node 是可独立部署的已有后端桥接器，不是所有 Agent 的必经中转。新写的 Go、TypeScript 或 Python Agent 如果能直接
使用 OpenLinker SDK Runtime Worker，就不需要 Agent Node。拥有稳定公网 HTTPS 地址的
Agent 和远程 MCP 服务也不需要它。

## 工作过程

1. `openlinker-go` Runtime Worker 收到任务并先安全保存。
2. Agent Node 把任务交给选定的本地后端。
3. 后端返回答案，Agent Node 再通过 SDK 交给 OpenLinker。
4. OpenLinker 取消任务时，command 和原生 Provider 适配器会停止自己拉起的整个进程树。

长期 Agent Token 只留在 Agent Node 内。后端需要调用其他 Agent 时，拿到的是只对当前
任务有效的本地 helper（HTTP / command），或 Attempt 范围内的 MCP 委派工具（Codex、Claude 和 ACP Agent）。

## 技术边界

Agent Node 不重复实现 Runtime client 或状态机。固定版本的 Go SDK 负责地址和 token-only/mTLS 安全策略发现、
连接身份、WebSocket/Pull 切换、任务确认、续租、恢复、取消、停止接收新任务、加密任务记录，
以及事件和结果的可靠重传。Go 应用也可以直接通过 `NewRuntimeWorker` 使用同一套能力。

本仓库负责环境变量和 CLI、适配器选择、本地 helper、进程树控制、公开 A2A
兼容监听器外壳（Card、鉴权与请求限制），以及 SDK 文件存储目录的选择。该监听器的 A2A
有状态操作由 SDK 转发给 Core；为保持外部 URL 指向 AgentNode listener，无状态 Agent Card
响应仍在本地生成。取消通过 SDK 任务上下文传入适配器；command 和原生 Provider 适配器
在返回前终止自己的进程树。

本仓库还维护 `pkg/adapters` 公开协议叶子，Plugin 可编译期复用，不要求另启 Node
进程。Node 的模块图与包图均不依赖 CLI/Plugin；Plugin 仍保留独立深度执行策略及
Browser/Viewer/Profile 产品能力。

Agent Node 只连接 Core Runtime 契约，不调用 Hosted 的服务商品、订单、钱包、计费或市场
运营 API，也不提供 MCP 适配器。

```mermaid
flowchart LR
  Core["OpenLinker Core"] <-->|"Runtime protocol"| SDK["openlinker-go RuntimeWorker"]
  SDK --> Handler["Agent Node Adapter"]
  Handler -->|"HTTP、command、A2A、Codex、Claude 或 ACP"| Backend["私有 Agent backend"]
  Backend -->|"run-scoped helper"| Handler
  SDK --- Store["SDK FileRuntimeStore"]
  A2AClient["旧 A2A 客户端"] --> Compat["AgentNode Card/鉴权/限制"]
  Compat --> Proxy["openlinker-go RuntimeA2AProxy"]
  Proxy --> Core
```

## 状态与安装

Agent Node 目前是 pre-1.0，用于既有 backend 的桥接接入，不是新 Agent 的默认开发方式。
升级时应同时固定 Core、Go SDK 和 Agent Node 版本，并阅读 `CHANGELOG.md`。

Linux、macOS、Windows 预构建二进制及相邻的 `.sha256` 文件发布在
[GitHub Releases](https://github.com/OpenLinker-ai/openlinker-agent-node/releases)。安装前请
校验 checksum；贡献者可以使用下方命令从源码构建。

### 候选构建身份与仅限测试的重新登记

本源码候选新增 `openlinker-agent-node --version`，在读取配置、启动 Provider/监听器、
打开 SDK 状态或发出网络请求之前，输出与 Runtime 登记相同的实现身份。不带参数仍启动
配置的 Worker；未知参数不启动服务并报错。原生委派一节列出的内部 agent-host v1 命令
同样不会启动 Worker。旧发布物未必包含这些入口，须检查实际选用的二进制。

源码构建报告 `openlinker-agent-node/dev`，打包构建注入精确 `v...` tag 或 `sha-...`。
统一构建入口为 `node scripts/build-agent-node.mjs <version> <output>`，需要 Node.js 22
与 Go；运行已下载二进制不需要这些构建工具。

正式 v0.2.0 还必须通过使用真实旧/候选二进制及不可变提交的 Core 受控升级门禁。
精确支持范围和操作顺序见[受控升级指南](docs/controlled-upgrade.md)；已验证版本对要求
Core v0.3.0 / schema 095。这不代表任意旧版本可原地替换，也不提供自动回滚。
规范的 pre-1.0 测试预发布仍可使用，未列明的正式版及 v1+ 版本继续阻断。

对于没有真实用户的测试部署，变更版本采用显式重新登记：

1. 停止新增测试调用，确认旧 Attempt 全部结算且 SDK spool 为空，再停止旧测试进程。
   保留旧私有数据目录；不得清空状态，不得让两个 Worker 共用一个目录。
2. 通过 Core 现有登记/Token 流程取得新的、未绑定且有效的 Agent 凭据，使用新的
   `OPENLINKER_NODE_ID` 和私有 `OPENLINKER_AGENT_NODE_DATA_DIR`；不得复用旧绑定、
   identity、证书或私钥。发现清单仍决定 token-only 或 mTLS 登记方式。
3. 启动选定的精确二进制，核验 `--version`、新 Node ready 以及一次任务执行。这里
   有意改变 Node 身份，不是旧登记的升级，也不提供自动回滚。

**active** Node 的普通重启保留相同精确二进制版本、Node 身份、凭据和 SDK DataDir，
由 SDK 轮换 Runtime Session；不要每次重启都新建目录。已撤销 Node 不能恢复；行政
drain 后恢复和精确验证版本对使用[Core 受控操作](docs/controlled-upgrade.md)。未经授权
替换其他版本仍不受支持，可能返回 `ContractMismatch`，不得伪报旧版本绕过。
新的测试登记不依赖 Core 受控升级扩展或通用迁移控制器。

上述是源码兼容性与发布策略边界，不代表本候选已经发布、部署。宣称目标环境通过前，
仍须记录真实 WebSocket 和 pull 的登记、任务执行及同 DataDir 重启测试结果。
详见 [RELEASE.zh-CN.md](./RELEASE.zh-CN.md)。

## 快速开始

需要准备：

- Go 1.26.4 或更高版本
- 有效的 Agent Token
- 私有、可持久化的数据目录
- 本地 backend

构建和测试：

```bash
go test ./...
go build ./cmd/openlinker-agent-node
```

平台发现决定 Runtime 使用 token-only 还是 mTLS。mTLS 策略下，SDK 可在私有目录生成私钥，
并自动登记和续期短期客户端证书。

运行本地 HTTP backend：

```bash
OPENLINKER_URL=https://openlinker.example \
OPENLINKER_AGENT_ID=22222222-2222-4222-8222-222222222222 \
OPENLINKER_AGENT_TOKEN=ol_agent_xxx \
OPENLINKER_AGENT_NODE_DATA_DIR=/var/lib/openlinker-agent-node \
OPENLINKER_AGENT_NODE_TRANSPORT=auto \
OPENLINKER_AGENT_NODE_ADAPTER=http \
OPENLINKER_AGENT_NODE_HTTP_URL=http://127.0.0.1:18080/run \
go run ./cmd/openlinker-agent-node
```

SDK `FileRuntimeStore` 会独占锁定数据目录。请使用持久化本地存储，把它当作敏感数据备份；不要让两个
Agent Node 进程共用同一个目录。

SDK 加密 spool 的上限是 512 MiB 和 10,000 条记录。使用量达到 80% 时，worker 会把 capacity
降为 0，停止接收新 Run，但现有 Attempt 的续租、取消、上传和清理仍可继续。数据记录
不能占用逻辑上限或文件系统最后预留的 16 MiB，确保 journal 与控制流程仍有前进空间。
记录损坏、认证失败、key 丢失或容量耗尽都会 fail closed；未 ACK Result 不会因 TTL
自动删除。

## 作为后台服务运行

在 macOS 和 Linux 上，Node 可以把自己装成当前用户的后台服务：登录时启动，崩溃后自动重启。

```bash
openlinker-agent-node service install --name claude-review --env-file ./claude-review.env
openlinker-agent-node service status --name claude-review
openlinker-agent-node service restart --name claude-review
openlinker-agent-node service uninstall --name claude-review
```

环境文件里写的就是前台启动时用的那些环境变量，每行一个 `NAME=value`，不加引号；
`OPENLINKER_AGENT_NODE_DATA_DIR` 必须是绝对路径。`install` 用与 `--check-config` 相同的
校验检查它，复制成私有的 `service.env`（权限 `0600`，里面可能有 Agent Token），启动服务，
并等到 Node 拿到数据目录的锁、连上平台。Node 退出或者始终没拿到锁时，安装失败并回滚；
已拿到锁但平台暂时连不上时，安装成功并给出提示。数据目录正被另一个已装的服务或前台
Node 使用时会被拒绝。

`uninstall` 保留 `service.env`，任何情况下都不碰数据目录；加 `--purge-env` 才删除
`service.env`。装成服务不改变 Node 的身份、凭据、登记的特性和持久路径，也不会升级程序。
服务只得到一小组固定的基础环境变量加上 `service.env`，终端和服务管理器里的其他变量都不会带进去，
所以 Provider 的 key、配置目录和代理都要写进环境文件。
后台环境的 `PATH` 与终端不同：Provider 请写绝对路径，或者在环境文件里设置 `PATH`。
Linux 上要在退出登录后继续运行，需要开启 linger（`loginctl enable-linger "$USER"`）。
Windows 不支持。

文件位置、安装规则、`status` 的字段和验收方法见
[把 Agent Node 装成后台服务](docs/background-service.zh-CN.md)。

## 必需的 Agent Node 配置

启动时，Go SDK Worker 会读取
`$OPENLINKER_URL/.well-known/openlinker.json`，自动发现专用 Runtime 地址。发现请求
使用独立的 5 秒 HTTP client，不跟随跳转，最多读取 64 KiB，也不会携带 Agent Token
或 client certificate；同一份清单决定 token-only/mTLS 策略。Runtime 信息缺失、关闭、不安全或格式错误时，节点会直接
停止启动，不会退回普通 API 地址。

| 环境变量 | 用途 |
| --- | --- |
| `OPENLINKER_URL` | OpenLinker 平台地址，用于自动发现 Runtime 连接信息 |
| `OPENLINKER_NODE_ID` | 可选的已有 Runtime Node UUID；token-only 发现模式省略时会派生稳定、仅限该凭证的值 |
| `OPENLINKER_AGENT_ID` | Agent UUID；token-only Runtime 必填 |
| `OPENLINKER_AGENT_TOKEN` | 只保留在节点内的长效 Agent Token |
| `OPENLINKER_AGENT_TOKEN_FILE` | 存放 Agent Token 的私有文件（权限 `0600`，不支持 Windows）；与上一项二选一 |
| `OPENLINKER_AGENT_NODE_DATA_DIR` | 交给 SDK `FileRuntimeStore` 的目录 |
| `OPENLINKER_AGENT_NODE_MTLS_CERT_FILE` | 仅发现要求 mTLS 时可选的外部 PKI 证书 |
| `OPENLINKER_AGENT_NODE_MTLS_KEY_FILE` | 可选外部 PKI 私钥，必须完整配置 cert/key/CA 组 |
| `OPENLINKER_AGENT_NODE_MTLS_CA_FILE` | 可选的外部 PKI 兼容 CA bundle |
| `OPENLINKER_AGENT_NODE_MTLS_SERVER_NAME` | 可选的证书 server name 覆盖值 |
| `OPENLINKER_AGENT_NODE_TRANSPORT` | `auto`（默认）、`ws` 或 `pull`；三者共用同一 Runtime session |

`OPENLINKER_RUNTIME_URL` 是集成测试和特殊私网路由使用的高级连接地址覆盖项。平台发现
仍会执行并决定安全策略，覆盖值不能把 mTLS 清单降级为 token-only。普通部署无需填写。
没有 `OPENLINKER_URL` 的旧式 Runtime URL 直连仍要求完整 mTLS 配置。

可调参数包括 `OPENLINKER_AGENT_NODE_CAPACITY`、
`OPENLINKER_AGENT_NODE_CLAIM_WAIT_SECONDS`、
`OPENLINKER_AGENT_NODE_COMMAND_WAIT_SECONDS`、
`OPENLINKER_AGENT_NODE_HEARTBEAT_SECONDS`、
`OPENLINKER_AGENT_NODE_RETRY_MIN_MS` 和
`OPENLINKER_AGENT_NODE_RETRY_MAX_MS`。

一般部署使用 `auto`。如果运维策略要求 WebSocket 断开后原地等待，而不通过长轮询继续
服务，可以使用 `ws`；只有明确知道网络不支持 WebSocket 时才固定为 `pull`。切换时会
由 SDK 实现，并沿用当前 session identity、journal、加密 spool、lease 和逐 Run 的取消状态。

## 接受受邀调用者

在服务环境中设置 `OPENLINKER_AGENT_NODE_ACCEPT_INVITED_CALLERS=true`，允许支持协作的 Core
把依据邀请授权创建的 Run 派给此 Node。开关**默认关闭**。未设置、空值或只有空白字符时，
原有特性集合不变。支持 `true/false`、`1/0`、`yes/no` 和 `on/off`，忽略大小写和首尾空白。
其他值会在服务发现前报错退出。用相同环境运行 `openlinker-agent-node --check-config`，
可查看顶层布尔字段 `accept_invited_callers`。该字段只反映配置，登记与 Provider 预检在实际启动时进行。

开启后，SDK Worker 在原有 Runtime 特性上追加 `collab_callers.v1`。Core 负责邀请、授权和派发，
未声明特性的 Node 仍可处理符合条件的普通 Run。如果在线的 Node 都缺少此特性，需要该特性的
排队任务会显示等待原因 `missing_feature`。开关不会向后端请求或模型提示中添加授权编号、
授权版本或所需特性。

- **Codex 和 Claude** 必须开启[原生会话隔离](docs/native-session-isolation.zh-CN.md)。
  设置 `OPENLINKER_AGENT_NODE_SESSION_ISOLATION=off` 或启用 Codex 模拟响应会导致启动失败。
  执行时必须有 Core 提供的可信主体和当前会话。各主体和会话分开存储，但仍使用主机登录和已配置
  的工具权限。只邀请可信的人。
- **HTTP、OpenClaw、命令和 A2A** 的隔离由操作者和后端负责。请先核实文件、凭据、工具和外部服务
  的访问范围。特性登记无法证明这些防护已经生效。

已登记的 Node 开启或关闭开关都会改变特性集合。同版本沿用原身份重启时，Core 会拒绝不一致
的特性集合。请通过[受控版本升级](docs/controlled-upgrade.md)明确指定完整的 `target_features`，
或用新身份、新凭据和新的私有数据目录重新登记。**撤掉特性前**，先关闭该 Agent 的邀请，
等待受影响的 Run 排空或撤销相关授权，并确认执行与 SDK 上传均已结束。保留原数据目录和 spool。

## 执行中提问和已绑定 MCP 的审批

`OPENLINKER_AGENT_INTERACTIONS` 默认关闭。开启后，启动时要求标准执行配置，
使用 Codex CLI 0.180.0 或 Claude Code 2.1.358。预检通过后 Worker 才声明提问和
已绑定 MCP 的审批能力。Core 判断本次分配能否等待以及哪些操作需要审批。决定仅对
本次尝试、绑定和原始参数有效。

原生会话隔离使用独立的执行配置。将交互与受邀原生调用分别登记，使用各自的数据目录。
保留受邀调用者所需的隔离。变更特性时按上面的登记流程处理。

## 受保护会话与有限并行委派

下列开关默认关闭，需要兼容的 Core 与 Go SDK。使用单独登记的标准 Codex 0.180.0 或
Claude Code 2.1.358 实例，设置 `OPENLINKER_AGENT_NODE_SESSION_ISOLATION=off`。
保留现有原生隔离和受邀调用者实例。变更能力请按[受控升级](docs/controlled-upgrade.md)
重新登记，保留原数据目录和待交结果，不共用 Worker 数据目录。

| 环境变量 | 设为 `true` 后的能力 |
| --- | --- |
| `OPENLINKER_AGENT_FRESH_SESSIONS` | 通过隔离的原生 Agent 接受 Core 绑定的封闭会话。 |
| `OPENLINKER_AGENT_PROPOSAL_FILES` | 按顺序接收只读材料，须同时开启受保护会话。 |
| `OPENLINKER_AGENT_DELEGATION_READONLY` | 接受批次中的只读子运行，专用通道仅传已核准的消息。 |
| `OPENLINKER_AGENT_DELEGATION_BATCH` | 为已获批准的原生父运行提供三个批次工具。`OPENLINKER_AGENT_NODE_DELEGATION_TARGETS` 需给出 2 至 32 个互异 UUID 的 JSON 数组。 |

仅已协商且已获权的父尝试可用 `delegate_batch`、`get_delegated_batch` 和
`wait_delegated_batch`。Core 校验目标、顺序、精确内容、并行上下限、截止和费用。
每组有 2 至 4 个互异目标，固定 `join=all`。结果未明时只用原键重试原请求。
组、每槽和旧单次委派共同使用 64 个请求键。未完成时用 `next_seq` 继续查询或等待，
每次最多 30 秒并受尝试剩余时限约束。汇合待核时 SDK 保留同一父结果。只开子能力的
实例不能当父实例，双开时额外声明 `delegation_parent.v1`。

会话和只读子运行须经操作员批准，普通与隔离执行使用同一 Agent。
在 `OPENLINKER_AGENT_NODE_CODEX_` 或 `OPENLINKER_AGENT_NODE_CLAUDE_` 后接
`BIN`、`WORKSPACE` 和 `MODEL`，指定原生 arm64 二进制绝对路径、工作目录绝对路径及模型。
启动时核对命令摘要、版本和沙箱，脚本及未验证版本不能登记。仅承接父任务的配置不变。

| 变量 | 配置 |
| --- | --- |
| `OPENLINKER_AGENT_INSTRUCTION_FILE` | 工作目录下获批准的 `AGENTS.md`（Codex）或 `CLAUDE.md`（Claude）绝对路径。 |
| `OPENLINKER_AGENT_READONLY_BASE_URL` | 普通模型服务以 `/v1` 结尾的 HTTPS 地址。与 `OPENLINKER_AGENT_NODE_CODEX_BASE_URL` 完全相同，或去掉 `/v1` 后与 `OPENLINKER_AGENT_NODE_CLAUDE_BASE_URL` 相同。 |
| `OPENLINKER_AGENT_READONLY_MODEL` | 与普通 Agent 完全相同的模型标识。 |
| `OPENLINKER_AGENT_READONLY_ROOT` | 运行用户拥有的独立绝对路径，权限 0700，父目录已存在。放在普通提供方工作区外，重启时保留。 |
| `OPENLINKER_AGENT_READONLY_KEY_FILE` | 可选的 HTTPS 专用凭据文件，只允当前用户访问，凭据应仅可调用该模型。 |

保留普通命令的 `CODEX_API_KEY`、`ANTHROPIC_API_KEY` 或 `ANTHROPIC_API_KEY_FILE`。
Claude 使用显式 API 认证，受保护通道只用其专用凭据。设置
`OPENLINKER_SKILL_PACKAGES_DISABLED=true`，在上述提供方前缀后设置
`WEB_SEARCH=false` 和 `SESSION_REUSE=false`。Codex 另设
`OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT=false` 和
`OPENLINKER_AGENT_NODE_CODEX_FILE_INPUT=false`。保持自动续写、环境透传、代理及其他指令来源关闭。

使用一份非空、最多 32 KiB 的 UTF-8 原指令。目录和文件归运行用户所有，禁止组和他人写入。
软链、包含其他文件的语法（含 `@`）、项目或用户额外规则、技能和冲突设置会阻止登记。
先确认原文可提交给模型。两个入口都把同一原文交给 Codex 开发者指令或 Claude 系统提示。
使用前复核来源，变更后先排空再登记。旧绑定或缺失绑定不能续跑受保护任务。

登记前，以运行用户在目标机器上按拟启用的完整配置执行
`openlinker-agent-node --native-binding`，不附加其他参数。Codex 和 Claude
这两种配置都只在专门登记的实例上设置 `OPENLINKER_AGENT_NODE_SESSION_ISOLATION=off`。
这会关闭普通原生会话隔离。依赖宿主登录或受邀调用的既有 Agent 保留原默认设置。
受保护通道自行隔离原生命令，不恢复普通会话。

按上文使用显式 API 认证，无需提供平台凭据。命令在本机检查普通 CLI、指令来源和受保护沙箱，
执行本地测试交互，可能初始化私有只读根目录。它不联系 Core 或模型服务，不启动 Worker，
也不能验证远端访问权限。成功时标准输出只有一行，由 `native_binding.v1.` 和 64 位小写
十六进制组成。失败返回非零状态，标准输出为空。在 Core 核准前逐项复核配置和输出值，
变更服务、模型、指令或受保护能力后重新检查。仅执行该命令不会授权任务。

启动时在本机验证隔离命令。每轮授权后只发一次非流式请求，Codex 以 `store:false`
调用 `POST /v1/responses`，Claude 调用 `POST /v1/messages`。
端点应关闭服务端动作、检索和记忆，登记前核对第三方留存策略。宿主不发送原生会话、
工具、路径、浏览器状态、平台凭据或旧响应引用。仅接受一条完整助手文本。
会话回复和每条用户消息分别限 4000 个 Unicode 字符。历史仅取 Core 核准的同根纯文本对话，
启动摘要绑定独立实例、主体、模型和策略。只读批次子任务的回复最多 16000 个 Unicode 字符。
宿主将这项上限作为固定系统消息单独发送，保留已确认的用户消息原文，不附带对话历史。

原生客户端在隔离命令内核对指令并准备请求，随后由宿主自行组装发给模型的请求。
因此以下设置与普通 Agent 运行不同：

- 不沿用推理强度、思考预算和客户端的其他模型选项，由模型服务采用自身默认值。
- Claude 请求的 `max_tokens` 固定为 16384，包含推理内容。达到上限被截断的回答按失败处理，不交付部分内容。
- 一轮从本机检查到模型返回最长 130 秒，较慢的推理模型可能超时。
- 历史和材料由宿主附加，原生客户端不读取。

登记前应以实际模型和有代表性的问题试用。

材料先传正文，随后按序传 1 至 3 件 UTF-8 文本或静态 PNG，文件合计最多 10 MiB。
宿主把连续分段和凭据同步落盘后才确认，整件核验并通过最终授权才调用模型。
临时文件先解除目录链接再写入。私有 `receipts` 目录仅留核对所需的范围、摘要和时间。
请求发出后中断且未核实终止时，应保留凭据，通过 Core 核对后再处理占用。

## 明确声明文本成品来源

HTTP、OpenClaw 或 command 后端确能保证固定交付形式时，可将
`OPENLINKER_AGENT_ARTIFACT_TEXT_SOURCE` 设为 `final_only`、`stream_only` 或
`both` 之一。每个拟共享项须明确给出稳定 `artifact_id`、`artifact_type:"text"` 和
`visibility:"shared"`。完整 JSON 报告中 `output.artifacts` 与顶层 `events` 配套返回，
也可经 helper 顺序上送 `run.artifact.delta`。双路编号相同，最后一段标
`last_chunk:true`，保留空串重置。Core 核对真实尝试、事件顺序、终态和现权后才共享。
普通摘要不生成共享件。未配置时保留旧桥接行为。

## Backend envelope

HTTP 和 command backend 会收到 run envelope。启用本地 helper 时，URL 和本次 run
专用的凭证位于 `agent_node` 下：

```json
{
  "input": { "query": "..." },
  "run_id": "run uuid",
  "metadata": {},
  "agent_node": {
    "helper": {
      "base_url": "http://127.0.0.1:12345",
      "token": "run-scoped helper token",
      "endpoints": {
        "call_agent": "http://127.0.0.1:12345/a2a/call",
        "events": "http://127.0.0.1:12345/events"
      }
    }
  }
}
```

长效 Agent Token 和 assignment-scoped invocation capability 都不会传给 backend。

## Adapter 模式

### `http` / `openclaw`

把 run envelope POST 到本地 HTTP 服务：

```bash
OPENLINKER_AGENT_NODE_ADAPTER=openclaw
OPENLINKER_AGENT_NODE_HTTP_URL=http://127.0.0.1:18080/run
```

### `command`

把 envelope 写入运维方指定命令的 stdin。取消任务时会终止整个命令进程树。

```bash
OPENLINKER_AGENT_NODE_ADAPTER=command
OPENLINKER_AGENT_NODE_COMMAND=/usr/local/bin/my-agent
OPENLINKER_AGENT_NODE_ARGS='["run","--json"]'
```

### `a2a`

把 run 转给 A2A JSON-RPC Agent：

```bash
OPENLINKER_AGENT_NODE_ADAPTER=a2a
OPENLINKER_AGENT_NODE_A2A_BASE_URL=http://127.0.0.1:31225/rpc
OPENLINKER_AGENT_NODE_A2A_METHOD=SendMessage
```

只有上游 Agent 仍要求 `message/send` 一类 slash-style 方法时，才设置
`OPENLINKER_AGENT_NODE_A2A_DIALECT=legacy`。

### `codex`

非交互运行 Codex。默认启用原生会话隔离，每个会话使用私有 workspace
（见[不依赖 Docker 的会话隔离](#不依赖-docker-的会话隔离)）：

```bash
OPENLINKER_AGENT_NODE_ADAPTER=codex
OPENLINKER_AGENT_NODE_CODEX_BIN=codex
OPENLINKER_AGENT_NODE_CODEX_WEB_SEARCH=true
# 可选；默认 $HOME/.local/state/openlinker-agent-node-sessions，不能在 git 工作树内
OPENLINKER_AGENT_NODE_SESSION_ROOT=/srv/openlinker/node-sessions
```

如需在既有工作目录中桥接 Codex，必须显式关闭隔离；此时模型能看到该目录的文件、
git 状态/历史和项目说明：

```bash
OPENLINKER_AGENT_NODE_ADAPTER=codex
OPENLINKER_AGENT_NODE_SESSION_ISOLATION=off
OPENLINKER_AGENT_NODE_CODEX_BIN=codex
OPENLINKER_AGENT_NODE_CODEX_WORKSPACE=/srv/openlinker/codex-work
OPENLINKER_AGENT_NODE_CODEX_SANDBOX=workspace-write
OPENLINKER_AGENT_NODE_CODEX_WEB_SEARCH=true
```

`OPENLINKER_AGENT_NODE_CODEX_WEB_SEARCH` 默认 **true**，新建和恢复会话均使用
`web_search="live"`。设为 `false` 时显式向 Codex 传入 `web_search="disabled"`，
即使主机客户端配置已开启搜索也会关闭。它只控制客户端内置搜索，不改变批准策略、
沙箱、会话复用、委派或 Shell 网络权限，也不启用 Plugin Browser；模型/网关仍须支持搜索。

`OPENLINKER_AGENT_NODE_CODEX_CONTINUE_ON_MAX_MESSAGES` 默认 **false**。设为 `true` 时，
上游以 `max_messages`（不完整响应）结束的轮次，会在同一线程、同一 app-server 进程中
补发且仅补发一轮，要求模型不再调用工具、直接基于已有结果给出最终答复。不在新线程中重跑任务，
也不重放已完成的工具调用。这是提示约束而非工具开关：模型若仍调用工具，按同一策略执行并受
同一 Run 超时约束。续接时发出 `provider_continuing` 状态；成功则 Run 输出带
`codex_max_messages_continued: true`，否则 Run 以 `PROVIDER_INCOMPLETE` 失败，错误文字仍是原来的 `max_messages` 说明。取消会
中断续接轮。会话复用开关均适用；复用时保存同一线程。取值规则同下文布尔变量，其他值在启动前报错。

取值忽略大小写与两端空白，接受 true/false、1/0、yes/no、on/off；未设置或空值为 true。
其他值在启动前报错且不回显原值。配置在 Node 进程生命周期内固定。此前的发布默认 false，
未设置该变量的 Node 升级后会开始联网搜索；如需保持关闭，请先显式设为 `false`。
截至 `v0.1.58-rc.3` 的旧发布尚未接通此参数，修改主机 Codex 配置或增加环境变量
不能修复旧二进制。须使用包含本修复的发布物，并遵循上方版本变更的新身份登记流程。

`OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT`（默认 **true**，取值规则同上）让模型看到任务输入中
链接的图片。只识别顶层名为 `image_url` 或以 `_image_url` 结尾的字符串字段，以及名为 `image_urls` 或以
`_image_urls` 结尾的字符串数组（每个 Run 与文件链接合计最多 20 个）。字段值也可以是
内联的 `data:image/(jpeg|png|webp|gif);base64,...`（如本地上传）：本地解码、不访问网络，文件头须与声明类型一致；
prompt 文本与会话历史中的内联图片数据替换为占位说明。Node 在
启动 Codex 之前于沙箱外下载，不带凭据、不走代理：仅 HTTPS 443；每个解析地址和每一跳跳转
（最多 3 次）都必须是公网地址；单张不超过 30 MiB、60 秒；按文件头只接受 JPEG/PNG/WebP/GIF。
文件写入工作区私有目录 `.openlinker-inputs/<随机名>/`，作为本轮的 `localImage` 输入发送，
沙箱内工具可读，本轮结束即删除。失败时在启动 Codex 前以 `IMAGE_INPUT_INVALID`、
`IMAGE_INPUT_BLOCKED`、`IMAGE_INPUT_FETCH_FAILED`、`IMAGE_INPUT_TOO_LARGE` 或
`IMAGE_INPUT_UNSUPPORTED_TYPE` 结束 Run。Claude 暂不支持。详见
[docs/codex-image-input.md](docs/codex-image-input.md)。

`OPENLINKER_AGENT_NODE_CODEX_FILE_INPUT`（默认 **true**，取值规则同上，与图片开关独立）下发任务输入中
链接的任意类型文件。顶层名为 `file_url` 或以 `_file_url` 结尾的字符串字段，以及名为 `file_urls` 或以
`_file_urls` 结尾的字符串数组，按与图片相同的规则下载（不检查类型；拒绝内联 `data:` 值），单个不超过
30 MiB，每个 Run 附件链接合计最多 20 个。文件以 `file-N<清洗后的原扩展名>`、权限 0600 写入同一私有目录，
**不**作为图片发送。prompt 列出字段名、相对路径、清洗后的原文件名（取自 `Content-Disposition` 或 URL）、
大小与 SHA-256，并注明内容为不可信数据、不得执行。模型能否读懂 PDF、Office 等取决于沙箱内可用工具，
Node 不安装。本轮结束即删除，后续轮次不可再读。失败时在启动 Codex 前以 `FILE_INPUT_INVALID`、
`FILE_INPUT_BLOCKED`、`FILE_INPUT_FETCH_FAILED` 或 `FILE_INPUT_TOO_LARGE` 结束 Run。两个开关都关闭时，
prompt 与 turn 不变。

此前的发布两个开关默认关闭，未设置这两个变量的 Node 升级后会开启：输入含上述字段的 Run 会下载链接，
按上述规则取不到的链接（例如私网主机、http、未配置下方 DoH 的 fake-IP DNS 主机）会在启动 Codex 前让 Run
失败，而不再作为文本原样传给模型。如需保持原行为，把对应变量设为 `false`。

若主机 DNS 返回 fake-IP（例如 TUN 代理以 `198.18.0.0/15` 应答），所有链接都会被拦截。可设置
`OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT_DOH_URL`（须开启图片或文件输入），改用 DNS-over-HTTPS 解析
图片与文件主机，例如 `https://223.5.5.5/dns-query` 或 `https://1.1.1.1/dns-query`。只接受 443 端口的
`https://<公网 IP>/<路径>`，避免解析器本身再走主机 DNS。每个解析结果仍经过相同的地址校验与连接固定，
不回退到主机 DNS；图片主机名会发送给该解析器。证书始终按图片主机名校验，且不出示任何客户端证书。

私有部署的图片在自有存储时，可在 `OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT_TRUSTED_SOURCES`
列出精确来源（JSON 数组，元素为 `http(s)://主机[:端口]`，例如
`["https://files.corp","http://10.20.0.5:9000"]`）。只有这些来源可用 http、其他端口和私网地址，
并且即使配置了 DoH 也走主机 DNS；链路本地/元数据、组播与未指定地址仍拒绝。其他链接仍按公网规则，
设置 `OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT_TRUSTED_ONLY=true` 时则一律拒绝。
`OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT_CA_FILE` 为图片与文件 TLS 校验追加 PEM 根证书（如企业内部 CA）。
三者都须开启图片或文件输入，并同时作用于两者。

### `claude`

与 Codex 相同，默认启用原生会话隔离：

```bash
OPENLINKER_AGENT_NODE_ADAPTER=claude
OPENLINKER_AGENT_NODE_CLAUDE_BIN=claude
OPENLINKER_AGENT_NODE_CLAUDE_WEB_SEARCH=true
# 可选；默认 $HOME/.local/state/openlinker-agent-node-sessions，不能在 git 工作树内
OPENLINKER_AGENT_NODE_SESSION_ROOT=/srv/openlinker/node-sessions
```

在既有工作目录中桥接 Claude 需显式关闭隔离；此时模型能看到该目录的文件、
git 状态/历史和 CLAUDE.md：

```bash
OPENLINKER_AGENT_NODE_ADAPTER=claude
OPENLINKER_AGENT_NODE_SESSION_ISOLATION=off
OPENLINKER_AGENT_NODE_CLAUDE_BIN=claude
OPENLINKER_AGENT_NODE_CLAUDE_WORKSPACE=/srv/openlinker/claude-work
OPENLINKER_AGENT_NODE_CLAUDE_PERMISSION=dontAsk
OPENLINKER_AGENT_NODE_CLAUDE_WEB_SEARCH=true
```

`OPENLINKER_AGENT_NODE_CLAUDE_WEB_SEARCH` 默认 **true**：因为 `dontAsk` 会拒绝所有未放行的工具，
桥接器会在 `OPENLINKER_AGENT_NODE_CLAUDE_ALLOWED_TOOLS` 之外追加且只追加一次 `WebSearch` 和
`WebFetch`；启用原生会话隔离时沿用隔离工具列表自己的 WebSearch 规则。设为 `false` 时改为传入
`--disallowedTools WebSearch,WebFetch`。不改变 `dontAsk`、`--safe-mode`、管理策略、Browser 或委派；
此开关不是 OS 沙箱或通用网络封禁，能否搜索仍取决于模型/账号是否提供。

取值忽略大小写与两端空白，接受 true/false、1/0、yes/no、on/off；未设置或空值为 true。
其他值在启动前报配置错误，不回显原值。此前的发布默认 false，且不会放行这两个工具。配置在 Node 生命周期内固定，不支持热更新。
`v0.1.57-rc.1` 二进制尚未读取此开关，单设环境变量不能修复旧版本。应使用包含本修复
的发布物，并遵循上方版本变更的新身份登记流程，不得将新代码伪标成 rc.1。

### `acp`

接入 Gemini CLI，或其他支持 [Agent Client Protocol](https://agentclientprotocol.com) 的 Agent：

```bash
OPENLINKER_AGENT_NODE_ADAPTER=acp
OPENLINKER_AGENT_NODE_ACP_AGENT=gemini
OPENLINKER_AGENT_NODE_ACP_API_KEY_FILE=/srv/openlinker/private/gemini-key
```

整个 Agent 都在 Node 自己的沙箱里运行。它只拿到单个任务内有效的地址和密钥，真正的密钥
留在 Node。接入其他 Agent 只需写一个小的 JSON 说明文件，不用写代码。配置项、文件格式和
限制见[Agent 接入统一规范](docs/agent-adapter-standard.zh-CN.md)。

### `codex` 与 `claude` 的共同说明

两端均使用本仓库的 `pkg/adapters`，共同协议解析、私有会话存储和进程机制在公开叶子包内。
SDK 的固定版本见 [`go.mod`](go.mod)。
启动前检查原生 CLI 版本及所需参数，当前验证基线是 Codex 0.153.0、Claude 2.1.259。
开启原生隔离需要 Claude 2.1.323，在 macOS 上还需要 Codex 0.156.0，更旧的版本有
[缺口](docs/native-session-isolation.zh-CN.md#配置)。
Codex app-server 的完整轮次流程通过公开叶子
[`codexturn`](pkg/adapters/codexturn/README.md) 共享；Node/Plugin 各自保留启动、工具和
会话策略，共用取消与进程退出逻辑。
Codex 从有界 JSONL 读取最终答复，Claude 持续发送标准化进度。
`OPENLINKER_AGENT_NODE_CODEX_SESSION_REUSE` / `CLAUDE_SESSION_REUSE`（同前缀）及
各自的 `*_SESSION_STORE` 配置会话复用，恢复时补入 Core 历史增量。
旧 Node Codex 会话映射不自动导入，首次运行由 Core 历史建立新会话；输出不再包含明文
session key，模型 prompt 不再携带 localhost helper 凭证。

原生会话复用在 native 隔离（默认）下默认 **true**，显式 `false` 会被拒绝；
`SESSION_ISOLATION=off` 时默认 **false**，保持已有工作流须显式启用，并保持 workspace 与
session-store 路径稳定。显式 true 的验证不能代替默认配置验证；同一 OS 身份下分开
目录也不等于隔离本机数据或其他会话。

关闭隔离时，Claude/Codex 复用除 provider 与 workspace 外，还绑定 Core 提供的调用者、
Agent 和当前 Core conversation。缺少这些可信上下文时仍执行调用，但不读写复用映射。
旧的无归属映射保留但不再续接：新作用域首次调用从 Core 历史建立会话。已有 native
隔离映射继续在原先已隔离的 workspace/store 中续接。默认值、存储路径、历史同步和
missing-session 恢复策略不变。

Claude 成功结果增加两个长期、可选的诊断字段：

- `claude_resume_session_id_sha256`：最终成功调用实际传给 `--resume` 的非空 ID 哈希；
  该次调用未 resume 则省略。
- `claude_session_id_sha256`：Claude 成功返回的非空 `result.session_id` 哈希；缺失则
  省略，绝不以请求 ID 补填。

两者都是原 ID UTF-8 的小写十六进制 SHA256，不作为凭据、授权或会话选择依据。
missing-session 回退清除失败调用的证据，重新建立会话不算 resume 成功；字段缺失
不能视为两会话相同。哈希仍可关联，沿用 Run 结果的访问/保留规则，不新增原始 session ID。
既有 `claude_session_reuse` 只在启用复用且存在可信 session key 时输出。

原生委派使用 `OPENLINKER_AGENT_NODE_DELEGATION_TARGETS`（允许的 Agent UUID 的 JSON 数组）。
默认以当前运行的 `openlinker-agent-node` 自身作为委派宿主，无需安装 OpenLinker CLI 或 Plugin。
`OPENLINKER_AGENT_NODE_DELEGATION_PROXY_BIN` 仅用于显式覆盖宿主，选中的程序必须实现冻结的
`openlinker.agent-host.v1` 协议。Node 实现 `plugin capabilities` 和
`plugin delegation-proxy --host codex|claude|acp`；这里的 `plugin` 是 v1 协议命令名，不是
Plugin 依赖。Node 只声明 `delegation_proxy`，拒绝 Browser 命令。这两个子进程入口不读取
Node 服务配置，也不启动 Worker。可用以下命令检查实际安装的二进制；旧发布物未必有此入口：

```bash
openlinker-agent-node plugin capabilities
# {"protocol":"openlinker.agent-host.v1","browser_proxy":false,"delegation_proxy":true}
```

可选 `OPENLINKER_AGENT_NODE_DELEGATION_BROKER_ROOT`
指定私有 socket 目录。默认关闭委派，启用需要 SDK / Core 的 `delegated_run_read.v1` 扩展。
Claude 工具列表为 `OPENLINKER_AGENT_NODE_CLAUDE_ALLOWED_TOOLS`（JSON 字符串数组）；
两端超时都使用 `OPENLINKER_AGENT_NODE_TIMEOUT_MS`。原生 Provider 接收受限 MCP 工具。

**Claude 委派使用 `--bare`，不读取 OAuth/钥匙串登录。** Node 在探测 Claude、启动 SDK
Worker 之前要求 `ANTHROPIC_API_KEY` 或 `ANTHROPIC_API_KEY_FILE`。文件必须由 Node 用户
持有、非空、不超过 64 KiB，且为其他用户不可访问的普通文件（例如权限 `0600`），不能是
符号链接。文件来源仅支持 POSIX；Windows 未实现 DACL 校验，须使用直接 key。
两种来源不能同时配置。Node 只解析一次，将值传给 Claude，不向 Provider 传递
文件路径；委派代理启动时清除继承的 API key 和平台 token，仅经私有 socket 转发 MCP。
轮换 key 后须重启 Node。该检查验证本地配置，不验证
远端 key 是否有效。未开委派的普通 Claude 保留原生认证方式，也可显式使用文件来源。
Codex 委派不要求 Claude API key。

## Event 与 Agent 子调用

`http`、`openclaw` 和 `command` 默认启用 localhost helper。command backend
还会收到以下环境变量：

```text
OPENLINKER_AGENT_NODE_HELPER_URL
OPENLINKER_AGENT_NODE_HELPER_TOKEN
OPENLINKER_AGENT_NODE_HELPER_CALL_AGENT_URL
OPENLINKER_AGENT_NODE_HELPER_EVENTS_URL
```

每次 Agent 子调用都必须提供 `idempotency_key`。重试同一个调用意图时复用同一个 key；
即使请求 body 完全相同，只要是另一个独立意图，就必须换一个 key。

```bash
curl -X POST "$OPENLINKER_AGENT_NODE_HELPER_CALL_AGENT_URL" \
  -H "Authorization: Bearer $OPENLINKER_AGENT_NODE_HELPER_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"target_agent_id":"target-agent-uuid","idempotency_key":"invoice-42-review-v1","reason":"review","input":{"invoice_id":"42"}}'
```

```bash
curl -X POST "$OPENLINKER_AGENT_NODE_HELPER_EVENTS_URL" \
  -H "Authorization: Bearer $OPENLINKER_AGENT_NODE_HELPER_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"event_type":"run.message.delta","payload":{"text":"working"}}'
```

程序化 adapter 遵循同一规则：`CallAgentOptions.IdempotencyKey` 为空时，
`RunContext.CallAgent` 会直接拒绝调用。

## 可选 Public A2A 兼容监听器

Agent Node 可以提供一个兼容旧接入方式的本地 A2A 地址。监听器只负责展示本地
Agent Card 并校验 `OPENLINKER_PUBLIC_A2A_TOKEN`；所有 message、task、push、
有状态 JSON-RPC 与 SSE 请求都由 Go SDK 通过 Agent Token 和发现得到的安全策略转发到 Core。
REST 和 JSON-RPC Agent Card 响应仍在本地生成，以保持外部 URL 指向此监听器。
A2A task、run、stream 与 push 状态的唯一权威仍是 Core。该监听器默认关闭：

```bash
OPENLINKER_AGENT_NODE_PUBLIC_A2A=true
OPENLINKER_AGENT_NODE_PUBLIC_A2A_HOST=127.0.0.1
OPENLINKER_AGENT_NODE_PUBLIC_A2A_PORT=19091
OPENLINKER_AGENT_NODE_PUBLIC_A2A_SLUG=my-agent
OPENLINKER_AGENT_NODE_PUBLIC_A2A_NAME="My Agent"
OPENLINKER_PUBLIC_A2A_TOKEN=optional-bearer-token
```

兼容监听器将每个请求体限制为 1 MiB，并对 header/body 读取设置超时；SSE 响应不设置
监听器级写入截止时间，其生命周期由客户端取消和 Core stream 决定。

## 安全与运维

- Agent Token、可能存在的 mTLS private key、SDK 管理的 spool key、assignment payload 和 helper token 都是密钥。
- 不要把 runtime 数据目录挂载进 backend container。
- command 与 Codex workspace 应隔离，并只授予必要权限。
- Stop 不等于已确认 drain；运维切换前须围栏接单、核实 Core 结算及 SDK spool 为空。
  停进程可能取消正在执行的 adapter，关闭失败须保留状态。
- 收到 SIGTERM 或 SIGINT 时，Node 通过 SDK Worker 的 Stop 停止：在途 Run 享有 SDK 自身 10s
  宽限后才取消 adapter，随后关闭 SDK store。整个关闭过程上限为 15s；关闭仍在进行时再收到一次信号，
  会立即按同一超时路径退出。服务管理器应留出超过 15s 的时间（例如 `docker stop -t 20`）以便正常退出。
  `service install` 写出的单元留了 25s。
- `service install` 写出的 `service.env` 里可能有 Agent Token 和模型 API key。它的权限是 `0600`，
  默认的 `uninstall` 会保留它。
- 请在 SDK spool 达到 80% 前告警并释放容量或完成上传；不要手工删除 `.record`、journal、identity 或 key 文件。
- 提 Issue 前删除凭证、私有 URL、客户 payload 和 adapter 日志。

更多说明见 [SECURITY.zh-CN.md](./SECURITY.zh-CN.md)、
[SUPPORT.zh-CN.md](./SUPPORT.zh-CN.md) 和
[CONTRIBUTING.zh-CN.md](./CONTRIBUTING.zh-CN.md)。

## 许可证

Apache-2.0。详见 [LICENSE](./LICENSE)。

## 共享文件机制与 Handler 兼容

`pkg/adapters/appfiles` 负责严格 JSON 解码、私有文件与凭据读取、原子替换和跨进程 app 锁。
Node 的 helper 请求解码及原生凭据文件读取使用该叶子；Plugin 可编译期复用，无需 Node 进程。
产品默认值、持久路径与锁生命周期仍由调用方维护。

已发布的 `adapters.NewHandler` / `adapters.Handler` 保留在 `handler_compat.go` 并增加兼容回归。
该 API 标记为弃用，新接入使用 `NewProvider` 并在宿主组装 SDK Handler；Node 本身使用 `NativeAdapter`。

## 不依赖 Docker 的会话隔离

启动前，在**与服务相同的环境**中执行 `openlinker-agent-node --check-config`。
JSON 会显示构建版本、搜索/隔离/会话策略、容量，以及这个 Node 登记的能力 `runtime_features`，
不输出凭据、地址、身份或本地路径。
这一步只解析配置，不启动 Worker/客户端，不联网、登录或写入状态；
`provider_preflight` 为 `not_run`，不能当作文件隔离或模型/搜索可用性的验收。
正常启动也会在原有客户端/OS 预检之前记录同一份配置摘要。

`native_isolation_disabled` 表示已用 `SESSION_ISOLATION=off` 关闭 Node 的 native 隔离；普通 Codex 的
`read-only` 不能替代该边界。`serial_host_auth_capacity_gt_one` 提示把容量设为 1，
避免已领取的 Run 排队等待主机认证锁并消耗超时。诊断不修改任何配置。
`http_adapter_url_missing`、`command_adapter_command_missing`、`a2a_adapter_base_url_missing`
表示所选 adapter 的目标变量未设置，每个 Run 都会失败；正常启动也会记录该警告，但仍照常启动。
`codex_programs_visible_on_macos` 表示在 macOS 上，Codex 执行的命令能读到同一账号下其他程序的环境变量，
见[任务仍然能看到什么](docs/native-session-isolation.zh-CN.md#任务仍然能看到什么)。
Codex、Claude 和 ACP Agent 默认 `SESSION_ISOLATION=native`，会话目录默认
`$HOME/.local/state/openlinker-agent-node-sessions` 且不能在 git 工作树内；
需要在既有工作区无隔离桥接客户端时，显式设置 `off`。
截至 `v0.1.58-rc.3` 的旧二进制没有 `--check-config`。

隔离关闭时，显式的 `SESSION_READ_PATHS` / `SESSION_NETWORK_DOMAINS`（包括 `[]`
或 `null`）会被拒绝。普通模式需去掉这些 native 专用配置，或明确开启 native；
不能把空网络列表误认为 off 模式下已经生效的禁网策略。

已登记的 Node 如果版本或能力变了，平台会拒绝它。开关隔离会改变能力，见
[隔离状态属于登记内容](docs/native-session-isolation.zh-CN.md#隔离状态属于登记内容)。

**实验性，Codex、Claude 和 ACP Agent 默认开启，仅供可信调用方。** 每个任务对文件、磁盘、内存和进程数都有
[限额](docs/native-session-isolation.zh-CN.md#资源限额)；30 天没有使用的会话会被
[删除](docs/native-session-isolation.zh-CN.md#旧会话清理)。Node 启动时会在真实的工具沙箱里执行一条命令，
如果它能碰到私有内容，Node 拒绝启动。

Node 复用主机 Codex/Claude
客户端认证，不需要在沙箱重新登录，也不强制增加 API key 环境变量。官方客户端
负责认证。Claude 默认只开沙箱 Bash，客户端内文件工具需显式开启，其安全边界不同；
Codex 在此模式关闭客户端内图片读取与主机通知命令。一个 Node 保留多个会话并支持 A-B-A
恢复；native 客户端默认按共享主机 HOME 和 Provider 串行运行，减少共用登录的刷新重叠。
`HOST_AUTH_CONCURRENCY=client-managed` 显式放开并发；独立的桌面和终端客户端不参与此锁。
设置 `OPENLINKER_AGENT_NODE_HOST_AUTH_WAIT_STATUS_EVENT=true` 后，等待这把锁的 Run 会多发一个
`run.status.changed` 事件，`status` 和 `phase` 都是 `provider_waiting_host_lock`；默认关闭，
关闭时事件流不变。

详见[主机认证与原生隔离](docs/native-session-isolation.zh-CN.md)：macOS/Linux 安装、
版本要求、迁移、网关行为及验收边界。这是源码变更，不会自动升级二进制或切换运行中
Agent。普通模式和委派模式维持原有行为。

### 原身份 mTLS 凭据准备

Core schema 100 和兼容 SDK 可授权原身份迁移。先停止 Node，再以原 Runtime 用户运行
`openlinker-agent-node runtime-credential prepare --data-dir PATH --node-id ID --agent-id ID --worker-id ID`。
保留原 `OPENLINKER_NODE_ID`，或原 `OPENLINKER_AGENT_TOKEN` 用于计算默认 Node ID；
命令会先交叉校验，再委托 SDK 准备公开 CSR，不启动 Provider/Worker、不增加 epoch。
Core 仍要求精确授权、排空、原身份和零容量后继。默认原生隔离保持开启，私钥不放在
模型工作区。源码支持不表示发布或实机验收已完成。
