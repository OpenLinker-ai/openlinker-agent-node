# OpenLinker Agent Node

Chinese documentation: [README.zh-CN.md](./README.zh-CN.md)

Agent Node connects an Agent you already have to OpenLinker. It runs next to the
existing backend, receives a task from OpenLinker Runtime, starts or calls the
backend, and returns the answer.

It can adapt:

- a local HTTP service;
- an operator-chosen command;
- an A2A JSON-RPC Agent;
- a non-interactive Codex or Claude Code process, through this repository's native adapters;
- Gemini CLI, or another agent that speaks the Agent Client Protocol (ACP).

Agent Node is a deployable bridge for existing backends, not a mandatory intermediary. If a new Go, TypeScript, or Python
Agent can use an OpenLinker SDK Runtime Worker directly, it does not need Agent
Node. A stable public HTTPS Agent or remote MCP server also does not need it.

## How it works

1. The `openlinker-go` Runtime Worker receives and safely records a task.
2. Agent Node passes the task to the selected local backend.
3. The backend returns its answer; Agent Node sends it back through the SDK.
4. If OpenLinker cancels the task, command and native provider adapters stop their process
   trees.

The long-lived Agent Token stays inside Agent Node. A backend that needs to call
another Agent receives a short-lived localhost helper (HTTP/command) or
Attempt-scoped MCP delegation tools (Codex, Claude and ACP agents) instead.

## Technical boundary

Agent Node does not implement a Runtime client or state machine. The pinned Go
SDK owns discovery and the token-only or mTLS security policy, Session identity, WebSocket/Pull switching,
assignment confirmation, lease renewal, resume, cancellation, drain, the
encrypted journal, and stable Event/Result replay. The same SDK behavior is
available directly to any Go application through `NewRuntimeWorker`.

This repository owns environment and CLI parsing, Adapter selection,
localhost helper sessions, process-tree control, the public A2A compatibility
listener shell (cards, authentication, and request limits), and the choice of
SDK file-store directory. The SDK proxies that listener's A2A operations to
Core, except for stateless Agent Card responses whose external URL must remain
the AgentNode listener. Cancellation reaches an Adapter through the SDK handler
context; command and native provider Adapters terminate their own process trees before
returning.

The public `pkg/adapters` packages also provide protocol leaves that Plugin
can reuse at compile time; that does not require running a Node process.
Neither the Node module nor its package graph depends on CLI or Plugin. Plugin
keeps its independent deep execution policy and Browser/Viewer/Profile products.

Agent Node connects only to the Core Runtime contract. It does not call Hosted
service-listing, order, wallet, billing, or marketplace-operation APIs, and it
does not provide an MCP Adapter.

```mermaid
flowchart LR
  Core["OpenLinker Core"] <-->|"Runtime protocol"| SDK["openlinker-go RuntimeWorker"]
  SDK --> Handler["Agent Node Adapter"]
  Handler -->|"HTTP, command, A2A, Codex, Claude, or ACP"| Backend["Private Agent backend"]
  Backend -->|"run-scoped helper"| Handler
  SDK --- Store["SDK FileRuntimeStore"]
  A2AClient["Legacy A2A client"] --> Compat["AgentNode card/auth/limits"]
  Compat --> Proxy["openlinker-go RuntimeA2AProxy"]
  Proxy --> Core
```

## Page-managed skill packages

Native Codex/Claude adapters consume the same owner-selected package versions as
Plugin hosts. Import SKILL.md and supporting UTF-8 files in OpenLinker, associate
an exact version with the Agent, and connect a compatible Node. New Runs snapshot
that selection; retries retain their original versions. HTTP, command, A2A and ACP
bridges do not advertise this contract: those backends need an explicit loader.

The SDK delivers Core-owned snapshots separately from ordinary task metadata.
After native session isolation chooses the workspace, Node verifies the payload
and dependencies, prepares `.openlinker-skills/<agent-id>/<digest>/` there, and
emits durable loaded/failed evidence. Only a repository rooted at the execution
workspace with an internal gitdir receives a local exclude rule; a cache-local
.gitignore protects nested or external worktrees without editing their metadata.
No install scripts run, and skills grant no additional tools or credentials.

Adding, removing or upgrading packages starts a fresh provider session while
preserving Core conversation history. Unchanged versions resume normally. Full
instructions appear on a new/recovered session; resumed turns include a short
SKILL.md path index so the model can reread after compaction. Load evidence does
not prove model use. Immutable cache versions remain available for older Runs;
this version does not automatically garbage-collect them. Damaged same-UID cache
entries are replaced with a separate verified recovery copy, leaving the original
tree untouched and starting a fresh provider session. This is recovery from prior
corruption, not protection against a still-running process with the Host UID.
Prerequisite lookup uses the Provider PATH and configured native tool read roots;
it does not execute commands or certify that all runtime dependencies will work.

The reusable `pkg/adapters/skillpackages` leaf owns package validation, immutable
files and prompt fragments. Plugin consumes it without depending on Node's host,
Worker lifecycle or full execution policy. This source change requires a new Node
release and an explicit rollout before existing installations gain support.

## Status and installation

Agent Node is pre-1.0 and intended as a bridge for existing backends,
not as the default way to build a new Agent. Pin the Core, Go SDK, and Agent
Node versions together and review `CHANGELOG.md` before upgrading.

Prebuilt binaries for Linux, macOS, and Windows, together with adjacent
`.sha256` files, are available from
[GitHub Releases](https://github.com/OpenLinker-ai/openlinker-agent-node/releases).
Verify the checksum before installing a binary. Contributors can build from
source with the commands below.

### Candidate build identity and test-only enrollment

This source candidate adds `openlinker-agent-node --version`. It returns the
same implementation identity used for Runtime enrollment before reading
configuration, starting a Provider/listener, opening SDK state, or making a
network request. No arguments starts the configured Worker; unsupported
arguments fail without startup. The internal agent-host v1 commands described
under native delegation also bypass Worker startup. Older published binaries
do not necessarily have these entry points; check the selected artifact.

Source builds report `openlinker-agent-node/dev`; packaged builds inject the
exact `v...` tag or `sha-...` identity. The release builder is
`node scripts/build-agent-node.mjs <version> <output>` (Node.js 22 and Go are
build tools, not requirements for running a downloaded binary).

Stable v0.2.0 packaging additionally requires the executable Core-controlled
upgrade gate, using real old/candidate binaries and immutable source commits.
See [the exact compatibility scope and operator procedure](docs/controlled-upgrade.md).
The MCP-capable candidate matrix requires Core schema 099 with explicit target features; this does not authorize
arbitrary version replacement or automatic rollback. Canonical pre-1.0 test
prereleases remain available, while unsupported stable/v1+ tags stay blocked.

For a test deployment with no real users, the supported change-of-version path
is explicit fresh enrollment:

1. Stop new test calls, confirm all old Attempts have settled and the SDK spool
   is empty, then stop the old test process. Retain its private data directory;
   do not erase state or run two Workers on one directory.
2. Obtain a new, unbound, active Agent credential through the existing Core
   registration/token flow. Use a new `OPENLINKER_NODE_ID` and a new private
   `OPENLINKER_AGENT_NODE_DATA_DIR`; do not reuse the old binding, identity,
   certificates, or keys. Discovery still selects token-only or mTLS enrollment.
3. Start the exact selected binary, verify its `--version` and new Core readiness,
   then verify a test task. A changed Node identity is intentional; this is not
   an upgrade of the old enrollment or an automatic rollback mechanism.

An ordinary restart of an **active** Node retains the exact binary version,
Node identity, credential and SDK DataDir. The SDK rotates the Runtime Session;
do not create a fresh directory on each restart. This does not cover a revoked
Node. Administrative drain recovery and the tested version pair instead use
[Core-controlled operations](docs/controlled-upgrade.md). Replacing other enrolled
versions without authorization is unsupported and can fail with `ContractMismatch`;
never spoof the old version. Fresh test enrollment needs no upgrade extension.

These are source-level compatibility and release-policy boundaries, not proof
that this candidate has been published or deployed. Record real WebSocket and
pull enrollment, task execution and same-DataDir restart results before declaring
a target environment verified. See [RELEASE.md](./RELEASE.md).

## Quick start

Prerequisites:

- Go 1.26.4 or newer
- an active Agent Token
- a private, persistent data directory
- a local backend

Build and test:

```bash
go test ./...
go build ./cmd/openlinker-agent-node
```

Platform discovery decides whether the Runtime is token-only or requires mTLS.
For mTLS, the SDK can create the private key inside the data directory and
automatically enroll and renew a short-lived client certificate.

Run a local HTTP backend:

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

The SDK `FileRuntimeStore` takes a single-process lock on the data directory.
Keep it on persistent local storage, back it up as sensitive state, and never
share one directory between two node processes.

The SDK's encrypted spool is bounded to 512 MiB and 10,000 records. At 80% usage the
worker advertises capacity zero and stops accepting new Runs while it continues
renewal, cancellation, upload, and cleanup for existing Attempts. Data writes
cannot consume the final 16 MiB of logical or filesystem capacity, leaving
space for journal/control progress. Corruption, authentication failure, a
missing key, or exhausted capacity fails closed; unacknowledged Results are
never expired or deleted.

## Run as a background service

On macOS and Linux the Node can install itself as a per-user background service
that starts at login and restarts after a crash:

```bash
openlinker-agent-node service install --name claude-review --env-file ./claude-review.env
openlinker-agent-node service status --name claude-review
openlinker-agent-node service restart --name claude-review
openlinker-agent-node service uninstall --name claude-review
```

The env file holds the same environment variables as a foreground start, one
`NAME=value` per line without quotes, and `OPENLINKER_AGENT_NODE_DATA_DIR` must
be an absolute path. `install` validates it like `--check-config`, copies it to
a private `service.env` (mode `0600`, which may contain the Agent Token), starts
the service and waits until the Node holds its data directory lock and reaches
the platform. If the Node exits or never takes the lock, the install fails and
is rolled back; if it holds the lock but the platform is not reachable yet, the
install succeeds with a notice. A data directory that another installed service
or a foreground Node is using is refused.

`uninstall` keeps `service.env` and never touches the data directory;
`--purge-env` also removes `service.env`. Installing a service does not change
the Node's identity, credentials, enrolled features or persistent paths, and it
does not upgrade the binary. The service gets a small fixed base environment
plus `service.env` and nothing else from your shell or the service manager, so
provider keys, configuration directories and proxies must be in the env file.
The background `PATH` is not your shell's: use an absolute provider path or set
`PATH` in the env file. On Linux, enable
lingering (`loginctl enable-linger "$USER"`) to keep the service running after
logout. Windows is not supported.

See [Running Agent Node as a background service](docs/background-service.md)
for file locations, the install rules, `status` fields and acceptance.

## Required Agent Node configuration

At startup, the Go SDK Worker reads the public connection manifest from
`$OPENLINKER_URL/.well-known/openlinker.json` and discovers the dedicated
Runtime origin. Discovery uses a separate five-second HTTP client, follows no
redirects, reads at most 64 KiB, and sends neither the Agent Token nor a client
certificate. The same manifest selects token-only or mTLS security. A missing, disabled, insecure, or malformed Runtime entry
stops startup instead of falling back to the ordinary API origin.

| Variable | Purpose |
| --- | --- |
| `OPENLINKER_URL` | OpenLinker platform origin used to discover the Runtime connection |
| `OPENLINKER_NODE_ID` | Optional existing Runtime Node UUID; token-only discovery derives a stable token-scoped value when omitted |
| `OPENLINKER_AGENT_ID` | Agent UUID; required for token-only Runtime |
| `OPENLINKER_AGENT_TOKEN` | Long-lived Agent Token kept inside the node |
| `OPENLINKER_AGENT_TOKEN_FILE` | Private file (mode `0600`, not on Windows) that holds the Agent Token; use one of the two |
| `OPENLINKER_AGENT_NODE_DATA_DIR` | Directory selected for the SDK `FileRuntimeStore` |
| `OPENLINKER_AGENT_NODE_MTLS_CERT_FILE` | Optional external-PKI certificate used only when discovery requires mTLS |
| `OPENLINKER_AGENT_NODE_MTLS_KEY_FILE` | Optional external-PKI private key; configure the complete cert/key/CA group |
| `OPENLINKER_AGENT_NODE_MTLS_CA_FILE` | Optional external-PKI CA bundle |
| `OPENLINKER_AGENT_NODE_MTLS_SERVER_NAME` | Optional certificate server-name override |
| `OPENLINKER_AGENT_NODE_TRANSPORT` | `auto` (default), `ws`, or `pull`; all share one Runtime session |

`OPENLINKER_RUNTIME_URL` is an advanced connection-address override for tests
and private routing. Platform discovery still runs and remains authoritative
for the security policy; an override cannot downgrade an mTLS manifest. Normal
deployments should leave it unset. A Runtime URL without `OPENLINKER_URL` uses
the legacy direct mode and requires a complete mTLS configuration.

Useful tuning options are `OPENLINKER_AGENT_NODE_CAPACITY`,
`OPENLINKER_AGENT_NODE_CLAIM_WAIT_SECONDS`,
`OPENLINKER_AGENT_NODE_COMMAND_WAIT_SECONDS`,
`OPENLINKER_AGENT_NODE_HEARTBEAT_SECONDS`,
`OPENLINKER_AGENT_NODE_RETRY_MIN_MS`, and
`OPENLINKER_AGENT_NODE_RETRY_MAX_MS`.

Use `auto` for normal deployments. Use `ws` when operators prefer the node to
wait for WebSocket recovery instead of serving through long-poll. Use `pull` only
for networks where WebSocket is known to be unavailable. Transport changes are
implemented by the SDK and reuse the current session identity, journal,
encrypted spool, leases, and per-Run cancellation state.

## Accepting invited callers

Set `OPENLINKER_AGENT_NODE_ACCEPT_INVITED_CALLERS=true` to let a compatible Core
assign Runs authorized by an invitation to this Node. The default is **false**.
Unset, empty and whitespace-only values keep the current feature set. The switch
accepts `true/false`, `1/0`, `yes/no` and `on/off`, ignoring case and surrounding
whitespace. Other values stop startup before discovery. Run
`openlinker-agent-node --check-config` in the service environment to inspect
the top-level `accept_invited_callers` boolean. It reports configured intent.
Core enrollment and provider preflight happen at startup.

When enabled, the SDK Worker adds `collab_callers.v1` to the existing Runtime
features. Core controls invitations, grants and assignment eligibility. A Node
without this feature remains eligible for ordinary Runs. If only Nodes without
this feature are available, Core reports `missing_feature` for queued Runs that
require it. The switch adds no grant IDs, grant versions or required features
to backend requests or provider prompts.

- **Codex and Claude** require [native isolation](docs/native-session-isolation.md).
  Startup rejects `OPENLINKER_AGENT_NODE_SESSION_ISOLATION=off` and Codex mock
  responses. Runs require a trusted Core principal and current conversation.
  Only invite people you trust. Invited callers and the owner use the same
  configured tools and host login. Session storage is separate for each
  principal and conversation.
- **HTTP, OpenClaw, command and A2A** rely on the operator and backend for
  isolation. Review access to files, credentials, tools and external services
  before enabling this switch. Advertising a feature cannot verify those controls.

Changing the switch in either direction changes the enrolled feature set.
Core rejects a same-version restart under the old identity with different features.
Use a [Core-controlled version change](docs/controlled-upgrade.md) with the complete
`target_features` set or enroll a new identity with a new credential and private
data directory. Before removal, disable invitations for the Agent, let affected
Runs finish or revoke the grants, and confirm all work and SDK uploads have
settled. Preserve the existing data directory and spool.

## Questions and bound MCP approvals

`OPENLINKER_AGENT_INTERACTIONS` defaults to off. When enabled, startup requires
a standard profile with Codex CLI 0.180.0 or Claude Code 2.1.358. The Worker
advertises questions and bound MCP approvals after preflight. Core controls
whether a particular assignment may wait and which operations need approval.
The decision only applies to the original attempt, binding and arguments.

Native session isolation uses a different profile. Use separate enrollments
and data directories for interactions and for isolated invited callers. Keep
the isolation required by invited callers enabled. A feature change requires
the enrollment procedure described above.

## Protected sessions and delegation batches

All switches here default to off. They require a matching Core and Go SDK.
Choose a separate, standard Codex 0.180.0 or Claude Code 2.1.358 enrollment
with `OPENLINKER_AGENT_NODE_SESSION_ISOLATION=off`. Keep existing native
isolation and invited-caller enrollments intact. Feature changes require the
[controlled enrollment procedure](docs/controlled-upgrade.md). Never share a
Worker data directory or remove the spool when changing features.

| Environment variable | Effect when set to `true` |
| --- | --- |
| `OPENLINKER_AGENT_FRESH_SESSIONS` | Accept a Core-bound, sealed conversation with an isolated native Agent. |
| `OPENLINKER_AGENT_PROPOSAL_FILES` | Accept ordered read-only materials. Also requires fresh sessions. |
| `OPENLINKER_AGENT_DELEGATION_READONLY` | Accept only the approved child message on the dedicated inference path for batch children. |
| `OPENLINKER_AGENT_DELEGATION_BATCH` | Offer three batch tools to an authorized native parent. Requires two to 32 distinct UUIDs in `OPENLINKER_AGENT_NODE_DELEGATION_TARGETS`. |

The parent sees `delegate_batch`, `get_delegated_batch` and
`wait_delegated_batch` only for a negotiated, authorized attempt. Core
verifies the approved order, message bytes, limits, deadlines and costs.
One group has two to four different targets and `join=all`. Reuse the exact
request and key after an uncertain reply. The group and slots share the
64-key budget with existing single calls. Read or wait again with `next_seq`
while work remains. A wait is bounded by 30 seconds and the remaining
attempt budget. A pending join keeps the original parent result in the SDK
spool. A child-only instance cannot serve a parent. A dual-role instance
also advertises `delegation_parent.v1`.

For sessions and read-only children, approve the **same Agent** for ordinary
and isolated execution. Use the matching arm64 native binary, an absolute
workspace and an explicit model under `OPENLINKER_AGENT_NODE_CODEX_` or
`OPENLINKER_AGENT_NODE_CLAUDE_` with suffixes `BIN`, `WORKSPACE` and `MODEL`.
The host checks the exact binary digest, version and sandbox at startup.
Scripts and unsupported builds cannot enroll. A parent-only enrollment
keeps its existing startup requirements.

| Setting | Required value |
| --- | --- |
| `OPENLINKER_AGENT_INSTRUCTION_FILE` | Absolute path to the approved `AGENTS.md` (Codex) or `CLAUDE.md` (Claude) in that workspace. |
| `OPENLINKER_AGENT_READONLY_BASE_URL` | The ordinary model service's HTTPS origin ending in `/v1`. Set `OPENLINKER_AGENT_NODE_CODEX_BASE_URL` to this exact URL or `OPENLINKER_AGENT_NODE_CLAUDE_BASE_URL` to the same origin without `/v1`. |
| `OPENLINKER_AGENT_READONLY_MODEL` | The ordinary Agent's exact model ID. |
| `OPENLINKER_AGENT_READONLY_ROOT` | Dedicated absolute directory, mode 0700, owned by the Runtime user. Its parent must exist. Keep it outside provider workspaces and preserve it across restarts. |
| `OPENLINKER_AGENT_READONLY_KEY_FILE` | Optional owner-only regular secret file for HTTPS. Use a credential restricted to this model endpoint. |

Keep the ordinary credential in `CODEX_API_KEY`, `ANTHROPIC_API_KEY` or
`ANTHROPIC_API_KEY_FILE` as appropriate. Claude uses explicit API authentication.
The protected channel only uses its own credential. Set
`OPENLINKER_SKILL_PACKAGES_DISABLED=true`, provider `WEB_SEARCH=false` and
`SESSION_REUSE=false`. For Codex also set
`OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT=false` and
`OPENLINKER_AGENT_NODE_CODEX_FILE_INPUT=false`. Leave continuation,
environment passthrough, proxies and other instruction sources disabled.

Use one nonempty, owner-controlled UTF-8 instruction file of at most 32 KiB.
The directory and file must be owned by the Runtime user and must disallow
group or other writes. Symlinks, includes (including `@`), extra project or
user rules, skills and conflicting settings prevent enrollment. Verify that
the file is suitable for submission to the model. Both paths load the same
original text as Codex developer instructions or a Claude system prompt.
The host checks for changes before each use. Drain and re-enroll after a
change. A stale or absent native binding cannot resume protected work.

Before enrollment, run `openlinker-agent-node --native-binding` on the target
machine as the Runtime user with exactly the intended settings. Use no other
arguments. Both the Codex and Claude profiles above require
`OPENLINKER_AGENT_NODE_SESSION_ISOLATION=off` only on the dedicated enrollment.
This disables ordinary native session isolation there. Keep that default on
existing Agents that rely on host login or invited callers. The protected
channel runs its own isolated command and never restores ordinary sessions.

Use explicit API authentication as described above. Omit platform credentials.
The command checks the ordinary CLI, instruction source and protected sandbox
locally, including a local test exchange. It can initialize the private
read-only root. It does not contact Core or the model service, start a Worker,
or validate remote access. Success prints one line, `native_binding.v1.`
followed by 64 lowercase hexadecimal digits. Failure exits nonzero with empty
stdout. Review the exact settings and this value before approving it in Core.
Changing the service, model, instructions or protected features requires a
new check. A successful check does not authorize work.

Startup tests an isolated command locally. Each authorized turn sends one
non-streaming request to `POST /v1/responses` with `store:false` for Codex
or `POST /v1/messages` for Claude. Use stateless inference with no
server-side actions, retrieval or memory. Review its retention policy before
enrollment. The client sends no native sessions, tools, file paths, browser state,
platform credentials or previous response handles. It accepts one completed
assistant text answer. A session reply and each user message are limited to
4,000 Unicode characters. Session history contains only Core-approved text
pairs from this root. Each root uses a stable startup proof bound to the local
instance, model, principal and policy. A read-only batch child may return up
to 16,000 Unicode characters. A fixed system message states this limit before
the unchanged user message. Batch children receive no conversation history.

The native client validates the instructions and prepares the request inside
the isolated command. The host then builds the model request itself, so these
settings differ from an ordinary Agent run:

- Reasoning effort, thinking budget and other client model options are not
  carried over. The model service applies its own defaults.
- Claude requests always use `max_tokens` 16384, including any reasoning. An
  answer cut off by this limit fails instead of being delivered in part.
- One turn, including local checks and the model response, ends after 130
  seconds. A slow reasoning model can exceed this limit.
- The host adds the approved history and materials. The native client does not
  read them.

Try the exact model with representative questions before enrollment.

Materials contain the body followed by one to three verified UTF-8 or static
PNG files, up to 10 MiB combined for the files. The host acknowledges each
contiguous segment only after syncing the bytes and receipt. It checks the
complete contents and waits for final authorization before sending anything
to inference. Temporary input files are unlinked before use. The private
`receipts` directory stores offsets, hashes and times for reconciliation.
An interrupted request after transmission can leave execution unconfirmed.
Keep the receipt and check Core before freeing capacity or retrying.

## Explicit text artifact sources

An HTTP, OpenClaw or command backend may set
`OPENLINKER_AGENT_ARTIFACT_TEXT_SOURCE` to exactly one of `final_only`,
`stream_only` or `both` when it guarantees that delivery format. Use a stable
`artifact_id`, `artifact_type:"text"` and explicit `visibility:"shared"`
on each intended item. Place `output.artifacts` and `events` in one complete
JSON report, or submit ordered `run.artifact.delta` events through the helper.
Keep the same ID across both channels, set `last_chunk:true` on the final
delta and preserve empty resets. Core checks the actual attempt, ordered
events, final result and current visibility before sharing. Plain summaries
never create a shared artifact. Leaving this option unset preserves the
legacy bridge response.

## Backend envelope

HTTP and command backends receive a run envelope. When the local helper is
enabled, its URL and run-scoped credential are included under `agent_node`:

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

The long-lived Agent Token and assignment-scoped invocation capability are not
passed to the backend.

## Adapter modes

### `http` / `openclaw`

POST the run envelope to a local HTTP service:

```bash
OPENLINKER_AGENT_NODE_ADAPTER=openclaw
OPENLINKER_AGENT_NODE_HTTP_URL=http://127.0.0.1:18080/run
```

### `command`

Write the envelope to an operator-configured command's stdin. Cancellation
terminates the command process tree.

```bash
OPENLINKER_AGENT_NODE_ADAPTER=command
OPENLINKER_AGENT_NODE_COMMAND=/usr/local/bin/my-agent
OPENLINKER_AGENT_NODE_ARGS='["run","--json"]'
```

### `a2a`

Forward the run to an A2A JSON-RPC Agent:

```bash
OPENLINKER_AGENT_NODE_ADAPTER=a2a
OPENLINKER_AGENT_NODE_A2A_BASE_URL=http://127.0.0.1:31225/rpc
OPENLINKER_AGENT_NODE_A2A_METHOD=SendMessage
```

Set `OPENLINKER_AGENT_NODE_A2A_DIALECT=legacy` only for an upstream Agent that
still expects slash-style methods such as `message/send`.

### `codex`

Run Codex non-interactively. By default each conversation gets a private
workspace under native session isolation (see
[native session isolation](#native-session-isolation-without-docker)):

```bash
OPENLINKER_AGENT_NODE_ADAPTER=codex
OPENLINKER_AGENT_NODE_CODEX_BIN=codex
OPENLINKER_AGENT_NODE_CODEX_WEB_SEARCH=true
# Optional; defaults to $HOME/.local/state/openlinker-agent-node-sessions and
# must be outside any git worktree.
OPENLINKER_AGENT_NODE_SESSION_ROOT=/srv/openlinker/node-sessions
```

To bridge Codex in an existing workspace instead, turn isolation off
explicitly. The model can then see that workspace's files, git status/history
and project instructions:

```bash
OPENLINKER_AGENT_NODE_ADAPTER=codex
OPENLINKER_AGENT_NODE_SESSION_ISOLATION=off
OPENLINKER_AGENT_NODE_CODEX_BIN=codex
OPENLINKER_AGENT_NODE_CODEX_WORKSPACE=/srv/openlinker/codex-work
OPENLINKER_AGENT_NODE_CODEX_SANDBOX=workspace-write
OPENLINKER_AGENT_NODE_CODEX_WEB_SEARCH=true
```

`OPENLINKER_AGENT_NODE_CODEX_WEB_SEARCH` defaults to **true**, passing
`web_search="live"` on new and resumed conversations. Set it to `false` to pass
`web_search="disabled"`, which turns search off even when the host client enables it.
This changes only the native search tool: approvals, sandbox, session reuse,
delegation, and shell network access retain their configured policies. It does
not enable Plugin Browser. The selected model/provider must also support search.

`OPENLINKER_AGENT_NODE_CODEX_CONTINUE_ON_MAX_MESSAGES` defaults to **false**. When
`true`, a turn that the upstream stops with `max_messages` (incomplete response) gets
exactly one follow-up turn on the same thread and app-server process, asking the model
to stop calling tools and answer from the results it already has. The task is not
re-run on a new thread and completed tool calls are not replayed. The follow-up is a
prompt, not a tool switch: if the model still calls a tool, it runs under the same
policy and the same Run timeout. The follow-up emits a `provider_continuing` status;
if it succeeds the Run output includes `codex_max_messages_continued: true`, otherwise
the Run fails with `PROVIDER_INCOMPLETE` and the original `max_messages` message. Cancellation interrupts the
follow-up turn. It works with or without session reuse; with reuse the same thread is
saved. Values follow the boolean rules below; other values fail before startup.

Values are case-insensitive and whitespace-trimmed: true/false, 1/0, yes/no,
on/off; unset or empty is true. Other values fail before startup without echoing their
contents. Configuration is fixed for the Node process lifetime. Releases before this
change defaulted to false, so upgrading a Node that never set the variable turns
search on; set `false` first to keep it off. Releases through
`v0.1.58-rc.3` did not wire this setting; changing the host Codex config or setting
the variable cannot repair those binaries. Use a release containing this fix and
follow the fresh-enrollment version-change procedure above.

`OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT` (default **true**, same boolean values)
lets the model see images linked from the task input. Only top-level string fields
named `image_url` or ending in `_image_url`, and string arrays named `image_urls` or ending in
`_image_urls`, are used (at most 20 links per Run, counted together with file links). A value may also be an
inline `data:image/(jpeg|png|webp|gif);base64,...` image (for example a local upload): it is
decoded without any network access, its signature must match the declared type, and inline
image data is replaced by a placeholder in the prompt text and conversation history. Node downloads each
link before starting Codex, outside the sandbox and without credentials or proxies:
HTTPS on port 443 only, every resolved address and redirect hop (at most 3) must be
public, at most 30 MiB and 60 seconds, and only JPEG/PNG/WebP/GIF by file signature.
Files are written to a private `.openlinker-inputs/<random>/` directory in the
workspace, sent as `localImage` inputs with this turn, readable by sandboxed tools,
and deleted when the turn ends. Failures stop the Run before Codex starts with
`IMAGE_INPUT_INVALID`, `IMAGE_INPUT_BLOCKED`, `IMAGE_INPUT_FETCH_FAILED`,
`IMAGE_INPUT_TOO_LARGE` or `IMAGE_INPUT_UNSUPPORTED_TYPE`. Claude does not support
this yet. See [docs/codex-image-input.md](docs/codex-image-input.md).

`OPENLINKER_AGENT_NODE_CODEX_FILE_INPUT` (default **true**, same boolean values, independent
of image input) delivers files of any type linked from the task input. Top-level string fields
named `file_url` or ending in `_file_url`, and string arrays named `file_urls` or ending in
`_file_urls`, are downloaded with the same rules as images (no type check; inline `data:`
values are rejected), at most 30 MiB each and 20 attachment links per Run in total. Each file
is written as `file-N<sanitized original extension>` with mode 0600 to the same private
directory; it is **not** sent as an image. The prompt lists the field, relative path, sanitized
original name (from `Content-Disposition` or the URL), size and SHA-256, and states that the
content is untrusted and must not be executed. Whether the model can read PDFs or Office
documents depends on the tools available in the sandbox; Node installs none. Files are deleted
when the turn ends and are not available to later turns. Failures stop the Run before Codex
starts with `FILE_INPUT_INVALID`, `FILE_INPUT_BLOCKED`, `FILE_INPUT_FETCH_FAILED` or
`FILE_INPUT_TOO_LARGE`. With both switches off, prompts and turns are unchanged.

Both switches were off by default before this release, so upgrading a Node that never set
them turns them on: a Run whose input has one of these fields now has the links downloaded,
and a link that cannot be fetched under the rules above (for example a private host, plain
http, or a host behind fake-IP DNS without the DoH option below) fails the Run before Codex
starts instead of being passed through as text. Set either variable to `false` to keep the
previous behavior.

On hosts whose DNS returns fake-IP addresses (for example a TUN proxy answering with
`198.18.0.0/15`), every link is blocked. Set
`OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT_DOH_URL` (requires image or file input) to resolve image and file
hosts through DNS-over-HTTPS instead, for example `https://223.5.5.5/dns-query` or
`https://1.1.1.1/dns-query`. Only `https://<public IP>/<path>` on port 443 is accepted, so
the resolver itself is not looked up through host DNS. Every answer still passes the same
address checks and connection pinning, there is no fallback to host DNS, and image host
names are sent to that resolver. Certificates are always verified against the image host
and no client certificate is presented.

For private deployments whose images live on their own storage, list exact origins in
`OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT_TRUSTED_SOURCES` (JSON array of
`http(s)://host[:port]`, for example `["https://files.corp","http://10.20.0.5:9000"]`).
Only those origins may use http, another port or private addresses, and they resolve through
host DNS even when DoH is set; link-local/metadata, multicast and unspecified addresses stay
blocked. Other links keep the public rules, or are rejected when
`OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT_TRUSTED_ONLY=true`.
`OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT_CA_FILE` adds PEM roots (for example an internal CA)
to image and file TLS verification. All three require image or file input and apply to both.

### `claude`

Native session isolation is the default, as for Codex:

```bash
OPENLINKER_AGENT_NODE_ADAPTER=claude
OPENLINKER_AGENT_NODE_CLAUDE_BIN=claude
OPENLINKER_AGENT_NODE_CLAUDE_WEB_SEARCH=true
# Optional; defaults to $HOME/.local/state/openlinker-agent-node-sessions and
# must be outside any git worktree.
OPENLINKER_AGENT_NODE_SESSION_ROOT=/srv/openlinker/node-sessions
```

Bridging Claude in an existing workspace requires an explicit opt-out; the
model can then see that workspace's files, git status/history and CLAUDE.md:

```bash
OPENLINKER_AGENT_NODE_ADAPTER=claude
OPENLINKER_AGENT_NODE_SESSION_ISOLATION=off
OPENLINKER_AGENT_NODE_CLAUDE_BIN=claude
OPENLINKER_AGENT_NODE_CLAUDE_WORKSPACE=/srv/openlinker/claude-work
OPENLINKER_AGENT_NODE_CLAUDE_PERMISSION=dontAsk
OPENLINKER_AGENT_NODE_CLAUDE_WEB_SEARCH=true
```

`OPENLINKER_AGENT_NODE_CLAUDE_WEB_SEARCH` defaults to **true**: the bridge adds
`WebSearch` and `WebFetch` to `--allowedTools`, because `dontAsk` refuses any tool
that is not allowed. It adds exactly those two, once, on top of
`OPENLINKER_AGENT_NODE_CLAUDE_ALLOWED_TOOLS`; with native session isolation the
isolated tool list keeps its own WebSearch rule. Set `false` to pass
`--disallowedTools WebSearch,WebFetch` instead. It does not change `dontAsk`,
`--safe-mode`, managed policy, Browser or delegation, and it is not an OS sandbox
or a general network-deny switch. Search still needs a model/account that offers it.

Values are case-insensitive and whitespace-trimmed: true/false, 1/0, yes/no,
on/off; unset or empty is true. Other values fail configuration before startup without
echoing the value. Releases before this change defaulted to false and did not grant
the two tools. Configuration is fixed for the Node lifetime, not hot-reloaded.
The `v0.1.57-rc.1` binary did not read this setting; setting an environment
variable cannot repair that binary. Use a release containing this fix and follow
the fresh-enrollment version-change procedure above; do not relabel it as rc.1.

### `acp`

Run Gemini CLI, or another agent that speaks the
[Agent Client Protocol](https://agentclientprotocol.com):

```bash
OPENLINKER_AGENT_NODE_ADAPTER=acp
OPENLINKER_AGENT_NODE_ACP_AGENT=gemini
OPENLINKER_AGENT_NODE_ACP_API_KEY_FILE=/srv/openlinker/private/gemini-key
```

The whole agent runs in Node's own sandbox. It gets an address and a key that are valid
for one task; the real key stays in Node. Other agents are described in a small JSON file
instead of code. Settings, the file format and limits are in the
[agent adapter standard](docs/agent-adapter-standard.md).

### Notes for `codex` and `claude`

Both native adapters use this repository's `pkg/adapters`; shared protocol
parsing, private session storage and process mechanisms live in its public
leaf packages. The complete Codex app-server turn lifecycle is shared through
[`codexturn`](pkg/adapters/codexturn/README.md); Node and Plugin keep their own
launch/tool/session policy and use the same cancellation and shutdown flow.
On macOS, ordinary native Codex additionally retains identity-checked observed
descendants across process-group changes and reparenting, with bounded cleanup
after scoped interruption and EOF shutdown. This is not an arbitrary process-tree
or hostile-code isolation guarantee; see the leaf's [ownership and test
limits](pkg/adapters/codexturn/README.md#macos-native-cancellation-and-ownership).
No SDK, credential, session-store or tool-policy configuration changes are required.
The pinned SDK version is in [`go.mod`](go.mod). Startup checks the installed
CLI version and required flags (tested baselines: Codex 0.153.0, Claude 2.1.259).
Native isolation needs Claude 2.1.323, and Codex 0.156.0 on macOS, because older versions
leave [gaps](docs/native-session-isolation.md#setup).
Codex uses bounded JSONL final messages; Claude streams normalized progress.
`CODEX_SESSION_REUSE` / `CLAUDE_SESSION_REUSE` and `*_SESSION_STORE` with the
`OPENLINKER_AGENT_NODE_` prefix configure native session reuse. Core history
is synchronized on resume. Legacy Node Codex maps are not imported: a new
session is seeded from Core history. The old plaintext session-key output and
model-visible localhost helper credentials have been removed.

Native session reuse defaults to **true** under native isolation (the default),
which rejects an explicit `false`. With `SESSION_ISOLATION=off` it defaults to
**false**; enable it explicitly when preserving an existing workflow, and keep
workspace and session-store paths stable for reuse.
Separate directories alone do not isolate processes running under the same OS
identity from local files or other sessions.

With isolation off, Claude/Codex reuse is scoped to the Core-provided principal,
Agent and current Core conversation, in addition to provider and workspace.
Without that trusted context, calls still execute but do not read or write reuse
maps. Existing unscoped maps are retained, but are not resumed: the first call
under the new scope starts a session from Core history. Existing native-isolation
maps continue to resume in their already scoped workspace/store. Defaults, store
paths, history synchronization and missing-session recovery are unchanged.

Successful Claude results provide two optional, long-lived diagnostics:

- `claude_resume_session_id_sha256`: SHA256 of the exact ID passed to `--resume`
  in the successful invocation; omitted when that invocation did not resume.
- `claude_session_id_sha256`: SHA256 of the exact nonempty `result.session_id`
  returned by Claude; omitted when unavailable, never backfilled from a request.

They are lowercase hexadecimal SHA256 values of the UTF-8 IDs, not credentials
or authorization inputs. Missing-session recovery clears evidence from the
failed invocation; a successful fresh retry does not claim a successful resume.
Missing fields do not prove matching sessions. These hashes remain correlatable
Run diagnostics and follow result access/retention policy; raw session IDs are
not added to the result. The existing `claude_session_reuse` field is emitted
only when reuse is enabled and a trusted session key is available.

To enable native delegation, set `OPENLINKER_AGENT_NODE_DELEGATION_TARGETS` to a
JSON array of allowed Agent UUIDs. The default transport host is the running
`openlinker-agent-node` executable itself. No OpenLinker CLI or Plugin install
is required. `OPENLINKER_AGENT_NODE_DELEGATION_PROXY_BIN` is an optional explicit
host override; it must implement the frozen `openlinker.agent-host.v1` contract.
Node implements `plugin capabilities` and
`plugin delegation-proxy --host codex|claude|acp`. The `plugin` prefix is the v1
protocol name, not a dependency on Plugin. Node advertises `delegation_proxy`
only and rejects Browser commands. These subprocess commands never start a
Worker or read Node serving configuration. Check the installed binary with:

```bash
openlinker-agent-node plugin capabilities
# {"protocol":"openlinker.agent-host.v1","browser_proxy":false,"delegation_proxy":true}
```

`OPENLINKER_AGENT_NODE_DELEGATION_BROKER_ROOT` optionally selects a private
socket directory. Delegation is disabled by default and requires the SDK/Core
`delegated_run_read.v1` extension. `CLAUDE_ALLOWED_TOOLS` with the same Node
prefix takes a JSON string array; `OPENLINKER_AGENT_NODE_TIMEOUT_MS` applies to
both providers. Native providers receive scoped MCP tools, not helper tokens.

**Claude delegation uses `--bare`**, which does not use OAuth/Keychain login.
Startup requires `ANTHROPIC_API_KEY` or `ANTHROPIC_API_KEY_FILE`, before probing
Claude or starting the SDK Worker. The file must be a nonempty regular file
owned by the Node user, inaccessible to group/other users (for example mode
`0600`), at most 64 KiB, and not a symlink. The file source requires POSIX;
Windows users must use the direct key until DACL checks are implemented.
Setting both sources is an error.
Node resolves the key once and passes the value to Claude without the file
path. The delegation proxy clears inherited API keys and platform tokens at
startup and only transports MCP over its private socket. Restart Node
after rotating the key. This checks configuration, not remote key validity.
Ordinary Claude without delegation keeps its existing native authentication;
the optional file source is also supported there. Codex delegation does not
gain a Claude API-key requirement.

## Events and delegated Agent calls

The localhost helper is enabled by default for `http`, `openclaw`, and `command`. Command backends also receive:

```text
OPENLINKER_AGENT_NODE_HELPER_URL
OPENLINKER_AGENT_NODE_HELPER_TOKEN
OPENLINKER_AGENT_NODE_HELPER_CALL_AGENT_URL
OPENLINKER_AGENT_NODE_HELPER_EVENTS_URL
```

Every delegated Agent call must provide an `idempotency_key`. Reuse the same
key when retrying the same call intent; use a new key for a distinct intent,
even when its request body is identical.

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

Programmatic adapters follow the same rule: `RunContext.CallAgent` rejects a
call whose `CallAgentOptions.IdempotencyKey` is empty.

## Optional public A2A compatibility listener

Agent Node can expose a local inbound A2A URL for compatibility. The listener
serves the local Agent Card and validates `OPENLINKER_PUBLIC_A2A_TOKEN`; the Go
SDK forwards every message, task, push-notification, stateful JSON-RPC, and SSE
request to Core over the configured Agent Token and discovered security policy. REST and
JSON-RPC Agent Card responses remain local so their external URL continues to
name this listener. Core remains the sole authority for A2A task, run, stream,
and push state. The listener is disabled by default:

```bash
OPENLINKER_AGENT_NODE_PUBLIC_A2A=true
OPENLINKER_AGENT_NODE_PUBLIC_A2A_HOST=127.0.0.1
OPENLINKER_AGENT_NODE_PUBLIC_A2A_PORT=19091
OPENLINKER_AGENT_NODE_PUBLIC_A2A_SLUG=my-agent
OPENLINKER_AGENT_NODE_PUBLIC_A2A_NAME="My Agent"
OPENLINKER_PUBLIC_A2A_TOKEN=optional-bearer-token
```

The compatibility listener caps each request body at 1 MiB and applies bounded
header/body read timeouts. SSE responses have no listener-wide write deadline;
their lifetime follows client cancellation and the Core stream.

## Security and operations

- Treat the Agent Token, any mTLS private key, SDK-managed spool key, assignment
  payloads, and helper tokens as secrets.
- Do not mount the runtime data directory into backend containers.
- Keep command and native provider workspaces isolated and narrowly permissioned.
- Stop is not a substitute for a confirmed drain. Fence admissions and verify
  Core settlement and empty SDK spool before an operational switch; stopping a
  process can cancel active adapters. Preserve state when shutdown cannot finish.
- On SIGTERM or SIGINT the Node stops through the SDK Worker's Stop, which
  gives in-flight Runs the SDK's 10s grace before canceling adapters, then
  closes the SDK store. The whole shutdown is bounded at 15s; a second signal
  while it is still running exits immediately through the same timeout path.
  Give the service manager more than 15s (for example `docker stop -t 20`) for
  a clean exit. Units written by `service install` allow 25s.
- `service.env`, written by `service install`, can contain the Agent Token and
  model API keys. It is private (`0600`) and is kept by a default `uninstall`.
- Redact credentials, private URLs, customer payloads, and adapter logs before
  filing an issue.
- Alert before the SDK spool reaches 80%. Free space or complete existing uploads;
  never delete `.record`, journal, identity, or key files by hand.

See [SECURITY.md](./SECURITY.md), [SUPPORT.md](./SUPPORT.md), and
[CONTRIBUTING.md](./CONTRIBUTING.md).

## License

Apache-2.0. See [LICENSE](./LICENSE).

## Shared file mechanisms and Handler compatibility

The `pkg/adapters/appfiles` leaf owns strict JSON decoding, private file and secret
I/O, atomic replacement and cross-process app locks. Node consumes it for helper
request decoding and native credential files; Plugin can reuse it without a Node
process. Product defaults, persistent paths and lock lifetime remain with callers.

The published `adapters.NewHandler` and `adapters.Handler` API remains available in
`handler_compat.go` for source compatibility, with regression coverage. It is
deprecated for new integrations: use `NewProvider` and compose the SDK handler in
the host. Node itself uses `NativeAdapter`.

## Native session isolation without Docker

Run `openlinker-agent-node --check-config` with the **same environment as the
service** before starting it. The JSON reports the build version, configured
search/isolation/session policy, capacity and `runtime_features`, the capabilities
this Node registers. It omits credentials, endpoints,
identities and local paths. It performs configuration parsing only: no Worker,
provider, network request, login or state write, and `provider_preflight` is
`not_run`. A successful check does not establish filesystem enforcement or
model/search availability. Normal startup logs the same policy before its
existing provider/OS preflight checks.

`native_isolation_disabled` means the Node-specific native boundary was turned
off with `SESSION_ISOLATION=off`; ordinary Codex `read-only` is not a substitute
for that boundary.
`serial_host_auth_capacity_gt_one` recommends capacity 1 so assigned Runs do not
spend their timeout waiting for the host-auth lock. These diagnostics do not
change any setting. `http_adapter_url_missing`,
`command_adapter_command_missing` and `a2a_adapter_base_url_missing` mean the
selected adapter's target variable is unset, so every Run will fail; startup also
logs this warning but still proceeds as before. `codex_programs_visible_on_macos`
means that commands run by Codex on macOS can read the environment of other
programs of the same account; see
[what a task can still see](docs/native-session-isolation.md#what-a-task-can-still-see).
Codex, Claude and ACP agents default to `SESSION_ISOLATION=native` with a
private session root outside any git worktree (default
`$HOME/.local/state/openlinker-agent-node-sessions`); set `off` explicitly to
bridge a client in an existing workspace without isolation. Releases through
`v0.1.58-rc.3` do not include `--check-config`.

Explicit native-only `SESSION_READ_PATHS` / `SESSION_NETWORK_DOMAINS` values,
including `[]` or `null`, are rejected while isolation is off. Remove those
settings for ordinary mode or explicitly enable native isolation; an empty
network list must not be mistaken for an enforced offline policy in off mode.

OpenLinker refuses a registered Node whose version or capabilities changed. Turning
isolation on or off changes them; see
[isolation is part of the registration](docs/native-session-isolation.md#isolation-is-part-of-the-registration).

**Experimental and on by default for Codex, Claude and ACP agents, trusted callers only.**
Tasks have [limits](docs/native-session-isolation.md#resource-limits) for files, disk, memory
and processes; conversations unused for 30 days are
[deleted](docs/native-session-isolation.md#cleanup-of-old-sessions). At startup Node runs a
command in the real tool sandbox and refuses to start if it can reach something private.

Node reuses the installed Codex/Claude client's authentication. Native mode does not
require another login or new API-key environment variables. The official client
owns authentication. Claude defaults to sandboxed Bash; its in-process file tools
require explicit opt-in and have a different security boundary. Codex disables
in-process image viewing and host notification commands in this mode.
One Node retains multiple conversations and persistent A-B-A continuation. Native
clients default to serial admission per shared host HOME/provider to reduce shared-login
refresh overlap. `HOST_AUTH_CONCURRENCY=client-managed` explicitly opts into
parallel clients; independently launched desktop/terminal clients are not locked.
`OPENLINKER_AGENT_NODE_HOST_AUTH_WAIT_STATUS_EVENT=true` makes a Run that waits
for this admission also emit one `run.status.changed` event with `status` and
`phase` `provider_waiting_host_lock`; it is off by default and the event stream
is unchanged while it is off.

See [host-auth native isolation](docs/native-session-isolation.md) for macOS/Linux
setup, supported clients, migration, gateway behavior and verification limits.
This changes source behavior; it does not upgrade installed binaries or switch
running Agents automatically. Ordinary/delegation behavior remains unchanged.

## Owner-selected MCP tools

Select registered MCP service tools on the Agent's Skill / MCP settings page.
A compatible Host advertises `mcp_bindings.v1` after checking its local proxy and
writable broker root. Core supplies a trusted selection snapshot on the next Run;
the Host configures the installed Codex/Claude client or ACP agent with only those tools.
No service credential is sent to the client. The same selection resumes the
existing scoped conversation; changing or removing tools starts a fresh model
session so stale tool configuration is not reused. Existing scope and native
isolation defaults remain unchanged. Tool discovery and successful calls report
separate receipts. A configured tool proxy that never loads fails the Run with
`MCP_TOOLS_UNAVAILABLE`, rather than silently claiming tools are available.

Calls use Core-authorized child Runs and may continue for up to 30 seconds per
MCP request. A pending result includes a request key that can be repeated without
executing the operation again. Removal revokes subsequent calls even from an
already running parent. Owner-private associations are not public listings;
callers may still discover tool names/results and exercise granted side effects.

### Existing-identity mTLS preparation

With a compatible Core/SDK release, a stopped Node can run
`openlinker-agent-node runtime-credential prepare --data-dir PATH --node-id ID --agent-id ID --worker-id ID`
as the existing Runtime data owner with the original `OPENLINKER_NODE_ID` (or
original `OPENLINKER_AGENT_TOKEN` for a token-derived Node ID) in its environment.
The command checks that configuration against `--node-id` before writing a key,
then delegates offline key/CSR
preparation to the SDK. It starts no Provider or Worker and preserves the original
Worker epoch and acknowledged spool. Core must separately authorize the exact
key, credential, revision and drained Node before migration or early rotation.
Default native isolation remains enabled. Keep Runtime keys outside Provider
workspaces and validate that the sandbox cannot read them.
