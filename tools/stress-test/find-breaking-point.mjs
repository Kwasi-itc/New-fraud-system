#!/usr/bin/env node
/**
 * Step-load breaking-point finder for the fraud detection pipeline.
 * Ramps concurrent workers (delay=0ms) in fixed-duration steps until
 * error rate >= 5% or p95 E2E latency >= 5000ms (or all steps finish).
 *
 * Usage:
 *   node tools/stress-test/find-breaking-point.mjs
 *   node tools/stress-test/find-breaking-point.mjs --prod --steps 1,2 --step-seconds 10
 *   node tools/stress-test/find-breaking-point.mjs --target http://localhost:8098 --steps 4,8,16,24,32,48,64,96,128 --step-seconds 25
 *   node tools/stress-test/find-breaking-point.mjs --analyze stress-tests/breaking-point/20261211-114126/summary.json
 */
import { existsSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs';
import { isIPv4 } from 'node:net';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

import { ClientSession, recordServerE2e, recordServerLeg, summarize, walletRecord } from './app.mjs';

const HERE = path.dirname(fileURLToPath(import.meta.url));
const REPO_ROOT = path.resolve(HERE, '../..');
const EC2_DEMO_DIR = path.join(REPO_ROOT, '.local/demo-seed-fraud-ec2');

export function isPrivateHost(value) {
  if (!isIPv4(value)) return false;
  const [first, second] = value.split('.').map(Number);
  return first === 10 || (first === 172 && second >= 16 && second <= 31) || (first === 192 && second === 168);
}

function parseArgs(argv) {
  const opts = {
    target: null,
    prod: false,
    connectHost: null,
    merchantPayouts: false,
    steps: [4, 8, 16, 24, 32, 48, 64, 96, 128],
    stepSeconds: 25,
    largePayoutEvery: null,
    maxErrorPct: 5,
    maxP95Ms: 5000,
    analyzePath: null,
    out: path.join(REPO_ROOT, 'stress-tests/breaking-point'),
  };
  for (let i = 0; i < argv.length; i += 1) {
    const k = argv[i];
    const v = argv[i + 1];
    if (k === '--analyze' && v) {
      opts.analyzePath = path.resolve(v);
      i += 1;
    } else if (k === '--open-tenant') {
      if (!v || v.startsWith('--')) throw new Error('--open-tenant requires a tenant UUID');
      opts.openTenant = v;
      i += 1;
    } else if (k === '--prod') {
      opts.prod = true;
    } else if (k === '--merchant-payouts') {
      opts.merchantPayouts = true;
    } else if (k === '--connect-host') {
      if (!isPrivateHost(v)) throw new Error('--connect-host requires a private IPv4 address');
      opts.connectHost = v;
      i += 1;
    } else if (k === '--target') {
      if (!v || v.startsWith('--')) throw new Error('--target requires a gateway URL');
      opts.target = v.replace(/\/+$/, '');
      i += 1;
    } else if (k === '--out') {
      if (!v || v.startsWith('--')) throw new Error('--out requires a directory');
      opts.out = path.resolve(v);
      i += 1;
    } else if (k === '--steps' && v) {
      opts.steps = v
        .split(',')
        .map((x) => Math.max(1, Number(x.trim())))
        .filter((x) => Number.isFinite(x));
      i += 1;
    } else if (k === '--large-payout-every') {
      if (!/^[1-9]\d*$/.test(v ?? '') || !Number.isSafeInteger(Number(v))) {
        throw new Error('--large-payout-every requires a positive whole number');
      }
      opts.largePayoutEvery = Number(v);
      i += 1;
    } else if (k === '--step-seconds' && v) {
      opts.stepSeconds = Math.max(5, Number(v) || 25);
      i += 1;
    } else if (k === '--max-error-pct' && v) {
      opts.maxErrorPct = Math.max(0.1, Number(v) || 5);
      i += 1;
    } else if (k === '--max-p95-ms' && v) {
      opts.maxP95Ms = Math.max(100, Number(v) || 5000);
      i += 1;
    }
  }
  if (opts.merchantPayouts && opts.largePayoutEvery !== null) {
    throw new Error('Choose either --merchant-payouts or --large-payout-every');
  }
  if (opts.connectHost && !opts.prod) throw new Error('--connect-host requires --prod');
  if (opts.openTenant && (!opts.target || opts.prod || opts.connectHost)) {
    throw new Error('--open-tenant requires --target on a local lab and cannot use --prod');
  }
  if (opts.openTenant && (!opts.steps.length || opts.steps.some(n => !Number.isSafeInteger(n) || n > 256) ||
      !Number.isFinite(opts.stepSeconds) || opts.stepSeconds > 900)) throw new Error('Invalid open workload size');
  return opts;
}

function cliSession(opts, stateJson, keysDir) {
  const t = stateJson.tenants?.['wallet-api'];
  if (!t) throw new Error('Tenant wallet-api not found in state.json');
  const tenantId = t.tenant_id || t.id;
  const clientId = t.client_id;
  const keyDir = path.join(keysDir, 'wallet-api');

  const connect = opts.connectHost ? [opts.connectHost] : [];
  return new ClientSession(opts.target, tenantId, clientId, keyDir, ...connect);
}

// The caller warms a shared session before the timed interval.
export async function runStep(workersCount, opts, api, errorLabel = (e) => String(e?.message || 'unknown').slice(0, 100)) {
  const deadlineMs = Date.now() + opts.stepSeconds * 1000;
  const startedMs = Date.now();

  const legs = { ingest: [], decide: [], e2e: [] };
  const stages = {};
  const errorCounts = Object.create(null);
  let total = 0;
  let ok = 0;
  let err = 0;
  let largePayoutAttempts = 0;
  let largePayoutSuccesses = 0;

  async function workerLoop() {
    while (!opts.signal?.aborted && Date.now() < deadlineMs && total < (opts.attemptLimit ?? Infinity)) {
      total += 1;
      // One sequence per step across all clients, assigned before the first await.
      const largePayout = opts.largePayoutEvery !== null && total % opts.largePayoutEvery === 0;
      if (opts.merchantPayouts || largePayout) largePayoutAttempts += 1;
      const record = (opts.makeRecord ?? walletRecord)({ largePayout, merchantPayouts: opts.merchantPayouts });
      const t0 = performance.now();
      try {
        const ingT0 = performance.now();
        const ingRes = await api.postWithTiming('ingestion', `/v1/tenants/${api.tenantId}/ingest/wallet_transactions`, record);
        const ingMs = performance.now() - ingT0;

        const fields = Object.fromEntries(Object.entries(record).filter(([k]) => k !== 'object_id'));
        const decT0 = performance.now();
        const decRes = await api.postWithTiming('decisions', `/v1/tenants/${api.tenantId}/decisions/all`, {
          object_id: record.object_id,
          object_type: 'wallet_transactions',
          fields,
        });
        const decMs = performance.now() - decT0;
        const e2eMs = performance.now() - t0;

        legs.ingest.push(ingMs);
        legs.decide.push(decMs);
        legs.e2e.push(e2eMs);

        recordServerLeg(stages, 'ingest', ingRes.serverTiming, ingMs);
        recordServerLeg(stages, 'decide', decRes.serverTiming, decMs);
        recordServerE2e(stages, ingRes.serverTiming, decRes.serverTiming);
        ok += 1;
        if (opts.merchantPayouts || largePayout) largePayoutSuccesses += 1;
      } catch (e) {
        err += 1;
        const msg = errorLabel(e);
        errorCounts[msg] = (errorCounts[msg] || 0) + 1;
      }
      if (opts.workerDelayMs > 0) {
        const wait = Math.min(opts.workerDelayMs, deadlineMs - Date.now());
        if (wait > 0) await new Promise((resolve) => setTimeout(resolve, wait));
      }
    }
  }

  await Promise.all(Array.from({ length: workersCount }, () => workerLoop()));
  const endedMs = Date.now();
  const dur = Math.max(0.001, (endedMs - startedMs) / 1000);
  const serverLatencies = {};
  for (const [k, vals] of Object.entries(stages)) {
    if (vals.length > 0) serverLatencies[k] = summarize(vals);
  }

  return {
    workers: workersCount,
    started_at: new Date(startedMs).toISOString(),
    ended_at: new Date(endedMs).toISOString(),
    duration_seconds: Math.round(dur * 100) / 100,
    total_requests: total,
    ok_requests: ok,
    error_requests: err,
    large_payout_attempts: largePayoutAttempts,
    large_payout_successes: largePayoutSuccesses,
    error_rate_pct: total ? Math.round((err / total) * 10000) / 100 : 0,
    achieved_rps: Math.round((ok / dur) * 100) / 100,
    latencies_ms: {
      ingest: summarize(legs.ingest),
      decide: summarize(legs.decide),
      e2e: summarize(legs.e2e),
    },
    server_latencies_ms: serverLatencies,
    error_counts: errorCounts,
  };
}

export function serverTimingCsv(steps) {
  const stats = ['min', 'mean', 'p50', 'p90', 'p95', 'p99', 'p999', 'max'];
  const rows = [['workers', 'ok_requests', 'stage', 'count', ...stats.map((key) => `${key}_ms`)]];
  for (const step of steps) {
    for (const [stage, samples] of Object.entries(step.server_latencies_ms)) {
      // Stage names are prefixed HTTP tokens. All other fields are numbers.
      rows.push([step.workers, step.ok_requests, stage, samples.count, ...stats.map((key) => samples[key])]);
    }
  }
  return rows.map((row) => row.join(',')).join('\n') + '\n';
}

export function stopReason(step, peakRps, opts) {
  const workers = step.workers;
  if (step.total_requests >= opts.attemptLimit) return `attempt limit reached at ${workers} workers`;
  if (step.error_rate_pct >= opts.maxErrorPct) {
    return `error_rate_pct=${step.error_rate_pct}% >= ${opts.maxErrorPct}% at ${workers} workers`;
  }
  const p95 = step.latencies_ms?.e2e?.p95;
  if (p95 >= opts.maxP95Ms) {
    return `client_e2e_p95=${p95}ms >= ${opts.maxP95Ms}ms at ${workers} workers`;
  }
  const minPeakPct = opts.minPeakPct ?? 70;
  if (peakRps > 0 && step.achieved_rps < peakRps * (minPeakPct / 100) && workers >= 16) {
    return `throughput collapsed (${step.achieved_rps} tx/s < ${minPeakPct}% of peak ${peakRps} tx/s) at ${workers} workers`;
  }
  return null;
}

export function analyzeCapacity(steps, opts = {}) {
  if (!Array.isArray(steps) || steps.length === 0) {
    return null;
  }
  const baseServerP95 = steps[0].server_latencies_ms?.server_e2e?.p95 ?? null;
  let safeStep = null;
  let kneeStep = null;
  let firstErrorStep = null;
  let peakStep = steps[0];

  for (const step of steps) {
    if (step.achieved_rps > peakStep.achieved_rps) {
      peakStep = step;
    }
    const srvP95 = step.server_latencies_ms?.server_e2e?.p95;
    if (!firstErrorStep && step.error_requests > 0) {
      firstErrorStep = step;
    }
    if (!kneeStep && baseServerP95 > 0 && srvP95 > baseServerP95 * 2 && step.workers > steps[0].workers) {
      kneeStep = step;
    }
    if (step.error_requests === 0 && !stopReason(step, peakStep.achieved_rps, opts) &&
        (!kneeStep || step.workers < kneeStep.workers)) {
      safeStep = step;
    }
  }

  const lastStep = steps[steps.length - 1];
  const errKeys = Object.keys(lastStep.error_counts || {});
  const dqP95 = lastStep.server_latencies_ms?.decide_queue?.p95;
  const iqP95 = lastStep.server_latencies_ms?.ingest_queue?.p95;
  const safeServerP95 = safeStep?.server_latencies_ms?.server_e2e?.p95 ?? null;

  let bottleneck = 'none_detected';
  let scalingAdvice = 'Headroom available; increase --steps to find the ceiling.';
  if (lastStep.total_requests >= opts.attemptLimit) {
    bottleneck = 'runner_attempt_limit';
    scalingAdvice = 'The load generator reached its sample limit. Shorten each step and repeat before drawing capacity conclusions.';
  } else if (errKeys.some((k) => k.includes('429') && k.includes('create_all_decisions_failed'))) {
    bottleneck = 'aggregate_or_db_concurrency_limit';
    scalingAdvice =
      'Decision requests returned 429. Check queue wait, AGGREGATE_QUERY_CONCURRENCY_LIMIT and DATABASE_MAX_CONNS against the shared Postgres budget before adding replicas.';
  } else if (errKeys.some((k) => k.includes('Client token exchange failed with HTTP 429'))) {
    bottleneck = 'auth_token_rate_limit';
    scalingAdvice = 'Workers hit /oauth/token rate limit. Reuse/cache tokens per client rather than scaling decision containers.';
  } else if (dqP95 > 10 || iqP95 > 10) {
    bottleneck = 'service_concurrency_slots';
    scalingAdvice = 'Requests are queueing on service slots (queue_p95 > 10ms). Scale out Go service replicas (within DB connection budget).';
  } else if (baseServerP95 === null || dqP95 === undefined || iqP95 === undefined) {
    bottleneck = 'insufficient_server_timing';
    scalingAdvice = 'Check Server-Timing coverage on both responses before using server latency or queue wait to size replicas.';
  } else if (firstErrorStep || kneeStep || stopReason(lastStep, peakStep.achieved_rps, opts)) {
    bottleneck = 'cpu_or_db_saturation';
    scalingAdvice = 'Check application CPU, database waits and load generator utilization to identify the cause of the slowdown.';
  }

  return {
    safe_workers: safeStep?.workers ?? null,
    safe_tps: safeStep?.achieved_rps ?? null,
    safe_server_p95_ms: safeServerP95,
    peak_tps: peakStep.achieved_rps,
    peak_workers: peakStep.workers,
    knee_workers: kneeStep?.workers ?? null,
    first_error_workers: firstErrorStep?.workers ?? null,
    primary_bottleneck: bottleneck,
    scaling_advice: scalingAdvice,
    autoscaling_thresholds: {
      scale_out: {
        server_e2e_p95_ms_gt: safeServerP95 === null ? null : Math.round(safeServerP95 * 1.75),
        queue_p95_ms_gt: 10,
        error_rate_pct_gt: 0.5,
        sustained_for: '1-2 min',
      },
      scale_in: {
        tps_lt: safeStep ? Math.round(safeStep.achieved_rps * 0.3 * 100) / 100 : null,
        server_e2e_p95_ms_lt: baseServerP95 === null ? null : Math.round(baseServerP95 * 1.25),
        queue_p95_ms_eq: 0,
        sustained_for: '5-10 min',
      },
    },
  };
}

async function main() {
  const opts = parseArgs(process.argv.slice(2));
  if (opts.analyzePath) {
    const raw = JSON.parse(readFileSync(opts.analyzePath, 'utf8'));
    const analysis = analyzeCapacity(raw.steps || [], raw.config ?? {});
    console.log(JSON.stringify(analysis, null, 2));
    return;
  }
  const localFile = (name) => existsSync(path.join(HERE, name))
    ? path.join(HERE, name)
    : path.join(REPO_ROOT, '.local/demo', name);
  const keysDir = opts.prod ? path.join(EC2_DEMO_DIR, 'client-keys') : localFile('client-keys');
  const statePath = opts.prod ? path.join(EC2_DEMO_DIR, 'state.json') : localFile('state.json');
  const stateJson = opts.openTenant ? null : JSON.parse(readFileSync(statePath, 'utf8'));
  const open = opts.openTenant
    ? new (await import('./open-wallet.mjs')).OpenWalletSession(opts.target, opts.openTenant)
    : null;
  if (opts.prod) {
    opts.target ??= stateJson.target?.origin;
    if (!opts.target) throw new Error('EC2 seed state has no saved origin; pass --target with the EC2 gateway URL');
    const target = new URL(opts.target);
    if (!['http:', 'https:'].includes(target.protocol) || target.username || target.password ||
        target.pathname !== '/' || target.search || target.hash) {
      throw new Error('--prod requires an HTTP(S) gateway origin without credentials, path, query, or fragment');
    }
    opts.target = target.origin;
    if (opts.connectHost && target.protocol !== 'http:') {
      throw new Error('--connect-host is only for private HTTP gateways');
    }
  } else {
    opts.target ??= 'http://localhost:8098';
  }

  const runId = new Date().toISOString().replace(/[-:]/g, '').replace(/\..+/, '').replace('T', '-');
  const runDir = path.join(opts.out, runId);
  mkdirSync(runDir, { recursive: true });

  const results = [];
  let peakRps = 0;
  let breakingReason = null;

  const via = opts.connectHost ? ` via ${opts.connectHost}` : '';
  const workload = opts.merchantPayouts ? 'merchant-payouts' :
    opts.largePayoutEvery ? `large-payout-every-${opts.largePayoutEvery}` : 'standard';
  console.log(`[breaking-point] Target=${opts.target}${via} | Steps=${opts.steps.join(',')} | ${opts.stepSeconds}s/step | Workload=${workload}`);

  for (const workers of opts.steps) {
    const api = open ?? cliSession(opts, stateJson, keysDir);
    if (!open) await api.token();
    const step = await runStep(workers, opts, api);
    results.push(step);
    writeFileSync(path.join(runDir, `step-${workers}w.json`), JSON.stringify(step, null, 2) + '\n');

    if (step.achieved_rps > peakRps) peakRps = step.achieved_rps;
    const cP50 = step.latencies_ms.e2e.p50;
    const cP95 = step.latencies_ms.e2e.p95;
    const cP99 = step.latencies_ms.e2e.p99;
    const server = step.server_latencies_ms.server_e2e;
    const dqP95 = step.server_latencies_ms.decide_queue?.p95 ?? 'n/a';
    const iqP95 = step.server_latencies_ms.ingest_queue?.p95 ?? 'n/a';

    console.log(
      `[step ${workers}w] ok=${step.ok_requests}/${step.total_requests} err=${step.error_rate_pct}% | ` +
        `tps=${step.achieved_rps} tx/s | client p50=${cP50} p95=${cP95} p99=${cP99}ms | ` +
        `server samples=${server?.count ?? 0}/${step.ok_requests} p50=${server?.p50 ?? 'n/a'} p95=${server?.p95 ?? 'n/a'}ms | ` +
        `queue_p95=(ing=${iqP95}, dec=${dqP95})ms`
    );

    breakingReason = stopReason(step, peakRps, opts);
    if (breakingReason) break;
    // Brief 3s cooldown between steps so transient sockets settle
    await new Promise((r) => setTimeout(r, 3000));
  }

  const capacity = analyzeCapacity(results, opts);
  const final = {
    hostname: os.hostname(),
    config: opts,
    peak_tps: peakRps,
    breaking_reason: breakingReason || 'completed all configured steps without hitting stop thresholds',
    capacity_recommendation: capacity,
    steps: results,
  };
  writeFileSync(path.join(runDir, 'summary.json'), JSON.stringify(final, null, 2) + '\n');
  writeFileSync(path.join(runDir, 'server-timing.csv'), serverTimingCsv(results));
  console.log(`\n[breaking-point] Done -> ${runDir} | Peak=${peakRps} tx/s | Reason=${final.breaking_reason}`);
  if (capacity) {
    console.log('[capacity-advisor]', JSON.stringify(capacity, null, 2));
  }
}

if (process.argv[1] && pathToFileURL(path.resolve(process.argv[1])).href === import.meta.url) {
  main().catch((e) => {
    console.error('[breaking-point] FAILED:', e);
    process.exit(1);
  });
}
