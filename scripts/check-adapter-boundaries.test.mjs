import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtemp, mkdir, writeFile, rm, rmdir } from "node:fs/promises";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { pathToFileURL } from "node:url";
import test from "node:test";
import { checkAdapterBoundaries, checkAgentNeutrality, checkSessionFiles, goStrings, jsonObjects, nodeModule } from "./check-adapter-boundaries.mjs";

test("Go JSON streams are nonempty, complete and structurally parsed", () => {
  assert.deepEqual(jsonObjects(' {"Path":"brace } and \\\" quote"}\n{"Main":true}'), [{Path: 'brace } and " quote'}, {Main: true}]);
  for (const value of ["", " ", "{}garbage", '{"Path":', "[]", "{} {}x"]) assert.throws(() => jsonObjects(value));
});

test("Go string literals are found with their lines and without comments", () => {
  const source = 'package a\n// "comment"\n/* "block"\n "more" */\nvar a = "one \\" two" // "tail"\nvar r = \'"\'\nvar q = \'\\\'\'\nvar b = `raw // "inside"\nsecond`\nvar c = "three"\n';
  assert.deepEqual(goStrings(source), [{line: 5, text: 'one \\" two'}, {line: 8, text: 'raw // "inside"\nsecond'}, {line: 10, text: "three"}]);
});

test("agents are described by definition files and never named in Node code", async (t) => {
  const root = await mkdtemp(join(tmpdir(), "openlinker-agent-neutrality-"));
  t.after(() => rm(root, { recursive: true, force: true }));
  async function file(path, contents) {
    await mkdir(dirname(join(root, path)), { recursive: true });
    await writeFile(join(root, path), contents);
  }
  const code = (body) => `package adapters\n\n${body}\n`;
  const definition = {id: "sample", name: "Sample CLI", command: "sample-cli", model_access: {api_key_env: "THE_KEY", base_url_env: "THE_URL"}};
  await file("cmd/node/main.go", "package main\n\nfunc main() {}\n");
  await file("internal/host/host.go", 'package host\n\nconst note = "resampled samples"\n');
  await assert.rejects(async () => checkAgentNeutrality(root), /ENOENT/, "missing definitions must fail closed");
  await file("pkg/adapters/acpagent/agents/sample.json", JSON.stringify(definition));
  await file("pkg/adapters/acp_test.go", code('const agent = "sample"'));
  await file("pkg/adapters/testdata/agent/main.go", 'package main\n\nconst agent = "sample"\n');
  await file("pkg/adapters/acp.go", code("// sample is described by its definition file\nvar sample = 1"));
  assert.deepEqual(checkAgentNeutrality(root), {agents: ["sample"], files: 3});
  for (const body of [
    'func special(id string) bool { return id == "sample" }',
    'const message = "Run Sample CLI again"',
    "const program = `/opt/sample-cli`",
    'const variable = "THE_KEY"',
    'const variable = "THE_URL"',
  ]) {
    await file("pkg/adapters/acp.go", code(body));
    assert.throws(() => checkAgentNeutrality(root), /agent-specific code at pkg\/adapters\/acp\.go:3 /, body);
  }
  await file("pkg/adapters/acp.go", code("var sample = 1"));
  checkAgentNeutrality(root);
  await rm(join(root, "pkg/adapters/acpagent/agents/sample.json"));
  assert.throws(() => checkAgentNeutrality(root), /no agent definitions/);
});

test("this repository names no agent in its code", () => {
  const checked = checkAgentNeutrality(join(import.meta.dirname, ".."));
  assert.ok(checked.agents.includes("gemini") && checked.files > 50);
});

test("files of a session are changed only through an opened directory", async (t) => {
  const root = await mkdtemp(join(tmpdir(), "openlinker-session-files-"));
  t.after(() => rm(root, { recursive: true, force: true }));
  const sessions = join(root, "pkg/adapters/sessionsandbox");
  const file = (name, body) => writeFile(join(sessions, name), `package sessionsandbox\n\n${body}\n`);
  assert.throws(() => checkSessionFiles(root), /ENOENT/, "a missing package must fail closed");
  await mkdir(sessions, { recursive: true });
  assert.throws(() => checkSessionFiles(root), /no Go sources/);
  await file("session_test.go", "func leave(path string) { _ = os.RemoveAll(path) }");
  assert.throws(() => checkSessionFiles(root), /no Go sources/);
  const allowed = [
    "func (owned session) leave() error { return owned.directory.Remove(name) }",
    "func look(path string) bool { _, err := os.Lstat(path); return err == nil }",
    'var note = "os.RemoveAll(path)" // os.RemoveAll(path)',
    "func leave(path string) error { return syscall.Rmdir(path) }",
    "func reuse(files *os.Root) error { return files.RemoveAll(name) }",
  ];
  await file("session.go", allowed.join("\n"));
  assert.deepEqual(checkSessionFiles(root), { files: 1 });
  for (const call of ["Remove", "RemoveAll", "Chmod", "Chown", "Lchown", "Chtimes", "Truncate", "WriteFile", "Create", "CreateTemp", "MkdirTemp", "OpenFile", "Link", "Symlink"]) {
    await file("session.go", `${allowed[2]}\n\nvar change = os.${call}`);
    assert.throws(() => checkSessionFiles(root), new RegExp(`pkg/adapters/sessionsandbox/session\\.go:5 .*os\\.${call}\\b`), call);
  }
});

test("this repository changes files of a session only through an opened directory", () => {
  assert.ok(checkSessionFiles(join(import.meta.dirname, "..")).files > 10);
});

test("real isolated Go graphs reject direct, transitive, replacement, host and platform contamination", { timeout: 240_000 }, async (t) => {
  const fixture = await mkdtemp(join(tmpdir(), "openlinker-adapter-boundaries-"));
  t.after(() => rm(fixture, { recursive: true, force: true }));
  const root = join(fixture, "node");
  async function file(path, contents) {
    await mkdir(dirname(path), { recursive: true });
    await writeFile(path, contents);
  }
  const plugin = "github.com/OpenLinker-ai/openlinker-plugin";
  const cli = "github.com/OpenLinker-ai/openlinker-cli";
  const leaf = "example.invalid/leaf";
  const middle = "example.invalid/middle";
  const cobra = "github.com/spf13/cobra";
  const environment = {
    GOPROXY: `${pathToFileURL(join(fixture, "proxy")).href},off`, GOSUMDB: "off",
    GOPRIVATE: "", GONOPROXY: "none", GONOSUMDB: "none",
    GOMODCACHE: join(fixture, "mod-cache"), GOCACHE: join(fixture, "build-cache"),
    GOWORK: join(fixture, "go.work"),
  };
  // Real immutable file-proxy fixtures, not checker mocks or release replaces.
  async function module(path, requires = "") {
    const mod = `module ${path}\n\ngo 1.23.0\n${requires}\n`;
    const escaped = path.replace(/[A-Z]/g, (char) => `!${char.toLowerCase()}`);
    const prefix = `${path}@v1.0.0`;
    const archiveRoot = join(fixture, "archives", escaped);
    const proxyRoot = join(fixture, "proxy", escaped, "@v");
    await file(join(archiveRoot, prefix, "go.mod"), mod);
    await file(join(archiveRoot, prefix, "value.go"), "package value\nconst Value = 1\n");
    await file(join(proxyRoot, "v1.0.0.mod"), mod);
    await file(join(proxyRoot, "v1.0.0.info"), JSON.stringify({Version: "v1.0.0", Time: "2026-01-01T00:00:00Z"}));
    execFileSync("zip", ["-q", "-r", join(proxyRoot, "v1.0.0.zip"), prefix], { cwd: archiveRoot, timeout: 10_000 });
  }
  for (const path of [leaf, plugin, `${plugin}/nested`, cli, cobra]) await module(path);
  await module(middle, `require ${plugin} v1.0.0`);
  async function manifest(extra = "") {
    await file(join(root, "go.mod"), `module ${nodeModule}\n\ngo 1.23.0\nrequire ${leaf} v1.0.0\n${extra}\n`);
  }
  async function source(imports = `import _ "${leaf}"`) {
    await file(join(root, "pkg/adapters/value.go"), `package adapters\n${imports}\nconst Value = 1\n`);
  }
  const callers = join(root, "pkg/adapters/collabcallers/callers.go");
  const commandPath = join(root, "cmd/fixture/main.go");
  async function command(extraImport = `_ "${nodeModule}/pkg/adapters/collabcallers"`) {
    await file(commandPath, `package main\nimport (\n "${nodeModule}/pkg/adapters"\n ${extraImport}\n)\nfunc main() { _ = adapters.Value }\n`);
  }
  function download() {
    execFileSync("go", ["mod", "download", "all"], {
      cwd: root, env: {...process.env, ...environment, GOWORK: "off", GOENV: "off", GOTOOLCHAIN: "local", GOFLAGS: "-modcacherw"},
      timeout: 30_000, stdio: "pipe",
    });
  }
  const check = (targets = ["linux/amd64"]) => checkAdapterBoundaries(root, {targets, environment});
  await manifest();
  await source();
  await file(callers, "package collabcallers\n");
  await command();
  await file(join(root, "pkg/adapters/providertest/value.go"), "package providertest\nconst Value = 1\n");
  await file(join(root, "pkg/adapters/value_test.go"), `package adapters\nimport (\n "testing"\n _ "${nodeModule}/pkg/adapters/providertest"\n)\nfunc TestFixture(t *testing.T) {}\n`);
  await file(join(fixture, "unrelated-plugin/go.mod"), `module ${plugin}\n\ngo 1.23.0\n`);
  await file(join(fixture, "go.work"), "go 1.23.0\nuse (\n ./node\n ./unrelated-plugin\n)\n");
  download();
  const baseline = check();
  assert.equal(baseline.gowork, "off", "workspace Plugin must not contaminate isolated check");
  assert.equal(baseline.results.length, 4, "test-inclusive graphs retain their existing count");
  assert.equal(baseline.production_results.length, 1, "production graphs are reported separately");
  assert.equal(baseline.production_results[0].commands, 1);

  await command("");
  assert.throws(() => check(), /missing.*collabcallers/, "the production command must include the caller policy");
  await command();
  await file(callers, `package collabcallers\nimport _ "${nodeModule}/pkg/adapters"\n`);
  assert.throws(() => check(), /forbidden.*adapters/, "the policy leaf must not depend on provider execution");
  await file(callers, "package wrongpackage\n");
  assert.throws(() => check(), /collabcallers/, "the public package name is part of the contract");
  await file(callers, "package collabcallers\n");

  for (const path of [plugin, `${plugin}/nested`, cli]) {
    await manifest(`require ${path} v1.0.0`);
    download();
    assert.throws(() => check(), /forbidden module/, "unused require must still fail");
  }
  await manifest();
  download();
  check();
  await manifest(`require ${plugin} v1.0.0`);
  assert.throws(() => check(), /forbidden module/, "success/cache must not mask restored violation");

  await manifest(`require ${middle} v1.0.0`);
  download();
  assert.throws(() => check(), /forbidden module/, "indirect edge must fail without a Plugin import");
  await manifest(`replace ${leaf} v1.0.0 => ../unrelated-plugin`);
  assert.throws(() => check(), /replacements/);

  await manifest();
  await file(join(root, "internal/host/host.go"), "package host\nconst Value = 1\n");
  await source(`import _ "${nodeModule}/internal/host"`);
  assert.throws(() => check(), /forbidden package/);
  await manifest(`require ${cobra} v1.0.0`);
  await source(`import _ "${cobra}"`);
  download();
  assert.throws(() => check(), /forbidden package/);

  await manifest();
  await source();
  await file(join(root, "pkg/adapters/platform_windows.go"), `package adapters\nimport _ "${nodeModule}/internal/host"\n`);
  check(["linux/amd64"]);
  assert.throws(() => check(["windows/amd64"]), /forbidden package/);
  await rm(join(root, "pkg/adapters/platform_windows.go"));
  await file(join(root, "pkg/adapters/platform_cgo.go"), `//go:build cgo\n\npackage adapters\nimport _ "${nodeModule}/internal/host"\n`);
  assert.throws(() => check(), /forbidden package/, "cgo consumers must not escape the library boundary");
  await rm(join(root, "pkg/adapters/platform_cgo.go"));

  // Legal testing/providertest imports in _test.go must not fail a production
  // graph. Only reachable production dependencies are rejected, without -test.
  await command(' _ "testing"');
  assert.throws(() => check(), /forbidden production package: testing/, "direct testing import must not enter the command");
  await command();
  check();
  await file(join(root, "internal/testbridge/bridge.go"), `package testbridge\nimport _ "${nodeModule}/pkg/adapters/providertest"\n`);
  await command(` _ "${nodeModule}/internal/testbridge"`);
  assert.throws(() => check(), /forbidden production package: .*\/pkg\/adapters\/providertest/, "indirect test helper import must not enter the command");
  await command();
  check();

  await rm(commandPath);
  assert.throws(() => check(), /empty Go JSON|no production command packages/, "missing command graph must fail closed");
  await file(commandPath, "package command\n");
  assert.throws(() => check(), /no production command packages/, "a library under cmd is not a production entrypoint");
  await command();
  const targets = ["linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64", "windows/amd64", "windows/arm64"];
  const recovered = check(targets);
  assert.equal(recovered.results.length, 24, "production checks must not change the original 24 graphs");
  assert.equal(recovered.production_results.length, 6);
  assert.deepEqual(recovered.production_results.map((result) => result.target), targets);
  for (const result of recovered.production_results) {
    assert.equal(result.cgo_enabled, "0");
    assert.equal(result.scope, "./cmd/...");
    assert.equal(result.commands, 1);
    assert.ok(result.packages > 0);
  }

  await file(commandPath, "package main\nfunc main() {}\n");
  await rm(join(root, "pkg/adapters/value_test.go"));
  await rm(join(root, "pkg/adapters/providertest"), { recursive: true, force: true });
  await rm(join(root, "pkg/adapters/value.go"));
  await rm(join(root, "pkg/adapters/collabcallers"), { recursive: true });
  assert.throws(() => check(), /no adapter packages|empty Go JSON/);
  await rmdir(join(root, "pkg/adapters"));
  assert.throws(() => check(), /ENOENT/);
});
