import test from 'node:test';
import assert from 'node:assert/strict';
import { chmodSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { spawnSync } from 'node:child_process';
import { hostReviewerPaths, reviewerEnvironment, startHostReviewer } from './setup-postgres-reviewer.mjs';

test('reviewer environment targets the configured shared local database and signer', () => {
  const values = reviewerEnvironment('/fixture', { ADAPTATION_POSTGRES_PORT: '15433', ADAPTATION_DATA_MODEL_PORT: '18080' }, { PLATFORM_AUTH_SIGNING_KEY_ID: 'review-key' });
  assert.equal(values.DATABASE_URL, 'postgres://fraud:fraud@127.0.0.1:15433/fraud?sslmode=disable');
  assert.equal(values.DATA_MODEL_SERVICE_URL, 'http://127.0.0.1:18080');
  assert.equal(values.PLATFORM_AUTH_SERVICE_ID, 'adaptation-review');
  assert.equal(values.PLATFORM_AUTH_SIGNING_KEY_FILE, '/fixture/.local/auth-provider/adaptation-review-private.pem');
  assert.throws(() => reviewerEnvironment('/fixture', { ADAPTATION_POSTGRES_PORT: '0' }, { PLATFORM_AUTH_SIGNING_KEY_ID: 'x' }), /port/);
  assert.throws(() => reviewerEnvironment('/fixture', {}, {}), /signing key ID/);
});

test('host reviewer Compose overlay only publishes loopback ports', () => {
  const result = spawnSync('docker', ['compose', '-f', 'docker-compose.yml', '-f', 'docker-compose.gateway.yml',
    '-f', 'docker-compose.adaptation-review-host.yml', 'config', '--no-env-resolution', '--format', 'json'], {
    encoding: 'utf8', env: { ...process.env, ADAPTATION_POSTGRES_PORT: '5433', ADAPTATION_DATA_MODEL_PORT: '8080' },
  });
  assert.equal(result.status, 0, result.stderr);
  const services = JSON.parse(result.stdout).services;
  for (const [service, published, target] of [['postgres', '5433', 5432], ['data-model-service', '8080', 8080]]) {
    assert.deepEqual(services[service].ports.map(p => [p.host_ip, String(p.published), p.target]), [['127.0.0.1', published, target]]);
  }
});

test('setup starts a detached host reviewer and refuses a conflicting existing instance', { skip: process.platform === 'win32' }, async t => {
  const root = mkdtempSync(path.join(tmpdir(), 'postgres-reviewer-'));
  const worker = path.join(root, 'backend/decision-engine-service/tools/adaptation-review');
  const python = path.join(worker, '.venv/bin/python');
  const artifacts = path.join(root, 'artifacts');
  const status = path.join(artifacts, 'services', (await import('node:os')).hostname(), 'status.json');
  mkdirSync(path.dirname(python), { recursive: true });
  mkdirSync(path.dirname(status), { recursive: true });
  assert.throws(() => hostReviewerPaths(root), /config.local.json and .venv/);
  writeFileSync(path.join(worker, 'config.local.json'), JSON.stringify({ artifact_directory: artifacts, codex_home: root, codex_command: ['/fixture/codex'] }));
  writeFileSync(python, `#!${process.execPath}
const fs = require('fs');
const args = process.argv.slice(2);
if (args.includes('--check') || args.includes('--healthcheck')) process.exit(0);
if (args[0] === '-c') {
  if (args[1].includes('process_iter')) console.log(process.env.FAKE_REVIEWERS || '[]');
  else if (process.env.FAKE_NO_CONNECTION) process.exit(1);
  process.exit(0);
}
fs.writeFileSync(process.env.FAKE_STATUS_FILE, JSON.stringify({pid: process.pid}));
setInterval(() => {}, 1000);
`);
  chmodSync(python, 0o755);
  const old = { CODEX_API_KEY: process.env.CODEX_API_KEY, FAKE_STATUS_FILE: process.env.FAKE_STATUS_FILE, FAKE_REVIEWERS: process.env.FAKE_REVIEWERS, FAKE_NO_CONNECTION: process.env.FAKE_NO_CONNECTION };
  process.env.CODEX_API_KEY = 'test-only';
  process.env.FAKE_STATUS_FILE = status;
  t.after(() => {
    if (existsSync(status)) {
      try { process.kill(JSON.parse(readFileSync(status, 'utf8')).pid, 'SIGTERM'); } catch (error) { if (error.code !== 'ESRCH') throw error; }
    }
    for (const [key, value] of Object.entries(old)) {
      if (value === undefined) delete process.env[key]; else process.env[key] = value;
    }
    rmSync(root, { recursive: true, force: true });
  });
  const options = { root, config: {}, parse: () => ({ PLATFORM_AUTH_SIGNING_KEY_ID: 'test-key' }) };
  process.env.FAKE_NO_CONNECTION = '1';
  await assert.rejects(startHostReviewer(options), /cannot reach/);
  delete process.env.FAKE_NO_CONNECTION;
  process.env.FAKE_REVIEWERS = '[{"pid":123,"matches":false}]';
  await assert.rejects(startHostReviewer(options), /different settings/);
  process.env.FAKE_REVIEWERS = JSON.stringify([{ pid: process.pid, matches: true }]);
  await startHostReviewer(options);
  assert.equal(existsSync(status), false, 'a matching reviewer must not spawn another process');
  delete process.env.FAKE_REVIEWERS;
  await startHostReviewer(options);
  const env = JSON.parse(readFileSync(path.join(root, '.local/postgres-dev/adaptation-review.env.json'), 'utf8'));
  assert.match(env.DATABASE_URL, /127\.0\.0\.1:5433\/fraud/);
  assert.ok(JSON.parse(readFileSync(status, 'utf8')).pid > 0);
});
