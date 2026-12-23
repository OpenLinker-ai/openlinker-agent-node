import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { chmodSync, existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import test from "node:test";

const script = fileURLToPath(new URL("./test-service-acceptance.sh", import.meta.url));
const optIn = "install-real-user-service";

function run(env) {
  const dir = mkdtempSync(path.join(tmpdir(), "service-acceptance-gate-"));
  try {
    const marker = path.join(dir, "invoked");
    for (const name of ["go", "node", "npm", "launchctl", "systemctl", "loginctl"]) {
      writeFileSync(path.join(dir, name), `#!/bin/sh\necho "${name} $*" >> "${marker}"\nexit 97\n`);
      chmodSync(path.join(dir, name), 0o755);
    }
    const result = spawnSync("/bin/bash", [script], {
      encoding: "utf8", timeout: 30_000,
      env: { PATH: `${dir}:/usr/bin:/bin`, HOME: dir, ...env },
    });
    return { ...result, invoked: existsSync(marker) ? readFileSync(marker, "utf8") : "" };
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
}

test("the service acceptance script refuses to run without the explicit CI opt-in", () => {
  const clients = { OPENLINKER_TEST_NATIVE_CLAUDE_BIN: "/nonexistent/claude", OPENLINKER_TEST_NATIVE_SANDBOX_BIN: "/nonexistent/srt" };
  for (const env of [
    {},
    { CI: "true" },
    { OPENLINKER_TEST_SERVICE_ACCEPTANCE: optIn },
    { CI: "true", OPENLINKER_TEST_SERVICE_ACCEPTANCE: "1" },
    { CI: "true", OPENLINKER_TEST_SERVICE_ACCEPTANCE: "true" },
    { CI: "1", OPENLINKER_TEST_SERVICE_ACCEPTANCE: optIn },
    { CI: "false", OPENLINKER_TEST_SERVICE_ACCEPTANCE: optIn },
  ]) {
    const result = run({ ...clients, ...env });
    assert.notEqual(result.status, 0, `accepted ${JSON.stringify(env)}`);
    assert.match(result.stderr, /installs a real user service/);
    assert.match(result.stderr, /OPENLINKER_TEST_SERVICE_ACCEPTANCE=install-real-user-service/);
    assert.equal(result.invoked, "", `ran a tool for ${JSON.stringify(env)}: ${result.invoked}`);
    assert.equal(result.stdout, "");
  }
});

test("the opted-in script still requires the pinned client and sandbox runtime before it runs anything", () => {
  for (const env of [
    {},
    { OPENLINKER_TEST_NATIVE_CLAUDE_BIN: "/nonexistent/claude" },
    { OPENLINKER_TEST_NATIVE_SANDBOX_BIN: "/nonexistent/srt" },
  ]) {
    const result = run({ CI: "true", OPENLINKER_TEST_SERVICE_ACCEPTANCE: optIn, ...env });
    assert.notEqual(result.status, 0);
    assert.match(result.stderr, /OPENLINKER_TEST_NATIVE_(CLAUDE|SANDBOX)_BIN/);
    assert.equal(result.invoked, "");
  }
});

test("the opted-in script runs only the acceptance tests and fails when they do not pass", () => {
  const result = run({
    CI: "true", OPENLINKER_TEST_SERVICE_ACCEPTANCE: optIn,
    OPENLINKER_TEST_NATIVE_CLAUDE_BIN: "/nonexistent/claude", OPENLINKER_TEST_NATIVE_SANDBOX_BIN: "/nonexistent/srt",
  });
  assert.notEqual(result.status, 0, "a failing test run was reported as success");
  const lines = result.invoked.trim().split("\n");
  assert.equal(lines.length, 1, result.invoked);
  assert.match(lines[0], /^go test /);
  assert.match(lines[0], /-run \^\(TestServiceNativeProviderThroughFakeManager\|TestServiceAcceptance\)\$/);
  assert.match(lines[0], /\.\/cmd\/openlinker-agent-node$/);
  assert.doesNotMatch(result.invoked, /launchctl|systemctl|loginctl/);
});
