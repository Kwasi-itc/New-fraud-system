import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { apiWindow, usage } from './measure.mjs';
import { validate, evaluate, names, ports } from './policy.mjs';
import { change, exposition } from './control.mjs';

const defaults = JSON.parse(readFileSync(new URL('./policy.json', import.meta.url)));
const policy = { ...defaults, upSamples: 2, downSamples: 2 };
const model = Object.fromEntries(
  names.map((name) => [
    name,
    {
      cpus: 1,
      mem_limit: 256 * 1048576,
      environment: {
        DATABASE_URL: 'postgres://localhost/test?pool_max_conns=4',
        DB_POOL_MAX_CONNS: '4',
        WORKER_DATABASE_MAX_CONNS: '5',
        DATABASE_MAX_CONNS:
          name === 'decision-engine-worker' ? '22' : name === 'screening-case-delivery-worker' ? '2' : '4',
      },
    },
  ]),
);
const api = 'decision-engine-service',
  worker = 'decision-engine-worker';
const host = {
  maxConnections: 100,
  reservedConnections: 3,
  connections: 26,
  blocked: 0,
  databaseCpus: 0.3,
  cpuPercent: 32,
  cpus: 16,
  freeMemory: 3 * 2 ** 30,
  memory: 7 * 2 ** 30,
  memoryPercent: 42,
};
const baseline = () => ({
  time: 1000,
  host: { ...host },
  services: Object.fromEntries(
    names.map((name) => [
      name,
      {
        identity: name,
        count: 1,
        ready: true,
        window: true,
        cpuPercent: 0,
        cpu: 0,
        memory: 0,
        ...(ports[name]
          ? { requests: 0, p95: 0, active: 0, checkoutMs: 0, errors: 0 }
          : { due: 0, oldest: 0, running: 0 }),
      },
    ]),
  ),
});
const busy = { requests: 90, p95: 350, cpuPercent: 77 };
function run(sample, n = 3, state = {}) {
  let result;
  for (let i = 0; i < n; i++) {
    result = evaluate(model, structuredClone(sample), policy, {}, state);
    sample.time += 15;
    state = result.state;
  }
  return result;
}

test('validates policy and resource bounds before any action', () => {
  validate(policy, model);
  for (const patch of [
    { mode: 'enabled' },
    { upSamples: 0 },
    { minimumRequests: NaN },
    { downSamples: 1.5 },
    { services: { ...policy.services, [api]: { min: 0, max: 2 } } },
  ])
    assert.throws(() => validate({ ...policy, ...patch }, model));
  assert.throws(() => validate(policy, { ...model, [api]: { ...model[api], ports: [{}] } }));
  assert.throws(() => validate(policy, { ...model, [api]: { ...model[api], cpus: 0 } }));
});

test('requires sustained load, resets on identity change or telemetry gap, observes cooldown', () => {
  const sample = baseline();
  Object.assign(sample.services[api], busy);
  const warm = run(sample, 2);
  assert.equal(warm.action, null);
  const fired = run(sample, 1, warm.state);
  assert.deepEqual(fired.action, { name: api, before: 1, after: 2, reason: 'CPU and latency' });
  assert.equal(fired.current.required, 61);
  assert.equal(run(sample, 1, { ...fired.state, changedAt: sample.time }).blocked[api], 'cooldown');
  sample.services[api].identity = 'changed';
  assert.equal(run(sample, 1, fired.state).action, null);
  sample.services[api].identity = api;
  sample.time += 100;
  assert.equal(run(sample, 1, fired.state).action, null);
});

test('no scale on slow DB, saturated host, excessive errors or checkout wait', () => {
  for (const patch of [
    { blocked: 1 },
    { databaseCpus: 4 },
    { cpus: 14 },
    { freeMemory: 1 },
    { connections: 78 },
    { memoryPercent: 96 },
    { cpuPercent: 95 },
    { memory: 1000 },
  ]) {
    const sample = baseline();
    Object.assign(sample.services[api], busy);
    Object.assign(sample.host, patch);
    const d = run(sample);
    assert.equal(d.action, null);
    assert.ok(d.blocked[api]);
  }
  for (const patch of [
    { errors: 4 },
    { checkoutMs: 30 },
    { requests: 9 },
    { cpuPercent: 3 },
    { p95: 10 },
    { window: false },
  ]) {
    const sample = baseline();
    Object.assign(sample.services[api], busy, patch);
    assert.equal(run(sample).action, null);
  }
});

test('one service per cycle, deployment gate protects worker allocation and job slots', () => {
  const s = baseline();
  Object.assign(s.services[worker], { due: 12, oldest: 30 });
  assert.match(run(s).blocked[worker], /83 connections/);
  s.host.maxConnections = 1000;
  assert.equal(run(s).action.name, worker);
  Object.assign(s.services[api], busy);
  assert.equal(run(s).action.name, api);
  assert.match(run(s).blocked[worker] ?? '', /^$/);
  const d = run(s);
  const guarded = evaluate(model, s, policy, { decisionJobBudget: 20 }, d.state);
  assert.match(guarded.blocked[worker], /concurrent jobs/);
  assert.equal(d.current.ceiling, 150);
  assert.match(exposition(s, d, false), /fraud_proposed_delta\{service="decision-engine-service"\} 1/);
});

test('no shrink with live work, and never below configured minimum', () => {
  const s = baseline();
  assert.equal(run(s).action, null);
  Object.assign(s.services[api], { count: 2, active: 1 });
  Object.assign(s.services['case-manager-worker'], { count: 2, running: 1 });
  assert.equal(run(s).action, null);
  s.services[api].active = 0;
  assert.equal(run(s).action.after, 1);
});

test('aggregates distribution across replicas, ignores counter resets and measures real usage', () => {
  const row = {
    started: 'start',
    active: 0,
    errors: 0,
    capacity: 4,
    acquired: 0,
    checkouts: 4,
    checkoutMicros: 1000,
    emptyCheckouts: 1,
    bins: [0, 0, 0],
    bounds: [50, 100],
  };
  const sample = apiWindow(
    [
      { ...row, id: 'a', bins: [98, 0, 0] },
      { ...row, id: 'b', bins: [0, 2, 0] },
    ],
    { a: row, b: row },
    5,
  );
  assert.equal(sample.p95, 50);
  assert.equal(sample.rps, 20);
  assert.equal(sample.capacity, 8);
  assert.equal(apiWindow([{ ...row, id: 'a' }], { a: { ...row, bins: [1, 0, 0] } }, 1).window, false);
  assert.deepEqual(usage({ CPUPerc: '125%', MemUsage: '8MiB / 1GiB' }), { cpu: 1.25, memory: 8388608 });
  assert.throws(() => usage({}));
});

test('refuses concurrent changes and rolls back an unhealthy scale-out', async () => {
  const sample = { members: { [api]: [{ id: 'x', started: 't' }] } };
  const action = { name: api, before: 1, after: 2 };
  const calls = [];
  const client = {
    inventory: async () => sample.members,
    readApis: async () => {},
    scale: async (n, c) => calls.push([n, c]),
  };
  const opts = { pause: async () => {}, attempts: 2 };
  await assert.rejects(change(client, sample, action, opts), /restored/);
  assert.deepEqual(calls, [
    [api, 2],
    [api, 1],
  ]);
  client.inventory = async () => ({ [api]: [{ id: 'other', started: 't' }] });
  await assert.rejects(change(client, sample, action, opts), /changed/);
  assert.equal(calls.length, 2);
});

test('rechecks work before removing a replica', async () => {
  const sample = {
    members: { [api]: [{ id: 'a' }, { id: 'b' }] },
    services: { [api]: { window: true, active: 1 } },
  };
  assert.equal(
    await change({ inventory: async () => sample.members, collect: async () => sample }, sample, {
      name: api,
      before: 2,
      after: 1,
    }),
    false,
  );
});

test('keeps a live reserve under a tighter policy even when Postgres allows 1000 connections', () => {
  const s = baseline();
  s.host.maxConnections = 1000;
  Object.assign(s.services[worker], { due: 101, oldest: 91 });
  const { state } = run(s, 2);
  const result = evaluate(model, s, { ...policy, connectionBudget: 90 }, {}, state);
  assert.equal(result.action, null);
  assert.equal(result.blocked[worker], 'live connection reserve');
  const changed = evaluate(model, s, { ...policy, connectionBudget: 95 }, { liveReserve: 35 }, state);
  assert.equal(changed.action, null);
  assert.equal(changed.blocked[worker], 'live connection reserve');
});

test('a shrinking queue and newly scheduled work both prevent worker changes', () => {
  const s = baseline();
  s.host.maxConnections = 1000;
  Object.assign(s.services[worker], { due: 10, oldest: 50 });
  const { state } = run(s, 2);
  s.services[worker].due = 2;
  assert.equal(run(s, 1, state).action, null);
  Object.assign(s.services[worker], { count: 2, due: 1, oldest: 1 });
  assert.equal(run(s).action, null);
});

test('failed rollback requires operator intervention', async () => {
  const sample = { members: { [api]: [{ id: 'x', started: 't' }] } };
  const client = {
    inventory: async () => sample.members,
    scale: async () => {
      throw Error('unavailable');
    },
  };
  await assert.rejects(change(client, sample, { name: api, before: 1, after: 2 }), /failed to recover/);
});
