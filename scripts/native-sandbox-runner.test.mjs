import { test } from 'node:test';
import assert from 'node:assert/strict';
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { quotedArgv, hardenMacCommand, linuxCommand, verifyRuntime } from '../pkg/adapters/sessionsandbox/runner.mjs';

test('an external runtime must resolve the patched dependency from its own policy module', t => {
  const root = mkdtempSync(join(tmpdir(), 'srt-deps-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const entry = join(root, 'dist', 'cli.js');
  const setPackage = (dir, name, version) => {
    mkdirSync(dir, { recursive: true });
    writeFileSync(join(dir, 'package.json'), JSON.stringify({ name, version }));
  };
  setPackage(root, '@anthropic-ai/sandbox-runtime', '0.0.77');
  setPackage(join(root, 'node_modules', 'zod'), 'zod', '4.6.7');
  assert.doesNotThrow(() => verifyRuntime(entry));
  const other = join(root, 'other');
  setPackage(other, '@anthropic-ai/sandbox-runtime', '0.0.77');
  setPackage(join(other, 'dist', 'sandbox', 'node_modules', 'zod'), 'zod', '3.25.76');
  assert.throws(() => verifyRuntime(join(other, 'dist', 'cli.js')), /Zod/);
  setPackage(root, '@anthropic-ai/sandbox-runtime', '0.0.76');
  assert.throws(() => verifyRuntime(entry), /runtime version/);
});

const quote = args => args.map(s => `'${s.replaceAll("'", `'"'"'`)}'`).join(' ');
test('generated argv preserves quotes, newlines and shell-looking bytes without evaluation', () => {
  const args = ['env','A=value','/usr/bin/sandbox-exec','-p','(version 1)\n(deny default)', '/bin/bash','-c', `printf '%s' '$(touch INJECTED)' "a ! b"`, '', "x\ny"];
  assert.deepEqual(quotedArgv(quote(args)),args);
  for (const value of ['env x; touch bad','env $(id)', 'env "$HOME"', "env 'unclosed", 'env x\ny']) {
    assert.throws(()=>quotedArgv(value));
  }
});
test('Linux decodes outer argv without a host shell and requires isolated namespaces', () => {
  const args = ['/usr/bin/bwrap','--new-session','--die-with-parent','--unshare-net','--unshare-pid','--unshare-user',
    '--ro-bind',"/tmp/a'b", "/tmp/a'b", '--proc','/proc','--','/bin/bash','-c',`printf '%s' '$(touch INJECTED)'`];
  assert.deepEqual(linuxCommand(quote(args)),args);
  assert.throws(()=>linuxCommand(quote(args)+'; touch INJECTED'));
  assert.throws(()=>linuxCommand(quote(['/bin/bash','-c','echo bypass'])));
  for(const flag of ['--new-session','--die-with-parent','--unshare-net','--unshare-pid','--unshare-user','--proc']) {
    assert.throws(()=>linuxCommand(quote(args.filter(v=>v!==flag))));
  }
  assert.throws(()=>linuxCommand(quote([...args.slice(0,2),'--share-net',...args.slice(2)])));
});
test('macOS adds IPC denials and symlink metadata to one original Seatbelt profile',()=>{
  const original='(version 1)\n(deny default)\n(allow process-exec)';
  const argv=hardenMacCommand(quote(['env','HTTP_PROXY=http://127.0.0.1:123','/usr/bin/sandbox-exec','-p',original,'/bin/bash','-c','echo ok']));
  assert.equal(argv[0],'/usr/bin/env');
  assert.ok(argv[4].startsWith(original));
  assert.match(argv[4],/\(deny user-preference-read\)/);
  assert.match(argv[4],/\(deny ipc-posix-shm\)/);
  assert.match(argv[4],/com\.apple\.securityd\.xpc/);
  assert.match(argv[4],/\(allow file-read-metadata \(vnode-type SYMLINK\)\)/);
  assert.equal(argv.filter(v=>v==='/usr/bin/sandbox-exec').length,1);
  assert.deepEqual(argv.slice(5),['/bin/bash','-c','echo ok']);
  assert.throws(()=>hardenMacCommand('echo bypass'));
});
