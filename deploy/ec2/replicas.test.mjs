import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { replicaBudget } from './replicas.mjs';

const database = 'postgres://fixture@postgres/fraud?pool_max_conns=4';
const pool = environment => ({ environment: { DATABASE_URL: database, ...environment } });
const databaseLimits = { schema: 9, legacy: 0, maxConnections: 100, reservedConnections: 3, trainerJobs: 1 };
const services = {
  frontend: {},
  'auth-service': pool(),
  'data-model-service': pool(),
  'data-model-worker': pool(),
  'ingestion-service': pool({ DATABASE_MAX_CONNS: '4' }),
  'ingestion-worker': pool({ WORKER_DATABASE_MAX_CONNS: '5' }),
  'decision-engine-service': pool({ DATABASE_MAX_CONNS: '4' }),
  'decision-engine-worker': pool({ DATABASE_MAX_CONNS: '22' }),
  'screening-service': pool(),
  'screening-worker': pool(),
  'screening-case-delivery-worker': pool({ DATABASE_MAX_CONNS: '2' }),
  'case-manager-service': pool({ DB_POOL_MAX_CONNS: '4' }),
  'case-manager-worker': pool({ DB_POOL_MAX_CONNS: '4' }),
  keycloak: { environment: { KC_DB_POOL_MAX_SIZE: '5' } },
};

test('Auth adds five connections after the v9 cutover', () => {
  const model = { ...services, 'auth-service': { ...services['auth-service'], scale: 2 } };
  assert.deepEqual(replicaBudget(model, databaseLimits), { required: 76, available: 80, highestRequested: 2 });
  assert.throws(() => replicaBudget(model, { ...databaseLimits, schema: 8 }), /one replica/);
  assert.throws(() => replicaBudget(model, { ...databaseLimits, legacy: 1 }), /one replica/);
});

test('the shared database budget governs counts above two', () => {
  const callbacks = { ...services, 'screening-case-delivery-worker': { ...services['screening-case-delivery-worker'], scale: 4 } };
  assert.deepEqual(replicaBudget(callbacks, databaseLimits), { required: 77, available: 80, highestRequested: 4 });

  const auth = { ...services, 'auth-service': { ...services['auth-service'], scale: 3 } };
  assert.throws(() => replicaBudget(auth, databaseLimits), /require 81 connections.*allows 80/);
  assert.throws(() => replicaBudget(auth, { ...databaseLimits, schema: 8, maxConnections: 110 }), /one replica/);
  assert.throws(() => replicaBudget(auth, { ...databaseLimits, legacy: 1, maxConnections: 110 }), /one replica/);
  assert.deepEqual(replicaBudget(auth, { ...databaseLimits, maxConnections: 110 }), { required: 81, available: 90, highestRequested: 3 });
});

test('the shared budget includes trainer, configured read pools and private-list writers', () => {
  const model = { ...services,
    'anomaly-trainer': pool(),
    'case-manager-service': { ...services['case-manager-service'], scale: 2 },
  };
  assert.deepEqual(replicaBudget(model, databaseLimits), { required: 78, available: 80, highestRequested: 2 });
  model['screening-service'] = pool({ PRIVATE_LIST_DATABASE_URL_FILE: '/run/secrets/private-lists' });
  assert.deepEqual(replicaBudget(model, databaseLimits), { required: 80, available: 80, highestRequested: 2 });
  model['ingestion-service'] = pool({ DATABASE_MAX_CONNS: '4', READ_DATABASE_URL: database, READ_DATABASE_MAX_CONNS: '4' });
  assert.throws(() => replicaBudget(model, databaseLimits), /require 84 connections/);
});

test('Frontend adds no direct pools and Ingestion and Data Model share the same database budget', () => {
  const frontend = { ...services, frontend: { scale: 3 } };
  const ingestion = { ...frontend,
    'ingestion-service': { ...services['ingestion-service'], scale: 2 },
    'ingestion-worker': { ...services['ingestion-worker'], scale: 2 },
  };
  const dataModelReplicas = {
    'data-model-service': { ...services['data-model-service'], scale: 2 },
    'data-model-worker': { ...services['data-model-worker'], scale: 2 },
  };
  assert.deepEqual(replicaBudget(frontend, databaseLimits), { required: 71, available: 80, highestRequested: 3 });
  assert.deepEqual(replicaBudget(ingestion, databaseLimits), { required: 80, available: 80, highestRequested: 3 });
  assert.deepEqual(replicaBudget({ ...frontend, ...dataModelReplicas }, databaseLimits),
    { required: 79, available: 80, highestRequested: 3 });
  assert.throws(() => replicaBudget({ ...ingestion, ...dataModelReplicas }, databaseLimits), /require 88 connections.*allows 80/);
});

test('Decision Engine API and worker replicas use their configured pools', () => {
  const model = { ...services, 'decision-engine-service': { ...services['decision-engine-service'], scale: 2 } };
  assert.deepEqual(replicaBudget(model, databaseLimits), { required: 75, available: 80, highestRequested: 2 });
  assert.throws(() => replicaBudget(model, { ...databaseLimits, maxConnections: 94 }), /require 75 connections.*allows 74/);
  const workers = { ...services, 'decision-engine-worker': { ...services['decision-engine-worker'], scale: 2 } };
  assert.throws(() => replicaBudget(workers, databaseLimits), /require 93 connections.*allows 80/);
  assert.deepEqual(replicaBudget(workers, { ...databaseLimits, maxConnections: 115 }),
    { required: 93, available: 95, highestRequested: 2 });
});

test('a source publication worker uses four connections from the shared budget', () => {
  const model = {
    ...services,
    'case-manager-worker': { ...services['case-manager-worker'], scale: 2 },
    'screening-source-worker': { environment: { SOURCE_DATABASE_URL_FILE: '/run/secrets/screening-source-dsn' } },
  };
  assert.deepEqual(replicaBudget(model, databaseLimits), { required: 79, available: 80, highestRequested: 2 });
  assert.throws(() => replicaBudget({ ...model, 'screening-source-worker': { ...model['screening-source-worker'], scale: 2 } }, databaseLimits),
    /require 83 connections.*allows 80/);
});

test('the runner rejects invalid counts, bound ports and unknown database consumers', () => {
  for (const scale of [0, -1, 1.5, Number.MAX_SAFE_INTEGER + 1]) {
    assert.throws(() => replicaBudget({ 'case-manager-worker': { scale } }, databaseLimits), /positive whole-number replica count/);
  }
  assert.throws(() => replicaBudget({ 'auth-service': { scale: 3, ports: [{}] } }, databaseLimits), /internal-only ports/);
  const model = { ...services, 'case-manager-worker': { ...services['case-manager-worker'], scale: 2 }, experimental: pool() };
  assert.throws(() => replicaBudget(model, databaseLimits), /pool limit for experimental/);
  model.experimental = { environment: { DATABASE_URL_FILE: '/run/secrets/database' } };
  assert.throws(() => replicaBudget(model, databaseLimits), /pool limit for experimental/);
});

test('the CLI reports the verified count while allowing a larger count that fits', () => {
  const script = fileURLToPath(new URL('./replicas.mjs', import.meta.url));
  const model = { services: { ...services, 'case-manager-worker': { ...services['case-manager-worker'], scale: 3 } } };
  const result = spawnSync(process.execPath, [script, '9', '0', '100', '3'], { input: JSON.stringify(model), encoding: 'utf8' });
  assert.equal(result.status, 0, result.stderr);
  assert.match(result.stdout, /79 of 80 PostgreSQL connections/);
  assert.match(result.stdout, /Highest requested replica count: 3\. Highest verified locally: 2 replicas per service/);
  assert.match(result.stderr, /exceeds the local failover tests/);
});
