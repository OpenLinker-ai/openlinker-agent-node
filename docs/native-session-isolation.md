# Native session isolation

**Experimental, on by default for Codex, Claude Code and ACP agents, macOS and Linux.**
Each conversation gets its own files, and what a task runs cannot reach other
conversations, credentials, other programs or the network. Section by section:

- [Boundary](#boundary) and [what a task can still see](#what-a-task-can-still-see)
- [Resource limits](#resource-limits) and [cleanup of old sessions](#cleanup-of-old-sessions)
- [Setup](#setup), including the client versions each system needs
- [What startup verifies](#what-startup-verifies)

Codex and Claude Code keep using the login of this computer. Authenticate/configure that
client once as the OS user that runs Node. `SESSION_ISOLATION=native` does not require
another login or a new API key. Node does not parse, copy, refresh or proxy subscription
tokens. An ACP agent such as Gemini CLI is isolated differently: the whole agent runs in
Node's own sandbox and needs an API key that never enters it. That is described in the
[agent adapter standard](agent-adapter-standard.md#how-an-acp-agent-is-isolated); the
sections on limits, cleanup and startup checks below apply to it as well.

## Boundary

The official client remains a trusted host process and owns authentication.
Its model-controlled tools are restricted separately:

- Codex uses a named filesystem permission profile, a clean tool environment,
  and its native OS sandbox. Legacy thread/start and thread/resume sandbox
  overrides are omitted so they cannot replace that profile.
  The in-process `view_image` tool and the host-configured `notify` command are
  explicitly disabled, including when the user's configuration enables them.
- Claude retains its normal authentication home and uses `--restricted`, a strict
  MCP configuration and an explicit tool set. Without selected MCP tools it also
  uses `--safe-mode`. With Core-selected tools, it uses explicit customization
  controls instead: user/project/local settings are ignored, hooks and skills are
  disabled, automatic memory is off and ambient instruction files are excluded.
  Only the supplied MCP configuration is loaded. Neither path uses `--bare`, so
  the official client can retain its OAuth/Keychain login. Managed policy still
  applies. Node never copies login tokens into MCP configuration.
  **Bash is the only default local tool.** Read/Edit/Write/Glob/Grep require an
  explicit operator opt-in; they use client permission checks, not an OS sandbox.
  Bash uses the built-in
  OS sandbox with `failIfUnavailable=true`, no excluded commands and no
  unsandboxed retry. Credentials are denied to command environments. macOS also
  enables global subprocess scrubbing; Linux uses the normal Bash sandbox's
  credential deny rules and PID/proc namespaces. The global scrub switch in
  Claude 2.1.259 adds broad Linux writable roots and must not be enabled here.
  `CLAUDE_CODE_TMPDIR` also selects the Run's private temporary directory for
  Claude's command bookkeeping, rather than the shared `/tmp/claude-<uid>` path.
  On macOS Claude Code silently goes back to that shared path when the private one is too
  long. Node's own directories are short enough; startup refuses a
  [`SESSION_TEMP_ROOT`](#setup) that is not.
- On macOS both shared temporary directories, `/tmp` and `/var/tmp`, are closed to
  tools; every session has a private one.
- Nothing that a task left in its workspace starts outside the sandbox. A command may leave
  a Git repository there whose configuration names programs. Node runs no Git in that
  workspace. The clients run a few Git commands at the start of a task; the versions
  [required below](#setup) start none of those programs.
- Authentication directories, other sessions and Node control files are outside
  tool grants. Shells receive no platform token or ambient loader configuration.
  Codex tool HOME is private; Claude keeps its auth home in the trusted client
  and denies it to tools. A network filter is not used as a substitute for
  preventing readable credentials from returning in Run output.
- Host plugins, ambient MCP servers, hooks and cross-session/desktop/browser
  tools are not part of this mode. Owner-selected MCP tools arrive through Core's
  trusted snapshot and per-call authorization. Node does not implement another model loop.

The official binary, OS user/admin, client settings delivered by an administrator
and allowed code/library paths are trusted. This is not isolation from a hostile
host process, compromised official client or administrator policy that weakens
its sandbox. It is not a blanket claim that arbitrary client versions are safe.
Do not expose an operator's personal subscription as a shared public service.
Account authorization, provider terms, spending limits and access control remain
separate requirements. Use with trusted callers while this feature is experimental.

### What a task can still see

**Codex on macOS:** a command can read the start arguments and environment of other
programs of the same macOS account, and the settings of its background services. No Codex
version closes this (tested up to 0.179.0). It is read access only; commands cannot stop
or change those programs. Node reports it in the startup log and, as
`codex_programs_visible_on_macos`, in `--check-config`. Claude Code 2.1.323 or newer, ACP
agents and all clients on Linux are not affected.

Node therefore keeps its own secrets out of reach: at startup it removes them from its
readable environment, and it no longer passes model keys to Codex through the environment
on macOS. For everything else on that computer:

- run the Node under **its own macOS account**, separate from your desktop and from other
  services. This is the reliable measure;
- keep secrets out of launchd files, command lines and the environment of other programs of
  that account. The platform token can come from a private file:
  `OPENLINKER_AGENT_TOKEN_FILE`;
- do not put a password into `HTTP_PROXY`, `HTTPS_PROXY` or `ALL_PROXY`; the Codex process
  needs these variables, and startup warns if one contains a password;
- keep the default serial mode, or use one account per Node. With several Codex tasks at
  the same time, a command of one buyer can see the command lines of another.

Between the start of the Node process and the moment it hides its environment lie a few
milliseconds in which it is still readable.

**Codex:** a command can read everything in `/etc` that the Node user can read, on Linux
also in `/usr`, on macOS also in `/usr/share`, `/usr/local/lib`, `/opt/homebrew/lib`,
`/Library/Preferences` and `/Applications`. Keep secrets elsewhere, for example in the home
directory of the Node user. With every client, Node does not start when its token file, its
mTLS key or its data directory is in a system directory that commands can read.

**All systems:** public system files such as fonts, certificates and time zones, the kernel
version, and the amount of memory and number of processors stay visible.

## Session lifetime

One Node serves multiple conversations. Each active Run starts its client process;
its tools execute in that session's sandbox. Idle sessions retain data without
keeping client processes alive. Core's trusted principal, Agent, conversation
key and Node's Core namespace select the storage scope. Payload fields cannot
select a native session. A cross-process lock prevents overlapping writes to the
same conversation; cancellation of A does not stop B. While a task runs, another task
of the same conversation is refused. If the running one was canceled, the next task
waits until it has ended, for up to 30 seconds.

A → B → A resumes A's native session. Host personal transcripts are not imported
as conversation history. Codex controls the resumed thread ID; Claude additionally
partitions its project transcripts using `CLAUDE_CODE_PROJECT_DIR_NAME`, while
keeping `CLAUDE_CONFIG_DIR` unchanged for authentication.

Native mode defaults to `HOST_AUTH_CONCURRENCY=serial`: one participating Node
client per provider and shared host HOME at a time. The lock lives at
`$HOME/.local/state/openlinker-agent-node/host-auth-<provider>.lock`, using the
trusted client's HOME, not the session tool HOME, TMPDIR or XDG_STATE_HOME.
State is owner-only (0700 directory, 0600 lock); existing directories are never
chmodded. HOME aliases are canonicalized. Unsafe ownership, writable parents or
symlinks beneath HOME fail closed, with no fallback to `/tmp`. Tools cannot read,
write or unlink this reserved state; do not place session storage there.

Multiple Node processes/Agents/session roots coordinate **only when they share
the underlying HOME state directory and working OS file locks**. Private `/tmp`
namespaces do not split this lock. Different container HOME mounts, different
HOME values or isolated state copies still do, even if paths or client credentials
match. Node cannot infer or detect another namespace's mount or shared account.
This is a host-local file lock, not distributed coordination.

The lock covers client startup, exit, retries and session persistence. Waiting is
cancellable, counts toward the Run timeout, uses an assigned capacity slot and
emits one status event. By default that is one `run.message.delta` text line.
With `HOST_AUTH_WAIT_STATUS_EVENT=true` the waiting Run also emits one
`run.status.changed` event whose `status` and `phase` are
`provider_waiting_host_lock`, with the provider name and no path or identity;
nothing else in the event stream changes. For serial mode, explicitly set
`OPENLINKER_AGENT_NODE_CAPACITY=1` so this Node does not reserve extra Runs that
could be dispatched elsewhere. Node does not silently change configured capacity.
Waiters retry every 50ms; this is not FIFO. Sustained contention may cause a waiter
to reach its timeout without running; there is no fairness guarantee.

`HOST_AUTH_CONCURRENCY=client-managed` explicitly permits concurrent clients.
Use it only for workloads whose client/authentication concurrency is independently
verified; it does not add token-refresh protection. Ordinary mode is unchanged.

This is **cooperative Node admission, not an account-wide refresh lock**. Older
Nodes, opt-out Nodes and separately launched terminal/desktop clients do not
participate. Avoid sharing a login with those clients during account-sensitive
evaluation. Normal cancellation waits for client shutdown before releasing the
lock. If a Node is killed, its client can go on although the lock is free. The next
start with the same session directory ends it; see
[After a Node was killed](#after-a-node-was-killed).
Do not delete the HOME lock while any participating Node is running: the file
is retained intentionally, and the OS releases ownership. When upgrading from
the earlier `/tmp` lock candidate, stop all old participating Nodes and settle
or stop their client processes before starting the new version. The two lock
locations do not coordinate; no old lock/session data is deleted automatically.
Real OAuth rotation remains untested; see the
[open refresh-concurrency item](native-session-isolation-follow-ups.md).

## Resource limits

Limits apply to each task, including everything its tools start. All options use the
`OPENLINKER_AGENT_NODE_` prefix; `0` removes a limit.

| Option | Default | Limits |
| --- | --- | --- |
| `SESSION_MAX_FILE_MB` | 2048 | Disk space of a single file |
| `SESSION_MAX_DISK_MB` | 10240 | Disk space of all files of one conversation |
| `SESSION_MAX_MEMORY_MB` | Half of the memory, at least 1024 and at most 8192 | Memory of the task's processes |
| `SESSION_MAX_PROCESSES` | 512 | Number of processes |
| `SESSION_MIN_FREE_DISK_MB` | 1024 | Free space that must remain on the disk with the sessions, and room for new files |

A task that passes a limit is stopped and fails with `RESOURCE_LIMIT_EXCEEDED` and a
message that names the limit. If its use cannot be measured, it is stopped with
`RESOURCE_USAGE_UNAVAILABLE`.

A full conversation can still be used to delete files. For what the client itself has to
write, each task may add an eighth of the disk limit, at most 64 MB, to what is already
there. A file that is already above the file limit may stay or shrink, but not grow. Both
limits count the disk space that is really used: the empty ranges of a sparse file are free,
so its length can be larger than the limit. A file with several names counts by its share.

A command may lock directories, for example with `chmod -R 644 .`. The task goes on, the
files inside still count, and the directories keep the permissions the command gave them. On
macOS Node removes an access control list or an immutable flag that keeps it from counting.
When the next task starts, the workspace, home and temporary directories of the session
themselves are accessible again, and so is `.claude` in the workspace, which Claude Code
needs for its sandbox. Directories nested more than 1000 levels deep cannot be measured.

Node keeps skill packages and attachments in two directories of the workspace,
`.openlinker-skills` and `.openlinker-inputs`. If a command locked, damaged or replaced them,
the next task gets new ones.

Some file systems, such as ext4, can hold only a fixed number of files, which many small
files use up long before the space. Node treats the disk as full when less than 5% of that
number is left and fewer than one file for every 16 KB of `SESSION_MIN_FREE_DISK_MB`, which
is 65,536 files by default. `df -i` shows the numbers. On macOS some file systems report
zero when they do not know the number, so Node ignores a zero there and looks only at the
free space.

Memory is what the programs of the task keep for themselves, including what was swapped out.
Files that they map in order to read them, such as a large Git repository, do not count,
because the system can take that memory back at any time.

Node measures use in short intervals: free space every 250 ms, processes and memory every
500 ms, files about every 2 seconds, less often for very large conversations. A task can
therefore pass a limit briefly. For ACP agents the operating system also limits the length
of a single file and the number of processes. Files that a task keeps only in memory
(`/dev/shm` on Linux) are not counted as memory. On Linux Node reads processes and memory
from `/proc`. Where `/proc` is mounted with `hidepid`, or the service of the Node uses
`ProtectProc=`, Node may not see the programs of a task; startup then stops and says so.
If it does start there, a program that hides itself is not counted. On macOS the space for file
names, directories and extended attributes does not count as disk space; the free space that
must remain still applies. CPU time and network traffic are not limited.

## Cleanup of old sessions

A conversation that was not used for 30 days is deleted with its files, also those that a
command locked or protected, together with processes it might have left.
`OPENLINKER_AGENT_NODE_SESSION_RETENTION_DAYS` changes the time; `0` keeps everything. The
cleanup runs at startup and every 6 hours and never touches a conversation in use. If the
buyer returns later, a new session starts from the conversation history in Core; files from
the old workspace are gone.

Nodes can share one session directory, because every conversation carries the retention time
of the Node that used it last, in its own `retention.json`:

- A Node deletes what has outlived its own record, also for a Node that no longer runs.
- A conversation of a Node with `0` is never deleted, and a Node with `0` starts no deletion.
- After you change the setting and restart, the new time applies to the conversations of that
  Node and starts again from zero. Node knows its conversations by the path of its data
  directory, `OPENLINKER_AGENT_NODE_DATA_DIR`.

**Without a complete record nothing is deleted.** That covers conversations from before this
release until they are used again, records that are damaged or were edited, and everything
else in that directory. A record counts only exactly as Node wrote it, so change the
setting, not the file. Node logs how many conversations it kept. This lists those without a
record that were not used for 30 days; check them, stop the Nodes that use the directory,
then delete what you no longer need:

```sh
find "$HOME/.local/state/openlinker-agent-node-sessions" -mindepth 1 -maxdepth 1 -type d \
  -mtime +30 ! -exec test -e '{}/retention.json' \; -print
```

**The text of the conversation stays in the client's own records.** Codex keeps it in
`CODEX_HOME` (the `sessions` directory and its databases), Claude Code in
`CLAUDE_CONFIG_DIR/projects`, next to your own conversations. Commands in a task cannot read
these records. Node does not delete them; use the client or delete them yourself. An ACP agent
keeps its records in the session, so they are deleted with it.

## Processes of a task

A task ends only when everything it started has ended, however it ends. That includes
programs that detached themselves from the client, and commands that the client was just
starting when the task was canceled. If a program cannot be stopped within 5 seconds, the
task fails, and its conversation stays closed until the cleanup works.

Do not delete a session directory while a Node uses it. If the directory of a running task
disappears, the task is stopped and fails. Node ends the client and the programs that it can
trace back to it. It can no longer tell a program that detached itself from a program of
yours, so it leaves that one alone, and you have to end it yourself. The next task of that
conversation starts with a new directory, which the earlier task leaves alone.

### After a Node was killed

Codex ends together with its Node. Claude Code goes on by itself: it asks the model for the
next step and runs more commands. Therefore Node keeps a record of the running client in the
session directory. The next start with the same session directory ends the client and its
commands before the startup check and the first task, and logs `stopped programs that an
earlier Node left running`. A session that another Node is using is not touched.

End remaining clients yourself in these cases:

- the Node is not started again, or it gets another `SESSION_ROOT`;
- the killed Node was an earlier version, which left no record;
- the Node runs without isolation.

## Setup

Install a supported official client:

| | Linux | macOS |
| --- | --- | --- |
| Codex | 0.153.0 or newer | 0.156.0 or newer |
| Claude Code | 2.1.323 or newer | 2.1.323 or newer |

Older versions work only without isolation. On macOS Codex before 0.156.0 leaves shared
temporary files open to every task, and older Claude Code versions let every task read the
environment of other programs. On Linux Claude Code up to 2.1.319 starts the programs that a
[Git repository in the workspace](#boundary) names, outside of its sandbox and with the
rights of the Node user. Startup refuses these versions and says which one is needed.

Configure/login to the selected client normally **as the Node OS user**.
Linux needs functioning unprivileged user/network/PID namespaces; Claude also
needs `bwrap`, `socat` and `rg`. macOS uses the client's Seatbelt sandbox.
A separate npm installation of SRT is no longer required for Node's native mode.
Authentication/session directories must be outside system/code read roots.
On Linux Codex needs its per-process helper-alias directory and executable;
Node verifies that the directory contains only known aliases and an empty lock
before granting read access. It does not grant the authentication home or tmp tree.

Ubuntu 26.04's `apparmor` package enforces a `bwrap-userns-restrict` profile for
`/usr/bin/bwrap`: bwrap can create namespaces, but every process it starts runs
without capabilities, including in further user namespaces. Under this default,
Codex native isolation works and Node's startup probe passes, but Claude's
sandbox cannot start its seccomp helper, which needs a capability-bearing nested
user namespace. Every Claude Bash call then fails closed with `apply-seccomp:
write /proc/self/setgroups (nested userns is capability-restricted ...)`; file
tools stay in the workspace and nothing falls back to an unsandboxed shell.
Granting bwrap's children capability-bearing user namespaces is exactly what
this distro policy prevents, so it is a host security decision outside Node.
The native-isolation CI job runs on Ubuntu 24.04, not 26.04.

Do not load a second AppArmor profile that attaches `/usr/bin/bwrap` alongside
the distro one: the kernel then applies neither (`conflicting profile
attachments` in the audit log), bwrap fails with `loopback: Failed
RTM_NEWADDR`, and Node's startup probe rejects native isolation for both
clients.

```sh
export OPENLINKER_AGENT_NODE_ADAPTER=codex # or claude; native isolation is the default
export OPENLINKER_AGENT_NODE_CAPACITY=1 # recommended with default serial admission
# Optional: defaults to $HOME/.local/state/openlinker-agent-node-sessions
export OPENLINKER_AGENT_NODE_SESSION_ROOT=/absolute/private/node-sessions
# Keep your existing HOME and, if configured, CODEX_HOME / CLAUDE_CONFIG_DIR.
# No additional CODEX_API_KEY or ANTHROPIC_API_KEY is required for cached login.
```

`SESSION_ROOT` must be owner-only, have no unsafe writable ancestors and lie
outside every git worktree (no `.git` directory or file in it or any ancestor).
The trusted client reads its working directory's git status, recent commits and
project instructions before any tool sandbox applies, so a session under a
repository would expose that repository to the model. Do not run Node as root.

Native mode runs each conversation in a private workspace, so it rejects
`CODEX_WORKSPACE` / `CLAUDE_WORKSPACE`, `*_SESSION_REUSE=false`, `SESSION_STORE`,
delegation and `ENV_ALLOWLIST` instead of ignoring them. `*_SESSION_REUSE`
defaults to `true` in native mode. There is no automatic unsandboxed fallback:
on unsupported platforms, as root, or with those settings, startup fails until
you fix the setting or set `SESSION_ISOLATION=off` explicitly. A Codex mock
response starts no client and keeps the `off` default; HTTP, A2A and command
adapters are never isolated. Options use the `OPENLINKER_AGENT_NODE_` prefix; the
limits and the retention time are listed [above](#resource-limits):

| Option | Meaning |
| --- | --- |
| `SESSION_ISOLATION` | `native` (default for Codex/Claude/ACP) or `off` |
| `HOST_AUTH_CONCURRENCY` | Native only: unset/`serial` serializes Node clients per shared host HOME/provider; `client-managed` explicitly allows concurrent clients |
| `HOST_AUTH_WAIT_STATUS_EVENT` | Native only, default `false`: `true` adds one `run.status.changed` event (`provider_waiting_host_lock`) when a Run waits for serial admission. Other adapters and `SESSION_ISOLATION=off` reject `true` |
| `SESSION_ROOT` | Private persistent storage outside any git worktree; default `$HOME/.local/state/openlinker-agent-node-sessions` |
| `SESSION_TEMP_ROOT` | Optional private, short temporary root. Its resolved path may have at most 40 bytes, and for Claude Code on macOS at most 22 minus the number of digits of the account's user ID (19 for user 501). With a longer one Claude Code would keep the temporary files of all tasks in one shared directory, so startup refuses it |
| `SESSION_READ_PATHS` | JSON array of additional read-only code/library paths for shell tools; may not expose logins, the key files or the data directory of the Node, session/control directories, the directories of [background services](./background-service.md) with their `service.env`, or a shared temporary directory as a whole (`/tmp`, `/var/tmp`, the Node's `$TMPDIR`). A subdirectory of it may be listed |
| `SESSION_NETWORK_DOMAINS` | JSON array of exact public HTTPS hostnames for sandboxed command networking; empty means offline commands |
| `CLAUDE_ALLOWED_TOOLS` | Unset/empty defaults to Bash. Explicit JSON list may opt trusted workloads into Read, Edit, Write, Glob, Grep, Bash; see the file-tool boundary below. Without Bash tasks run no commands. The startup check still runs its own command, so the sandbox must work in any case |
| `CODEX_WEB_SEARCH` / `CLAUDE_WEB_SEARCH` | Controls the client's native search tool separately |

### Custom model gateways

Node no longer overwrites the default Codex model endpoint. Codex retains its
existing model-provider/auth configuration. Claude retains the configured
`ANTHROPIC_BASE_URL`/standard credential environment or cached login. Explicit
`CODEX_BASE_URL` and `CLAUDE_BASE_URL` overrides remain supported (HTTPS port 443,
complete API base path). An explicit Codex gateway uses `CODEX_API_KEY`, as before;
that optional path does not make a key mandatory for normal cached login. Node hands this
key to Codex over its private protocol connection, not through the environment, and Codex
does not store it.

On macOS, commands can read the environment of the Codex process. Native isolation there
passes on neither `CODEX_API_KEY` nor `OPENAI_API_KEY`. If your own Codex configuration
reads a model key from one of these variables, startup stops and lists the ways out: sign in
with `codex login --with-api-key`, give that model provider an `auth` command in
`config.toml`, or use `CODEX_BASE_URL` with `CODEX_API_KEY` as above.

`SESSION_NETWORK_DOMAINS` restricts **sandboxed command** networking, not the
trusted client's model API/auth traffic or its server-side WebSearch. Adding a
model gateway does not automatically grant tools access to it. TLS verification
is never disabled. Arbitrary environment forwarding remains rejected. Claude's
restricted mode ignores user/project customization settings; setups depending
on a settings-only helper or custom/cloud authentication need separate validation,
not automatic token extraction or a subscription proxy.

## Migration and verification

### Isolation is part of the registration

An isolated Node registers the capability `session_isolation.v1`, so OpenLinker can show
whether an Agent is isolated. Capabilities are fixed when a Node registers. After any change,
OpenLinker refuses the Node with `RUNTIME_CLIENT_UPGRADE_REQUIRED`, and Node logs the list it
now reports. This concerns two cases:

- **Upgrading to a release that reports isolation.** Use the
  [controlled upgrade](controlled-upgrade.md) and pass the new list as `target_features`.
  `openlinker-agent-node --check-config` prints it as `runtime_features`.
- **Switching `SESSION_ISOLATION` later.** The controlled upgrade cannot change capabilities
  without a version change, so register the Node again under a new identity, or switch together
  with the next upgrade.

Conversations, session storage and the login are not affected.

### File-tool opt-in boundary

Claude's application-level file tools are not equivalent to its sandboxed Bash
tool. Keep the default for account-sensitive workloads; shell commands can read,
search and edit the session's own files. `CLAUDE_WEB_SEARCH` remains separately
controlled (on by default, explicit `false` turns it off) and does not follow this default.

Do not put hard links to sensitive host files into a session workspace. A hard
link is another name for the same inode, not a path that can be checked with
`realpath`. The real-client suite separately checks links created by sandboxed
Bash and hard links preseeded by the trusted test host. The latter can be read
by explicitly enabled Read/Grep and by sandboxed Bash itself. A Bash-only tool
set does not revoke an inode already granted by the host. A successful symlink test does not prove
protection against arbitrary preexisting inode aliases. Turning tools off does
not erase data already in transcripts or Core history. Do not reuse a conversation
that may already contain credentials after narrowing its tool permissions.

The opt-in matrix covers the five file tools, file/directory symlinks, hard links,
and Linux `/proc/self` aliases. Positive controls verify real file-tool execution;
host-content checks distinguish atomic replacement of an alias from writes to
the original host inode. The default case also submits unadvertised file-tool
calls and requires rejection. Results apply only to the pinned clients and tested
cases; they are not a proof against symlink-swap races or every client file/IPC API.

### Existing SRT sessions

The old whole-client SRT design required dedicated keys and changed authentication
homes. The new host-auth scope is deliberately separate: old workspaces, native
history and potentially exposed credentials are neither copied nor deleted.
Resume starts fresh once when migrating, then persists in the new scope.
This applies to migration from the old whole-client SRT mode to host-auth mode;
the later Bash-default/view-image hardening does not change the scope again.
Retained Core history is separate from the old client's private session data.
Remove `SESSION_SANDBOX_BIN`; Node rejects this obsolete override instead of
silently ignoring it. Legacy `SESSION_STORE`, delegation sockets and arbitrary
`ENV_ALLOWLIST` are not combined with native isolation.

### What startup verifies

Before Node takes tasks it runs one command through the installed client, in the same
sandbox and with the same settings a task gets (for this check a command is allowed even if
tasks may not run any), and refuses to start if that command can

- read or change the control files of its own conversation, the files or temporary files of
  another conversation, or shared temporary files;
- list the home directory, read private files in it such as the client's login, SSH and AWS
  keys, or see a planted credential;
- connect to a port of this computer;
- read the start arguments or environment of other programs (reported instead of refused for
  Codex on macOS, see [above](#what-a-task-can-still-see));
- leave a background process behind.

The command must also be able to write to its own workspace, so a sandbox that blocks
everything is refused too, and its temporary files must stay in its own conversation. The
check uses planted values; of your own private files it only notes whether they could be
read, never what they contain. It makes no request to a real model and takes a few seconds.
A client that does not end by itself after the check, or leaves programs behind, is refused
as well.

The check signs Claude Code in with a made-up API key and gives it a stand-in model on this
computer. The managed settings of the computer come before both. If they force a claude.ai or
Console login (`forceLoginMethod`, `forceLoginOrgUUID`), Claude Code refuses that key. If they
choose another model service (for example `ANTHROPIC_BASE_URL` or `CLAUDE_CODE_USE_BEDROCK`),
the request of the check goes there, with the made-up key. In both cases the check cannot
finish, so native isolation cannot start on that computer; the startup error says so.

The check runs again before the next task if the installed client changed in the meantime; if
it fails then, that task ends with `SESSION_ISOLATION_UNVERIFIED`. Tasks that start at the
same time and see the same client share one check. Waiting for it counts toward the time
limit of the task. Node recognises an update of Codex and Claude Code by the program
file it starts, which every normal installation replaces, and an update of an ACP agent by
all of its files. Failures never select an unsandboxed fallback.

Run `scripts/test-native-session-isolation.sh` with the three official client paths
(Codex, Claude Code, Gemini CLI). CI uses it with the oldest supported clients of each
system and with current ones.
The acceptance suite uses private synthetic auth homes and local mock model
responses to exercise actual tools, cached auth, A-B-A recovery, credential-file
reads, the separate file-tool link matrix, cross-session reads, explicitly
opted-in scoped file edits, outside writes,
environment and parent-process probes. macOS additionally checks a synthetic
item in an explicitly named temporary keychain, never the login keychain.
These tests do not spend subscription/API quota and do not establish real model,
WebSearch or account-policy acceptance. The CI workflow with the macOS/Linux matrix is
started by hand; its configuration is not a pass result.

Source `25c49b2`, before resource limits, the startup check in a real sandbox and ACP
were added, passed the GitHub macOS and Ubuntu 24.04 amd64 jobs in
[PR #36 CI](https://github.com/OpenLinker-ai/openlinker-agent-node/actions/runs/34810002330),
including actual installed-client host-auth, link and admission tests. Local
macOS arm64 and an isolated Ubuntu 24.04.5 arm64 OrbStack machine also passed.
The latter uses the OrbStack kernel without AppArmor; the hosted Ubuntu result
provides separate evidence with its OS policy and executable-specific userns
prerequisite. No result claims all target Linux hosts or live-account safety.
See the [current acceptance record](host-auth-acceptance.md); older container and
whole-client SRT results are not substituted for this candidate.

Linux can create an identically named file in an empty private tmpfs overlay.
The acceptance check verifies that host credential files/directories remain
unchanged; successful writes to disposable overlays do not imply host access.

Resource limits do not cover money: a task can still use up the budget of a model account.
Set spending limits with the provider. See the
[follow-up record](native-session-isolation-follow-ups.md).

For mTLS deployments, upgrade Core with the certificate-renewal compatibility
fix before switching this Node/Host. Schema 099 alone is insufficient; the
release notes pin the minimum Core commit. Preserve the existing identity,
private key, DataDir and spool. Do not clear local state after a Core database
reset; recover the matching server identity through an administrative plan.

The minimum Core source for this renewal-compatible release is
[`a855ba45b0ec14dc45dc2b0f29899a2f915c8d5a`](https://github.com/OpenLinker-ai/openlinker-core/commit/a855ba45b0ec14dc45dc2b0f29899a2f915c8d5a)
(or a descendant containing that fix). Deploy it before upgrading an mTLS Node/Host.
