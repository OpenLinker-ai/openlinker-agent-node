# Changelog

All notable changes to OpenLinker Agent Node will be documented in this file.

This project is currently pre-1.0. Breaking changes may happen before the
runtime protocol, adapter interfaces, and CLI behavior are declared stable.

## Unreleased

- Add opt-in handler questions and bound MCP approvals for verified standard
  profiles with `OPENLINKER_AGENT_INTERACTIONS`. Invited native callers require
  a separate, isolated profile. Keep existing session roots when recognizing
  Codex's Linux `tmp/arg0-linux` layout and the earlier `tmp/arg0` layout.

- Add `OPENLINKER_AGENT_NODE_ACCEPT_INVITED_CALLERS` (default off) and the
  `accept_invited_callers` configuration report field. Opting in advertises
  `collab_callers.v1`. Codex and Claude require native isolation. Changing an
  enrollment requires a controlled version change or fresh enrollment.
  [Drain affected Runs before removing the feature](README.md#accepting-invited-callers).

- New `acp` adapter: connect Gemini CLI, or another agent that speaks the Agent Client
  Protocol, with `OPENLINKER_AGENT_NODE_ADAPTER=acp`. The whole agent runs in Node's own
  sandbox (macOS Seatbelt, Linux bubblewrap) and reaches only a model gateway with a key
  that is valid for one task; the real key stays in Node. Other agents are described in a
  JSON file. Rules, settings and limits: `docs/agent-adapter-standard.md`. New public
  leaves: `acprpc`, `acpagent`, `acpturn` and `agentsandbox`. Skill packages selected on
  the Agent page are not supported for these agents yet. With `SESSION_ISOLATION=off` Node
  says no whenever the agent asks to use a tool, including tools selected on the Agent page,
  until you set `ACP_PERMISSION=allow`. This is not a sandbox: tools that the agent uses
  without asking still run.
- Session isolation is stricter:
  - Codex on macOS no longer shares `/private/tmp` and `/private/var/tmp` between tasks.
  - All processes of a task are stopped when it ends, including background processes that
    detached themselves from the client and commands that the client was just starting when
    the task was canceled. Before, such a command could go on: with Claude Code 2.1.323 on
    Linux after most cancellations. The next task of that conversation waits for this.
  - After a Node was killed, its next start first ends the client that it left behind.
    Claude Code otherwise goes on by itself, with more model requests and commands. Earlier
    versions left no trace of their clients, so end remaining ones once before you upgrade.
  - Startup stops when Node cannot recognize the programs in the sandbox of the client, for
    example because Linux hides them (`hidepid`, `ProtectProc=`).
  - Startup runs a command in the real tool sandbox and refuses to start if it can reach
    another conversation, credentials, shared temporary files, ports of this computer or
    other programs, or can leave a process behind. It repeats the check when the installed
    client changes.
  - Claude Code on macOS keeps the temporary files of all tasks in one shared directory when
    the path of the task's own directory is too long. Node's directories now always have the
    same short length, and startup refuses a `SESSION_TEMP_ROOT` that is too long for Claude
    Code: on macOS at most 19 bytes for a three-digit user ID.
  - `SESSION_READ_PATHS` can no longer open a whole shared temporary directory such as
    `/tmp` to commands; list the subdirectory that they need. It can also not open the data
    directory of the Node, which holds the orders of every buyer, its key files, or the
    directories in which `service install` keeps `service.env`.
  - Commands of Codex can always read `/etc` and some other system directories, on Linux all
    of `/usr`. Startup stops when the platform token file, the mTLS key or the data directory
    of the Node is in a system directory that commands can read. Before, a buyer could read
    them there. Move them, for example into the home directory of the Node user.
  - Tasks have limits for single files, disk, memory, processes and free disk space. With the
    defaults, a Node whose disk has less than 1 GB free ends every task until there is room
    again. Defaults and settings: `docs/native-session-isolation.md`. Set a limit to `0` to
    turn it off.
  - Conversations unused for 30 days are deleted. Each one keeps the retention time of the
    Node that used it last, so Nodes with different settings can share a session directory.
    Conversations from earlier versions are kept until they are used again, and so are those
    whose record was damaged or edited; the guide shows how to find them. Codex and Claude
    Code keep their own record of the text.
  - Isolated Nodes register the capability `session_isolation.v1`. Core refuses a registered
    Node whose capabilities changed, so upgrading needs a controlled upgrade with
    `target_features` or a new registration. `--check-config` prints the list as
    `runtime_features`, and Node names it when Core refuses the connection.
  - Whatever a command did to the permissions or to the skill and attachment directories of
    its workspace, the next task of that conversation works again.
- **Action needed:** native isolation now needs Claude Code 2.1.323, and Codex 0.156.0 on
  macOS. Older versions leave gaps that only the client can close. Linux keeps Codex 0.153.0.
- **Security, Claude Code on Linux:** a command could leave a Git repository in its workspace
  whose configuration names programs. In the next task of that conversation Git started them
  outside of the sandbox, with the rights of the Node user. Two callers were affected: Node
  itself, when skill packages are selected, and Claude Code up to 2.1.319 in every task. Node
  no longer runs Git in the workspace of an isolated session. Upgrade both. Codex, and Claude
  Code on macOS, do not let a command create such a repository there.
- **Security, Codex on macOS:** commands in a task could read the environment of every other
  program of the same macOS account, including the platform token of Agent Nodes. No Codex
  version prevents this. Node now hides its own environment and passes a gateway key to
  Codex without the environment. After every Node of that account is upgraded, replace the
  platform tokens. Other programs of the account stay readable; run the Node under its own
  macOS account. Node reports this as `codex_programs_visible_on_macos`.
- Codex on macOS with isolation no longer receives `CODEX_API_KEY` or `OPENAI_API_KEY`. If
  your own Codex configuration reads its key from one of them, startup stops and lists the
  alternatives. `CODEX_BASE_URL` with `CODEX_API_KEY` works as before.
- New `OPENLINKER_AGENT_TOKEN_FILE`: read the platform token from a private file (not on
  Windows). Setting it together with `OPENLINKER_AGENT_TOKEN` is an error.
- Codex, Claude and ACP agents report failures with the same codes, with and without
  isolation: `PROVIDER_AUTH_FAILED`, `PROVIDER_USAGE_LIMITED`, `PROVIDER_UNREACHABLE`,
  `PROVIDER_UNRESPONSIVE`, `PROVIDER_PROTOCOL_ERROR`, `PROVIDER_INCOMPLETE`,
  `RESOURCE_LIMIT_EXCEEDED`, `RESOURCE_USAGE_UNAVAILABLE` and `SESSION_ISOLATION_UNVERIFIED`.
  These cases ended with `AGENT_NODE_ERROR` before; timeouts and crashes still do. The Codex
  `max_messages` stop is now `PROVIDER_INCOMPLETE` with unchanged text.
- **Security:** the buyer of a failed Claude task saw the words of Claude Code unchanged,
  including a key, the address of a private model service or the home directory of the seller
  if Claude Code printed them. Errors of Node itself could show local paths for Codex as well.
  Keys, logins inside of addresses, the address of the model service and the directories of
  the seller are now replaced by `[key]`, `[model service]`, `~` and the like.
- Codex on Linux: isolation works with Codex 0.179.0, which could not start before, and
  commands can use `/dev/null`.
- A Claude task that is canceled is no longer reported as a protocol error.
- A disk that stalls while Node stores progress no longer makes a task fail. Before, an
  answered Claude task could end with `exec: WaitDelay expired before I/O complete`, and a
  Codex task whose command printed a lot with `Codex RPC notification queue exceeded`. A
  canceled Codex task also stored all its waiting progress before it ended. Codex is now asked
  to leave out the output of running commands, which Node never used, and up to 4096 of its
  messages may wait instead of 128, with the same limit of 512 MB for all of them.
- Without isolation and with session reuse, a Codex or Claude task that waited for an earlier
  task of its conversation ignored cancellation and its time limit until that task ended. It
  now ends at once.
- When a Codex or Claude task was canceled just as the client ended, Node could signal another
  program that had already been given the process ID of that client. It now uses the ID only
  while the system still reserves it.
- Add `openlinker-agent-node service install | run | status | restart | uninstall`
  for macOS (per-user LaunchAgent) and Linux (systemd user unit). `install` validates
  the env file with the `--check-config` rules, requires an absolute
  `OPENLINKER_AGENT_NODE_DATA_DIR`, refuses a data directory that another installed
  service uses, writes a private `service.env` (directory `0700`, file `0600`; it may
  contain the Agent Token) and the unit, starts the service and waits up to 30 s for
  that start: the Node exited, or neither exited nor took the data directory lock,
  fails and rolls the install back; the Node holds the lock and reached the platform
  succeeds; the Node holds the lock but has not reached the platform succeeds with a
  notice. `service run` opens the SDK store before the Worker contacts the platform
  and hands the same store to the Worker, so a data directory held by a foreground
  Node fails the install even when the platform does not answer. Success also needs
  the service manager to report an active job with the reporting process id; a
  stopped service must be positively confirmed by the service manager. `install`,
  `restart` and `uninstall` hold one service-management lock. A pending-install
  record makes a service whose install never finished refuse to serve until
  `service uninstall` clears it. The service environment is a fixed base set
  (`HOME`, `USER`, `LOGNAME`, `SHELL`, `PATH`, `TMPDIR`, `LANG`, `LC_*`, `TZ`, and on
  Linux `XDG_CONFIG_HOME`, `XDG_RUNTIME_DIR`, `DBUS_SESSION_BUS_ADDRESS`) plus
  `service.env`; nothing else is inherited, and the unit pins `HOME` and the
  configuration root. Markers and `status.json` hold fixed reason codes, never error
  text. `uninstall` keeps `service.env` and never touches the data directory;
  `--purge-env` removes `service.env`. New persistent files: `service.env`,
  `status.json` and the `.lock` file under the user configuration directory, the unit
  file, and on macOS a log file (mode `0600`) under
  `~/Library/Logs/openlinker-agent-node/`. Identity, credential values, enrolled
  features, the data directory, spool and session directories are unchanged, nothing
  is migrated and there is no automatic upgrade. Starting the Node without arguments
  is unchanged. On Windows every `service` subcommand fails with "not supported".
  See [docs/background-service.md](./docs/background-service.md).
- Add `OPENLINKER_AGENT_NODE_HOST_AUTH_WAIT_STATUS_EVENT` (native Codex/Claude only,
  default `false`). When `true`, a Run that waits for host-auth serial admission emits
  one extra `run.status.changed` event
  `{"provider":"<codex|claude>","status":"provider_waiting_host_lock","phase":"provider_waiting_host_lock"}`
  after the existing text line. It carries no path or identity. With the default the
  event stream is byte-for-byte what it was. `--check-config` reports
  `host_auth_wait_status_event` only when it is enabled. The library field
  `ProviderConfig.HostAuthWaitStatusEvent` defaults to `false`, so embedding products
  that do not set it are unaffected.

- Pin Go SDK `v0.2.1-0.20261204131636-4672a8c70dd8` (openlinker-go main `4672a8c7`, #59).
  The embedded Runtime Worker now returns to WebSocket after falling back to long-poll:
  the WebSocket dial uses its own TLS config with ALPN `http/1.1`, so a pull request that
  negotiated HTTP/2 through Cloudflare no longer breaks every later upgrade with
  `malformed HTTP response`. Failed probes are logged (rate-limited) and back off up to
  5 minutes, or the policy's probe interval when Core sets a longer one. In `auto` mode,
  when Core allows long-poll fallback, a WebSocket that drops after being watched for at
  least 30 s is redialed once before falling back (one that drops sooner falls back at
  once), and the redial's resume retries for at most 30 s before the Worker starts
  long-poll. When Core allows only WebSocket, the Worker keeps redialing and retrying
  resume on WebSocket as before. Idle long-poll costs roughly 70 times the traffic of an
  idle WebSocket, so a Node that stayed on long-poll after a network cut used tens of MB
  per day. No Node flags, environment variables or defaults change.
- Claude: a Claude Code CLI that is not signed in or whose login expired no longer
  holds a Run until the Node timeout (30 minutes by default). The Run fails with
  `PROVIDER_AUTH_FAILED` and the CLI's own message (for example "Failed to
  authenticate: OAuth session expired and could not be refreshed") as soon as the
  stream reports `authentication_failed`, an auth error result, two consecutive
  `api_retry` events for `authentication_failed`, or an auth message on stderr. The
  Node stops a CLI that stays alive 5 s after reporting an error, and fails with
  `PROVIDER_UNRESPONSIVE` when the CLI writes nothing to stdout for 2 minutes after
  starting. Other error results now include the CLI's result text instead of
  "no diagnostic output". Session reuse, isolation defaults, identity and session
  paths are unchanged; an auth failure does not clear the saved session mapping.
- Codex image and file input are now on by default (`OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT`
  and `OPENLINKER_AGENT_NODE_CODEX_FILE_INPUT` default to `true`). A Node that never set them
  starts downloading `image_url` / `file_url` style input links after upgrading, and a link
  that cannot be fetched under the safety rules fails the Run before Codex starts instead of
  reaching the model as text. Set the variable to `false` to keep the previous behavior. The
  library field defaults (`ProviderConfig.CodexImageInput` / `CodexFileInput`) are unchanged;
  only the Node environment defaults moved.
- Add opt-in Codex file input (`OPENLINKER_AGENT_NODE_CODEX_FILE_INPUT`, default off,
  independent of image input). Top-level `file_url` / `*_file_url` strings and
  `file_urls` / `*_file_urls` arrays are downloaded with the image-input safety rules
  but without a type check, written as `file-N<sanitized extension>` (mode 0600) to the
  run's private input directory, listed in the prompt (field, path, sanitized original
  name, size, SHA-256, marked untrusted and not to be executed) and deleted when the turn
  ends; they are never sent as images. Image input also accepts `image_urls` /
  `*_image_urls` arrays. One Run accepts at most 20 attachment links in total; the
  per-link limit is 30 MiB and the timeout 60 s for images and files. New error codes
  `FILE_INPUT_INVALID|BLOCKED|FETCH_FAILED|TOO_LARGE`. The DoH, trusted-source and CA
  options now accept either switch and apply to both. `imageinput` gains `Select`,
  `Field.Kind`, `Set.Files` and `SanitizeName` (additive). With both switches off,
  prompts and turns are unchanged.
- Codex: opt-in `OPENLINKER_AGENT_NODE_CODEX_CONTINUE_ON_MAX_MESSAGES` (default off).
  After a turn stops at the upstream `max_messages` limit and its end is confirmed,
  one fixed follow-up turn runs on the same thread and app-server process asking for
  a final answer without more tools. Success adds `codex_max_messages_continued: true`
  to the Run output; otherwise the original error is returned. The shared `codexturn`
  leaf gains optional `MessageLimitContinuation` / `OnMessageLimitContinuation` fields
  (zero value keeps current behavior). Nothing changes when the variable is unset.
- Add opt-in Codex image input (`OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT`, default
  off). Top-level `image_url` / `*_image_url` input links are downloaded by Node
  outside the sandbox (public HTTPS 443 only, per-hop address checks against
  DNS rebinding, 20 MiB, 30s, JPEG/PNG/WebP/GIF by signature, no credentials or
  proxies), sent as `localImage` inputs with that turn and deleted afterwards.
  New public leaf `pkg/adapters/imageinput`; `codexturn.Config.LocalImages` is an
  additive field. With the switch off, prompts and turns are unchanged.
  Optional `OPENLINKER_AGENT_NODE_CODEX_IMAGE_INPUT_DOH_URL` resolves image hosts via
  DNS-over-HTTPS at a public IP (for fake-IP DNS hosts), keeping all address checks and
  without falling back to host DNS. TLS overrides cannot disable verification or present
  a client certificate. Private deployments can list exact trusted image origins
  (`..._TRUSTED_SOURCES`, optional `..._TRUSTED_ONLY`, `..._CA_FILE`) that may use http,
  other ports and private addresses, never link-local/metadata. Image fields also accept
  inline `data:image/...;base64` values (local uploads), decoded without network access and
  redacted from prompt text and history.
- Pin Go SDK `v0.2.1-0.20261108071305-2c5fa0b19319` (openlinker-go main `2c5fa0b1`).
  It brings the SDK's registration-journal durability and replay fixes (#53, #55) and
  the Runtime Worker capacity, retry-log and shutdown hardening (#54) into the Node's
  embedded Worker. No Node flags, environment variables or defaults change.
- SIGTERM/SIGINT still stops the Node through the SDK Worker's `Stop`, but the
  process-level bound is now 15s (the SDK's 10s shutdown grace plus a margin)
  instead of a 10s timer that raced the equal SDK grace and exited non-zero
  before the store closed. `Stop` runs once, on its own goroutine; if the bound
  expires, or a second signal arrives while it is still running, the process
  exits through the same timeout path as before. Listener shutdown on the first
  signal is unchanged. No flags, environment variables or defaults changed.
- Startup logs, and `--check-config` reports as warnings, a selected HTTP,
  command or A2A adapter whose target variable is unset
  (`http_adapter_url_missing`, `command_adapter_command_missing`,
  `a2a_adapter_base_url_missing`). Startup success or failure is unchanged.
- CI no longer loads its bubblewrap AppArmor profile when the installed policy
  already authorizes `/usr/bin/bwrap`. Next to Ubuntu 26.04's
  `bwrap-userns-restrict` the two profiles conflicted and the kernel applied
  neither. The native-isolation job runs on Ubuntu 24.04 and macOS. Node
  runtime behavior is unchanged.
- Documented Ubuntu 26.04: under the default bwrap policy, Codex native
  isolation works, but Claude Bash calls fail closed because Claude's sandbox
  needs capability-bearing nested user namespaces.
- Build with Go 1.26.11 (`toolchain go1.26.11`, which CI and release builds
  read) and upgrade `golang.org/x/net` to v0.62.0. Release binaries were built
  with Go 1.26.4, where `govulncheck` finds 22 advisories reachable from
  `cmd/openlinker-agent-node` in the standard library, GO-2026-6859 among them.
  Four of them (GO-2026-6603, GO-2026-6611, GO-2026-6612, GO-2026-6617) are
  also reachable through x/net v0.58.0. The new toolchain and x/net fix all
  22. The `go` line stays at 1.26.4, so modules that import Node's public
  packages need no newer Go. GO-2026-6278 in `github.com/gorilla/websocket`
  v1.5.3 has no newer tagged fix and stays: the SDK's Runtime WebSocket client
  uses it, so the mask keys of the frames Node sends are predictable.

## 0.2.0 - 2026-10-05

- Formal six-platform packaging with a required Linux amd64 packaged-binary
  Core-controlled upgrade/restart/reverse gate for the documented version pair
  and state scope. macOS arm64 release artifacts require separate verification.
- Preserve the existing exact Go SDK pin at source `63fc87d73406`, also tagged
  as SDK v0.2.0. Worker implementation and provider execution are unchanged.
- Same-identity controlled operations require Core v0.3.0 / schema 095 and an
  administrator-authorized drain/stop/operation/start/activate sequence. See
  [supported state and platform limits](docs/controlled-upgrade.md).

The following session-hardening changes were already in v0.1.62-rc.1:

- **Behavior change:** when native session isolation is off, Codex/Claude reuse
  is now scoped to the SDK-provided trusted principal, Agent and current Core
  conversation. Legacy unbound mappings remain on disk but are not resumed;
  the first call under the new scope starts a fresh private session using
  available Core history, and later calls can resume it normally.
  Direct adapter callers without this trusted context still execute, but do not
  read or write private-session mappings. Native isolation retains its existing
  mappings. Defaults, credentials and persistent paths are unchanged.

- Restore effective OS login names in native Codex/Claude client environments.
  Derive `USER` and `LOGNAME` from the effective identity, replacing supplied
  values, so native authentication receives the same login name as ordinary
  launches. The shared process leaf now also adds `LOGNAME` to its other
  consumers. Claude Bash inherits these names under the supported client policy;
  Codex keeps its separately configured tool environment. This does not change
  process UIDs, tool grants, authentication homes or session storage. Synthetic
  official-client acceptance covers tool inheritance and credential isolation;
  personal Keychain login and live-model authentication remain unverified.

- **Behavior change:** Codex and Claude now default to native session
  isolation. Unset `OPENLINKER_AGENT_NODE_SESSION_ISOLATION` means `native` for
  these adapters; HTTP, A2A, command and a Codex mock response stay `off`.
  `SESSION_ROOT` defaults to `$HOME/.local/state/openlinker-agent-node-sessions`
  and `*_SESSION_REUSE` to `true` in native mode. Settings native mode cannot
  honour (`*_WORKSPACE`, `*_SESSION_REUSE=false`, `SESSION_STORE`, delegation,
  `ENV_ALLOWLIST`), unsupported platforms and root fail startup with a hint to
  set `SESSION_ISOLATION=off`; there is no silent unsandboxed fallback. An
  existing Codex/Claude Node that never set the variable fails to start after
  upgrading until it sets `off` (keeping its workspace and sessions) or removes
  the conflicting settings. Moving to native starts new private sessions and
  serializes clients per host HOME by default.
- **Behavior change:** reject a native `SESSION_ROOT` inside a git worktree
  (a `.git` directory or file in the root or any ancestor). The trusted client
  collects git status, recent commits and project instructions from its
  working directory before the tool sandbox applies, so such a root exposed
  that repository to the model. Missing owner-only parents of the root are now
  created.

- **Behavior change:** turn native web search on by default for both Codex and
  Claude. `OPENLINKER_AGENT_NODE_CODEX_WEB_SEARCH` and
  `OPENLINKER_AGENT_NODE_CLAUDE_WEB_SEARCH` now treat unset or empty as `true`;
  explicit false/0/no/off still turns search off and invalid values still fail
  startup. Codex receives `web_search="live"`. Because Claude runs with
  `dontAsk`, enabling search now also adds exactly `WebSearch` and `WebFetch`
  to `--allowedTools` (once, after the configured list); native session
  isolation keeps its own tool list. A Node that never set the variable starts
  searching after upgrading; set `false` before upgrading to keep it off.
  `--check-config` reports the effective value.

- Fix Codex missing-session recovery hiding incomplete native process cleanup.
  When the failed resume attempt reports both a missing session and
  `ErrProcessCleanup`, return that failure instead of retrying with a new
  session and reporting a later success. Ordinary missing-session recovery,
  cancellation and timeout results are unchanged.

- Fix macOS native descendant tracking failing long, successful Codex turns
  after about 1,024 short-lived tool commands. The bound now counts recorded
  processes that may still need cleanup: a record leaves only when the admission
  snapshot shows a new birth time for its PID, or an exact lookup confirms the
  unlisted PID is gone or reused. Alive-but-unlisted and unreadable records stay
  and are still reported. A real OS regression runs 1,100 short-lived commands,
  then still reaps a lingering descendant after its parent exits.

- Fix ordinary native Codex cancellation on macOS leaving observed tool
  children/grandchildren alive after they changed process groups. Keep scoped
  `turn/interrupt`, allow bounded EOF teardown, then revalidate recorded kernel
  process identities before cleanup, including after parent exit. Preserve
  cleanup errors even when the Run context is canceled. Real OS regressions
  keep independent same-command and unrelated processes alive. This is bounded
  observed-ancestry cleanup, not hostile double-fork containment or a new
  file/network sandbox; other OS/process factories keep their existing scope.

- Stop a Codex turn at the first scoped `max_messages` incomplete-response
  diagnostic instead of allowing repeated native retries. Interrupt the client,
  close stdin and allow up to 500 ms for EOF shutdown and pending rollout writes
  before bounded cleanup, then report a fixed failure and discard partial output.
  Preserve its native session for an explicit follow-up when reuse is enabled;
  do not replay the failed Run. Unknown diagnostics retain native retry behavior.
  The shared lifecycle exports no raw provider errors, credentials, endpoints or
  request text. This limits retry waste; the upstream cause remains unconfirmed.

- Add a read-only `--check-config` command and the same allowlisted native policy
  summary before startup preflight. Report search, native isolation, session reuse
  and host-auth concurrency without exposing credentials, paths or endpoints.
  Warn when native isolation is off or serial admission has capacity above one.
  Configuration checking never starts a Worker/provider or proves enforcement;
  existing opt-in defaults and provider/OS preflight behavior remain unchanged.
  Reject explicit native-only path/network JSON settings even when they decode
  to empty arrays or null while isolation is off, instead of silently ignoring
  the requested policy. Ordinary mode should omit those settings.

- Wire `OPENLINKER_AGENT_NODE_CODEX_WEB_SEARCH` from the Node environment entry
  through CodexAdapter to the launched provider. Default false still disables
  native search; true enables live search for new and resumed conversations.
  Invalid values fail before startup. Approvals, host authentication, native
  isolation, session paths, and other tool policies are unchanged. Releases
  through `v0.1.58-rc.3` ignored this setting; follow fresh-enrollment rules when
  adopting a new binary version.

- Pin the verified Go SDK module at `63fc87d73406`, adopting the gRPC
  1.83.2 and protobuf dependency updates while retaining the SDK Go 1.25 baseline.
  Command, credential, session and persistent-state contracts are unchanged.

- Pin the shared SDK contract synchronization commit `6da420c00979`. This
  updates module identity and contract metadata; the Go SDK production sources
  and existing command, credential, session, and persistent-state behavior are unchanged.

- Move native admission locks from predictable `/tmp` files to private state at
  `$HOME/.local/state/openlinker-agent-node/host-auth-<provider>.lock`. Services
  with PrivateTmp coordinate when they share the underlying HOME storage. Separate
  HOME mounts/values do not. Reject unsafe parents/symlinks and reserve this path
  from tools. Stop older `/tmp`-lock Nodes/clients before upgrade; no session reset.
  Recommend capacity 1 for serial mode; polling remains non-FIFO and timeout-bound.

- Native clients now default to cooperative serial admission per shared host HOME/provider,
  across Node processes and session roots that share the same HOME storage. Waiting respects Run
  cancellation and timeout; `HOST_AUTH_CONCURRENCY=client-managed` explicitly
  allows parallel clients. Existing native capacity greater than one will queue
  provider work by default; session scope/history is unchanged. This does not
  coordinate external clients or guarantee OAuth rotation/orphan-process safety.
- Expose `appfiles.ErrLockBusy` for typed contention without changing the legacy
  contention message; unsafe lock files fail instead of being retried as busy.
- Native isolation now reuses the installed Codex/Claude client's authentication
  and restricts its tools. No per-session login or mandatory dedicated key.
- Native Claude local tools now default to Bash only. In-process Read/Grep/Glob/
  Edit/Write require explicit `CLAUDE_ALLOWED_TOOLS` opt-in for trusted workloads;
  file tools are not covered by the Bash OS sandbox. Add real-client link probes
  and distinguish host-preseeded hard links from sandbox-created links.
- Explicitly disable Codex `view_image` and host `notify` in native mode. Put
  Claude command bookkeeping under the Run's private temp directory as well.
- Deprecate historical `sessionsandbox.Open`/`Session.Command` without deleting
  their experimental compatibility API; track coordinated runner/CI removal.
- Migration from whole-client SRT to host-auth mode starts a fresh workspace and
  native session once; old directories/private histories are retained, not copied
  or deleted. Subsequent host-auth Runs reuse the new scope. The later Bash-only
  default/view-image hardening does not reset it again. Core history is separate.
  Remove the obsolete SESSION_SANDBOX_BIN override. Model gateways no longer
  require a tool-network grant. Experimental: no resource-quota guarantee.
- Current host-auth source passed macOS and Ubuntu PR CI, plus isolated Ubuntu
  arm64 client acceptance. Real shared-login OAuth rotation remains unverified;
  synthetic-auth tests and Node admission do not prove account-wide protection.


### Added

- Keep native session isolation and its public/configuration surfaces
  **experimental, trusted-callers-only**. Add real-client cached-auth, scoped
  file-edit, cross-session, parent-environment and temporary-keychain probes
  using synthetic credentials; network filtering is not credential isolation.
- Historical SRT runtime remains a separately locked experimental leaf fixture;
  Node binary archives now carry host-auth setup documentation, without bundling
  an obsolete SRT installation.
- Optional `SESSION_TEMP_ROOT` selects private storage on an administrator's
  quota-backed filesystem. No byte/inode/memory quota is enforced by Node.
- Opt-in native session isolation for macOS and Linux using the installed
  client's tool sandbox. One Agent Node manages concurrent conversations;
  each Run launches a trusted client that reuses host authentication, with
  persistent scoped workspace/history, exclusive ownership and independent
  cancellation. The default remains off. Personal conversation history,
  Browser and host delegation are not imported.
  See `docs/native-session-isolation.md` for configuration and limitations.
- Share the complete Codex app-server turn lifecycle in `pkg/adapters/codexturn`.
  Native command preparation, protocol ordering, scoped events, cancellation
  and shutdown now have one implementation with command-factory, pre-thread
  and progress hooks. Product launch/session/tool policy stays in each caller.

### Fixed

- Wire explicit Codex and Claude model base URLs through the production Node
  adapters. Preserve nested API paths and reject ambiguous or credential-bearing
  overrides. Trusted-client model traffic is separate from tool-network grants.

- In the retained historical SRT leaf, decode the Linux outer sandbox command to argv and execute bubblewrap directly;
  reject unexpected command formats or missing required namespaces. Restore the
  private client TMPDIR/TMP/TEMP after SRT's override, and explicitly deny
  loopback, link-local/metadata and other reserved address ranges.
- Node now owns its agent-host v1 delegation commands and uses its own
  executable by default. No runtime dependency on the platform CLI or Plugin
  host is needed; Browser is not advertised. Tests build the real Node binary,
  exercise both provider transports, and verify default self-host startup.
- Claude delegation fails before provider probes and Worker startup when
  `--bare` lacks an API key. Direct and private-file sources share one resolved
  configuration for preflight and execution; errors redact values and paths.
  Ordinary Claude native authentication and Codex defaults are preserved.
- Wire `OPENLINKER_AGENT_NODE_CLAUDE_WEB_SEARCH` through the native Claude
  environment entry. Default false preserves the WebSearch/WebFetch deny;
  explicit true removes only that deny, without widening other permissions.
  Invalid values fail before startup. The rc.1 binary lacked this mapping;
  follow fresh-enrollment rules when changing the registered binary version.

### Local Claude bridge candidate — test prereleases only

- Build-injected Node identity (`dev`, exact release tag, or commit) and a
  read-only `--version` command that bypasses all runtime startup. Unsupported
  command arguments now fail instead of being ignored. This changes the
  enrollment version from the old hardcoded `openlinker-agent-node/0.1.43`.
  **Existing enrollment cannot be upgraded in place.** Test deployments without
  real users use a new NodeID, new unbound credential and new SDK DataDir after
  the old process has stopped with settled Attempts and empty spool; retain the
  old state. Ordinary active-Node restart keeps the same exact version and
  DataDir. No automatic rollback or general migration controller is supplied.
- The release gate now permits only canonical `v0.x.y-alpha.N`, `v0.x.y-beta.N`
  and `v0.x.y-rc.N` test tags, without an environment bypass. Stable/v1+ tags,
  malformed input and missing arguments fail. GitHub releases are marked
  prerelease; non-tag SHA artifacts remain CI-only. This replaces the blanket
  Core-upgrade prerequisite for fresh test enrollment, not Core's identity
  validation. WebSocket/pull intake and restart still need real verification.
- Long-lived Claude success diagnostics `claude_resume_session_id_sha256` and
  `claude_session_id_sha256`, bound to actual invocation/result IDs, with no raw
  IDs and no failed-retry evidence carried into a successful fresh invocation.
- Native Codex/Claude adapters and reusable protocol leaves belong to this
  repository, with no CLI/Plugin module dependency. Session reuse remains
  false by default; deep Plugin/Browser policy is unchanged.

### Breaking

- Removed Agent Node's duplicate Runtime client, transport supervisor,
  assignment journal, encrypted spool, and delivery state machine. There is no
  compatibility layer because the project is still pre-1.0.
- The pinned `openlinker-go` SDK now owns the complete reliable Runtime Worker.
  Public Go names are generation-free `Runtime*`, and Runtime URLs do not carry
  a protocol generation.
- Normal startup uses `OPENLINKER_URL` to discover the Runtime origin and its
  token-only or mTLS policy from `/.well-known/openlinker.json`.
  `OPENLINKER_RUNTIME_URL` remains an advanced address override but no longer
  bypasses discovery or downgrades its security policy.
- Delegated Agent calls require an explicit idempotency key. Reuse a key only
  for retries of the same intent.
- The optional public A2A listener no longer executes an Adapter or owns
  in-memory task and push-notification state. It retains only local Agent Card,
  bearer-authentication, request-size, and timeout guards; the Go SDK proxies
  every stateful A2A operation to Core over Agent Token plus the discovered security policy. REST and
  JSON-RPC Agent Card responses remain stateless and local so their external
  URL continues to identify the AgentNode listener.

### SDK boundary

- Token-only startup no longer requires `OPENLINKER_NODE_ID`; the pinned SDK
  derives a deterministic token-scoped identity. Explicit mTLS startup keeps
  the provisioned Node ID requirement.
- Pinned `openlinker-go` version `v0.2.0-rc8.0.20260908135527-31afbf9c1a18`;
  dependencies use standard Go module resolution instead of a checked-in vendor tree.
- The SDK owns discovery, token-only/TLS 1.3 mTLS policy, Session identity, WebSocket/Pull
  switching, assignment confirmation, lease renewal, resume, cancellation,
  drain, durable assignment state, encrypted Event/Result delivery, ACK repair,
  backpressure, and duplicate-execution prevention.
- Agent Node now owns only CLI and environment parsing, Adapter selection,
  HTTP/command/Codex/A2A execution, localhost helper sessions, process-tree
  control, the public A2A listener shell, and SDK file-store directory
  selection. Core owns public A2A message, task, run, stream, and push state.
- Prior builds identify themselves to Core as `openlinker-agent-node/0.1.43`;
  the version-injection candidate above is limited to fresh test enrollments. Direct SDK
  workers default to `openlinker-go/runtime-worker`.

### Verification

- Migrated Runtime failure-matrix and durable-store conformance coverage into
  the Go SDK, including crash/restart, ACK loss, cancellation, lease fencing,
  corruption, backpressure, and WebSocket/Pull recovery.
- Added static Agent Node boundary tests that reject reintroduced Runtime
  state-machine files, local public A2A authority, and direct Runtime wire
  operations, and require `NewRuntimeWorker` plus `NewRuntimeA2AProxy`
  integration.
- Added regressions for Stop during Worker startup and for Adapter error,
  cancellation, and panic mapping.
- Added token-only and mTLS proxy regressions for public A2A operation families, SSE,
  identity/header isolation, oversized requests, unavailable Core, and
  listener generation-safe shutdown/restart.
- Verified both repositories with ordinary and race-enabled Go tests and a
  read-only standard module dependency graph.
