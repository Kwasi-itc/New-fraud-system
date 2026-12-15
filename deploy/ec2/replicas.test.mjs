import assert from 'node:assert/strict';
import test from 'node:test';
import { replicaBudget } from './replicas.mjs';

const database = 'postgres://fixture@postgres/fraud?pool_max_conns=4';
const pool = environment => ({ environment: { DATABASE_URL: database, ...environment } });
const databaseLimits = { schema: 9, legacy: 0, maxConnections: 100, reservedConnections: 3, trainerJobs: 1 };
const services = {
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
  assert.deepEqual(replicaBudget(model, databaseLimits), { required: 76, available: 80 });
  assert.throws(() => replicaBudget(model, { ...databaseLimits, schema: 8 }), /one replica/);
  assert.throws(() => replicaBudget(model, { ...databaseLimits, legacy: 1 }), /one replica/);
});

test('the shared budget includes trainer, configured read pools and private-list writers', () => {
  const model = { ...services,
    'anomaly-trainer': pool(),
    'case-manager-service': { ...services['case-manager-service'], scale: 2 },
  };
  assert.deepEqual(replicaBudget(model, databaseLimits), { required: 78, available: 80 });
  model['screening-service'] = pool({ PRIVATE_LIST_DATABASE_URL_FILE: '/run/secrets/private-lists' });
  assert.deepEqual(replicaBudget(model, databaseLimits), { required: 80, available: 80 });
  model['ingestion-service'] = pool({ DATABASE_MAX_CONNS: '4', READ_DATABASE_URL: database, READ_DATABASE_MAX_CONNS: '4' });
  assert.throws(() => replicaBudget(model, databaseLimits), /require 84 connections/);
});

test('the runner rejects unsupported counts, bound ports and unknown database consumers', () => {
  assert.throws(() => replicaBudget({ 'case-manager-worker': { scale: 3 } }, databaseLimits), /one or two/);
  assert.throws(() => replicaBudget({ 'auth-service': { scale: 2, ports: [{}] } }, databaseLimits), /internal-only ports/);
  const model = { ...services, 'case-manager-worker': { ...services['case-manager-worker'], scale: 2 }, experimental: pool() };
  assert.throws(() => replicaBudget(model, databaseLimits), /pool limit for experimental/);
});
