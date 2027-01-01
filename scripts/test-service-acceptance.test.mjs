import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { chmodSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, statSync, writeFileSync } from "node:fs";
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
      writeFileSync(path.join(dir, name), `#!/bin/sh\necho "${name} $* evidence=\${OPENLINKER_TEST_SERVICE_EVIDENCE_DIR:-unset}" >> "${marker}"\nexit 97\n`);
      chmodSync(path.join(dir, name), 0o755);
    }
    const runnerTemp = path.join(dir, "runner-temp");
    mkdirSync(runnerTemp);
    const result = spawnSync("/bin/bash", [script], {
      encoding: "utf8", timeout: 30_000,
      env: { PATH: `${dir}:/usr/bin:/bin`, HOME: dir, RUNNER_TEMP: runnerTemp, ...env },
    });
    const evidence = path.join(runnerTemp, "service-acceptance-evidence");
    return {
      ...result, runnerTemp, invoked: existsSync(marker) ? readFileSync(marker, "utf8") : "",
      evidenceMode: existsSync(evidence) ? statSync(evidence).mode & 0o777 : null,
    };
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
}

test("the service acceptance script refuses to run without the explicit CI opt-in", () => {
  const client = { OPENLINKER_TEST_NATIVE_CLAUDE_BIN: "/nonexistent/claude" };
  for (const env of [
    {},
    { CI: "true" },
    { OPENLINKER_TEST_SERVICE_ACCEPTANCE: optIn },
    { CI: "true", OPENLINKER_TEST_SERVICE_ACCEPTANCE: "1" },
    { CI: "true", OPENLINKER_TEST_SERVICE_ACCEPTANCE: "true" },
    { CI: "1", OPENLINKER_TEST_SERVICE_ACCEPTANCE: optIn },
    { CI: "false", OPENLINKER_TEST_SERVICE_ACCEPTANCE: optIn },
  ]) {
    const result = run({ ...client, ...env });
    assert.notEqual(result.status, 0, `accepted ${JSON.stringify(env)}`);
    assert.match(result.stderr, /installs a real user service/);
    assert.match(result.stderr, /OPENLINKER_TEST_SERVICE_ACCEPTANCE=install-real-user-service/);
    assert.equal(result.invoked, "", `ran a tool for ${JSON.stringify(env)}: ${result.invoked}`);
    assert.equal(result.stdout, "");
    assert.equal(result.evidenceMode, null, "a refused run created the evidence directory");
  }
});

test("the opted-in script still requires the pinned client and a runner directory before it runs anything", () => {
  for (const [env, variable] of [
    [{}, /OPENLINKER_TEST_NATIVE_CLAUDE_BIN/],
    [{ OPENLINKER_TEST_NATIVE_CLAUDE_BIN: "/nonexistent/claude", RUNNER_TEMP: "" }, /RUNNER_TEMP/],
  ]) {
    const result = run({ CI: "true", OPENLINKER_TEST_SERVICE_ACCEPTANCE: optIn, ...env });
    assert.notEqual(result.status, 0);
    assert.match(result.stderr, variable);
    assert.equal(result.invoked, "");
  }
});

test("the opted-in script runs only the acceptance tests, keeps a private evidence directory and fails when they do not pass", () => {
  const result = run({ CI: "true", OPENLINKER_TEST_SERVICE_ACCEPTANCE: optIn, OPENLINKER_TEST_NATIVE_CLAUDE_BIN: "/nonexistent/claude" });
  assert.notEqual(result.status, 0, "a failing test run was reported as success");
  const lines = result.invoked.trim().split("\n");
  assert.equal(lines.length, 1, result.invoked);
  assert.match(lines[0], /^go test /);
  assert.match(lines[0], /-run \^\(TestServiceNativeProviderThroughFakeManager\|TestServiceAcceptance\)\$/);
  assert.match(lines[0], /\.\/cmd\/openlinker-agent-node evidence=/);
  assert.ok(lines[0].endsWith(`evidence=${path.join(result.runnerTemp, "service-acceptance-evidence")}`), lines[0]);
  assert.equal(result.evidenceMode, 0o700);
  assert.doesNotMatch(result.invoked, /launchctl|systemctl|loginctl/);
});
