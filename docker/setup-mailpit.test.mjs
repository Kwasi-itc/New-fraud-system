import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdtempSync, mkdirSync, writeFileSync, readFileSync, rmSync, statSync } from 'node:fs';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { spawnSync } from 'node:child_process';
import { prepareMailpit, readEnv } from './setup-mailpit.mjs';

function fixture(t, ec2 = false) {
  const root = mkdtempSync(path.join(tmpdir(), 'mailpit-setup-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const directory = path.join(root, '.local', ec2 ? 'capture-test' : 'postgres-dev');
  mkdirSync(directory, { recursive: true });
  writeFileSync(path.join(directory, 'compose.env'), `COMPOSE_PROJECT_NAME=capture-test\nCOMPOSE_PROFILES=local-idp,screening-worker\nGATEWAY_PUBLIC_ORIGIN=http://192.0.2.10:8088\nDATABASE_URL=postgres://test:test@database:5432/fraud\nRDS_HOST=database\nRDS_DATABASE=fraud\nRDS_USER=test\nRDS_PASSWORD=test\n`);
  return { root, ec2, project: 'capture-test' };
}

test('capture setup preserves existing invitation encryption keys and generated credentials across retries', t => {
  const options = fixture(t);
  const authDirectory = path.join(options.root, '.local/auth-provider');
  mkdirSync(authDirectory, { recursive: true });
  const key = Buffer.alloc(32, 7).toString('base64');
  const original = `AUTH_INVITATIONS_ENABLED=false\nAUTH_INVITATION_KEY=${key}\nAUTH_SMTP_PASSWORD=unchanged-secret\n`;
  writeFileSync(path.join(authDirectory, 'invitations.env'), original);
  const first = prepareMailpit(options);
  const initial = readEnv(first.mailpitEnvFile);
  assert.equal(initial.AUTH_INVITATION_KEY, key);
  assert.equal(initial.MAILPIT_APP_ORIGIN, 'http://192.0.2.10:8088');
  assert.equal(initial.MAILPIT_UI_BIND, '127.0.0.1');
  assert.equal(statSync(first.mailpitEnvFile).mode & 0o777, 0o600);
  const second = prepareMailpit({ ...options, bind: '0.0.0.0', port: '18025' });
  const next = readEnv(second.mailpitEnvFile);
  assert.equal(next.AUTH_INVITATION_KEY, key);
  assert.equal(next.MAILPIT_UI_PASSWORD, initial.MAILPIT_UI_PASSWORD);
  assert.equal(next.MAILPIT_UI_PORT, '18025');
  assert.equal(readFileSync(path.join(authDirectory, 'invitations.env'), 'utf8'), original);
  assert.equal(second.composeArgs.at(-1), 'docker-compose.mailpit.yml');
});

test('EC2 setup uses the project-specific invitation key and browser origin', t => {
  const options = fixture(t, true);
  const key = Buffer.alloc(32, 8).toString('base64');
  writeFileSync(path.join(options.root, '.local/capture-test/invitations.env'), `AUTH_INVITATION_KEY=${key}\n`);
  const result = prepareMailpit({ ...options, appOrigin: 'http://192.0.2.11:8088' });
  assert.equal(readEnv(result.mailpitEnvFile).AUTH_INVITATION_KEY, key);
  assert.equal(result.browserOrigin, 'http://192.0.2.11:8088');
  assert.ok(result.composeArgs.includes('docker-compose.ec2.yml'));
  assert.ok(result.composeArgs.includes('docker-compose.gateway.ec2.yml'));
});

test('invalid settings fail without replacing a prepared configuration', t => {
  const options = fixture(t);
  const result = prepareMailpit(options);
  const before = readFileSync(result.mailpitEnvFile, 'utf8');
  for (const changes of [{ port: 0 }, { port: 'abc' }, { bind: 'not-an-ip' },
    { appOrigin: 'http://user:password@example.test' }, { appOrigin: 'https://example.test/path' }]) {
    assert.throws(() => prepareMailpit({ ...options, ...changes }));
    assert.equal(readFileSync(result.mailpitEnvFile, 'utf8'), before);
  }
  assert.throws(() => prepareMailpit({ ...options, project: '../escape' }));
  assert.throws(() => prepareMailpit({ ...options, envFile: 'missing.env' }), /Missing/);
});

test('a changed invitation key or simultaneous setup cannot silently rotate capture secrets', t => {
  const options = fixture(t, true);
  const result = prepareMailpit(options);
  const before = readFileSync(result.mailpitEnvFile, 'utf8');
  writeFileSync(path.join(options.root, '.local/capture-test/invitations.env'), `AUTH_INVITATION_KEY=${Buffer.alloc(32).toString('base64')}\n`);
  assert.throws(() => prepareMailpit(options), /keys differ/);
  assert.equal(readFileSync(result.mailpitEnvFile, 'utf8'), before);
  mkdirSync(path.join(options.root, '.local/capture-test/.mailpit-setup.lock'));
  assert.throws(() => prepareMailpit(options), /Another Mailpit setup/);
});

test('both merged Compose configurations route mail privately to a healthy, authenticated capture service', t => {
  for (const ec2 of [false, true]) {
    const options = fixture(t, ec2);
    const { composeArgs } = prepareMailpit(options);
    const result = spawnSync('docker', [...composeArgs, 'config', '--no-env-resolution', '--format', 'json'], { encoding: 'utf8' });
    assert.equal(result.status, 0, result.stderr);
    const { services } = JSON.parse(result.stdout);
    const capture = services.mailpit;
    assert.equal(capture.image, 'axllent/mailpit:v1.34.0');
    assert.equal(capture.ports.length, 1, 'SMTP must not be published on the host');
    assert.equal(capture.ports[0].target, 8025);
    assert.equal(capture.ports[0].host_ip, '127.0.0.1');
    assert.match(capture.environment.MP_UI_AUTH, /^capture:.{24,}$/);
    const auth = services['auth-service'];
    assert.equal(auth.environment.AUTH_SMTP_ADDR, 'mailpit:1025');
    assert.equal(auth.environment.AUTH_SMTP_LOCAL_CAPTURE, 'true');
    assert.equal(auth.environment.AUTH_SMTP_PASSWORD, '');
    assert.equal(auth.environment.AUTH_INVITATIONS_ENABLED, 'true');
    assert.equal(auth.environment.AUTH_APP_ORIGIN, 'http://192.0.2.10:8088');
    assert.equal(auth.depends_on.mailpit.condition, 'service_healthy');
  }
});
