import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { createServer } from 'node:http';
import { once } from 'node:events';
import {
  validatePlan,
  baseline,
  measure,
  checkCapacity,
  safePoint,
  compare,
  recommend,
} from './calibration/advisor.mjs';
import { experiment, validateMixed } from './calibration/experiment.mjs';
import { verifyIsolation } from './calibration/lab.mjs';
import { records, generate } from './calibration/workload.mjs';
import { markdown } from './calibration/report.mjs';
import { OpenWalletSession } from '../../tools/stress-test/open-wallet.mjs';
import { ports, names, validate, evaluate } from './policy.mjs';

const api = 'decision-engine-service',
  worker = 'decision-engine-worker';
const read = (file) => JSON.parse(readFileSync(new URL(file, import.meta.url)));
const plan = { ...read('calibration/plan.json'), services: [api], repeats: 2, steps: [4], warmupSeconds: 0 };
const policy = read('policy.json');
policy.services[api].max = 2;
const model = Object.fromEntries(
  names.map((name) => [
    name,
    {
      cpus: 1,
      mem_limit: 256 * 2 ** 20,
      environment: {
        DATABASE_URL: 'postgres://postgres:5432/fraud?pool_max_conns=4',
        DB_POOL_MAX_CONNS: '4',
        WORKER_DATABASE_MAX_CONNS: '5',
        DATABASE_MAX_CONNS: name === worker ? '22' : name === 'screening-case-delivery-worker' ? '2' : '4',
      },
    },
  ]),
);
const host = {
  maxConnections: 100,
  reservedConnections: 3,
  connections: 35,
  activeConnections: 5,
  blocked: 0,
  databaseCpus: 0.4,
  cpuPercent: 50,
  cpus: 16,
  memory: 7 * 2 ** 30,
  freeMemory: 4 * 2 ** 30,
  memoryPercent: 44,
};
const sample = (counts = baseline(), time = 1000) => ({
  time,
  host: { ...host },
  services: Object.fromEntries(
    names.map((name) => [
      name,
      {
        count: counts[name],
        identity: name,
        ready: true,
        window: true,
        cpuPercent: 60,
        cpu: 0.6,
        memory: 100,
        ...(ports[name]
          ? { requests: 40, active: 0, p95: 180, errors: 0, checkoutMs: 0.5, acquired: 2 }
          : { due: 0, oldest: 0, running: 0 }),
      },
    ]),
  ),
});
function row(tps = 100, counts = baseline(), kind = 'wallet') {
  const step = {
    kind,
    workers: 4,
    achieved_rps: tps,
    ok_requests: 180,
    total_requests: 180,
    error_requests: 0,
    duration_seconds: 60,
    expectedSeconds: 60,
    latencies_ms: { e2e: { p95: 200 } },
    side: { achieved_rps: 15, routes: { cases: { p95: 40 } } },
  };
  return measure(
    step,
    [0, 15, 30, 45].map((t) => sample(counts, 1000 + t)),
    model,
    counts,
    policy,
    {},
    plan,
  );
}
test('only consecutive queue pressure can justify a worker comparison', () => {
  function pressure(depths) {
    const snapshots = depths.map((due, i) => {
      const s = sample(baseline(), 1000 + 10 * i);
      Object.assign(s.services[worker], { due, oldest: 40 });
      return s;
    });
    return measure(row(), snapshots, model, baseline(), policy, {}, plan).services[worker].backlog;
  }
  assert.equal(pressure([0, 3, 2, 3, 4]), false);
  assert.equal(pressure([1, 2, 2, 3]), true);
});

test('plan rejects invalid size, timing and unknown options before provisioning', () => {
  validatePlan(read('calibration/plan.json'));
  for (const invalid of [
    { steps: [] },
    { steps: [2, 2] },
    { stepSeconds: 5 },
    { services: ['other'] },
    { services: [api, api] },
    { services: [] },
    { readClients: 500 },
    { maxP95: 4 },
    { maxErrorPct: NaN },
    { minimumSamples: 0 },
    { maxRequests: 10 },
  ]) {
    assert.throws(() => validatePlan({ ...plan, ...invalid }));
  }
});
test('isolation requires a private project, network, loopback, database and no external provider', () => {
  const project = 'fraud-cal-test';
  const config = {
    name: project,
    volumes: { postgres_data: { name: project + '-data' } },
    networks: { default: { name: project + '_internal' } },
    services: {
      ...model,
      'api-gateway': { ports: [{ host_ip: '127.0.0.1', published: 18280, target: 8080 }] },
      postgres: {
        volumes: [{ type: 'volume', source: 'postgres_data', target: '/var/lib/postgresql/data' }],
      },
    },
  };
  verifyIsolation(config, project, 18280);
  for (const modify of [
    (x) => (x.name = 'prod'),
    (x) => (x.volumes.postgres_data.external = true),
    (x) => (x.networks.default.name = 'shared'),
    (x) => (x.services['api-gateway'].ports[0].host_ip = '0.0.0.0'),
    (x) => (x.services[api].environment.DATABASE_URL = 'postgres://elsewhere/fraud'),
    (x) => (x.services[api].environment.SCREENING_PROVIDER_URL = 'https://example.org'),
    (x) => (x.services[api].network_mode = 'host'),
  ]) {
    const changed = structuredClone(config);
    modify(changed);
    assert.throws(() => verifyIsolation(changed, project, 18280));
  }
});
test('combined capacity respects every service, shared live reserve, pressure and jobs', () => {
  const check = (after, h = host, p = policy) => checkCapacity(model, baseline(), after, h, p, {}).reason;
  assert.equal(check({ ...baseline(), [api]: 2 }), null);
  assert.equal(check({ ...baseline(), [api]: 4 }), 'host CPU');
  assert.equal(check(baseline(), { ...host, blocked: 1 }), 'database pressure');
  assert.equal(check(baseline(), host, { ...policy, connectionBudget: 61 }), 'live connection reserve');
  assert.throws(() => check({ ...baseline(), [worker]: 3 }, { ...host, maxConnections: 1000 }), /job/);
});
test('missing telemetry, errors, saturation and restart invalidate a step', () => {
  const base = row(),
    s = sample();
  Object.assign(s.services[api], { identity: 'new', checkoutMs: 40 });
  const bad = measure(
    { ...base, error_requests: 1, duration_seconds: 2 },
    [sample(), s],
    model,
    baseline(),
    policy,
    {},
    plan,
  );
  for (const problem of [
    'replicas changed',
    'insufficient samples',
    'API errors or pool wait',
    'request errors',
    'incomplete step',
  ])
    assert.ok(bad.holds.includes(problem));
  assert.equal(safePoint([base, bad, row(200)]), base);
});
test('rejects lucky peaks, unequal repeats, matched-load regressions and idle workers', () => {
  const a = [[row()], [row()]];
  assert.ok(compare(api, a, [[row(115)], [row(120)]], plan).accepted);
  assert.throws(() => compare(api, a, [], plan));
  assert.equal(compare(api, a, [[row(108)], [row(150)]], plan).accepted, false);
  assert.equal(compare(api, a, [[row(85)], [row(150)]], plan).accepted, false);
  assert.equal(compare(worker, a, a, plan).accepted, false);
  const queued = row(),
    drained = row();
  Object.assign(queued.services[worker], { backlog: 2, oldest: 20, endDue: 6 });
  Object.assign(drained.services[worker], { oldest: 10, endDue: 1 });
  const result = compare(worker, [[queued], [queued]], [[drained], [drained]], plan);
  assert.equal(result.gain, 50);
  assert.ok(result.accepted);
});
test('observe-only candidate uses measured signals and the existing controller honors an API-specific CPU threshold', () => {
  const candidate = recommend({
    model,
    policy,
    host,
    limits: {},
    counts: { ...baseline(), [api]: 2 },
    observations: { [api]: [row().services[api]] },
    readyTimes: [112],
    peakConnections: 44,
  });
  assert.equal(candidate.mode, 'observe');
  assert.equal(candidate.services[api].apiCpuPercent, 54);
  assert.equal(candidate.services[api].targetP95Ms, 180);
  assert.equal(candidate.services[worker].max, 1);
  assert.equal(candidate.upCooldownSeconds, 127);
  assert.ok(candidate.connectionBudget <= 80);
  let state, last;
  for (let i = 0; i <= candidate.upSamples; i++) {
    last = evaluate(model, sample(baseline(), 1000 + i * 15), candidate, {}, state);
    state = last.state;
  }
  assert.equal(last.action.name, api);
  candidate.services[api].apiCpuPercent = policy.idleCpuPercent;
  assert.throws(() => validate(candidate, model));
});
test('mixed validation detects target and side traffic regressions', () => {
  const base = row(100, baseline(), 'mixed');
  const after = structuredClone(base);
  after.side.routes.cases.p95 = 55;
  assert.deepEqual(validateMixed(base, after, { ...plan, targetTps: 120 }), [
    'TPS target missed',
    'mixed read regression',
  ]);
});
function simulation() {
  const live = baseline(),
    events = [],
    abort = new AbortController();
  const ctx = {
    client: { model, collect: async () => sample(live) },
    plan,
    policy,
    limits: {},
    signal: abort.signal,
    record: (e) => events.push(e),
    change: async (c, s, { name, before, after }) => {
      assert.equal(live[name], before);
      live[name] = after;
      return true;
    },
    window: async (c, { kind, counts }) => {
      assert.deepEqual(counts, live);
      return row(counts[api] === 1 ? 100 : 120, counts, kind);
    },
  };
  return { ctx, live, events, abort };
}
test('comparison reverses pair order, validates combined limits, then restores replicas', async () => {
  const { ctx, live, events } = simulation();
  const result = await experiment(ctx);
  assert.deepEqual(result.problems, []);
  assert.equal(result.chosen[api], 2);
  assert.deepEqual(live, baseline());
  assert.deepEqual(
    events.filter((e) => e.phase?.startsWith(api)).map((e) => e.counts[api]),
    [1, 2, 2, 1],
  );
  assert.equal(events.at(-1).type, 'restored');
  assert.match(markdown({ ...result, events, plan }), /Ready for observation/);
  assert.match(markdown({ ...result, events, plan }), /Wallet transactions\/s \| 100 \| 120/);
  assert.match(markdown({ ...result, events, plan }), /cases read p95 ms/);
  const smoke = await experiment({ ...ctx, smoke: true });
  assert.ok(smoke.problems.includes('smoke test only'));
});
test('exceptions and cancellation after scale-out both restore the starting counts', async () => {
  for (const cancel of [false, true]) {
    const { ctx, live, events, abort } = simulation();
    const run = ctx.window;
    ctx.window = async (c, opts) => {
      if (live[api] > 1) {
        if (!cancel) throw Error('probe failed');
        abort.abort();
      }
      return run(c, opts);
    };
    await assert.rejects(experiment(ctx), cancel ? /abort/i : /probe failed/);
    assert.deepEqual(live, baseline());
    assert.equal(events.at(-1).type, 'restored');
  }
});
test('deterministic workload preserves unique IDs and exercises the large payout rule', () => {
  const a = records(3),
    b = records(3);
  for (let i = 1; i <= 20; i++) {
    const { object_id: id, created_at: t, ...one } = a({});
    const { object_id: other, created_at: s, ...two } = b({});
    assert.notEqual(id, other);
    assert.deepEqual(one, two);
    if (i === 20) assert.equal(one.amount, 25000);
  }
});
test('open requests stay on loopback and use a single tenant with scored outcomes', async (t) => {
  const id = '00000000-0000-4000-8000-000000000001';
  const path = '/v1/tenants/' + id;
  let response = 'success',
    seen = 0;
  const server = createServer((req, res) => {
    seen++;
    assert.equal(req.headers.authorization, undefined);
    assert.equal(req.headers['x-tenant-id'], id);
    req.resume();
    res.setHeader('Content-Type', 'application/json');
    if (response === 'redirect') {
      res.writeHead(302, { location: '/elsewhere' });
      res.end();
      return;
    }
    if (req.url.endsWith('/dataset-update-jobs')) return res.end('null');
    if (req.url.endsWith('/cases')) return res.end('{"cases":null}');
    if (req.url.endsWith('/tables')) return res.end('{"tables":[]}');
    const decision = { outcome: 'approve', tenant_id: response === 'foreign' ? 'wrong' : id };
    res.end(JSON.stringify({ result: { results: response === 'missing' ? [] : [{ decision }] } }));
  });
  server.listen(0, '127.0.0.1');
  await once(server, 'listening');
  t.after(() => server.close());
  const origin = 'http://127.0.0.1:' + server.address().port;
  assert.throws(() => new OpenWalletSession('http://example.org', id));
  assert.throws(() => new OpenWalletSession(origin, 'bad'));
  const apiClient = new OpenWalletSession(origin, id);
  await assert.rejects(apiClient.postWithTiming('decisions', '/v1/tenants/another/decisions/all', {}));
  assert.equal(seen, 0);
  const result = await generate(
    { origin, tenant: { tenantId: id }, plan: { ...plan, maxRequests: 6 } },
    'mixed',
    2,
    2,
    new AbortController().signal,
  );
  assert.equal(result.ok_requests, 6);
  assert.equal(result.side.ok_requests, 6);
  for (response of ['foreign', 'missing', 'redirect']) {
    await assert.rejects(apiClient.postWithTiming('decisions', path + '/decisions/all', {}));
  }
  assert.equal(seen, 21);
});

test('throughput and latency must improve on the same measure across repeats', () => {
  const latencyWin = row(100);
  latencyWin.latencies_ms.e2e.p95 = 150;
  const r = compare(api, [[row()], [row()]], [[row(122)], [latencyWin]], plan);
  assert.equal(r.accepted, false);
});
test('an improvement without sustained CPU pressure does not authorize an automatic trigger', async () => {
  const { ctx } = simulation();
  const run = ctx.window;
  ctx.window = async (c, opts) => {
    const result = await run(c, opts);
    result.services[api].windows[1].cpuPercent = 0;
    return result;
  };
  const result = await experiment(ctx);
  assert.match(result.problems.join(' '), /sustained CPU/);
});
test('a failed restoration never leaves a successful result', async () => {
  const { ctx, events } = simulation();
  const apply = ctx.change;
  ctx.change = async (c, s, a) => {
    if (a.after === 1) throw Error('replica did not drain');
    return apply(c, s, a);
  };
  await assert.rejects(experiment(ctx), /did not drain/);
  assert.equal(events.at(-1).type, 'pending');
});
