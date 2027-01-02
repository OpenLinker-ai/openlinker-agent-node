#!/usr/bin/env node
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { existsSync, readFileSync, readdirSync, statSync } from "node:fs";
import { resolve, join, sep } from "node:path";
import { pathToFileURL } from "node:url";

export const nodeModule = "github.com/OpenLinker-ai/openlinker-agent-node";
const forbiddenModules = ["github.com/OpenLinker-ai/openlinker-plugin", "github.com/OpenLinker-ai/openlinker-cli"];
const leafForbidden = [...forbiddenModules, `${nodeModule}/internal`, `${nodeModule}/cmd`, "github.com/spf13/cobra"];
const callerPolicy = `${nodeModule}/pkg/adapters/collabcallers`;
const productionForbidden = ["testing", `${nodeModule}/pkg/adapters/providertest`];
const serviceHostScope = "./internal/servicehost/...";
const serviceHostForbidden = ["github.com/OpenLinker-ai/openlinker-go", `${nodeModule}/internal/agentnode`, `${nodeModule}/cmd`];
const platforms = ["linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64", "windows/amd64", "windows/arm64"];
const within = (value, prefix) => value === prefix || value.startsWith(`${prefix}/`);
const agentDefinitions = "pkg/adapters/acpagent/agents";
const sourceDirectories = ["cmd", "internal", "pkg"];
const sessionStorage = "pkg/adapters/sessionsandbox";
const changesByPath = /\bos\.(?:Remove(?:All)?|Chmod|L?[Cc]hown|Chtimes|Truncate|WriteFile|Create(?:Temp)?|MkdirTemp|OpenFile|Link|Symlink)\b/;
const goTokens = /\/\/[^\n]*|\/\*[\s\S]*?\*\/|'(?:\\.|[^'\\\n])+'|"((?:\\.|[^"\\\n])*)"|`([^`]*)`/g;

// go list emits a stream of JSON objects, not an array. Parse structurally so
// escaped braces in values cannot truncate an object or hide a following one.
export function jsonObjects(text) {
  const objects = [];
  let start = -1, depth = 0, quoted = false, escaped = false;
  for (let i = 0; i < text.length; i++) {
    const ch = text[i];
    if (start === -1) {
      if (/\s/.test(ch)) continue;
      assert.equal(ch, "{", "invalid Go JSON stream");
      start = i;
    }
    if (quoted) {
      if (escaped) escaped = false;
      else if (ch === "\\") escaped = true;
      else if (ch === '"') quoted = false;
    } else if (ch === '"') quoted = true;
    else if (ch === "{") depth++;
    else if (ch === "}" && --depth === 0) {
      objects.push(JSON.parse(text.slice(start, i + 1)));
      start = -1;
    }
  }
  assert.equal(start, -1, "truncated Go JSON stream");
  assert.ok(objects.length > 0, "empty Go JSON stream");
  return objects;
}

export function goStrings(source) {
  return [...source.matchAll(goTokens)].filter((token) => token[1] !== undefined || token[2] !== undefined)
    .map((token) => ({ line: source.slice(0, token.index).split("\n").length, text: token[1] ?? token[2] }));
}

const mentions = (text, name) => {
  const quoted = name.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  return new RegExp(`(?<![a-z0-9])${quoted}(?![a-z0-9])`, "i").test(text);
};

export function checkAgentNeutrality(root) {
  const definitions = join(root, agentDefinitions);
  const agents = readdirSync(definitions).filter((file) => file.endsWith(".json")).map((file) => JSON.parse(readFileSync(join(definitions, file), "utf8")));
  assert.ok(agents.length > 0, "no agent definitions");
  const names = agents.flatMap((agent) => [agent.id, agent.name, agent.command, agent.model_access?.api_key_env, agent.model_access?.base_url_env]).filter(Boolean);
  const sources = sourceDirectories.flatMap((directory) => readdirSync(join(root, directory), { recursive: true }).map((path) => join(directory, path)))
    .filter((path) => path.endsWith(".go") && !path.endsWith("_test.go") && !path.split(sep).includes("testdata"));
  assert.ok(sources.length > 0, "no Go sources");
  for (const path of sources) {
    for (const { line, text } of goStrings(readFileSync(join(root, path), "utf8"))) {
      const name = names.find((candidate) => mentions(text, candidate));
      assert.ok(name === undefined, `agent-specific code at ${path}:${line} (${name?.toLowerCase()}): describe agents in ${agentDefinitions} instead`);
    }
  }
  return { agents: agents.map((agent) => agent.id), files: sources.length };
}

const goCode = (source) => source.replace(goTokens, (token) => token.replace(/[^\n]/g, " "));

export function checkSessionFiles(root) {
  const sources = readdirSync(join(root, sessionStorage)).filter((file) => file.endsWith(".go") && !file.endsWith("_test.go"));
  assert.ok(sources.length > 0, "no Go sources");
  for (const file of sources) {
    goCode(readFileSync(join(root, sessionStorage, file), "utf8")).split("\n").forEach((line, index) => {
      const change = changesByPath.exec(line)?.[0];
      assert.ok(change === undefined, `${sessionStorage}/${file}:${index + 1} uses ${change}: change files of a session only through its opened directory (os.Root), because something else may have taken its path`);
    });
  }
  return { files: sources.length };
}

function rejectModule(value) {
  assert.ok(typeof value === "string" && value.length > 0, "missing module path");
  const path = value.split("@")[0];
  assert.ok(!forbiddenModules.some((prefix) => within(path, prefix)), `forbidden module: ${path}`);
}

export function checkAdapterBoundaries(root, { targets = platforms, environment = {}, requireServiceHost = false } = {}) {
  assert.ok(statSync(join(root, "pkg/adapters")).isDirectory(), "missing adapter directory");
  const hasServiceHost = existsSync(join(root, "internal/servicehost"));
  assert.ok(hasServiceHost || !requireServiceHost, "missing service host directory");
  assert.ok(targets.length > 0 && targets.every((target) => platforms.includes(target)), "invalid target selection");
  const env = { ...process.env, ...environment, GOWORK: "off", GOENV: "off", GOFLAGS: "", GOTOOLCHAIN: "local" };
  const go = (args, extra = {}) => execFileSync("go", args, {
    cwd: root, env: { ...env, ...extra }, encoding: "utf8", timeout: 120_000,
    maxBuffer: 64 * 1024 * 1024, stdio: ["ignore", "pipe", "pipe"],
  });
  const manifest = JSON.parse(go(["mod", "edit", "-json"]));
  assert.equal(manifest.Module?.Path, nodeModule, "unexpected Node module identity");
  assert.equal(manifest.Replace?.length ?? 0, 0, "release manifest must not contain replacements");
  for (const entry of manifest.Require ?? []) rejectModule(entry.Path);

  const graph = go(["mod", "graph"]).trim();
  assert.ok(graph, "empty module graph");
  for (const row of graph.split(/\r?\n/)) {
    const pair = row.trim().split(/\s+/);
    assert.equal(pair.length, 2, "invalid module graph edge");
    pair.forEach(rejectModule);
  }
  const modules = jsonObjects(go(["list", "-m", "-mod=readonly", "-json", "all"]));
  assert.ok(modules.some((entry) => entry.Path === nodeModule && entry.Main), "missing main module in build list");
  for (const entry of modules) {
    assert.ok(!entry.Error, `module resolution error: ${entry.Path}`);
    assert.ok(!entry.Replace, `resolved replacement: ${entry.Path}`);
    rejectModule(entry.Path);
  }

  const results = [];
  const productionResults = [];
  const serviceHostResults = [];
  for (const target of targets) {
    const [GOOS, GOARCH] = target.split("/");
    // Public library consumers (and race tests) may enable cgo even though
    // shipped binaries disable it. Both selections must obey the same boundary.
    for (const CGO_ENABLED of ["0", "1"]) {
      const platform = { GOOS, GOARCH, CGO_ENABLED };
      for (const [pattern, denied] of [["./pkg/adapters/...", leafForbidden], ["./...", forbiddenModules]]) {
        const packages = jsonObjects(go(["list", "-deps", "-test", "-mod=readonly", "-json", pattern], platform));
        assert.ok(packages.some((entry) => within(entry.ImportPath ?? "", `${nodeModule}/pkg/adapters`)), "no adapter packages resolved");
        for (const entry of packages) {
          assert.ok(!entry.Error && !entry.DepsErrors?.length && !entry.Incomplete, `unresolved package: ${entry.ImportPath}`);
          assert.ok(typeof entry.ImportPath === "string", "missing package identity");
          assert.ok(!denied.some((prefix) => within(entry.ImportPath, prefix)), `forbidden package: ${entry.ImportPath}`);
          if (entry.Module) rejectModule(entry.Module.Path);
          if (entry.ImportPath === callerPolicy) {
            assert.equal(entry.Name, "collabcallers", "invalid collabcallers package name");
            assert.ok(!entry.Deps?.includes(`${nodeModule}/pkg/adapters`), "forbidden collabcallers dependency on pkg/adapters");
          }
        }
        results.push({ target, cgo_enabled: CGO_ENABLED, scope: pattern, packages: packages.length });
      }
      if (hasServiceHost) {
        const hostPackages = jsonObjects(go(["list", "-deps", "-test", "-mod=readonly", "-json", serviceHostScope], platform));
        for (const entry of hostPackages) {
          assert.ok(!entry.Error && !entry.DepsErrors?.length && !entry.Incomplete, `unresolved service host package: ${entry.ImportPath}`);
          assert.ok(typeof entry.ImportPath === "string" && entry.ImportPath.length > 0, "missing service host package identity");
          const importPath = entry.ImportPath.split(" ")[0];
          assert.ok(!serviceHostForbidden.some((prefix) => within(importPath, prefix)), `forbidden service host package: ${importPath}`);
        }
        serviceHostResults.push({ target, cgo_enabled: CGO_ENABLED, scope: serviceHostScope, packages: hostPackages.length });
      }
    }
    // Test helpers may legitimately appear in the test-inclusive library graphs
    // above, but must never enter the transitive dependencies of shipped cmds.
    const pattern = "./cmd/...";
    const packages = jsonObjects(go(["list", "-deps", "-mod=readonly", "-json", pattern], { GOOS, GOARCH, CGO_ENABLED: "0" }));
    const commands = packages.filter((entry) => !entry.DepOnly && entry.Name === "main" && within(entry.ImportPath ?? "", `${nodeModule}/cmd`));
    assert.ok(commands.length > 0, "no production command packages resolved");
    for (const entry of packages) {
      assert.ok(!entry.Error && !entry.DepsErrors?.length && !entry.Incomplete, `unresolved production package: ${entry.ImportPath}`);
      assert.ok(typeof entry.ImportPath === "string" && entry.ImportPath.length > 0, "missing production package identity");
      assert.ok(!productionForbidden.some((prefix) => within(entry.ImportPath, prefix)), `forbidden production package: ${entry.ImportPath}`);
      if (entry.Module) rejectModule(entry.Module.Path);
    }
    assert.ok(packages.some((entry) => entry.ImportPath === callerPolicy), "missing collabcallers in production command graph");
    productionResults.push({ target, cgo_enabled: "0", scope: pattern, packages: packages.length, commands: commands.length });
  }
  return {
    scope: "isolated_module_graph_and_packages", gowork: "off", modules: modules.length, results,
    production_results: productionResults, service_host_results: serviceHostResults,
  };
}

if (process.argv[1] && import.meta.url === pathToFileURL(resolve(process.argv[1])).href) {
  try {
    assert.equal(process.argv.length, 2, "usage: node scripts/check-adapter-boundaries.mjs");
    const root = resolve(import.meta.dirname, "..");
    console.log(JSON.stringify({ agent_neutrality: checkAgentNeutrality(root), session_files: checkSessionFiles(root), ...checkAdapterBoundaries(root, { requireServiceHost: true }) }, null, 2));
  } catch (error) {
    // No environment or source payload is printed on diagnostic failures.
    console.error(`Adapter boundary check failed (${error.name}): ${error.message}`);
    process.exitCode = 1;
  }
}
