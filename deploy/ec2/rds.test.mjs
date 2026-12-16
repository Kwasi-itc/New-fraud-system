import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdtempSync, mkdirSync, writeFileSync, rmSync, chmodSync, realpathSync, copyFileSync, readFileSync } from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { spawnSync } from 'node:child_process';

const root = fileURLToPath(new URL('../../', import.meta.url));
const runner = path.join(root, 'deploy/ec2/rds.py');
const host = 'db.example.test';
const password = 'fixture:$uri@characters';
const dsn = (ca) => `postgresql://fraud_owner:${encodeURIComponent(password)}@${host}/fraud?sslmode=verify-full&sslrootcert=${encodeURIComponent(ca)}`;
const args = (ca) => ['--database-url', dsn(ca)];

function fixture(t) {
  const folder = mkdtempSync(path.join(os.tmpdir(), 'fraud-rds-'));
  t.after(() => rmSync(folder, { recursive: true, force: true }));
  const ca = path.join(folder, 'ca.pem');
  writeFileSync(ca, 'fixture certificate path, no network test\n');
  const bin = path.join(folder, 'bin');
  mkdirSync(bin);
  writeFileSync(path.join(bin, 'bash'), `#!/bin/sh\nexec python3 -c 'import json,os,sys; print(json.dumps({"args": sys.argv[1:], "db":os.environ["EC2_DATABASE_URL"], "migration":os.environ["EC2_MIGRATION_DATABASE_URL"], "host":os.environ["FRAUD_RDS_HOST"], "ca":os.environ["FRAUD_RDS_CA_FILE"], "keycloak":os.environ["FRAUD_RDS_KEYCLOAK_JDBC_URL"], "trainer":os.environ.get("ANOMALY_TRAINER_DATABASE_URL"), "mailpit":os.environ.get("FRAUD_RDS_MAILPIT"), "reviewer":os.environ.get("ADAPTATION_DATABASE_URL"), "reviewer_dir":os.environ.get("ADAPTATION_DEPLOYMENT_DIRECTORY")}))' "$@"\n`);
  chmodSync(path.join(bin, 'bash'), 0o700);
  return { ca, env: { ...process.env, PATH: `${bin}:${process.env.PATH}` } };
}

test('up passes verified RDS connections to the EC2 runner without credentials in child args', t => {
  const { ca, env } = fixture(t);
  const r = spawnSync('python3', [runner, 'up', ...args(ca), '--skip-build'], { env, encoding: 'utf8' });
  assert.equal(r.status, 0, r.stderr);
  const config = JSON.parse(r.stdout);
  assert.deepEqual(config.args.slice(1), ['up', '--skip-build']);
  assert.equal(config.host, host);
  assert.equal(config.ca, realpathSync(ca));
  assert.equal(decodeURIComponent(new URL(config.db).password), password);
  assert.equal(new URL(config.db).searchParams.get('sslmode'), 'verify-full');
  const runtime = new URL(config.db);
  const migration = new URL(config.migration);
  assert.equal(runtime.searchParams.get('pool_max_conns'), '4');
  runtime.searchParams.delete('pool_max_conns');
  runtime.searchParams.delete('pool_min_conns');
  assert.equal(migration.href, runtime.href);
  assert.match(config.keycloak, /^jdbc:postgresql:\/\/db\.example\.test:5432\/fraud\?sslmode=verify-full&sslrootcert=/);
});

test('an insecure connection string is rejected without printing credentials', t => {
  const { ca, env } = fixture(t);
  const r = spawnSync('python3', [runner, 'up', '--database-url', dsn(ca).replace('verify-full', 'disable')], { env, encoding: 'utf8' });
  assert.equal(r.status, 2);
  assert.match(r.stderr, /verify-full/);
  assert.doesNotMatch(r.stderr, /fixture/);
  assert.equal(r.stdout, '');
});

test('the explicit cutover flag is forwarded only for up', t => {
  const { ca, env } = fixture(t);
  const permitted = spawnSync('python3', [runner, 'up', ...args(ca), '--auth-v9-cutover'], { env, encoding: 'utf8' });
  assert.equal(permitted.status, 0, permitted.stderr);
  assert.deepEqual(JSON.parse(permitted.stdout).args.slice(1), ['up', '--auth-v9-cutover']);
  const rejected = spawnSync('python3', [runner, 'check', ...args(ca), '--auth-v9-cutover'], { env, encoding: 'utf8' });
  assert.equal(rejected.status, 2);
  assert.match(rejected.stderr, /only for up/);
});

test('one RDS up can opt in to trainer, AI Assist and Mailpit together', t => {
  const { ca, env } = fixture(t);
  const directory = path.dirname(ca);
  const trainer = path.join(directory, 'trainer.url');
  writeFileSync(trainer, `postgresql://trainer:fixture@${host}/fraud?sslmode=verify-full\n`, { mode: 0o600 });
  writeFileSync(path.join(directory, 'config.json'), '{"provider":"bedrock"}', { mode: 0o600 });
  writeFileSync(path.join(directory, 'service.json'), '{}', { mode: 0o600 });
  const result = spawnSync('python3', [runner, 'up', ...args(ca), '--trainer-database-url-file', trainer,
    '--ai-assist-config-dir', directory, '--with-mailpit'], { env, encoding: 'utf8' });
  assert.equal(result.status, 0, result.stderr);
  const model = JSON.parse(result.stdout);
  assert.deepEqual(model.args.slice(1), ['up']);
  assert.equal(model.mailpit, '1');
  assert.equal(model.reviewer_dir, realpathSync(directory));
  assert.equal(model.reviewer, model.migration);
  assert.equal(new URL(model.trainer).username, 'trainer');
});

test('merged configuration has no active local database and preserves ordered migrations', {skip: process.env.EC2_COMPOSE_TESTS !== 'true'}, t => {
  const { ca } = fixture(t);
  const env = { ...process.env, FRAUD_REPORTING_URL: 'postgres://reports:fixture@reader.example.test/fraud?sslmode=verify-full',
    COMPOSE_PROFILES: 'local-idp,screening-worker', EC2_DOMAIN: 'fraud.example.test', EC2_ACME_EMAIL: 'ops@example.test',
    EC2_FRONTEND_REPLICAS: '3', EC2_INGESTION_WORKER_REPLICAS: '2', EC2_DATA_MODEL_WORKER_REPLICAS: '2',
    EC2_PUBLIC_ORIGIN: 'https://fraud.example.test', EC2_DATABASE_URL: 'postgres://fraud_owner:fixture@db.example.test/fraud?sslmode=verify-full&pool_max_conns=4&pool_min_conns=0',
    EC2_MIGRATION_DATABASE_URL: 'postgres://fraud_owner:fixture@db.example.test/fraud?sslmode=verify-full',
    EC2_POSTGRES_VOLUME: 'fraud-ec2_postgres_data', FRAUD_RDS_HOST: host, FRAUD_RDS_PORT: '5432', FRAUD_RDS_DATABASE: 'fraud',
    FRAUD_RDS_USER: 'fraud_owner', FRAUD_RDS_PASSWORD: 'fixture', PROFILE_REFRESH_INTERVAL: '',
    FRAUD_RDS_KEYCLOAK_JDBC_URL: 'jdbc:postgresql://db.example.test:5432/fraud?sslmode=verify-full', FRAUD_RDS_CA_FILE: ca };
  const files = ['docker-compose.yml', 'docker-compose.gateway.yml', 'deploy/ec2/compose.yml', 'deploy/ec2/compose.rds.yml'];
  const r = spawnSync('docker', ['compose', '-p', 'fraud-ec2', ...files.flatMap(f => ['-f', f]), 'config', '--no-env-resolution', '--format', 'json'], { cwd: root, env, encoding: 'utf8' });
  assert.equal(r.status, 0, r.stderr);
  const { services } = JSON.parse(r.stdout);
  assert.equal(services['decision-engine-service'].environment.REPORTING_DATABASE_URL, env.FRAUD_REPORTING_URL);
  for (const [name, service] of Object.entries(services)) {
    if (name !== 'decision-engine-service') assert.equal(service.environment?.REPORTING_DATABASE_URL, undefined);
  }
  assert.equal(services.postgres, undefined);
  assert.equal(services.frontend.scale, 3);
  assert.equal(services['ingestion-worker'].scale, 2);
  assert.equal(services['data-model-worker'].scale, 2);
  assert.equal(services['ingestion-worker'].environment.PROFILE_REFRESH_INTERVAL, '1h');
  for (const [name, service] of Object.entries(services)) {
    assert.equal(service.depends_on?.postgres, undefined);
    if (service.environment?.DATABASE_URL) {
      assert.equal(service.environment.DATABASE_URL, name.endsWith('-migrate') ? env.EC2_MIGRATION_DATABASE_URL : env.EC2_DATABASE_URL);
      assert.ok(service.volumes.some(m => m.target === '/run/secrets/rds-ca.pem' && m.read_only));
    }
  }
  assert.equal(services['screening-migrate'].depends_on['decision-engine-migrate'].condition, 'service_completed_successfully');
  assert.equal(services.keycloak.depends_on['keycloak-db-init'].condition, 'service_completed_successfully');
  assert.equal(services.keycloak.environment.KC_DB_SCHEMA, 'keycloak');
  assert.equal(services.keycloak.environment.KC_DB_USERNAME, 'fraud_keycloak');
  assert.equal(services['keycloak-db-init'].environment.KC_DB_USERNAME, 'fraud_keycloak');
  assert.ok(services['keycloak-db-init'].env_file.some(file => path.basename(file.path) === 'database.env'));
  assert.ok(services['keycloak-db-init'].volumes.some(mount => mount.target === '/provider/provision.sql'));
  assert.equal(services.keycloak.environment.KC_DB_URL, env.FRAUD_RDS_KEYCLOAK_JDBC_URL);
  const officeOrigin = 'http://203.0.113.10:8098';
  const privateFiles = [...files, 'deploy/ec2/compose.private-http.yml'];
  const privateEnv = { ...env, EC2_DOMAIN: '', EC2_ACME_EMAIL: '', EC2_PUBLIC_ORIGIN: officeOrigin,
    EC2_PRIVATE_IP: '10.20.1.8', EC2_HTTP_PORT: '8098', PROFILE_REFRESH_INTERVAL: '30s' };
  const p = spawnSync('docker', ['compose', '-p', 'fraud-ec2', ...privateFiles.flatMap(f => ['-f', f]), 'config', '--no-env-resolution', '--format', 'json'], { cwd: root, env: privateEnv, encoding: 'utf8' });
  assert.equal(p.status, 0, p.stderr);
  const privateServices = JSON.parse(p.stdout).services;
  assert.equal(privateServices.postgres, undefined);
  assert.equal(privateServices['ingestion-worker'].environment.PROFILE_REFRESH_INTERVAL, '30s');
  assert.equal(privateServices['tls-edge'], undefined);
  assert.deepEqual(Object.keys(privateServices).filter(name => privateServices[name].ports?.length), ['api-gateway']);
  assert.equal(privateServices['api-gateway'].ports[0].host_ip, '10.20.1.8');
  assert.equal(privateServices['api-gateway'].ports[0].published, '8098');
  assert.equal(privateServices['auth-service'].environment.OIDC_ISSUER_URL, `${officeOrigin}/identity/realms/fraud`);
  assert.equal(privateServices['auth-service'].environment.OIDC_BACKCHANNEL_ORIGIN, 'http://keycloak:8080');
  assert.equal(privateServices['auth-service'].depends_on['tls-edge'], undefined);
  assert.equal(privateServices.frontend.environment.AUTH_COOKIE_SECURE, 'false');
  assert.equal(privateServices.frontend.environment.APP_ORIGIN, officeOrigin);
  assert.equal(privateServices.keycloak.environment.FRAUD_REALM_SSL_REQUIRED, 'none');
  assert.equal(privateServices.keycloak.environment.KC_DB_URL, env.FRAUD_RDS_KEYCLOAK_JDBC_URL);

  const addonFiles = [...privateFiles, 'docker-compose.anomaly-trainer.yml', 'deploy/ec2/compose.rds-trainer.yml',
    'docker-compose.adaptation-review.yml', 'deploy/ec2/compose.rds-ai-assist.yml', 'docker-compose.mailpit.yml'];
  const addonEnv = { ...privateEnv, ANOMALY_TRAINER_DATABASE_URL: `postgres://trainer:fixture@${host}/fraud?sslmode=verify-full`,
    ADAPTATION_DATABASE_URL: env.EC2_MIGRATION_DATABASE_URL, MAILPIT_UI_PASSWORD: 'fixture',
    MAILPIT_UI_BIND: '127.0.0.1', MAILPIT_UI_PORT: '8025', MAILPIT_APP_ORIGIN: officeOrigin,
    AUTH_INVITATION_KEY: 'fixture' };
  const addons = spawnSync('docker', ['compose', '-p', 'fraud-ec2', ...addonFiles.flatMap(f => ['-f', f]),
    '--profile', 'anomaly-trainer', '--profile', 'ai-assist', 'config', '--no-env-resolution', '--format', 'json'],
  { cwd: root, env: addonEnv, encoding: 'utf8' });
  assert.equal(addons.status, 0, addons.stderr);
  const enabled = JSON.parse(addons.stdout).services;
  assert.equal(enabled.postgres, undefined);
  assert.deepEqual(Object.keys(enabled).filter(name => enabled[name].ports?.length).sort(), ['api-gateway', 'mailpit']);
  assert.equal(enabled.mailpit.ports[0].host_ip, '127.0.0.1');
  assert.equal(enabled.mailpit.ports[0].published, '8025');
  assert.equal(enabled['auth-service'].environment.AUTH_INVITATIONS_ENABLED, 'true');
  assert.equal(enabled['auth-service'].environment.AUTH_SMTP_ADDR, 'mailpit:1025');
  assert.equal(enabled['auth-service'].environment.AUTH_APP_ORIGIN, officeOrigin);
  const reviewer = enabled['adaptation-review-service'];
  assert.equal(reviewer.environment.DATABASE_URL, addonEnv.ADAPTATION_DATABASE_URL);
  assert.equal(enabled['anomaly-trainer'].environment.DATABASE_URL, addonEnv.ANOMALY_TRAINER_DATABASE_URL);
  for (const service of [reviewer, enabled['anomaly-trainer']]) {
    assert.ok(service.volumes.some(m => m.target === '/run/secrets/rds-ca.pem' && m.read_only));
  }
});

test('RDS preflight distinguishes Keycloak failures without leaking libpq diagnostics', t => {
  const { ca, env } = fixture(t);
  const fake = path.join(path.dirname(ca), 'bin', 'psql');
  writeFileSync(fake, `#!/bin/sh
if [ "$PGUSER" = app ]; then
  case "$*" in *pg_is_in_recovery*) echo t ;; *) echo existing ;; esac
else
  printf '%s\\n' "FATAL: $TEST_DB_ERROR; sensitive fixture detail" >&2
  exit 2
fi
`);
  chmodSync(fake, 0o700);
  for (const [message, expected] of [
    ['password authentication failed', /rejected the saved Keycloak database password/],
    ['permission denied for database', /lacks CONNECT/],
    ['no pg_hba.conf entry', /access policy/],
    ['server certificate does not match host name', /certificate/],
    ['unrecognized error', /Keycloak RDS connection failed/],
  ]) {
    const r = spawnSync('/bin/sh', [path.join(root, 'deploy/ec2/rds-preflight.sh')], {
      env: {...env, FRAUD_RDS_USER: 'app', FRAUD_RDS_PASSWORD: 'fixture', KC_DB_USERNAME: 'fraud_keycloak', KC_DB_PASSWORD: 'fixture', TEST_DB_ERROR: message}, encoding: 'utf8',
    });
    assert.equal(r.status, 1);
    assert.match(r.stderr, expected);
    assert.doesNotMatch(r.stderr + r.stdout, /sensitive fixture detail/);
  }
});

test('EC2 RDS up preflights, starts identity first and does not start or back up local PostgreSQL', t => {
  const { ca } = fixture(t);
  const workspace = path.dirname(ca);
  const deploy = path.join(workspace, 'deploy/ec2');
  const state = path.join(workspace, '.local/ec2');
  const log = path.join(workspace, 'docker.log');
  mkdirSync(deploy, { recursive: true });
  mkdirSync(state, { recursive: true });
  writeFileSync(path.join(state, 'compose.env'), '');
  writeFileSync(path.join(deploy, 'keycloak.sh'), '');
  writeFileSync(path.join(deploy, 'runtime-key-permissions.sh'), '');
  copyFileSync(path.join(root, 'deploy/ec2/run.sh'), path.join(deploy, 'run.sh'));
  const fakeDocker = `printf "%s\\n" "$*" >>"$TEST_DOCKER_LOG"
case "$*" in
  "image inspect "*) echo postgres-v1 ;;
  *"auth-migrate -action deployment-info") echo "9 100 3" ;;
esac`;
  for (const [name, body] of Object.entries({ docker: fakeDocker, flock: 'exit 0' })) {
    const command = path.join(workspace, 'bin', name);
    writeFileSync(command, `#!/bin/sh\n${body}\n`);
    chmodSync(command, 0o700);
  }
  const env = { ...process.env, PATH: `${workspace}/bin:${process.env.PATH}`, TEST_DOCKER_LOG: log,
    FRAUD_RDS_MODE: '1', FRAUD_RDS_HOST: host, FRAUD_RDS_PORT: '5432', FRAUD_RDS_DATABASE: 'fraud' };
  const script = path.join(deploy, 'run.sh');
  const r = spawnSync('/bin/bash', [script, 'up', '--skip-build'], { env, encoding: 'utf8' });
  assert.equal(r.status, 0, r.stderr);
  const calls = readFileSync(log, 'utf8');
  assert.match(calls, /run --rm -T --no-deps keycloak-db-init[\s\S]*up -d --wait --wait-timeout 300 keycloak api-gateway tls-edge[\s\S]*--identity-only --wait[\s\S]*up -d --wait --wait-timeout 300\n/);
  assert.match(calls, /--env EC2_REPORTING_CONNECTION_BUDGET .*replicas\.mjs 9 0 100 3/);
  assert.doesNotMatch(calls, /up[^\n]* postgres\n|pg_dump/);
  assert.equal(readFileSync(path.join(state, 'rds-target'), 'utf8').trim(), `${host}:5432/fraud`);
  const local = spawnSync('/bin/bash', [script, 'up', '--skip-build'], { env: { ...env, FRAUD_RDS_MODE: '0' }, encoding: 'utf8' });
  assert.equal(local.status, 1);
  assert.match(local.stderr, /refusing local PostgreSQL mode/);
  writeFileSync(path.join(state, 'compose.env'), "EC2_ACCESS_MODE='private-http'\n");
  writeFileSync(log, '');
  const privateRun = spawnSync('/bin/bash', [script, 'up', '--skip-build'], { env, encoding: 'utf8' });
  assert.equal(privateRun.status, 0, privateRun.stderr);
  const privateCalls = readFileSync(log, 'utf8');
  assert.match(privateCalls, /compose\.private-http\.yml/);
  assert.match(privateCalls, /up -d --wait --wait-timeout 300 keycloak api-gateway\n/);
  assert.doesNotMatch(privateCalls, /up[^\n]*tls-edge/);
});
