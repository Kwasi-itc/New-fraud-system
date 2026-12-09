import test from 'node:test';
import assert from 'node:assert/strict';
import { randomBytes } from 'node:crypto';
import { spawn } from 'node:child_process';
import { fileURLToPath } from 'node:url';

const repository = fileURLToPath(new URL('../', import.meta.url));

function docker(args) {
  return new Promise((resolve, reject) => {
    const child = spawn('docker', args, { cwd: repository, stdio: ['ignore', 'pipe', 'pipe'] });
    let output = '';
    child.stdout.on('data', chunk => { output += chunk; });
    child.stderr.on('data', chunk => { output += chunk; });
    child.on('error', reject);
    child.on('exit', code => resolve({ code, output }));
  });
}

test('auth captures actual SMTP invitations in Mailpit, fences resend links and accepts once', { timeout: 600_000 }, async t => {
  const prefix = `fraud-mailpit-test-${randomBytes(6).toString('hex')}`;
  const names = { database: `${prefix}-database`, mailpit: `${prefix}-mailpit`, runner: `${prefix}-runner` };
  const network = `${prefix}-network`;
  const password = randomBytes(24).toString('base64url');
  const run = async args => {
    const result = await docker(args);
    assert.equal(result.code, 0, result.output);
    return result;
  };
  const created = [];
  await run(['network', 'create', network]);
  t.after(async () => {
    const failures = [];
    for (const name of created.reverse()) {
      const result = await docker(['rm', '-f', name]);
      if (result.code !== 0) failures.push(result.output);
    }
    const result = await docker(['network', 'rm', network]);
    if (result.code !== 0) failures.push(result.output);
    assert.deepEqual(failures, [], 'isolated integration resources must be cleaned up');
  });
  created.push(names.database);
  await run(['run', '-d', '--name', names.database, '--network', network, '--network-alias', 'database',
    '--tmpfs', '/var/lib/postgresql/data', '-e', 'POSTGRES_PASSWORD=capture-test',
    '--health-cmd', 'pg_isready -U postgres', '--health-interval', '1s', '--health-retries', '30', 'postgres:16']);
  created.push(names.mailpit);
  await run(['run', '-d', '--name', names.mailpit, '--network', network, '--network-alias', 'mailpit',
    '--tmpfs', '/data', '-e', 'MP_DATABASE=/data/mailpit.db', '-e', `MP_UI_AUTH=capture:${password}`,
    '-e', 'MP_DISABLE_VERSION_CHECK=true', 'axllent/mailpit:v1.34.0']);
  for (const name of [names.database, names.mailpit]) {
    let healthy = false;
    for (let attempt = 0; attempt < 60; attempt++) {
      const status = await run(['inspect', '--format', '{{.State.Health.Status}}', name]);
      if (status.output.trim() === 'healthy') { healthy = true; break; }
      await new Promise(resolve => setTimeout(resolve, 500));
    }
    assert.ok(healthy, `isolated ${name} did not become healthy`);
  }
  created.push(names.runner);
  const result = await run(['run', '--name', names.runner, '--network', network,
    '-v', `${repository}backend:/workspace/backend:ro`, '-w', '/workspace/backend/auth-service',
    '-v', 'fraud-mailpit-test-go-mod:/go/pkg/mod', '-v', 'fraud-mailpit-test-go-build:/root/.cache/go-build',
    '-e', 'GOTOOLCHAIN=local', '-e', 'GOMAXPROCS=2',
    '-e', 'AUTH_PREFLIGHT_TEST_DATABASE_URL=postgres://postgres:capture-test@database:5432/postgres?sslmode=disable',
    '-e', 'AUTH_MAILPIT_TEST_SMTP_ADDR=mailpit:1025', '-e', 'AUTH_MAILPIT_TEST_HTTP_URL=http://mailpit:8025',
    '-e', `AUTH_MAILPIT_TEST_UI_PASSWORD=${password}`, 'golang:1.27.4',
    'go', 'test', '-p', '2', '-count=1', '-v', '-run', 'TestInvitation|TestDelivery|TestSMTP|TestMailpit', './internal/platform', './cmd/server']);
  assert.match(result.output, /--- PASS: TestMailpitInvitationDeliveryAndAcceptance/);
  assert.doesNotMatch(result.output, /--- SKIP: TestInvitation|--- SKIP: TestDelivery|--- SKIP: TestSMTP|--- SKIP: TestMailpit/);
  t.diagnostic(result.output.trim());
});
