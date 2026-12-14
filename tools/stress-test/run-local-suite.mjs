#!/usr/bin/env node
/**
 * Local 4-worker Stress Test Suite (zero LAN/Wi-Fi network hop).
 * Runs the same two scenarios as the 4-device test against localhost:
 *   Scenario 1: 4 concurrent workers x 2000 records, 100ms delay
 *   Scenario 2: 4 concurrent workers x 2000 records, 0ms delay
 *
 * Usage:
 *   node tools/stress-test/run-local-suite.mjs
 *   node tools/stress-test/run-local-suite.mjs --target http://localhost:8098 --workers 4 --count 2000 --delays 100,0
 */
import { existsSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

import {
  ClientSession,
  disbursementRecord,
  renderHtmlReport,
  summarize,
  walletRecord,
} from './app.mjs';

const HERE = path.dirname(fileURLToPath(import.meta.url));
const REPO_ROOT = path.resolve(HERE, '../..');

function parseArgs(argv) {
  const opts = {
    target: 'http://localhost:8098',
    workers: 4,
    count: 2000,
    tenant: 'both',
    delays: [100, 0],
    out: path.join(REPO_ROOT, 'stress-tests/local-suite'),
  };
  for (let i = 0; i < argv.length; i += 1) {
    const k = argv[i];
    const v = argv[i + 1];
    if (k === '--target' && v) {
      opts.target = v.replace(/\/+$/, '');
      i += 1;
    } else if (k === '--workers' && v) {
      opts.workers = Math.max(1, Number(v) || 4);
      i += 1;
    } else if (k === '--count' && v) {
      opts.count = Math.max(1, Number(v) || 2000);
      i += 1;
    } else if (k === '--tenant' && v) {
      opts.tenant = v;
      i += 1;
    } else if (k === '--delays' && v) {
      opts.delays = v
        .split(',')
        .map((x) => Math.max(0, Number(x.trim())))
        .filter((x) => Number.isFinite(x));
      i += 1;
    } else if (k === '--out' && v) {
      opts.out = path.resolve(v);
      i += 1;
    }
  }
  return opts;
}

const SERVER_KEYS = [
  'ingest_bind',
  'ingest_queue',
  'ingest_model',
  'ingest_validate',
  'ingest_upsert',
  'ingest_audit',
  'ingest_commit',
  'ingest_tx',
  'ingest_total',
  'ingest_overhead',
  'decide_bind',
  'decide_queue',
  'decide_prepare',
  'decide_scenarios',
  'decide_metadata',
  'decide_trigger',
  'decide_rules',
  'decide_anomaly',
  'decide_screening',
  'decide_eval',
  'decide_persist',
  'decide_total',
  'decide_overhead',
  'server_e2e',
];

function emptyServerLegs() {
  return Object.fromEntries(SERVER_KEYS.map((k) => [k, []]));
}

function summarizeLegs(legs, serverLegs, meta) {
  const serverLatencies = {};
  for (const [k, vals] of Object.entries(serverLegs)) {
    if (vals.length > 0) serverLatencies[k] = summarize(vals);
  }
  const dur = Math.max(0.001, meta.durationSeconds);
  return {
    ...meta,
    duration_seconds: Math.round(dur * 100) / 100,
    achieved_rps: Math.round((meta.ok_requests / dur) * 100) / 100,
    error_rate_pct: meta.total_requests
      ? Math.round((meta.error_requests / meta.total_requests) * 10000) / 100
      : 0,
    latencies_ms: {
      token: summarize(legs.token),
      ingest: summarize(legs.ingest),
      decide: summarize(legs.decide),
      e2e: summarize(legs.e2e),
    },
    server_latencies_ms: serverLatencies,
    slowdowns: [],
  };
}

async function runWorker(workerIdx, opts, delayMs, stateJson, keysDir, onProgress) {
  const wanted = opts.tenant === 'both' ? ['wallet-api', 'disbursements'] : [opts.tenant];
  const clients = {};
  for (const slug of wanted) {
    const t = stateJson.tenants?.[slug];
    if (!t) throw new Error(`Tenant ${slug} not found in state.json`);
    clients[slug] = {
      api: new ClientSession(opts.target, t.tenant_id || t.id, t.client_id, path.join(keysDir, slug)),
      trigger: slug === 'wallet-api' ? 'wallet_transactions' : 'disbursement_payouts',
    };
  }

  const legs = { token: [], ingest: [], decide: [], e2e: [] };
  const serverLegs = emptyServerLegs();
  let total = 0;
  let ok = 0;
  let err = 0;
  let lastError = null;
  const startedMs = Date.now();

  const rec = (k, v) => {
    if (typeof v === 'number' && Number.isFinite(v)) serverLegs[k].push(v);
  };

  for (let seq = 1; seq <= opts.count; seq += 1) {
    const slug = wanted[Math.floor(Math.random() * wanted.length)];
    const { api, trigger } = clients[slug];
    const record = slug === 'wallet-api' ? walletRecord() : disbursementRecord();
    total += 1;
    const t0 = performance.now();
    try {
      if (!api.cachedToken || Date.now() >= api.expiresAt - 15_000) {
        const tokT0 = performance.now();
        await api.token();
        legs.token.push(performance.now() - tokT0);
      }
      const ingT0 = performance.now();
      const ingRes = await api.postWithTiming('ingestion', `/v1/tenants/${api.tenantId}/ingest/${trigger}`, record);
      const ingMs = performance.now() - ingT0;
      legs.ingest.push(ingMs);
      const ingSt = ingRes.serverTiming;
      rec('ingest_bind', ingSt.bind);
      rec('ingest_queue', ingSt.queue);
      rec('ingest_model', ingSt.model);
      rec('ingest_validate', ingSt.validate);
      rec('ingest_upsert', ingSt.upsert);
      rec('ingest_audit', ingSt.audit);
      rec('ingest_commit', ingSt.commit);
      rec('ingest_tx', ingSt.tx);
      rec('ingest_total', ingSt.total);
      if (typeof ingSt.total === 'number') rec('ingest_overhead', Math.max(0, ingMs - ingSt.total));

      const fields = Object.fromEntries(Object.entries(record).filter(([k]) => k !== 'object_id'));
      const decT0 = performance.now();
      const decRes = await api.postWithTiming('decisions', `/v1/tenants/${api.tenantId}/decisions/all`, {
        object_id: record.object_id,
        object_type: trigger,
        fields,
      });
      const decMs = performance.now() - decT0;
      const e2eMs = performance.now() - t0;
      legs.decide.push(decMs);
      legs.e2e.push(e2eMs);
      const decSt = decRes.serverTiming;
      rec('decide_bind', decSt.bind);
      rec('decide_queue', decSt.queue);
      rec('decide_prepare', decSt.prepare);
      rec('decide_scenarios', decSt.scenarios);
      rec('decide_metadata', decSt.metadata);
      rec('decide_trigger', decSt.trigger);
      rec('decide_rules', decSt.rules);
      rec('decide_anomaly', decSt.anomaly);
      rec('decide_screening', decSt.screening);
      rec('decide_eval', decSt.eval);
      rec('decide_persist', decSt.persist);
      rec('decide_total', decSt.total);
      if (typeof decSt.total === 'number') rec('decide_overhead', Math.max(0, decMs - decSt.total));
      if (typeof ingSt.total === 'number' && typeof decSt.total === 'number') {
        rec('server_e2e', ingSt.total + decSt.total);
      }
      ok += 1;
      onProgress?.(true, e2eMs, typeof ingSt.total === 'number' && typeof decSt.total === 'number' ? ingSt.total + decSt.total : null);
    } catch (e) {
      err += 1;
      lastError = e.message;
      onProgress?.(false, null, null);
    }
    if (delayMs > 0 && seq < opts.count) {
      await new Promise((r) => setTimeout(r, delayMs));
    }
  }

  return {
    workerIdx,
    legs,
    serverLegs,
    lastError,
    summary: summarizeLegs(legs, serverLegs, {
      device_id: `${os.hostname()}-worker-${workerIdx}`,
      hostname: os.hostname(),
      config: { target: opts.target, tenant: opts.tenant, count: opts.count, delay_ms: delayMs },
      durationSeconds: (Date.now() - startedMs) / 1000,
      total_requests: total,
      ok_requests: ok,
      error_requests: err,
    }),
  };
}

async function main() {
  const opts = parseArgs(process.argv.slice(2));
  const keysDir = existsSync(path.join(HERE, 'client-keys'))
    ? path.join(HERE, 'client-keys')
    : path.join(REPO_ROOT, '.local/demo/client-keys');
  const statePath = existsSync(path.join(HERE, 'state.json'))
    ? path.join(HERE, 'state.json')
    : path.join(REPO_ROOT, '.local/demo/state.json');
  if (!existsSync(statePath)) throw new Error(`Missing state.json at ${statePath}`);
  const stateJson = JSON.parse(readFileSync(statePath, 'utf8'));

  const runId = new Date().toISOString().replace(/[-:]/g, '').replace(/\..+/, '').replace('T', '-');
  const suiteDir = path.join(opts.out, runId);
  mkdirSync(suiteDir, { recursive: true });

  for (const delayMs of opts.delays) {
    const scenarioDir = path.join(suiteDir, `delay-${delayMs}ms`);
    mkdirSync(scenarioDir, { recursive: true });
    console.log(`\n[local-suite] Starting ${opts.workers} workers x ${opts.count} records (delay=${delayMs}ms) -> ${opts.target}`);

    const startedMs = Date.now();
    const targetTotal = opts.workers * opts.count;
    let progDone = 0;
    let progOk = 0;
    let progErr = 0;
    let lastClientE2e = null;
    let lastServerE2e = null;

    const timer = setInterval(() => {
      const elapsedSec = Math.max(0.1, (Date.now() - startedMs) / 1000);
      const rps = (progOk / elapsedSec).toFixed(2);
      const cStr = lastClientE2e !== null ? `${lastClientE2e.toFixed(1)}ms` : 'n/a';
      const sStr = lastServerE2e !== null ? `${lastServerE2e.toFixed(1)}ms` : 'n/a';
      console.log(
        `[local-suite] delay=${delayMs}ms progress=${progDone}/${targetTotal} | ok=${progOk} err=${progErr} | ` +
          `rate=${rps} tx/s | last_client_e2e=${cStr} | last_server_e2e=${sStr}`
      );
    }, 3000);

    let workers;
    try {
      workers = await Promise.all(
        Array.from({ length: opts.workers }, (_, i) =>
          runWorker(i + 1, opts, delayMs, stateJson, keysDir, (succeeded, cMs, sMs) => {
            progDone += 1;
            if (succeeded) {
              progOk += 1;
              lastClientE2e = cMs;
              if (sMs !== null) lastServerE2e = sMs;
            } else {
              progErr += 1;
            }
          })
        )
      );
    } finally {
      clearInterval(timer);
    }
    const totalDur = (Date.now() - startedMs) / 1000;

    const combinedLegs = { token: [], ingest: [], decide: [], e2e: [] };
    const combinedServerLegs = emptyServerLegs();
    let total = 0;
    let ok = 0;
    let err = 0;
    for (const w of workers) {
      writeFileSync(path.join(scenarioDir, `worker-${w.workerIdx}.summary.json`), JSON.stringify(w.summary, null, 2) + '\n');
      for (const k of ['token', 'ingest', 'decide', 'e2e']) combinedLegs[k].push(...w.legs[k]);
      for (const k of SERVER_KEYS) combinedServerLegs[k].push(...w.serverLegs[k]);
      total += w.summary.total_requests;
      ok += w.summary.ok_requests;
      err += w.summary.error_requests;
    }

    const aggregate = summarizeLegs(combinedLegs, combinedServerLegs, {
      device_id: `${os.hostname()}-${opts.workers}w-aggregate`,
      hostname: os.hostname(),
      config: { target: opts.target, tenant: opts.tenant, workers: opts.workers, count_per_worker: opts.count, delay_ms: delayMs },
      durationSeconds: totalDur,
      total_requests: total,
      ok_requests: ok,
      error_requests: err,
    });
    writeFileSync(path.join(scenarioDir, 'summary.json'), JSON.stringify(aggregate, null, 2) + '\n');
    writeFileSync(
      path.join(scenarioDir, 'report.html'),
      renderHtmlReport(`Local ${opts.workers}-Worker Suite (delay=${delayMs}ms)`, aggregate)
    );

    const srvMean = aggregate.server_latencies_ms?.server_e2e?.mean || 0;
    const srvTps = srvMean > 0 ? ((opts.workers * 1000) / srvMean).toFixed(2) : 'n/a';
    console.log(
      `[local-suite] delay=${delayMs}ms done in ${aggregate.duration_seconds}s | ok=${ok}/${total} | ` +
        `achieved=${aggregate.achieved_rps} tx/s | client_e2e_p50=${aggregate.latencies_ms.e2e.p50}ms | ` +
        `server_e2e_p50=${aggregate.server_latencies_ms?.server_e2e?.p50 ?? 'n/a'}ms | est_${opts.workers}w_server_tps=${srvTps}`
    );
  }
  console.log(`\n[local-suite] Reports written to ${suiteDir}`);
}

main().catch((e) => {
  console.error('[local-suite] FAILED:', e);
  process.exit(1);
});
