# Deprecated whole-client SRT fixture

This locked runtime is retained for the experimental `sessionsandbox.Open` /
`Session.Command` compatibility API and its historical regression tests only.
Current Node native mode uses the installed official client’s tool sandbox;
it does not require this package, ship this installer in its binary archives,
or accept `OPENLINKER_AGENT_NODE_SESSION_SANDBOX_BIN`.

To run the retained leaf tests, explicitly install here with
`npm ci --ignore-scripts --no-audit --no-fund` and set the test-only
`OPENLINKER_TEST_NATIVE_SANDBOX_BIN` to `node_modules/.bin/srt` (absolute path).
The adjacent lock pins direct/transitive versions and tarball integrity.
No installer starts an Agent or modifies OS policy.

Use `npm ci` to replace the previous 0.0.76 fixture. Version 0.0.77 supports
Node.js 20.11 and handles symlinks such as `/bin` on merged-usr Linux systems.
The runtime declares Zod 3. Its scoped npm override selects Zod 4.6.7
to address [GHSA-mrhx-c7xc-m3w5](https://github.com/advisories/GHSA-mrhx-c7xc-m3w5).
The regression test checks that the actual policy schema uses Zod 4.
SRT 0.0.78 explicitly loads the `zod/v3` compatibility API even when npm
reports Zod 4, so it cannot satisfy this check.
After a clean install, run `node --test runtime.test.mjs` here to check the
actual dependency resolution and the runtime's policy parser. Run the native
session isolation suite before changing the pin. Remove the override once a
compatible runtime depends on a patched version directly.
The legacy runner also checks the installed runtime and the Zod version that
its policy module resolves. Standalone installs without the override can
resolve Zod 3 and will stop before policy parsing. Use this locked fixture.

Do not add new product callers. Removal of this fixture, the old runner/staging
code and dedicated CI tests must be coordinated with a pre-1.0 API compatibility
announcement. Keep the current official-client OS acceptance tests.
See the [follow-up plan](../../docs/native-session-isolation-follow-ups.md).

中文：仅保留旧 SRT 实验 API 的兼容回归；当前 Node 原生模式不使用此包。
旧夹具须重新运行本目录的 `sh install.sh`。它校验 SRT 0.0.77 和 Zod 4.6.7，
确认策略解析使用 Zod 4，并输出仅用于兼容性测试的环境变量。
不要按旧说明给 Node 配置 SRT。删除需与公开 API、旧打包脚本和 CI 同步，
当前真实客户端的系统沙箱验收继续保留。
