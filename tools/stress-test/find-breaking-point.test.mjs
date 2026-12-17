import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { copyFileSync, mkdirSync, mkdtempSync, readFileSync, readdirSync, realpathSync, rmSync, writeFileSync } from 'node:fs';
import { createServer } from 'node:http';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { ClientSession, walletRecord } from './app.mjs';
import { generateClientKeyPair } from '../../backend/auth-service/scripts/client-proof.mjs';

const appUrl = new URL('./app.mjs', import.meta.url).href;

function fixture(t) {
  const root = realpathSync(mkdtempSync(path.join(os.tmpdir(), 'breaking-point-')));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const tool = path.join(root, 'tools/stress-test');
  mkdirSync(tool, { recursive: true });
  const script = path.join(tool, 'find-breaking-point.mjs');
  copyFileSync(new URL('./find-breaking-point.mjs', import.meta.url), script);
  // Stop at authentication to verify CLI selection without sending load.
  writeFileSync(path.join(tool, 'app.mjs'), `
    export * from '${appUrl}';
    export class ClientSession {
      constructor(...args) { this.args = args; }
      async token() { throw new Error(JSON.stringify(this.args)); }
    }
  `);
  const origin = 'http://demo.example.test:8088';
  for (const [dir, id] of [[tool, 'bundled'], [path.join(root, '.local/demo-seed-fraud-ec2'), 'ec2']]) {
    mkdirSync(path.join(dir, 'client-keys/wallet-api'), { recursive: true });
    writeFileSync(path.join(dir, 'state.json'), JSON.stringify({ target: { origin }, tenants: {
      'wallet-api': { tenant_id: `${id}-tenant`, client_id: `${id}-client` },
    } }));
  }
  return { root, origin, run: (...args) => {
    const result = spawnSync(process.execPath, [script, ...args], { encoding: 'utf8', timeout: 15000 });
    if (result.error) throw result.error;
    return result;
  } };
}

test('large payouts reach the seeded merchant rule only when explicitly requested', () => {
  for (let i = 0; i < 30; i++) {
    assert.ok(walletRecord().amount <= 915);
    const row = walletRecord({ largePayout: true });
    assert.equal(row.txn_type, 'payout');
    assert.equal(row.route, '/v1/payouts');
    assert.equal(row.currency, 'GHS');
    assert.equal(row.amount, 5000);
  }
});

test('invalid large payout intervals fail before authentication', t => {
  const { run } = fixture(t);
  for (const value of [[], ['0'], ['-2'], ['1.2'], ['9007199254740992']]) {
    const result = run('--large-payout-every', ...value);
    assert.equal(result.status, 1);
    assert.match(result.stderr, /--large-payout-every requires a positive whole number/);
    assert.doesNotMatch(result.stderr, /bundled-client/);
  }
});

test('the payout interval spans clients and counts a failed large payout only as an attempt', t => {
  const { root, run } = fixture(t);
  const out = path.join(root, 'results');
  // Simulate six records without issuing HTTP requests or waiting for a timed step.
  writeFileSync(path.join(root, 'tools/stress-test/app.mjs'), `
    let attempts = 0;
    Date.now = () => attempts >= 6 ? 5000 : 0;
    globalThis.setTimeout = callback => callback();
    export * from '${appUrl}';
    export function walletRecord({ largePayout }) {
      attempts++;
      if (largePayout !== (attempts % 3 === 0)) throw Error('wrong payout interval');
      return { object_id: String(attempts) };
    }
    export class ClientSession {
      async token() {}
      async postWithTiming(service, path, record) {
        if (service === 'ingestion' && record.object_id === '3') throw Error('fixture rejection');
        return { serverTiming: {} };
      }
    }
  `);
  const result = run('--large-payout-every', '3', '--steps', '2', '--step-seconds', '5', '--out', out);
  assert.equal(result.status, 0, result.stderr);
  const [id] = readdirSync(out);
  const step = JSON.parse(readFileSync(path.join(out, id, 'step-2w.json'), 'utf8'));
  assert.equal(step.total_requests, 6);
  assert.equal(step.large_payout_attempts, 2);
  assert.equal(step.large_payout_successes, 1);
  assert.equal(step.error_requests, 1);
  assert.deepEqual(step.server_latencies_ms, {});
  assert.match(result.stdout, /server samples=0\/5 p50=n\/a p95=n\/a/);
  const analysis = JSON.parse(run('--analyze', path.join(out, id, 'summary.json')).stdout);
  assert.equal(analysis.primary_bottleneck, 'insufficient_server_timing');
  assert.equal(analysis.safe_server_p95_ms, null);
  assert.equal(analysis.autoscaling_thresholds.scale_out.server_e2e_p95_ms_gt, null);
  assert.equal(analysis.autoscaling_thresholds.scale_in.server_e2e_p95_ms_lt, null);
});

test('breaking point records every reported stage and pairs only matching totals', t => {
  const { root, run } = fixture(t);
  const out = path.join(root, 'results');
  const ingest = { bind: 0.1, queue: 0, model: 0.3, validate: 0.4, upsert: 0.5, audit: 0.6,
    commit: 0.7, tx: 1.8, service: 2.6, total: 3 };
  const decide = { bind: 0.2, queue: 0.3, prepare: 0.4, scenarios: 0.5, metadata: 0.6, trigger: 0.7,
    rules: 0.8, anomaly: 0, screening: 0, eval: 2.5, persist: 1, service: 5.5, total: 6 };
  const header = timings => Object.entries(timings).map(([k, v]) => `${k};dur=${v}`).join(', ');
  const responses = [
    header(ingest), header(decide),
    'enqueue;dur=1.25, total;dur=2', 'new_stage;desc="extra, other;dur=90";dur=0.75, invalid;dur=-1',
    null, 'rules;dur=1.2, total;dur=7',
  ];
  // Use the real response parser and summaries. Advance the clock after three pairs.
  writeFileSync(path.join(root, 'tools/stress-test/app.mjs'), `
    export * from '${appUrl}';
    import { ClientSession as Base } from '${appUrl}';
    const responses = ${JSON.stringify(responses)};
    Date.now = () => responses.length ? 0 : 5000;
    globalThis.setTimeout = callback => callback();
    export class ClientSession extends Base {
      async token() { return 'fixture-token'; }
      constructor(...args) {
        super(...args);
        this.fetch = async () => {
          const timing = responses.shift();
          return new Response('{}', { headers: timing ? { 'Server-Timing': timing } : {} });
        };
      }
    }
  `);
  const result = run('--steps', '1', '--step-seconds', '5', '--out', out);
  assert.equal(result.status, 0, result.stderr);
  assert.match(result.stdout, /server samples=1\/3/);
  const dir = path.join(out, readdirSync(out)[0]);
  const step = JSON.parse(readFileSync(path.join(dir, 'step-1w.json'), 'utf8'));
  const summary = JSON.parse(readFileSync(path.join(dir, 'summary.json'), 'utf8'));
  assert.deepEqual(summary.steps, [step]);
  const stages = step.server_latencies_ms;
  for (const [leg, timings] of Object.entries({ ingest, decide })) {
    for (const [key, ms] of Object.entries(timings)) {
      const name = `${leg}_${key}`;
      const count = key === 'total' || name === 'decide_rules' ? 2 : 1;
      assert.equal(stages[name].count, count, name);
      assert.equal(stages[name].min, name === 'ingest_total' ? 2 : ms, name);
    }
  }
  assert.equal(stages.decide_rules.mean, 1);
  assert.equal(stages.decide_new_stage.p95, 0.75);
  assert.equal(stages.ingest_enqueue.p95, 1.25);
  assert.equal(stages.decide_other, undefined);
  assert.equal(stages.decide_invalid, undefined);
  assert.equal(stages.ingest_overhead.count, 2);
  assert.equal(stages.decide_overhead.count, 2);
  assert.equal(stages.server_e2e.count, 1);
  assert.equal(stages.server_e2e.p95, 9);
  const [columns, ...rows] = readFileSync(path.join(dir, 'server-timing.csv'), 'utf8').trim().split('\n');
  assert.equal(columns, 'workers,ok_requests,stage,count,min_ms,mean_ms,p50_ms,p90_ms,p95_ms,p99_ms,p999_ms,max_ms');
  assert.deepEqual(rows.map(row => row.split(',')[2]), Object.keys(stages));
  assert.ok(rows.includes('1,3,decide_new_stage,1,0.75,0.75,0.75,0.75,0.75,0.75,0.75,0.75'));
});

test('--prod selects the EC2 state, wallet key directory, and saved origin', t => {
  const { root, origin, run } = fixture(t);
  const result = run('--prod', '--connect-host', '172.31.42.171');
  assert.match(result.stdout, /Target=http:\/\/demo\.example\.test:8088/);
  assert.ok(result.stderr.includes(JSON.stringify([origin, 'ec2-tenant', 'ec2-client',
    path.join(root, '.local/demo-seed-fraud-ec2/client-keys/wallet-api'), '172.31.42.171'])));
});

test('--merchant-payouts selects the qualifying Wallet workload', t => {
  const { run } = fixture(t);
  assert.match(run('--merchant-payouts', '--large-payout-every', '5').stderr, /Choose either/);
  assert.match(run('--merchant-payouts').stdout, /Workload=merchant-payouts/);
  assert.match(run().stdout, /Workload=standard/);
});

test('merchant payout workload crosses the dormant merchant gate with valid Wallet fields', () => {
  for (let i = 0; i < 64; i++) {
    const record = walletRecord({ merchantPayouts: true });
    assert.equal(record.txn_type, 'payout');
    assert.equal(record.route, '/v1/payouts');
    assert.equal(record.currency, 'GHS');
    assert.ok(record.amount > 5000 && record.amount < 20000);
    assert.match(record.merchant_id, /^merchant-[a-j]$/);
    assert.equal(record.key_id, `key-${record.merchant_id}-1`);
    assert.ok(Number.isFinite(Date.parse(record.created_at)));
    assert.ok(walletRecord().amount <= 915);
  }
});

test('without --prod the bundled credentials and local target are unchanged', t => {
  const { root, run } = fixture(t);
  const result = run();
  assert.ok(result.stderr.includes(JSON.stringify(['http://localhost:8098', 'bundled-tenant', 'bundled-client',
    path.join(root, 'tools/stress-test/client-keys/wallet-api')])));
});

test('--prod never falls back to bundled credentials if EC2 state is missing', t => {
  const { root, run } = fixture(t);
  rmSync(path.join(root, '.local/demo-seed-fraud-ec2/state.json'));
  const result = run('--prod');
  assert.equal(result.status, 1);
  assert.ok(result.stderr.includes(path.join('demo-seed-fraud-ec2', 'state.json')));
  assert.doesNotMatch(result.stderr, /bundled-client/);
});

test('--prod honors an explicit --target', t => {
  const { run } = fixture(t);
  const result = run('--prod', '--target', 'https://another.example.test/');
  assert.match(result.stderr, /\["https:\/\/another\.example\.test","ec2-tenant","ec2-client"/);
});

test('--connect-host is rejected outside --prod before authentication', t => {
  const { run } = fixture(t);
  const result = run('--connect-host', '172.31.42.171');
  assert.equal(result.status, 1);
  assert.match(result.stderr, /--connect-host requires --prod/);
  assert.doesNotMatch(result.stderr, /bundled-client/);
});

test('private transport preserves the public Host and signed OAuth audience', async t => {
  const { root } = fixture(t);
  const keyDir = path.join(root, 'test-key');
  generateClientKeyPair(keyDir);
  const requests = [];
  const server = createServer(async (req, res) => {
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    requests.push({ host: req.headers.host, path: req.url, authorization: req.headers.authorization,
      body: Buffer.concat(chunks).toString() });
    res.setHeader('Content-Type', 'application/json');
    res.end(req.url === '/oauth/token'
      ? '{"access_token":"fixture-token","token_type":"Bearer","expires_in":60}' : '{"ok":true}');
  });
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  t.after(() => { server.close(); server.closeAllConnections(); });
  const publicHost = `127.0.0.2:${server.address().port}`;
  const origin = `http://${publicHost}`;
  const session = new ClientSession(origin, 'tenant', 'c2cef4ac-0940-4856-a08b-770ebfdd96ea', keyDir, '127.0.0.1');
  assert.deepEqual(await session.post('ingestion', '/fixture', { example: true }), { ok: true });
  assert.deepEqual(requests.map(r => [r.path, r.host]), [
    ['/oauth/token', publicHost], ['/services/ingestion/fixture', publicHost],
  ]);
  const assertion = new URLSearchParams(requests[0].body).get('client_assertion');
  const claims = JSON.parse(Buffer.from(assertion.split('.')[1], 'base64url'));
  assert.equal(claims.aud, `${origin}/oauth/token`);
  assert.equal(requests[1].authorization, 'Bearer fixture-token');
});
