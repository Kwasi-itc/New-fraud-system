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
  assert.deepEqual(replicaBudget(model, databaseLimits), { required: 76, available: 80, highestRequested: 2, live: 35, background: 41, backgroundLimit: 45, decisionJobs: 20 });
  assert.throws(() => replicaBudget(model, { ...databaseLimits, schema: 8 }), /one replica/);
  assert.throws(() => replicaBudget(model, { ...databaseLimits, legacy: 1 }), /one replica/);
});

test('the shared database budget governs counts above two', () => {
  const callbacks = { ...services, 'screening-case-delivery-worker': { ...services['screening-case-delivery-worker'], scale: 4 } };
  assert.deepEqual(replicaBudget(callbacks, databaseLimits), { required: 77, available: 80, highestRequested: 4, live: 30, background: 47, backgroundLimit: 50, decisionJobs: 20 });

  const auth = { ...services, 'auth-service': { ...services['auth-service'], scale: 3 } };
  assert.throws(() => replicaBudget(auth, databaseLimits), /require 81 connections.*allows 80/);
  assert.throws(() => replicaBudget(auth, { ...databaseLimits, schema: 8, maxConnections: 110 }), /one replica/);
  assert.throws(() => replicaBudget(auth, { ...databaseLimits, legacy: 1, maxConnections: 110 }), /one replica/);
  assert.deepEqual(replicaBudget(auth, { ...databaseLimits, maxConnections: 110 }), { required: 81, available: 90, highestRequested: 3, live: 40, background: 41, backgroundLimit: 50, decisionJobs: 20 });
});

test('the shared budget includes trainer, configured read pools and private-list writers', () => {
  const model = { ...services,
    'anomaly-trainer': pool(),
    'case-manager-service': { ...services['case-manager-service'], scale: 2 },
  };
  assert.deepEqual(replicaBudget(model, databaseLimits), { required: 78, available: 80, highestRequested: 2, live: 34, background: 44, backgroundLimit: 46, decisionJobs: 20 });
  model['screening-service'] = pool({ PRIVATE_LIST_DATABASE_URL_FILE: '/run/secrets/private-lists' });
  assert.deepEqual(replicaBudget(model, databaseLimits), { required: 80, available: 80, highestRequested: 2, live: 36, background: 44, backgroundLimit: 44, decisionJobs: 20 });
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
  assert.deepEqual(replicaBudget(frontend, databaseLimits), { required: 71, available: 80, highestRequested: 3, live: 30, background: 41, backgroundLimit: 50, decisionJobs: 20 });
  assert.deepEqual(replicaBudget(ingestion, databaseLimits), { required: 80, available: 80, highestRequested: 3, live: 34, background: 46, backgroundLimit: 46, decisionJobs: 20 });
  assert.deepEqual(replicaBudget({ ...frontend, ...dataModelReplicas }, databaseLimits),
    { required: 79, available: 80, highestRequested: 3, live: 34, background: 45, backgroundLimit: 46, decisionJobs: 20 });
  assert.throws(() => replicaBudget({ ...ingestion, ...dataModelReplicas }, databaseLimits), /require 88 connections.*allows 80/);
});

test('Decision Engine API and worker replicas use their configured pools', () => {
  const model = { ...services, 'decision-engine-service': { ...services['decision-engine-service'], scale: 2 } };
  assert.deepEqual(replicaBudget(model, databaseLimits), { required: 75, available: 80, highestRequested: 2, live: 34, background: 41, backgroundLimit: 46, decisionJobs: 20 });
  assert.throws(() => replicaBudget(model, { ...databaseLimits, maxConnections: 94 }), /require 75 connections.*allows 74/);
  const workers = { ...services, 'decision-engine-worker': { ...services['decision-engine-worker'], scale: 2 } };
  assert.throws(() => replicaBudget(workers, databaseLimits), /require 93 connections.*allows 80/);
  assert.deepEqual(replicaBudget(workers, { ...databaseLimits, maxConnections: 115 }),
    { required: 93, available: 95, highestRequested: 2, live: 30, background: 63, backgroundLimit: 65, decisionJobs: 40 });
});

test('a source publication worker uses four connections from the shared budget', () => {
  const model = {
    ...services,
    'case-manager-worker': { ...services['case-manager-worker'], scale: 2 },
    'screening-source-worker': { environment: { SOURCE_DATABASE_URL_FILE: '/run/secrets/screening-source-dsn' } },
  };
  assert.deepEqual(replicaBudget(model, databaseLimits), { required: 79, available: 80, highestRequested: 2, live: 30, background: 49, backgroundLimit: 50, decisionJobs: 20 });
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

test('pool-only changes and single replicas cannot bypass deployment limits', () => {
  const base = replicaBudget(services, databaseLimits);
  assert.equal(base.required, 71);
  assert.equal(base.background, 41);
  assert.equal(base.live, 30);
  const tuned = { ...services,
    'decision-engine-service': pool({ DATABASE_MAX_CONNS: '6' }),
    'decision-engine-worker': pool({ DATABASE_MAX_CONNS: '28' }),
    'anomaly-trainer': pool(),
  };
  assert.throws(() => replicaBudget(tuned, databaseLimits), /require 82 connections.*allows 80/);
  assert.throws(() => replicaBudget(services, { ...databaseLimits, maxConnections: NaN }), /Invalid database/);
  assert.throws(() => replicaBudget(services, { ...databaseLimits, liveReserve: 40 }), /Background pools require 41/);
  assert.throws(() => replicaBudget({ ...services, extra: pool() }, databaseLimits), /pool limit for extra/);
});

test('worker job limits apply across replicas independently of the connection ceiling', () => {
  const worker = { ...pool({ DATABASE_MAX_CONNS: '12', WORKER_ACTIVE_JOB_LIMIT: '8' }), scale: 2 };
  const model = { ...services, 'decision-engine-worker': worker };
  assert.equal(replicaBudget(model, { ...databaseLimits, decisionJobBudget: 16 }).decisionJobs, 16);
  assert.throws(() => replicaBudget(model, { ...databaseLimits, decisionJobBudget: 15 }), /16 concurrent jobs/);
  for (const invalid of ['0', '11', '-1', 'x']) {
    worker.environment.WORKER_ACTIVE_JOB_LIMIT = invalid;
    assert.throws(() => replicaBudget(model, databaseLimits), /two extra connections/);
  }
});

test('rollup reads require matching Ingestion capture and an explicit timeout', () => {
  const model = structuredClone(services);
  const api = model['decision-engine-service'].environment;
  api.ROLLUP_SHADOW_MODE = 'true';
  api.TENANT_DATA_READ_MODE = 'direct_db';
  assert.throws(() => replicaBudget(model, databaseLimits), /enabled Ingestion/);
  for (const name of ['ingestion-service', 'ingestion-worker']) {
    model[name].environment.ENABLE_ROLLUP_AGGREGATES = 'true';
  }
  api.AGGREGATE_SQL_STATEMENT_TIMEOUT = '0s';
  assert.throws(() => replicaBudget(model, databaseLimits), /bounded aggregate/);
  api.AGGREGATE_SQL_STATEMENT_TIMEOUT = '500ms';
  assert.equal(replicaBudget(model, databaseLimits).required, 71);
});

test('two smaller Decision workers and two APIs leave capacity for Ingestion rollup work', () => {
  const model = structuredClone(services);
  model['decision-engine-service'] = { ...pool({ DATABASE_MAX_CONNS: '3' }), scale: 2 };
  model['decision-engine-worker'] = { ...pool({ DATABASE_MAX_CONNS: '12', WORKER_ACTIVE_JOB_LIMIT: '10' }), scale: 2 };
  model['anomaly-trainer'] = pool();
  const ingestion = model['ingestion-worker'].environment;
  ingestion.ENABLE_ROLLUP_AGGREGATES = 'true';
  ingestion.ROLLUP_QUEUE_WORKERS = '2';
  assert.throws(() => replicaBudget(model, databaseLimits), /both rollup queues/);
  ingestion.WORKER_DATABASE_MAX_CONNS = '6';
  const budget = replicaBudget(model, { ...databaseLimits, decisionJobBudget: 20 });
  assert.equal(budget.required, 79);
  assert.equal(budget.decisionJobs, 20);
});

test('reporting has an independent deployment-wide reader budget', () => {
  const api = pool({ DATABASE_MAX_CONNS: '4', REPORTING_DATABASE_URL: 'postgres://reader/fraud', REPORTING_DATABASE_MAX_CONNS: '2' });
  const model = { ...services, 'decision-engine-service': { ...api, scale: 3 } };
  const budget = replicaBudget(model, { ...databaseLimits, reportingBudget: '6' });
  assert.equal(budget.reporting, 6);
  assert.equal(budget.required, 79);
  for (const reportingBudget of [undefined, 'bad', '5', '0']) {
    assert.throws(() => replicaBudget(model, { ...databaseLimits, reportingBudget }), /reader allocation/);
  }
});
