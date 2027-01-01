import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtemp, mkdir, writeFile, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { pathToFileURL } from "node:url";
import test from "node:test";
import { checkAdapterBoundaries, nodeModule } from "./check-adapter-boundaries.mjs";

test("the service host stays outside the SDK, the Node host and the public leaves", { timeout: 240_000 }, async (t) => {
  const fixture = await mkdtemp(join(tmpdir(), "openlinker-service-host-boundaries-"));
  t.after(() => rm(fixture, { recursive: true, force: true }));
  const root = join(fixture, "node");
  const sdk = "github.com/OpenLinker-ai/openlinker-go";
  const leaf = "example.invalid/leaf";
  const environment = {
    GOPROXY: `${pathToFileURL(join(fixture, "proxy")).href},off`, GOSUMDB: "off",
    GOPRIVATE: "", GONOPROXY: "none", GONOSUMDB: "none",
    GOMODCACHE: join(fixture, "mod-cache"), GOCACHE: join(fixture, "build-cache"),
  };
  async function file(path, contents) {
    await mkdir(dirname(path), { recursive: true });
    await writeFile(path, contents);
  }
  async function module(path) {
    const mod = `module ${path}\n\ngo 1.23.0\n`;
    const escaped = path.replace(/[A-Z]/g, (char) => `!${char.toLowerCase()}`);
    const prefix = `${path}@v1.0.0`;
    const archiveRoot = join(fixture, "archives", escaped);
    const proxyRoot = join(fixture, "proxy", escaped, "@v");
    await file(join(archiveRoot, prefix, "go.mod"), mod);
    await file(join(archiveRoot, prefix, "value.go"), "package value\nconst Value = 1\n");
    await file(join(proxyRoot, "v1.0.0.mod"), mod);
    await file(join(proxyRoot, "v1.0.0.info"), JSON.stringify({ Version: "v1.0.0", Time: "2026-01-01T00:00:00Z" }));
    execFileSync("zip", ["-q", "-r", join(proxyRoot, "v1.0.0.zip"), prefix], { cwd: archiveRoot, timeout: 10_000 });
  }
  for (const path of [leaf, sdk]) await module(path);
  await file(join(root, "go.mod"), `module ${nodeModule}\n\ngo 1.23.0\nrequire ${leaf} v1.0.0\nrequire ${sdk} v1.0.0\n`);
  await file(join(root, "pkg/adapters/value.go"), `package adapters\nimport _ "${leaf}"\nconst Value = 1\n`);
  await file(join(root, "pkg/adapters/appfiles/value.go"), "package appfiles\nconst Value = 1\n");
  await file(join(root, "internal/agentnode/node.go"), `package agentnode\nimport _ "${sdk}"\nconst Value = 1\n`);
  await file(join(root, "internal/agentnode/policy/policy.go"), "package policy\nconst Value = 1\n");
  const commandPath = join(root, "cmd/fixture/main.go");
  await file(commandPath, `package main\nimport (\n _ "${nodeModule}/internal/agentnode"\n "${nodeModule}/internal/servicehost"\n _ "${sdk}"\n)\nfunc main() { _ = servicehost.Value }\n`);
  const servicePath = join(root, "internal/servicehost/host.go");
  async function serviceHost(imports = `import _ "${nodeModule}/pkg/adapters/appfiles"`) {
    await file(servicePath, `package servicehost\n${imports}\nconst Value = 1\n`);
  }
  await serviceHost();
  execFileSync("go", ["mod", "download", "all"], {
    cwd: root, env: { ...process.env, ...environment, GOWORK: "off", GOENV: "off", GOTOOLCHAIN: "local", GOFLAGS: "-modcacherw" },
    timeout: 30_000, stdio: "pipe",
  });
  const check = (targets = ["linux/amd64"]) => checkAdapterBoundaries(root, { targets, environment });

  const baseline = check();
  assert.equal(baseline.results.length, 4, "the service host check must not change the library graphs");
  assert.equal(baseline.production_results.length, 1);
  assert.equal(baseline.service_host_results.length, 2);
  assert.deepEqual(baseline.service_host_results.map((result) => result.cgo_enabled), ["0", "1"]);
  for (const result of baseline.service_host_results) {
    assert.equal(result.scope, "./internal/servicehost/...");
    assert.ok(result.packages > 0);
  }

  await serviceHost(`import _ "${sdk}"`);
  assert.throws(() => check(), /forbidden service host package: github\.com\/OpenLinker-ai\/openlinker-go/, "the service host must not reach the SDK store or Worker");
  await serviceHost(`import _ "${nodeModule}/internal/agentnode/policy"`);
  assert.throws(() => check(), /forbidden service host package: .*\/internal\/agentnode\/policy/, "the service host must not reach the Node host");
  await serviceHost(`import _ "${nodeModule}/internal/agentnode"`);
  assert.throws(() => check(), /forbidden service host package/, "the Node host must not carry the SDK into the service host");
  await serviceHost();
  check();

  await file(join(root, "internal/servicehost/store_windows.go"), `package servicehost\nimport _ "${sdk}"\n`);
  check(["linux/amd64", "darwin/arm64"]);
  assert.throws(() => check(["windows/amd64"]), /forbidden service host package/, "a platform file must obey the same rule");
  await rm(join(root, "internal/servicehost/store_windows.go"));

  await file(join(root, "internal/servicehost/store_cgo.go"), `//go:build cgo\n\npackage servicehost\nimport _ "${sdk}"\n`);
  assert.throws(() => check(), /forbidden service host package/, "a file built only with cgo must obey the same rule");
  await rm(join(root, "internal/servicehost/store_cgo.go"));
  await file(join(root, "internal/servicehost/store_nocgo.go"), `//go:build !cgo\n\npackage servicehost\nimport _ "${sdk}"\n`);
  assert.throws(() => check(), /forbidden service host package/, "a file built only without cgo must obey the same rule");
  await rm(join(root, "internal/servicehost/store_nocgo.go"));

  await file(join(root, "internal/servicehost/host_test.go"), `package servicehost\nimport (\n "testing"\n _ "${sdk}"\n)\nfunc TestFixture(t *testing.T) {}\n`);
  assert.throws(() => check(), /forbidden service host package/, "service host tests must not open the SDK store either");
  await rm(join(root, "internal/servicehost/host_test.go"));

  await file(join(root, "pkg/adapters/value.go"), `package adapters\nimport _ "${nodeModule}/internal/servicehost"\nconst Value = 1\n`);
  assert.throws(() => check(), /forbidden package: .*\/internal\/servicehost/, "public leaves must not import the service host");
  await file(join(root, "pkg/adapters/value.go"), `package adapters\nimport _ "${leaf}"\nconst Value = 1\n`);
  const all = ["linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64", "windows/amd64", "windows/arm64"];
  const recovered = check(all);
  assert.deepEqual(recovered.service_host_results.map((result) => `${result.target}/${result.cgo_enabled}`), all.flatMap((target) => [`${target}/0`, `${target}/1`]));

  await rm(join(root, "internal/servicehost"), { recursive: true, force: true });
  await file(commandPath, `package main\nimport _ "${nodeModule}/internal/agentnode"\nfunc main() {}\n`);
  assert.equal(check().service_host_results.length, 0, "a module without a service host keeps passing");
  assert.throws(
    () => checkAdapterBoundaries(root, { targets: ["linux/amd64"], environment, requireServiceHost: true }),
    /missing service host/,
    "the release check must fail when the service host disappears",
  );
});
