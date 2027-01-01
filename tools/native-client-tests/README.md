# Official-client acceptance fixtures

CI only. The locks pin Codex, Claude Code and Gemini CLI with their platform packages.
No end-user credentials are used: tests construct private synthetic login homes and a
loopback model fixture, then exercise the actual tools. This is not an installer for Node
users.

There are three sets:

| Set | Directory | Purpose |
| --- | --- | --- |
| `minimum` on Linux | `.` | Oldest supported clients on Linux |
| `minimum` on macOS | `macos/` | Oldest supported clients on macOS, with a newer Codex |
| `current` | `current/` | The newest clients checked so far |

```bash
set=minimum   # or current
npm ci --ignore-scripts --no-audit --no-fund \
  --prefix "$(node tools/native-client-tests/path.mjs directory $set)"
export OPENLINKER_TEST_NATIVE_CODEX_BIN="$(node tools/native-client-tests/path.mjs codex $set)"
export OPENLINKER_TEST_NATIVE_CLAUDE_BIN="$(node tools/native-client-tests/path.mjs claude $set)"
export OPENLINKER_TEST_NATIVE_GEMINI_BIN="$(node tools/native-client-tests/path.mjs gemini $set)"
bash scripts/test-native-session-isolation.sh
```

Run both sets on macOS and Linux when changing a client version or the tool policy. The
`minimum` versions must equal the ones Node requires for isolation; `client_pins_test.go`
checks that. The tests also need `git`, and `python3` on Linux.

`TestNativeClaudeFileToolLinksInstalledClient` distinguishes the default Bash
policy from explicit file-tool opt-in. It requires positive controls, actual
Bash-created symlinks, rejected hardlink creation and no out-of-scope contents
or host mutations. Host-preseeded hard links are a separate, deliberately unsafe
control: both Read/Grep and Bash can read an inode the host already exposed.
A passing suite includes this documented exposure; it does not certify arbitrary
workspace contents or prove isolation for untrusted public callers.
