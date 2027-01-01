# Agent adapter standard

Chinese: [agent-adapter-standard.zh-CN.md](agent-adapter-standard.zh-CN.md)

Codex, Claude Code and every agent that speaks the
[Agent Client Protocol](https://agentclientprotocol.com) (ACP), such as Gemini CLI,
follow one set of rules in Agent Node. This page lists the rules, how to connect
Gemini CLI, and how to describe another ACP agent.

| You have | `OPENLINKER_AGENT_NODE_ADAPTER` |
| --- | --- |
| Codex | `codex` |
| Claude Code | `claude` |
| Gemini CLI, or another agent started with an ACP option | `acp` |
| A service, a command or a remote A2A Agent | `http`, `command`, `a2a` |

`http`, `command` and `a2a` call something Node does not control. The rules on
isolation, limits and error codes below do not apply to them.

## Rules for every adapter

1. **Capabilities decide, names do not.** Node code never asks which agent it runs.
   What an agent needs is written in its definition file; what it can do is what it
   declares when it starts. `scripts/check-adapter-boundaries.mjs` fails if an agent
   name appears in Node code.
2. **Identity comes only from Core.** Buyer, Agent and conversation select the private
   storage of a session. Fields inside a task cannot select or change them.
3. **Ready means tried.** With isolation on, startup runs a real command in the real
   tool sandbox and refuses to start if another conversation, credentials, shared
   temporary files or the local network can be reached. An ACP agent must also open a
   disposable session, and close it if the agent offers that. The check never uses the
   account of the seller: requests to the model are refused while it runs, and the agent
   must manage without them. The check without isolation is described
   [below](#without-isolation). A client that was updated while Node runs is checked again
   before its next task.
4. **An order ends completely.** After success, failure, timeout or cancellation Node
   stops every process of the task. With isolation on, detached processes are found
   through their sandbox, and the next start of a Node that was killed ends what it left.
   Without isolation Node can only follow parent and child, so a program whose parent
   ended first can escape; Codex and Claude without isolation end as in earlier releases,
   with their process group. From the moment an order is canceled or answered, no
   further tool use is approved. An order that ends before the agent has its task is never
   handed over, and a cancellation never reaches the agent before the task. An order that
   still waits for an earlier one of its conversation ends at once as well.
5. **One result shape.** `handled_by`, `summary`, `session_isolation`,
   `<adapter>_session_reuse`, `<adapter>_session_resumed`, `<adapter>_session_recovered`
   and progress events mean the same for every adapter. The answer is the agent's final
   message, without the text it wrote between tool calls. Node stores the progress of a
   task in order, before its result. Reading the agent never waits for that, so a slow disk
   does not make a task fail. A task that is canceled, times out or exceeds a limit skips the
   progress that still waits and ends as soon as the event that is just being stored is
   finished. While 4096 events wait, further ones are left out.
6. **One set of error codes**, listed below, with and without isolation. The explanation of
   a failure does not show what belongs to the seller: keys from the settings of Node and from
   variables whose name contains key, token, secret, password or credential, logins inside of
   addresses, the address of the model service, and the paths of the home, work, session and
   temporary directories become `[key]`, `[model service]`, `~` and the like before the text
   is shortened. This covers the words of the agent and the errors of Node itself. Of a text
   longer than 64 KB, only the beginning is used. Node does not know the login that a client
   keeps on its own, so it cannot recognize it. It may also miss an address or a path that is
   escaped, a host name that runs into the next word, or the IP address behind a host name.
7. **One set of limits** for files, disk, memory, processes and retention; see
   [native session isolation](native-session-isolation.md#resource-limits).
8. **One set of shared tests.** `pkg/adapters/conformance_test.go` and
   `supervision_test.go` run the same cases against every adapter that can be isolated.
   Results, errors, progress, cancellation, time limits and identity are tried with and
   without isolation; the startup check and the resource limits exist only with it. A new
   adapter must join them. What only one client needs, such as the settings of its own
   sandbox, has separate tests.

### Error codes

| Code | Meaning |
| --- | --- |
| `PROVIDER_AUTH_FAILED` | The agent is not signed in, its login or key was refused, or signing in failed |
| `PROVIDER_USAGE_LIMITED` | A rate, usage or spending limit was reached |
| `PROVIDER_UNREACHABLE` | The model service could not be reached or was overloaded |
| `PROVIDER_UNRESPONSIVE` | The agent did not finish starting within 2 minutes; for Codex only with isolation |
| `PROVIDER_PROTOCOL_ERROR` | The agent broke its protocol, for example by answering one task twice, or asked for a model request its definition does not allow |
| `PROVIDER_INCOMPLETE` | The agent ended without a complete answer |
| `MCP_TOOLS_UNAVAILABLE` | The tools selected for the Agent never reached the agent |
| `RESOURCE_LIMIT_EXCEEDED` | A limit of this Agent stopped the task |
| `RESOURCE_USAGE_UNAVAILABLE` | Resource use could not be measured, so the task was stopped |
| `SESSION_ISOLATION_UNVERIFIED` | The client was updated and its sandbox could not be verified again |

A timeout or a crash stays a Node error (`AGENT_NODE_ERROR`), as before.

## Connect Gemini CLI

```bash
npm install -g @google/gemini-cli   # 0.74.1 or newer

OPENLINKER_AGENT_NODE_ADAPTER=acp
OPENLINKER_AGENT_NODE_ACP_AGENT=gemini
OPENLINKER_AGENT_NODE_ACP_API_KEY_FILE=/home/node/private/gemini-key   # mode 0600
OPENLINKER_AGENT_NODE_ACP_MODEL=gemini-3.8-flash                       # optional
```

Isolation is on by default and needs a **Gemini API key**: the Google login stored in
`~/.gemini` stays outside the sandbox. `GEMINI_API_KEY` in Node's environment works in
place of the file; setting both is an error. Run `openlinker-agent-node --check-config`
with the same environment before starting the service.

| Setting (prefix `OPENLINKER_AGENT_NODE_`) | Meaning |
| --- | --- |
| `ACP_AGENT` | Built-in definition: `gemini` |
| `ACP_AGENT_FILE` | Absolute path of your own definition; excludes `ACP_AGENT` |
| `ACP_API_KEY_FILE` | Private file with the model key |
| `ACP_MODEL` | Model passed to the agent; unset leaves the choice to the agent |
| `ACP_BASE_URL` | Another address of the model service than in the definition (HTTPS, or HTTP on this computer) |
| `ACP_BIN` | Program to start instead of the command in the definition |
| `ACP_MAX_MODEL_REQUESTS` | Model requests one task may make; default 1000, 0 removes the limit; isolation only |
| `ACP_PERMISSION` | Without isolation only: `reject` (default) or `allow` when the agent asks before using a tool |
| `ACP_WORKSPACE`, `ACP_SESSION_STORE` | Without isolation only |
| `ACP_SESSION_REUSE` | Always `true` with isolation; default `false` without |

`SESSION_ROOT`, `SESSION_READ_PATHS`, the limits and `TIMEOUT_MS` work as for Codex and
Claude. `WEB_SEARCH`, `ALLOWED_TOOLS`, `HOST_AUTH_CONCURRENCY`,
`HOST_AUTH_WAIT_STATUS_EVENT=true` and `SESSION_NETWORK_DOMAINS` cannot be applied to an ACP
agent and are refused instead of being ignored.

## How an ACP agent is isolated

Codex and Claude bring their own tool sandbox, so Node trusts the official client and
restricts its tools. An ACP agent makes no such promise, so Node puts the **whole agent**
into its own sandbox.

| | Codex, Claude Code | ACP agent |
| --- | --- | --- |
| In the sandbox | Tools | The agent and its tools |
| Sandbox | The client's own, configured and tested by Node | Node's own: Seatbelt on macOS, bubblewrap on Linux |
| Model access | The client uses the login or key of this computer | The agent gets an address inside the sandbox and a key that is valid for one task |
| Real model key | Known to the client, hidden from tools | Never in the sandbox |
| Parallel tasks | One at a time by default, to protect a shared login | Not limited, because no login is shared |

Between the agent and the model service, Node passes on only the requests listed in the
definition. It adds the real key, refuses redirects, other addresses and other
credentials, and counts requests. The key for the task stops working when the task ends.
Everything else on the network stays unreachable.

macOS needs nothing else. Linux needs `bwrap` and `socat`, and working unprivileged user
namespaces.

## Describe another ACP agent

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

| Field | Meaning |
| --- | --- |
| `id`, `name` | Lowercase identifier, and the name shown in messages |
| `command`, `args` | Program name or absolute path, and the arguments that start ACP over standard input and output |
| `model_args` | Arguments that choose a model; `{model}` appears once |
| `version_args`, `minimum_version`, `install_hint` | Version check at startup and the advice in its message |
| `auth_method_id` | Login method to select, for agents that require one before a session |
| `env` | Fixed environment variables |
| `isolated_env` | Variables set only inside Node's sandbox |
| `model_access` | How the agent finds its model service. Required for isolation |
| `model_access.auth_errors`, `usage_errors` | Texts that identify a refused key or a reached limit when the service does not use 401, 403, 402 or 429. Node looks for them in the answers of the service and in the errors that the agent reports |
| `model_access.routes` | Model requests to allow, relative to `upstream`; `*` stands for one identifier |

The file must not be writable by other users. Unknown fields are refused.
`OPENLINKER_AGENT_NODE_ACP_AGENT_FILE` names it. An agent that cannot take the address of
its model service from an environment variable cannot be isolated this way; it only runs
with `SESSION_ISOLATION=off`.

## Without isolation

`SESSION_ISOLATION=off` starts the agent in `ACP_WORKSPACE` with the login of this
computer, or with its model key if you set one. The agent gets the key together with the
address of its service. If you chose a sign-in method in the settings of Gemini CLI, that
choice comes before the key.

Node does not see the answers of the model service here, so it goes by the error that the
agent reports: an HTTP status used as the error code, or a text listed in `auth_errors` or
`usage_errors`. Some agents also use status 500 for errors of their own. The message
therefore always ends with the words of the agent.

`ACP_PERMISSION` answers the agent when it asks before using a tool: `reject`, the default,
says no, `allow` says yes. Either answer counts once; Node never gives a permanent
permission. **`reject` is not a sandbox.** It does not stop tools that the agent uses without
asking; which ones those are is a setting of the agent. With `allow`, every buyer can use the
tools with the rights of the Node user. Without isolation, connect only agents and buyers you
trust.

At startup Node checks the version and lets the agent open a session. This check must not
use your account, so the agent gets an empty home directory and none of the variables in
`ENV_ALLOWLIST` for as long as the check lasts. Tasks use your real home directory and
variables. If the agent uses its own login, Node stops before the session, because opening
one could already use that account; it writes this to the log. A missing login then shows in
the first task, as `PROVIDER_AUTH_FAILED`.

The empty home directory has some consequences and limits:

- Programs that need your home directory to start fail the check, for example the launch
  scripts of the version managers volta, asdf and mise. Set `ACP_BIN` to the program itself.
  If it runs on Node.js, also put the directory of the real `node` first in `PATH`. A
  setting that the agent needs to start belongs in `env` of its definition.
- A command such as `npx` downloads its package again at every start of Node. Install the
  agent instead.
- The agent runs the check with its default settings. Gemini CLI may then send its anonymous
  usage statistics once, even if you turned them off.
- The check changes `HOME`, on Windows also the variables of the user profile. A login that
  the agent finds in another way, for example in the system keychain, stays visible.

Tools selected in OpenLinker and `DELEGATION_TARGETS` also need `ACP_PERMISSION=allow`
here, because ACP does not guarantee information about the origin of a tool that Node could
base a permission on. Gemini CLI moreover ignores all MCP tools in a folder it does not
trust. Inside its sandbox Node sets that trust. Without isolation you have to do it, for
example with `GEMINI_CLI_TRUST_WORKSPACE=true` and
`OPENLINKER_AGENT_NODE_ENV_ALLOWLIST=GEMINI_CLI_TRUST_WORKSPACE`. If one of the two is
missing, a task with selected tools fails with `MCP_TOOLS_UNAVAILABLE`.

## Known limits

- Images and files in a task reach an ACP agent only as links.
- A conversation continues if the agent can load or resume sessions; otherwise Node sends
  the earlier messages again. `acp_session_reuse` says which of the two happened.
- Node reads messages up to 32 MiB and answers up to 4 MiB.
- Gemini CLI repeats failed model requests by itself. If the service stays unavailable, a
  task fails after about three and a half minutes. When it repeats an interrupted answer,
  parts of the text can appear twice.
- On macOS a sandboxed agent cannot open a terminal device, listen on a local port or use
  POSIX shared memory. Tools from Xcode need
  `OPENLINKER_AGENT_NODE_SESSION_READ_PATHS='["/Library/Developer/CommandLineTools"]'`.
- On Linux `/usr/local` is visible only if the agent itself is installed there or
  `SESSION_READ_PATHS` names it.
