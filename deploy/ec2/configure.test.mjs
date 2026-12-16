import test from 'node:test';
import { replicaBudget } from './replicas.mjs';
import assert from 'node:assert/strict';
import { mkdirSync, mkdtempSync, readFileSync, writeFileSync, copyFileSync, rmSync, existsSync, statSync } from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { spawnSync } from 'node:child_process';
import { configure, checkConfiguration, readEnv, serializeEnv, identityFiles, renderGateway, validateDomain, decisionWorkerSizing } from './configure.mjs';

const repository = fileURLToPath(new URL('../../', import.meta.url));
const temporary = path.join(repository, '.local/ec2-tests/unit');
const tenant = '11111111-1111-4111-8111-111111111111';
const secondTenant = '22222222-2222-4222-8222-222222222222';
const options = { domain: 'fraud.example.test', email: 'ops@example.test' };

function fixture(t) {
  mkdirSync(temporary, { recursive: true });
  const root = mkdtempSync(path.join(temporary, 'case-'));
  t.after(() => {
    if (!path.resolve(root).startsWith(path.resolve(temporary) + path.sep)) throw new Error('Invalid fixture cleanup path.');
    rmSync(root, { recursive: true, force: true });
  });
  for (const file of ['docker/gateway/nginx.conf', 'docker/gateway/service.yaml', 'docker-compose.yml', 'docker-compose.gateway.yml', 'deploy/ec2/compose.yml', 'backend/ingestion-service/docker-compose.yml', 'backend/data-model-service/docker-compose.yml']) {
    mkdirSync(path.dirname(path.join(root, file)), { recursive: true });
    copyFileSync(path.join(repository, file), path.join(root, file));
  }
  return root;
}

test('untrusted origin input cannot become nginx, Caddy or Compose syntax', () => {
  for (const domain of ['localhost', 'fraud.localhost', '127.0.0.1', 'https://fraud.example.test', 'fraud.example.test:443', 'fraud.example.test/path', 'fraud.example.test\nserver {}', '${TOKEN}.example.test', '-bad.example.test', 'FRAUD.example.test']) assert.throws(() => validateDomain(domain));
  assert.equal(validateDomain(options.domain), options.domain);
});

test('private HTTP config needs no domain or email and cannot silently change its origin', t => {
  const root = fixture(t);
  assert.throws(() => configure({root, privateIp: '8.8.8.8'}), /private IPv4/);
  assert.throws(() => configure({root, privateIp: '10.20.1.8', ...options}), /without --domain/);
  const config = configure({root, privateIp: '10.20.1.8', httpPort: '8098'});
  assert.equal(config.EC2_PUBLIC_ORIGIN, 'http://10.20.1.8:8098');
  assert.equal(config.EC2_ACCESS_MODE, 'private-http');
  assert.equal(config.EC2_ACME_EMAIL, '');
  assert.equal(checkConfiguration(root).CASE_SESSION_COOKIE, 'fraud_session');
  assert.equal(readEnv(path.join(root, '.local/auth-provider/auth.env')).AUTH_ENV, 'development');
  const gateway = readFileSync(path.join(root, '.local/ec2/nginx.conf'), 'utf8');
  assert.match(gateway, /proxy_set_header Host 10\.20\.1\.8:8098;/);
  assert.match(gateway, /proxy_set_header X-Forwarded-Proto http;/);
  assert.equal(configure({root}).EC2_PUBLIC_ORIGIN, config.EC2_PUBLIC_ORIGIN);
  assert.throws(() => configure({root, privateIp: '10.20.1.9'}), /explicit migration/);
});

test('office HTTP publishes the EC2 public IP as origin but retains the private bind address', t => {
  const root = fixture(t);
  assert.throws(() => configure({root, publicIp: '203.0.113.10'}), /private IPv4/);
  const values = configure({root, publicIp: '203.0.113.10', privateIp: '10.20.1.8'});
  assert.equal(values.EC2_PUBLIC_ORIGIN, 'http://203.0.113.10:8088');
  assert.equal(values.EC2_PRIVATE_IP, '10.20.1.8');
  assert.equal(configure({root}).EC2_PUBLIC_ORIGIN, values.EC2_PUBLIC_ORIGIN);
  assert.match(readFileSync(path.join(root, '.local/ec2/nginx.conf'), 'utf8'), /proxy_set_header Host 203\.0\.113\.10:8088;/);
  assert.throws(() => configure({root, publicIp: '10.20.1.9'}), /public IPv4/);
  assert.throws(() => configure({root, publicIp: '203.0.113.11'}), /explicit migration/);
});

test('EC2 instance template requires IMDSv2, encrypted retained storage and narrow public ports', () => {
  const model = JSON.parse(readFileSync(path.join(repository, 'deploy/ec2/instance.json'), 'utf8'));
  const instance = model.Resources.Instance.Properties;
  assert.equal(instance.MetadataOptions.HttpTokens, 'required');
  assert.equal(instance.MetadataOptions.HttpPutResponseHopLimit, 1);
  assert.equal(instance.BlockDeviceMappings[0].Ebs.Encrypted, true);
  assert.equal(instance.BlockDeviceMappings[0].Ebs.DeleteOnTermination, false);
  const rules = model.Resources.SecurityGroup.Properties.SecurityGroupIngress;
  assert.deepEqual(rules.map(rule => rule.FromPort).sort((a, b) => a - b), [22, 80, 443]);
  assert.deepEqual(rules.find(rule => rule.FromPort === 22).CidrIp, { Ref: 'AdminCidr' });
  assert.ok(model.Rules.RestrictSSH);
  const cidr = new RegExp(`^${model.Parameters.AdminCidr.AllowedPattern}$`);
  assert.equal(cidr.test('203.0.113.10/32'), true);
  assert.equal(cidr.test('203.0.113.10/0'), false);
});

test('first setup creates matching production credentials without changing root .env', t => {
  const root = fixture(t);
  writeFileSync(path.join(root, '.env'), 'PRESERVE_EXISTING_ENV=true\n');
  const result = configure({ root, ...options });
  assert.equal(result.EC2_PUBLIC_ORIGIN, 'https://fraud.example.test');
  assert.equal(readFileSync(path.join(root, '.env'), 'utf8'), 'PRESERVE_EXISTING_ENV=true\n');
  assert.equal(checkConfiguration(root).CASE_SERVICE_TENANT_IDS, undefined);
  const auth = readEnv(path.join(root, '.local/auth-provider/auth.env'));
  const provider = readEnv(path.join(root, '.local/auth-provider/keycloak.env'));
  assert.equal(auth.AUTH_ENV, 'production');
  assert.equal(auth.OIDC_CLIENT_SECRET, provider.FRAUD_OIDC_CLIENT_SECRET);
  assert.equal(auth.OIDC_ISSUER_URL, 'https://fraud.example.test/identity/realms/fraud');
  assert.equal(new URL(result.EC2_DATABASE_URL).searchParams.get('pool_max_conns'), '4');
  // The dashboard and rule performance each add a periodic queue. River's
  // per-queue maxima can exceed the shared handler limit.
  const workerKeys = Object.keys(decisionWorkerSizing).filter(key => key.endsWith('_QUEUE_WORKERS'));
  const fixed = 2 /* monitor */ + 6 /* housekeeping */ + 2 /* dashboard and rule performance */;
  const queueSlots = workerKeys.reduce((sum, key) => sum + Number(result[key]), fixed);
  assert.equal(queueSlots, 22);
  assert.equal(Number(result.DECISION_WORKER_ACTIVE_JOB_LIMIT), 20);
  assert.equal(Number(result.DECISION_WORKER_DATABASE_MAX_CONNS), Number(result.DECISION_WORKER_ACTIVE_JOB_LIMIT) + 2);
  assert.equal(result.CASE_SESSION_COOKIE, '__Host-fraud_session');
  assert.equal(readFileSync(path.join(root, '.local/ec2/postgres-password.txt'), 'utf8').trim(), result.EC2_POSTGRES_PASSWORD);
  if (process.platform !== 'win32') {
    assert.equal(statSync(path.join(root, '.local/ec2/compose.env')).mode & 0o777, 0o600);
    assert.equal(statSync(path.join(root, '.local/auth-provider/platform-private.pem')).mode & 0o777, 0o600);
    assert.equal(statSync(path.join(root, '.local/ec2/nginx.conf')).mode & 0o777, 0o644);
  }
});

test('retry preserves every signing identity and requires no tenant allowlist', t => {
  const root = fixture(t);
  const before = configure({ root, ...options });
  const snapshot = Object.fromEntries(identityFiles.map(file => [file, readFileSync(path.join(root, '.local/auth-provider', file), 'utf8')]));
  const after = configure({ root });
  assert.equal(after.CASE_SERVICE_TENANT_IDS, undefined);
  assert.throws(() => configure({root,caseTenants:tenant}), /was retired/);
  for (const key of Object.keys(before).filter(key => /TOKEN|PASSWORD|DATABASE_URL/.test(key))) assert.equal(after[key], before[key]);
  for (const file of identityFiles) assert.equal(readFileSync(path.join(root, '.local/auth-provider', file), 'utf8'), snapshot[file]);
});

test('origin or volume changes require explicit migration and leave state intact', t => {
  const root = fixture(t);
  configure({ root, ...options });
  const file = path.join(root, '.local/ec2/compose.env');
  const before = readFileSync(file, 'utf8');
  assert.throws(() => configure({ root, domain: 'other.example.test' }), /explicit migration/);
  assert.throws(() => configure({ root, volume: 'another-volume' }), /explicit migration/);
  assert.equal(readFileSync(file, 'utf8'), before);
});

test('partial identity configuration is never silently regenerated', t => {
  const root = fixture(t);
  mkdirSync(path.join(root, '.local/auth-provider'), { recursive: true });
  const file = path.join(root, '.local/auth-provider/auth.env');
  writeFileSync(file, 'AUTH_ENV=development\n');
  assert.throws(() => configure({ root, ...options }), /Incomplete deployment state/);
  assert.equal(readFileSync(file, 'utf8'), 'AUTH_ENV=development\n');
  assert.equal(existsSync(path.join(root, '.local/ec2/compose.env')), false);
});

test('missing signing material fails read-only preflight without rotating identities', t => {
  const root=fixture(t); configure({root,...options});
  const dir=path.join(root,'.local/auth-provider');
  const before=readFileSync(path.join(dir,'platform-private.pem'),'utf8');
  rmSync(path.join(dir,'screening-service-private.pem'));
  assert.throws(()=>checkConfiguration(root), /Incomplete identity material/);
  assert.throws(()=>configure({root}), /Incomplete signing identity/);
  assert.equal(readFileSync(path.join(dir,'platform-private.pem'),'utf8'),before);
});

test('HTTPS forwarding is fixed to configured origin rather than client-supplied proxy headers', () => {
  const base = readFileSync(path.join(repository, 'docker/gateway/nginx.conf'), 'utf8');
  const result = renderGateway(base, options.domain);
  assert.ok(result.includes('proxy_set_header Host fraud.example.test;'));
  assert.ok(result.includes('proxy_set_header X-Forwarded-Proto https;'));
  assert.ok(result.includes('proxy_set_header X-Forwarded-Port 443;'));
  assert.ok(!result.includes('proxy_set_header Host $http_host;'));
  assert.ok(!result.includes('proxy_set_header X-Forwarded-Proto $scheme;'));
  assert.ok(result.includes('error_log /dev/stderr crit;'));
  assert.throws(() => renderGateway(base.replaceAll('proxy_set_header Host $http_host;', ''), options.domain), /template changed/);
});

test('merged EC2 Compose hides database/APIs, keeps PostgreSQL ownership and has no dependency cycle', { skip: process.env.EC2_COMPOSE_TESTS !== 'true' }, t => {
  const root = fixture(t);
  const values = configure({ root, ...options });
  const composeArgs = ['compose', '--project-directory', root, '--env-file', path.join(root, '.local/ec2/compose.env'), '-p', 'fraud-ec2',
    '-f', path.join(root, 'docker-compose.yml'), '-f', path.join(root, 'docker-compose.gateway.yml'),
    '-f', path.join(root, 'deploy/ec2/compose.yml'), 'config', '--format', 'json'];
  const composeOptions = { encoding: 'utf8', maxBuffer: 5 * 1024 * 1024 };
  const replicaSettings = {
    frontend: 'EC2_FRONTEND_REPLICAS',
    'data-model-service': 'EC2_DATA_MODEL_REPLICAS',
    'data-model-worker': 'EC2_DATA_MODEL_WORKER_REPLICAS',
    'ingestion-service': 'EC2_INGESTION_REPLICAS',
    'ingestion-worker': 'EC2_INGESTION_WORKER_REPLICAS',
    'decision-engine-service': 'EC2_DECISION_REPLICAS',
    'decision-engine-worker': 'EC2_DECISION_WORKER_REPLICAS',
  };
  const defaults = Object.fromEntries(Object.values(replicaSettings).map(setting => [setting, '']));
  const result = spawnSync('docker', composeArgs, { ...composeOptions, env: { ...process.env, ...defaults } });
  assert.equal(result.status, 0, 'EC2 Compose rendering failed');
  const model = JSON.parse(result.stdout);
  const db = { schema: 9, legacy: false, maxConnections: 100, reservedConnections: 3 };
  const budget = replicaBudget(model.services, db);
  assert.equal(budget.required, 71);
  assert.equal(budget.decisionJobs, 20);
  const shadow = spawnSync('docker', composeArgs, { ...composeOptions, env: {
    ...process.env, ...defaults, TENANT_DATA_READ_MODE: 'direct_db', ENABLE_ROLLUP_AGGREGATES: 'true',
    DECISION_ENABLE_ROLLUP_AGGREGATES: 'true', DECISION_ROLLUP_SHADOW_MODE: 'true',
  } });
  assert.equal(shadow.status, 0);
  const shadowServices = JSON.parse(shadow.stdout).services;
  for (const name of ['decision-engine-service', 'decision-engine-worker']) {
    assert.equal(shadowServices[name].environment.ROLLUP_SHADOW_MODE, 'true');
    assert.equal(shadowServices[name].environment.ENABLE_ROLLUP_AGGREGATES, 'true');
  }
  assert.equal(replicaBudget(shadowServices, db).required, 71);
  const overrides = Object.fromEntries(Object.values(replicaSettings).map(setting => [setting, '3']));
  const scaled = spawnSync('docker', composeArgs, { ...composeOptions, env: { ...process.env, ...overrides } });
  assert.equal(scaled.status, 0, 'EC2 Compose rendering with replica overrides failed');
  const scaledServices = JSON.parse(scaled.stdout).services;
  assert.throws(() => replicaBudget(scaledServices, db), /connections.*allows 80/);
  for (const name of Object.keys(replicaSettings)) {
    assert.equal(model.services[name].scale, 1, `${name} defaults to one replica`);
    assert.equal(scaledServices[name].scale, 3, `${name} accepts a three-replica configuration`);
    assert.equal(scaledServices[name].ports?.length ?? 0, 0, `${name} publishes a private port when replicated`);
  }
  for (const [name, service] of Object.entries(model.services)) if (name !== 'tls-edge') assert.equal(service.ports?.length ?? 0, 0, `${name} publishes a private port`);
  assert.deepEqual(model.services['tls-edge'].ports.map(port => port.published).sort(), ['443', '80']);
  assert.equal(model.volumes.postgres_data.name, 'fraud-ec2_postgres_data');
  assert.equal(model.services.postgres.environment.POSTGRES_PASSWORD, undefined);
  assert.equal(model.services.postgres.environment.POSTGRES_PASSWORD_FILE, '/run/secrets/postgres-password');
  for (const [name, service] of Object.entries(model.services)) {
    if (!service.environment?.DATABASE_URL) continue;
    assert.equal(service.environment.DATABASE_URL, name.endsWith('-migrate') ? values.EC2_MIGRATION_DATABASE_URL : values.EC2_DATABASE_URL);
    if (name.endsWith('-migrate')) assert.equal(new URL(service.environment.DATABASE_URL).searchParams.has('pool_max_conns'), false);
  }
  const decisionWorker = model.services['decision-engine-worker'].environment;
  assert.equal(decisionWorker.DATABASE_MAX_CONNS, '22');
  assert.equal(decisionWorker.SCHEDULED_EXECUTION_QUEUE_WORKERS, '2');
  assert.equal(decisionWorker.MONITOR_REPLAY_QUEUE_WORKERS, '1');
  const auth = model.services['auth-service'].environment;
  assert.equal(auth.AUTH_ENV, 'production');
  assert.equal(auth.OIDC_BACKCHANNEL_ORIGIN, '');
  assert.equal(auth.OIDC_ISSUER_URL, 'https://fraud.example.test/identity/realms/fraud');
  assert.equal(model.services.frontend.environment.APP_ORIGIN, values.EC2_PUBLIC_ORIGIN);
  assert.deepEqual(model.services.keycloak.command, ['start', '--import-realm']);
  assert.equal(model.services.keycloak.environment.KC_HOSTNAME, `${values.EC2_PUBLIC_ORIGIN}/identity`);
  assert.equal(model.services['case-manager-service'].environment.PLATFORM_AUTH_SERVICE_ID, 'case-manager-service');
  for(const service of Object.values(model.services)) assert.equal(service.environment?.SERVICE_AUTH_TOKEN, undefined);
  assert.equal(model.services['screening-case-delivery-worker'].environment.PLATFORM_AUTH_SERVICE_ID,'screening-case-delivery-worker');
  assert.equal(model.services['tls-edge'].networks.default.aliases[0], options.domain);
  const visiting = new Set(), visited = new Set();
  function visit(name) {
    assert.ok(!visiting.has(name), 'EC2 startup has a dependency cycle');
    if (visited.has(name)) return;
    visiting.add(name);
    for (const next of Object.keys(model.services[name].depends_on ?? {})) visit(next);
    visiting.delete(name); visited.add(name);
  }
  for (const name of Object.keys(model.services)) visit(name);
  for (const owner of ['data-model-service', 'ingestion-service']) {
    const included = spawnSync('docker', ['compose', '--env-file', path.join(root, '.local/ec2/compose.env'), '-f', path.join(root, 'backend', owner, 'docker-compose.yml'), 'config', '--format', 'json'], { encoding: 'utf8', maxBuffer: 5 * 1024 * 1024 });
    assert.equal(included.status, 0, `${owner} Compose rendering failed`);
    const shared = JSON.parse(included.stdout);
    assert.equal(shared.services[owner].environment.PLATFORM_AUTH_SERVICE_ID, owner);
    assert.equal(shared.services[owner].environment.SERVICE_AUTH_MODE, undefined);
    const databaseURLs = new Set(Object.values(shared.services).flatMap(service => {
      if (!service.environment?.DATABASE_URL) return [];
      const url = new URL(service.environment.DATABASE_URL);
      return [JSON.stringify([url.hostname, url.port || '5432', url.pathname])];
    }));
    assert.equal(databaseURLs.size, 1, `${owner} starts a separate application database`);
  }
});
