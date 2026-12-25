# Running Agent Node as a background service

Chinese: [background-service.zh-CN.md](./background-service.zh-CN.md)

`openlinker-agent-node service` installs the Node as a per-user background
service: a LaunchAgent on macOS and a systemd user unit on Linux. Windows is not
supported; every `service` subcommand there fails with "not supported" and
writes nothing.

A service changes how the process is started and kept alive. It does not change
the Node's identity, credentials, enrolled features, data directory, spool or
session directories, and it does not upgrade the binary. One process still
serves one Agent: install one service per Agent, each with its own name, env
file and data directory.

## Commands

```text
openlinker-agent-node service install --name <name> --env-file <file>
openlinker-agent-node service status [--name <name>] [--json]
openlinker-agent-node service restart --name <name>
openlinker-agent-node service uninstall --name <name> [--purge-env]
openlinker-agent-node service run --name <name>
```

`<name>` is 1 to 32 lowercase letters, digits or hyphens and starts and ends
with a letter or digit. `service run` is what the unit executes; you normally do
not call it yourself. Any other argument is a usage error and starts nothing.

## The env file

Configuration is still environment variables only. Put them in a file and pass
it with `--env-file`:

```text
# one NAME=value per line
OPENLINKER_URL=https://openlinker.example
OPENLINKER_AGENT_ID=22222222-2222-4222-8222-222222222222
OPENLINKER_AGENT_TOKEN=ol_agent_xxx
OPENLINKER_AGENT_NODE_DATA_DIR=/Users/me/.local/state/openlinker-agent-node/claude-review
OPENLINKER_AGENT_NODE_ADAPTER=claude
OPENLINKER_AGENT_NODE_CLAUDE_BIN=/Users/me/.local/bin/claude
```

- Blank lines and lines that start with `#` are ignored.
- The value is everything after the first `=`, used literally. Do not quote it
  and do not write `export`: a value wrapped in quotes, a repeated name, a name
  with spaces around it and control characters are rejected, and the error
  names the line, never the value.
- `OPENLINKER_AGENT_NODE_DATA_DIR` must be set to an absolute path.
- The file may set `PATH` and other non-Node variables (for example
  `ANTHROPIC_API_KEY`).

`install` copies the file byte for byte to `service.env`. To change the
configuration later, edit `service.env` and run `service restart`.

## What `install` does

1. It validates the env file with the same checks as `--check-config`, and
   prints the same errors. The check sees what the service will see: the env
   file, the values the unit pins (`HOME`, `PATH` and, on Linux,
   `XDG_CONFIG_HOME`) and the home directory as the working directory.
   Variables exported in the installing shell are not part of the service and
   are not consulted.
2. It takes the service-management lock. `install`, `restart` and `uninstall`
   never run at the same time; a second one fails at once with "another
   service install, restart or uninstall is in progress".
3. It refuses a data directory that another installed service already uses.
   The part of each path that exists is resolved by the filesystem itself,
   symbolic links included, and compared by file identity, so a link, a
   nested link or (on a case-insensitive volume) another spelling of an
   existing directory is recognised. The part that does not exist yet is
   compared by name, ignoring letter case; this is the only case-insensitive
   comparison. A path that cannot be resolved or compared is refused. It also
   refuses a name that is already installed, a service directory that is a
   symbolic link or is not owned by you, and an installed service whose own
   `service.env` is not a readable regular file or has no usable data
   directory setting.
4. It takes the install lock of this instance (`install.lock`, an operating
   system lock that ends with the installing process) and holds it until the
   install is committed or rolled back. Then it writes `service.env`
   (directory `0700`, file `0600`), a pending-install record and the unit, and
   asks the service manager to start it.
5. It waits up to 30 seconds for this start, and only this start, to report:

   | What the started Node reports | Result |
   | --- | --- |
   | It exited (bad configuration, data directory in use, platform refused discovery, ...) | Failure. The service is stopped, confirmed stopped and its unit removed. The reason is printed. |
   | It holds the data directory lock and reached the platform | Success: "installed and connected to the platform". |
   | It holds the lock but has not reached the platform within the limit | Success with a notice: "has not connected to the platform yet". The Node keeps retrying; check `service status`. |
   | Neither exited nor took the lock within the limit | Failure, rolled back as above. |

   Success in either row also needs the service manager to report the job as
   running with the same process id as the Node that reported, and that
   process to be alive. The service manager's answer is read as one of three
   things: running, stopped, or not settled (starting, stopping, restarting,
   reloading, loaded without a process, or anything unrecognised). Only
   "running" confirms an install and only "stopped" permits removal; an answer
   that is not settled is asked again until the limit, and a failed or
   unreadable answer is never taken as "stopped". When a rollback
   cannot confirm that the service stopped, the unit file and the
   pending-install record are left in place and the error says so; run
   `service uninstall` once the service manager responds.
6. A failed install keeps `service.env`, like a default `uninstall`.

If `install` itself is killed before it finishes, the pending-install record
stays. While it exists the service serves only when it is the process that
claimed this install's start request and the installer is still alive, which
it checks through the install lock. In every other case, including a first
start that the service manager performs after the installer died, it exits
cleanly without opening the data directory, and it is not restarted. `status`
shows "installation incomplete", and `install` and `restart` for that name
refuse. Run `service uninstall --name <name>` and install again. The check is
made once, before the data directory is opened: a Node that had already
started when its installer died keeps running until it is stopped, and
`status` reports it as incomplete.

"Holds the lock" means the SDK's own single-process lock on the data directory.
`service run` opens the SDK store before anything else and hands that same store
to the Worker, so a data directory that a foreground Node is using makes the
install fail even when the platform is slow or unreachable. Opening the store
advances the Worker's session epoch by one, also when the start then fails to
reach the platform; the Worker identity and any unacknowledged records stay.

The install-time handshake uses short-lived files in the service directory:
`install.lock` and `install.pending` (both above), `start-request` (an
identifier for this one start, claimed by exactly one `service run` through an
atomic rename to `start-claim-<identifier>`) and `start-<identifier>.json` (its
progress, with the process id and a per-process identity). Markers of an older
or later start carry another identifier and are ignored, and a reporter that
changes during confirmation fails the install. `install` removes them when it
finishes. `install` and `uninstall` remove only these exact names, with a
32-character hexadecimal identifier; any other file in the service directory,
also one whose name starts with `start-`, is left alone.

## What the service runs

The unit runs `<this binary> service run --name <name>`, which reads
`service.env`, applies it to its environment and then starts exactly like the
Node without arguments.

- Before it reads or writes anything, `service run` checks the service
  directory the way the other commands do: each directory down to the instance
  must be a plain directory that you own, not a symbolic link. `service.env`
  must be a regular file of at most 1 MiB; a symbolic link, a named pipe or a
  directory in its place is rejected without waiting on it.

- The service environment is deterministic. From what the service manager
  passes, `service run` keeps only `HOME`, `USER`, `LOGNAME`, `SHELL`, `PATH`,
  `TMPDIR`, `LANG`, `LC_*` and `TZ`, plus `XDG_CONFIG_HOME`, `XDG_RUNTIME_DIR`
  and `DBUS_SESSION_BUS_ADDRESS` on Linux. Everything else is dropped,
  including provider credentials, provider configuration directories, proxy
  and certificate variables and `OPENLINKER_*`. Then `service.env` is applied
  on top. Anything the service needs, for example `ANTHROPIC_API_KEY`,
  `CODEX_HOME`, `HTTPS_PROXY` or a longer `PATH`, must be in `service.env`.
- The unit pins `HOME` and, on Linux, `XDG_CONFIG_HOME` to the values resolved
  when you ran `install`, so the service always reads the `service.env` that
  `install` wrote.
- The working directory is your home directory, also during install-time
  validation. Set `OPENLINKER_AGENT_NODE_CWD` or the provider workspace
  explicitly instead of relying on it.
- The unit's `PATH` is `/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin`, not your
  shell's. `install` warns when the provider or command executable is not an
  absolute path and is not on the service `PATH`. The warning names the
  setting, not its value. Use an absolute path or set `PATH` in the env file.
- The service starts when you log in and is restarted after a crash or a
  non-zero exit. A clean stop (`SIGTERM`, exit 0) is not restarted.
- The service manager waits 25 seconds for a clean stop, longer than the Node's
  own 15 second shutdown bound.
- The binary path is the one that ran `install`. To upgrade, replace that file
  and run `service restart`. There is no automatic upgrade, and changing the
  enrolled feature set still needs the controlled upgrade or a new enrollment.

### Files

| | macOS | Linux |
| --- | --- | --- |
| Service directory | `~/Library/Application Support/openlinker-agent-node/services/<name>/` | `${XDG_CONFIG_HOME:-~/.config}/openlinker-agent-node/services/<name>/` |
| Unit | `~/Library/LaunchAgents/ai.openlinker.agent-node.<name>.plist` | `${XDG_CONFIG_HOME:-~/.config}/systemd/user/openlinker-agent-node-<name>.service` |
| Logs | `~/Library/Logs/openlinker-agent-node/<name>.log` | `journalctl --user -u openlinker-agent-node-<name>.service` |

The service directory holds `service.env` and `status.json` (the last state the
running Node reported). `status.json` and the install markers hold a phase, a
process id and one of a fixed set of reason codes, never error text or
configuration values; the detail is in the service log. `service.env` can
contain the long-lived Agent Token and model API keys: keep it private and
treat backups of it as secrets. With session isolation, commands of a task
cannot read the service directories, and Node does not start when
`SESSION_READ_PATHS` would open them. The directory that holds the service
directories also holds `.lock`, the service-management lock.

### macOS

The LaunchAgent lives in your GUI login session (`gui/<uid>`). It starts at
login, not at boot, and `install` over SSH without a logged-in desktop session
fails in the service manager. The log file is not rotated. `install` requires it
to be a regular file that you own and sets it to mode `0600`, also when it
already existed.

### Linux

A systemd user unit stops when your last session ends and does not start at
boot unless lingering is enabled. `install` checks it and, when it is off or
cannot be determined, prints the command to enable it:

```bash
loginctl enable-linger "$USER"
```

The Node never runs that command for you.

## `status`

```text
service claude-review
  unit:      /Users/me/Library/LaunchAgents/ai.openlinker.agent-node.claude-review.plist
  state:     running (pid 4242)
  platform:  connected
  last exit: none recorded
  logs:      /Users/me/Library/Logs/openlinker-agent-node/claude-review.log
  env file:  /Users/me/Library/Application Support/openlinker-agent-node/services/claude-review/service.env
note: Instances that share one provider login directory run one Run at a time by default (host-auth serial admission).
```

`--json` prints the same fields (`installed`, `install_incomplete`, `active`,
`state`, `pid`, `connected`, `phase`, `last_exit`, `last_exit_reason`,
`log_location`, `unit_path`, `env_path`, `note`). Without `--name` it lists
every instance.

`connected` means the process that the service manager is running now reported
that its Runtime session became ready. It is reported once per start; a later
network interruption that the SDK is recovering from does not change it. `last
exit` is what the service manager recorded and, when the Node could say why, one
of a fixed set of reasons (for example "the data directory is in use by another
process" or "the configuration in service.env is invalid"). The exact error is
in the service log, except for a configuration error (below).

`status` asks the service manager also when the unit file is missing. `active`
is true only when the service manager positively reports the job as running.
When the query fails, `state` starts with `unknown:` and `active` is not a
positive stopped result. A job that the service manager still has although its
unit file is gone is shown with the manager's state and "although the unit file
is missing"; `service uninstall` stops it.

### See the full configuration error

When `service.env` is invalid, a managed `service run` exits with the reason
"the configuration in service.env is invalid" and writes only that, the path of
the file and a pointer to this section to its log: the full message can quote a
configured value, and the log is persistent. `--check-config` and `install`
still print the full message on your terminal. To see it for an installed
instance, run `--check-config` against its `service.env` with the inputs the
service has (its `HOME`, the unit's `PATH`, the home directory as the working
directory, then the file); variables exported in your shell are not used:

```bash
SERVICE_ENV="$HOME/Library/Application Support/openlinker-agent-node/services/<name>/service.env"
(cd "$HOME" && env -i HOME="$HOME" PATH=/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin \
  SERVICE_ENV="$SERVICE_ENV" NODE_BIN="$(command -v openlinker-agent-node)" sh -c '
  while IFS= read -r line || [ -n "$line" ]; do
    case "$line" in ""|"#"*) ;; *) export "$line" ;; esac
  done < "$SERVICE_ENV"
  exec "$NODE_BIN" --check-config')
```

On Linux the file is
`${XDG_CONFIG_HOME:-$HOME/.config}/openlinker-agent-node/services/<name>/service.env`.
If the binary is not on your `PATH`, write its path in place of
`$(command -v openlinker-agent-node)`.

## Instances that share a login directory

Codex and Claude Nodes with native isolation that share the same provider login
directory (the same `HOME`) admit one Run at a time between them. A Run that
waits for another instance holds its capacity slot and counts toward its
timeout. See [native session isolation](./native-session-isolation.md).

Set `OPENLINKER_AGENT_NODE_HOST_AUTH_WAIT_STATUS_EVENT=true` to make a waiting
Run also emit one `run.status.changed` event
`{"provider":"<codex|claude>","status":"provider_waiting_host_lock","phase":"provider_waiting_host_lock"}`.
It carries no path and no identity. The default is off, and then the event
stream is exactly what it was before this variable existed.

## `uninstall`

`uninstall` asks the service manager to stop the job, also when the unit file
is already gone, and waits until the service manager reports it as stopped; a
job that is still stopping or may be started again does not count. Only then
does it remove the unit, the install lock file and any pending-install record.
If the stop is not confirmed, nothing is removed and the command fails; run it
again once the service manager responds. It keeps `service.env` and never
touches the data directory. `--purge-env` also removes `service.env` and, when
nothing else is left in it, the service directory. Repeating `uninstall` is
safe: it asks the service manager again each time. The macOS log file is left
in place.

## Acceptance

`scripts/test-service-acceptance.sh` installs a real user service, so it runs
only on disposable CI runners and refuses to start unless `CI=true` and
`OPENLINKER_TEST_SERVICE_ACCEPTANCE=install-real-user-service` are both set. It
runs in the macOS and Ubuntu jobs that already run
`scripts/test-native-session-isolation.sh`, with the pinned official Claude
client and a loopback model fixture; no account or real credential is used.
Instance names are random. Before it installs under a name the run confirms
that the name is not in use, and at the end it removes only instances whose
`service.env` carries this run's own data directory; a name it cannot verify is
left alone and recorded. A process inspection counts as "no process" only when
the tool gives its documented no-match answer; any other failure fails the run.
A record of the run (versions, the names of the configured settings without
their values, observed events, the service manager's own answers, the exit
status and result of each process inspection and the final states) is written
to `OPENLINKER_TEST_SERVICE_EVIDENCE_DIR` and uploaded as the
`service-acceptance-<os>-<clients>` artifact. It checks, first against a fake service
manager and then against the real one:

- install, and one Run through the real provider client from the service
  environment;
- recovery after the process is killed, with the same Worker identity;
- two instances that share a login directory run one at a time, and only the
  instance that opted in emits the wait status event;
- a second instance on the same data directory is refused;
- an install against a data directory held by a foreground process fails and is
  rolled back: the service manager itself no longer knows the job, no process
  is left, and after the foreground lock is released no delayed restart takes
  the directory;
- uninstall keeps `service.env` and the data directory, `--purge-env` removes
  only `service.env`; the service manager no longer knows the job afterwards.

The same scenario without a provider client is available for any other
disposable machine or container: with the same two variables set,
`go test -run '^TestServiceAcceptanceWithHTTPBackend$' ./cmd/openlinker-agent-node`
installs real services that use the HTTP adapter. It needs `RUNNER_TEMP` to
point at a directory for the installed binary. Never run either test on a
machine you use.

Two things cannot be automated on a hosted runner and need a recorded manual
check on a real machine before a target environment is declared verified:

1. **Start at login.** Install a service, reboot or log out and back in, and
   confirm with `service status` that the Node is running and connected without
   any manual start. Record the OS version, the Node version, the `status`
   output and the time between login and "connected".
2. **Linux lingering.** On a real Linux host, enable lingering, log out of every
   session, and confirm from another account or after a reboot that the unit is
   active and the Agent is reachable. Repeat with lingering disabled and record
   that the unit stops at logout.
