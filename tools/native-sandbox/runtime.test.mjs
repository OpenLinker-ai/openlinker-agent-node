import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import { test } from 'node:test';
import { SandboxRuntimeConfigSchema } from '@anthropic-ai/sandbox-runtime';
import { ZodType } from 'zod';

const require = createRequire(import.meta.url);
const runtime = require('@anthropic-ai/sandbox-runtime/package.json');
const fromRuntime = createRequire(require.resolve('@anthropic-ai/sandbox-runtime'));

test('the locked runtime resolves a single patched Zod', () => {
  const { packages } = JSON.parse(readFileSync(new URL('package-lock.json', import.meta.url)));
  const entries = Object.keys(packages).filter(key => key.endsWith('/node_modules/zod') || key === 'node_modules/zod');
  assert.deepEqual(entries, ['node_modules/zod']);
  const { version } = fromRuntime('zod/package.json');
  assert.equal(version, packages[entries[0]].version);
  assert.equal(fromRuntime.resolve('zod'), require.resolve('zod'));
  assert.match(version, /^4\.\d+\.\d+$/);
  const [, minor, patch] = version.split('.').map(Number);
  assert.ok(minor > 6 || (minor === 6 && patch >= 6), 'GHSA-mrhx-c7xc-m3w5 requires Zod 4.6.6 or later');
  assert.ok(SandboxRuntimeConfigSchema instanceof ZodType, 'policy must use the patched Zod 4 implementation');
  const manifest = require('./package.json');
  assert.equal(manifest.overrides[`@anthropic-ai/sandbox-runtime@${runtime.version}`].zod, version);
});

test('the installed runtime preserves the restricted policy and rejects invalid field types', () => {
  const policy = {
    filesystem: { denyRead: ['/'], allowRead: ['/opt/bin'], allowWrite: ['/state'], denyWrite: ['/dev/tty'] },
    network: {
      allowedDomains: ['api.example.com:443'], deniedDomains: [], strictAllowlist: true,
      allowLocalBinding: false, allowAllUnixSockets: false, allowUnixSockets: [],
      deniedResolvedAddresses: ['127.0.0.0/8', '::1/128'],
    },
    enableWeakerNestedSandbox: false,
    enableWeakerNetworkIsolation: false,
    allowAppleEvents: false,
  };
  assert.deepEqual(SandboxRuntimeConfigSchema.parse(policy), policy);
  for (const invalid of [
    { network: { ...policy.network, strictAllowlist: 'yes' } },
    { filesystem: { ...policy.filesystem, allowWrite: [false] } },
    { enableWeakerNetworkIsolation: 'false' },
  ]) {
    assert.equal(SandboxRuntimeConfigSchema.safeParse({ ...policy, ...invalid }).success, false);
  }
});
