import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { copyFileSync, mkdirSync, mkdtempSync, realpathSync, rmSync, writeFileSync } from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';

function fixture(t) {
  const root = realpathSync(mkdtempSync(path.join(os.tmpdir(), 'breaking-point-')));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const tool = path.join(root, 'tools/stress-test');
  mkdirSync(tool, { recursive: true });
  const script = path.join(tool, 'find-breaking-point.mjs');
  copyFileSync(new URL('./find-breaking-point.mjs', import.meta.url), script);
  // Stop at authentication to verify CLI selection without sending load.
  writeFileSync(path.join(tool, 'app.mjs'), `
    export function summarize() {}
    export function walletRecord() {}
    export class ClientSession {
      constructor(...args) { this.args = args; }
      async token() { throw new Error(JSON.stringify(this.args)); }
    }
  `);
  const origin = 'http://demo.example.test:8088';
  for (const [dir, id] of [[tool, 'bundled'], [path.join(root, '.local/demo-seed-fraud-ec2'), 'ec2']]) {
    mkdirSync(path.join(dir, 'client-keys/wallet-api'), { recursive: true });
    writeFileSync(path.join(dir, 'state.json'), JSON.stringify({ target: { origin }, tenants: {
      'wallet-api': { tenant_id: `${id}-tenant`, client_id: `${id}-client` },
    } }));
  }
  return { root, origin, run: (...args) => spawnSync(process.execPath, [script, ...args], { encoding: 'utf8', timeout: 5000 }) };
}

test('--prod selects the EC2 state, wallet key directory, and saved origin', t => {
  const { root, origin, run } = fixture(t);
  const result = run('--prod');
  assert.match(result.stdout, /Target=http:\/\/demo\.example\.test:8088/);
  assert.ok(result.stderr.includes(JSON.stringify([origin, 'ec2-tenant', 'ec2-client',
    path.join(root, '.local/demo-seed-fraud-ec2/client-keys/wallet-api')])));
});

test('without --prod the bundled credentials and local target are unchanged', t => {
  const { root, run } = fixture(t);
  const result = run();
  assert.ok(result.stderr.includes(JSON.stringify(['http://localhost:8098', 'bundled-tenant', 'bundled-client',
    path.join(root, 'tools/stress-test/client-keys/wallet-api')])));
});

test('--prod never falls back to bundled credentials if EC2 state is missing', t => {
  const { root, run } = fixture(t);
  rmSync(path.join(root, '.local/demo-seed-fraud-ec2/state.json'));
  const result = run('--prod');
  assert.equal(result.status, 1);
  assert.match(result.stderr, /demo-seed-fraud-ec2\/state\.json/);
  assert.doesNotMatch(result.stderr, /bundled-client/);
});

test('--prod honors an explicit --target', t => {
  const { run } = fixture(t);
  const result = run('--prod', '--target', 'https://another.example.test/');
  assert.match(result.stderr, /\["https:\/\/another\.example\.test","ec2-tenant","ec2-client"/);
});
