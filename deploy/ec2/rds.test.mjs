import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdtempSync, mkdirSync, writeFileSync, rmSync, chmodSync } from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { spawnSync } from 'node:child_process';

const root = fileURLToPath(new URL('../../', import.meta.url));
const runner = path.join(root, 'deploy/ec2/rds.py');
const host = 'db.example.test';
const args = (ca) => ['--host', host, '--database', 'fraud', '--user', 'fraud_owner',
  '--password', 'test:$pass@word', '--keycloak-user', 'keycloak_owner', '--keycloak-password', 'test-keycloak', '--ca-file', ca];

function fixture(t) {
  const folder = mkdtempSync(path.join(os.tmpdir(), 'fraud-rds-'));
  t.after(() => rmSync(folder, { recursive: true, force: true }));
  const ca = path.join(folder, 'ca.pem');
  writeFileSync(ca, 'fixture certificate path, no network test\n');
  const bin = path.join(folder, 'bin');
  mkdirSync(bin);
  writeFileSync(path.join(bin, 'bash'), `#!/bin/sh\nexec python3 -c 'import json,os,sys; print(json.dumps({"args": sys.argv[1:], "db":os.environ["EC2_DATABASE_URL"], "host":os.environ["FRAUD_RDS_HOST"], "ca":os.environ["FRAUD_RDS_CA_FILE"], "keycloak":os.environ["FRAUD_RDS_KEYCLOAK_JDBC_URL"]}))' "$@"\n`);
  chmodSync(path.join(bin, 'bash'), 0o700);
  return { ca, env: { ...process.env, PATH: `${bin}:${process.env.PATH}` } };
}

test('up passes verified RDS connections to the EC2 runner without credentials in child args', t => {
  const { ca, env } = fixture(t);
  const r = spawnSync('python3', [runner, 'up', ...args(ca), '--confirm-rds-backup', '--skip-build'], { env, encoding: 'utf8' });
  assert.equal(r.status, 0, r.stderr);
  const config = JSON.parse(r.stdout);
  assert.deepEqual(config.args.slice(1), ['up', '--skip-build']);
  assert.equal(config.host, host);
  assert.equal(config.ca, ca);
  assert.equal(decodeURIComponent(new URL(config.db).password), 'test:$pass@word');
  assert.equal(new URL(config.db).searchParams.get('sslmode'), 'verify-full');
  assert.match(config.keycloak, /^jdbc:postgresql:\/\/db\.example\.test:5432\/fraud\?sslmode=verify-full&sslrootcert=/);
});

test('up refuses to start without backup confirmation', t => {
  const { ca, env } = fixture(t);
  const r = spawnSync('python3', [runner, 'up', ...args(ca)], { env, encoding: 'utf8' });
  assert.equal(r.status, 2);
  assert.match(r.stderr, /confirm-rds-backup/);
  assert.equal(r.stdout, '');
});

test('merged configuration has no active local database and preserves ordered migrations', {skip: process.env.EC2_COMPOSE_TESTS !== 'true'}, t => {
  const { ca } = fixture(t);
  const env = { ...process.env, COMPOSE_PROFILES: 'local-idp,screening-worker', EC2_DOMAIN: 'fraud.example.test', EC2_ACME_EMAIL: 'ops@example.test',
    EC2_PUBLIC_ORIGIN: 'https://fraud.example.test', EC2_DATABASE_URL: 'postgres://fraud_owner:fixture@db.example.test/fraud?sslmode=verify-full',
    EC2_POSTGRES_VOLUME: 'fraud-ec2_postgres_data', FRAUD_RDS_HOST: host, FRAUD_RDS_PORT: '5432', FRAUD_RDS_DATABASE: 'fraud',
    FRAUD_RDS_USER: 'fraud_owner', FRAUD_RDS_PASSWORD: 'fixture', FRAUD_RDS_KEYCLOAK_USER: 'keycloak_owner', FRAUD_RDS_KEYCLOAK_PASSWORD: 'fixture2',
    FRAUD_RDS_KEYCLOAK_JDBC_URL: 'jdbc:postgresql://db.example.test:5432/fraud?sslmode=verify-full', FRAUD_RDS_CA_FILE: ca };
  const files = ['docker-compose.yml', 'docker-compose.gateway.yml', 'deploy/ec2/compose.yml', 'deploy/ec2/compose.rds.yml'];
  const r = spawnSync('docker', ['compose', '-p', 'fraud-ec2', ...files.flatMap(f => ['-f', f]), 'config', '--no-env-resolution', '--format', 'json'], { cwd: root, env, encoding: 'utf8' });
  assert.equal(r.status, 0, r.stderr);
  const { services } = JSON.parse(r.stdout);
  assert.equal(services.postgres, undefined);
  for (const service of Object.values(services)) {
    assert.equal(service.depends_on?.postgres, undefined);
    if (service.environment?.DATABASE_URL) {
      assert.equal(service.environment.DATABASE_URL, env.EC2_DATABASE_URL);
      assert.ok(service.volumes.some(m => m.target === '/run/secrets/rds-ca.pem' && m.read_only));
    }
  }
  assert.equal(services['screening-migrate'].depends_on['decision-engine-migrate'].condition, 'service_completed_successfully');
  assert.equal(services.keycloak.depends_on['keycloak-db-init'].condition, 'service_completed_successfully');
  assert.equal(services.keycloak.environment.KC_DB_SCHEMA, 'keycloak');
  assert.equal(services.keycloak.environment.KC_DB_USERNAME, 'keycloak_owner');
  assert.equal(services.keycloak.environment.KC_DB_URL, env.FRAUD_RDS_KEYCLOAK_JDBC_URL);
});
