#!/usr/bin/env node
/**
 * Single-device Transaction & Stress Test Runner (Node.js 20+, zero npm deps).
 * Follows the same native fetch + in-process exchangeClientProofDetails pattern
 * as docker/test-fraud-scenarios-ec2.mjs.
 *
 * Usage:
 *   node tools/stress-test/app.mjs
 * Then open http://localhost:8099
 */
import { randomBytes, randomUUID } from 'node:crypto';
import { existsSync, mkdirSync, readdirSync, readFileSync, statSync, writeFileSync } from 'node:fs';
import http from 'node:http';
import os from 'node:os';
import path from 'node:path';
import { Readable } from 'node:stream';
import { fileURLToPath, pathToFileURL } from 'node:url';

const HERE = path.dirname(fileURLToPath(import.meta.url));
const REPO_ROOT = path.resolve(HERE, '../..');
const IN_REPO = existsSync(path.join(REPO_ROOT, 'backend/auth-service/scripts/client-proof.mjs'));

const proofModulePath = existsSync(path.join(HERE, 'client-proof.mjs'))
  ? path.join(HERE, 'client-proof.mjs')
  : path.join(REPO_ROOT, 'backend/auth-service/scripts/client-proof.mjs');

// The open-workspace load generator does not require the former Auth backend.
async function exchangeClientProofDetails(...args) {
  const proof = await import(pathToFileURL(proofModulePath).href);
  return proof.exchangeClientProofDetails(...args);
}

const SCOPES = ['ingest:write', 'decisions:evaluate', 'decisions:read'];
const CATEGORIES = ['retail', 'food', 'transport', 'utilities', 'gaming', 'services'];
const NETWORKS = ['network_a', 'network_b', 'network_c'];
const AGENTS = ['MerchantPOS/3.2', 'okhttp/4.12.0', 'Java/17 merchant-sdk/2.1', 'MerchantWeb/1.9', 'node-fetch/3.3'];
const COLLECTION_NARRATIONS = ['Order payment', 'Bill payment', 'Ticket', 'Subscription', 'Top-up'];
const PAYOUT_NARRATIONS = ['Refund', 'Winnings payout', 'Cashback', 'Agent commission', 'Supplier settlement'];

function pick(arr, random = Math.random) {
  return arr[Math.floor(random() * arr.length)];
}

export function walletRecord({ merchantPayouts = false, largePayout = false, random = Math.random } = {}) {
  const letter = 'abcdefghij'[Math.floor(random() * 10)];
  const payout = merchantPayouts || largePayout || random() < 0.2;
  // Mixed workloads hit the threshold exactly. The merchant comparison samples above it.
  const base = merchantPayouts ? 5001 : 15;
  const amount = largePayout ? 5000 : Math.round((base + random() * (payout ? 900 : 250)) * 100) / 100;
  const idx = letter.charCodeAt(0) - 97;
  return {
    object_id: `wtx-${randomBytes(10).toString('hex')}`,
    merchant_id: `merchant-${letter}`,
    merchant_category: CATEGORIES[idx % CATEGORIES.length],
    key_id: `key-merchant-${letter}-1`,
    txn_type: payout ? 'payout' : 'collection',
    amount,
    currency: 'GHS',
    customer_wallet: `2330000${String(1 + Math.floor(random() * 4000)).padStart(5, '0')}`,
    network: pick(NETWORKS, random),
    source_ip: idx % 2 === 0 ? `198.51.100.${10 + idx * 4}` : `203.0.113.${10 + idx * 4}`,
    user_agent: AGENTS[idx % AGENTS.length],
    route: payout ? '/v1/payouts' : '/v1/collections',
    narration: pick(payout ? PAYOUT_NARRATIONS : COLLECTION_NARRATIONS, random),
    status: 'success',
    created_at: new Date().toISOString(),
  };
}

export function disbursementRecord() {
  const letter = 'abcdefgh'[Math.floor(Math.random() * 8)];
  const idx = letter.charCodeAt(0) - 97;
  const floatId = idx < 3 ? 'float-1' : idx < 5 ? 'float-2' : 'float-3';
  return {
    object_id: `dp-${randomBytes(10).toString('hex')}`,
    client_id: `client-${letter}`,
    float_account_id: floatId,
    batch_id: `stress-${randomBytes(4).toString('hex')}`,
    batch_size: 12,
    amount: Math.round((80 + Math.random() * 650) * 100) / 100,
    currency: 'GHS',
    beneficiary_account: `23359${idx}${String(1 + Math.floor(Math.random() * 350)).padStart(5, '0')}`,
    beneficiary_name: `Beneficiary ${letter.toUpperCase()}-0001`,
    channel: ['portal', 'api', 'sftp'][idx % 3],
    initiated_by: `ops-${letter}-1`,
    approved_by: `approver-${letter}-1`,
    created_at: new Date().toISOString(),
  };
}

function percentile(sorted, p) {
  if (!sorted.length) return 0;
  if (sorted.length === 1) return Math.round(sorted[0] * 1000) / 1000;
  const rank = (p / 100) * (sorted.length - 1);
  const lo = Math.floor(rank);
  const hi = Math.ceil(rank);
  if (lo === hi) return Math.round(sorted[lo] * 1000) / 1000;
  return Math.round((sorted[lo] + (rank - lo) * (sorted[hi] - sorted[lo])) * 1000) / 1000;
}

export function summarize(values) {
  if (!values.length) {
    return { count: 0, min: 0, mean: 0, p50: 0, p90: 0, p95: 0, p99: 0, p999: 0, max: 0 };
  }
  const s = [...values].sort((a, b) => a - b);
  const sum = s.reduce((a, b) => a + b, 0);
  return {
    count: s.length,
    min: Math.round(s[0] * 1000) / 1000,
    mean: Math.round((sum / s.length) * 1000) / 1000,
    p50: percentile(s, 50),
    p90: percentile(s, 90),
    p95: percentile(s, 95),
    p99: percentile(s, 99),
    p999: percentile(s, 99.9),
    max: Math.round(s[s.length - 1] * 1000) / 1000,
  };
}

export function parseServerTiming(headerValue) {
  const out = Object.create(null);
  if (!headerValue) return out;
  // A quoted description can contain commas, semicolons and escaped quotes.
  const header = headerValue.includes('"')
    ? headerValue.replace(/"(?:\\.|[^"\\])*"/g, (s) => /^\d+(?:\.\d+)?$/.test(s.slice(1, -1)) ? s.slice(1, -1) : '""')
    : headerValue;
  for (const part of header.split(',')) {
    const [key, ...params] = part.split(';');
    const name = key.trim();
    if (!/^[!#$%&'*+.^_`|~a-zA-Z0-9-]+$/.test(name)) continue;
    for (const param of params) {
      const match = param.trim().match(/^dur\s*=\s*(\d+(?:\.\d+)?)$/i);
      if (match && Number.isFinite(Number(match[1]))) {
        out[name] = Number(match[1]);
        break;
      }
    }
  }
  return out;
}

export function recordServerLeg(samples, leg, timings, elapsedMs) {
  for (const [name, ms] of Object.entries(timings)) {
    if (!Number.isFinite(ms) || ms < 0) continue;
    // Keep the historical client-derived overhead series separate from a header of that name.
    const key = name === 'overhead' ? `${leg}_header_overhead` : `${leg}_${name}`;
    (samples[key] ??= []).push(ms);
  }
  if (Number.isFinite(timings.total) && timings.total >= 0) {
    (samples[`${leg}_overhead`] ??= []).push(Math.max(0, elapsedMs - timings.total));
  }
}

export function recordServerE2e(samples, ingest, decide) {
  if (!Number.isFinite(ingest.total) || !Number.isFinite(decide.total)) return null;
  const ms = ingest.total + decide.total;
  (samples.server_e2e ??= []).push(ms);
  return ms;
}

export function extractDecisionInfo(payload) {
  const results = payload?.result?.results;
  if (!Array.isArray(results)) return { outcome: 'scored', score: null, rules: [] };
  let outcome = 'scored';
  let score = null;
  const hits = [];
  for (const r of results) {
    if (r?.decision?.outcome) outcome = String(r.decision.outcome);
    if (r?.decision?.score !== undefined) score = r.decision.score;
    for (const ex of r?.rule_executions || []) {
      if (ex?.outcome === 'hit' && ex?.rule_name) {
        hits.push({ name: ex.rule_name, mod: ex.score_modifier ?? 0 });
      }
    }
  }
  hits.sort((a, b) => b.mod - a.mod);
  return { outcome, score, rules: hits.map((h) => (h.mod ? `${h.name} (+${h.mod})` : h.name)) };
}

export function renderHtmlReport(title, summary) {
  const esc = (v) => String(v ?? '').replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
  const roundMs = (v) => Math.round(Number(v) || 0).toLocaleString();
  const legNames = {
    e2e: 'Full flow (Ingest + Decide)',
    ingest: 'Ingestion',
    decide: 'Decision scoring',
    token: 'Auth token',
  };
    const rows = ['e2e', 'ingest', 'decide', 'token']
    .filter((k) => summary.latencies_ms[k]?.count > 0)
    .map((k) => {
      const l = summary.latencies_ms[k];
      return `
          <tr>
            <td><strong>${esc(legNames[k] || k)}</strong></td>
            <td>${l.count.toLocaleString()}</td>
            <td>${roundMs(l.min)} ms</td>
            <td>${roundMs(l.mean)} ms</td>
            <td><strong>${roundMs(l.p50)} ms</strong></td>
            <td>${roundMs(l.p95)} ms</td>
            <td>${roundMs(l.p99)} ms</td>
            <td>${roundMs(l.max)} ms</td>
          </tr>`;
    }).join('');

  const serverStageNames = {
    ingest_bind: 'Ingest · JSON bind',
    ingest_queue: 'Ingest · Slot queue wait',
    ingest_model: 'Ingest · Model load',
    ingest_validate: 'Ingest · Validate',
    ingest_upsert: 'Ingest · DB upsert',
    ingest_audit: 'Ingest · DB audit & outbox',
    ingest_commit: 'Ingest · DB commit',
    ingest_tx: 'Ingest · DB transaction total',
    ingest_service: 'Ingest · Service time',
    ingest_total: 'Ingest · Server total',
    ingest_overhead: 'Ingest · Gateway / Network',
    decide_bind: 'Decide · JSON bind',
    decide_queue: 'Decide · Slot queue wait',
    decide_prepare: 'Decide · Prepare',
    decide_scenarios: 'Decide · Load scenarios',
    decide_metadata: 'Decide · Metadata & rules load',
    decide_trigger: 'Decide · Trigger eval',
    decide_rules: 'Decide · Rule evaluation',
    decide_anomaly: 'Decide · Anomaly features',
    decide_screening: 'Decide · Inline screening',
    decide_eval: 'Decide · Parallel eval total',
    decide_persist: 'Decide · DB commit',
    decide_service: 'Decide · Service time',
    decide_total: 'Decide · Server total',
    decide_overhead: 'Decide · Gateway / Network',
    server_e2e: 'E2E · Server total (Ingest + Decide)',
  };
  const serverRows = Object.keys(summary.server_latencies_ms ?? {})
    .filter((k) => summary.server_latencies_ms?.[k]?.count > 0)
    .map((k) => {
      const l = summary.server_latencies_ms[k];
      return `
          <tr>
            <td><strong>${esc(serverStageNames[k] ?? k)}</strong></td>
            <td>${l.count.toLocaleString()}</td>
            <td>${l.min.toFixed(2)} ms</td>
            <td>${l.mean.toFixed(2)} ms</td>
            <td><strong>${l.p50.toFixed(2)} ms</strong></td>
            <td>${l.p95.toFixed(2)} ms</td>
            <td>${l.p99.toFixed(2)} ms</td>
            <td>${l.max.toFixed(2)} ms</td>
          </tr>`;
    }).join('');

  const okPct = summary.total_requests ? Math.round((summary.ok_requests / summary.total_requests) * 100) : 0;
  const e2eMean = summary.latencies_ms?.e2e?.mean || 0;
  const decMean = summary.latencies_ms?.decide?.mean || 0;
  const srvE2eMean = summary.server_latencies_ms?.server_e2e?.mean || 0;
  const estE2e = e2eMean > 0 ? (1000 / e2eMean).toFixed(2) : '0.00';
  const estDec = decMean > 0 ? (1000 / decMean).toFixed(2) : '0.00';
  const estSrvE2e = srvE2eMean > 0 ? (1000 / srvE2eMean).toFixed(2) : null;
  const hasErrors = (summary.error_requests || 0) > 0;

  return `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1.0" />
  <title>${esc(title)}</title>
  <style>
    * { box-sizing: border-box; }
    body {
      margin: 0;
      padding: 28px 16px 48px;
      font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif;
      background: #f8fafc;
      color: #0f172a;
      -webkit-font-smoothing: antialiased;
    }
    .wrap { max-width: 980px; margin: 0 auto; }
    header {
      display: flex;
      flex-wrap: wrap;
      justify-content: space-between;
      align-items: flex-end;
      gap: 12px;
      border-bottom: 1px solid #e2e8f0;
      padding-bottom: 14px;
      margin-bottom: 20px;
    }
    h1 { margin: 0; font-size: 24px; font-weight: 700; letter-spacing: -0.02em; }
    .meta { font-size: 13px; color: #475569; margin-top: 4px; }
    .meta code { background: #e2e8f0; padding: 2px 6px; border-radius: 5px; font-size: 12px; color: #0f172a; }
    .pill {
      display: inline-block;
      padding: 4px 10px;
      border-radius: 999px;
      font-size: 12px;
      font-weight: 600;
      border: 1px solid;
    }
    .pill.ok { background: #ecfdf5; border-color: #a7f3d0; color: #065f46; }
    .pill.err { background: #fef2f2; border-color: #fecaca; color: #991b1b; }
    .kpis {
      display: grid;
      grid-template-columns: repeat(auto-fit, minmax(190px, 1fr));
      gap: 12px;
      margin-bottom: 18px;
    }
    .kpi, .card {
      background: #fff;
      border: 1px solid #e2e8f0;
      border-radius: 12px;
      padding: 16px;
    }
    .kpi .k { font-size: 12px; font-weight: 500; color: #64748b; }
    .kpi .v { font-size: 24px; font-weight: 700; margin-top: 4px; font-variant-numeric: tabular-nums; }
    .kpi .s { font-size: 12px; color: #64748b; margin-top: 2px; }
    .card h2 { margin: 0 0 12px; font-size: 16px; font-weight: 600; }
    .table-wrap { overflow-x: auto; }
    table { width: 100%; border-collapse: collapse; font-size: 13px; font-variant-numeric: tabular-nums; }
    th, td { text-align: left; padding: 10px 12px; border-bottom: 1px solid #e2e8f0; white-space: nowrap; }
    th { background: #f8fafc; color: #475569; font-weight: 600; font-size: 12px; }
    tbody tr:last-child td { border-bottom: none; }
    footer { margin-top: 16px; font-size: 12px; color: #64748b; text-align: right; }
  </style>
</head>
<body>
  <div class="wrap">
    <header>
      <div>
        <h1>${esc(title)}</h1>
        <div class="meta">
          Target: <code>${esc(summary.config.target)}</code> ·
          Scenario: <strong>${esc(summary.config.tenant)}</strong> ·
          Duration: <strong>${Math.round(summary.duration_seconds)}s</strong>
        </div>
      </div>
      <span class="pill ${hasErrors ? 'err' : 'ok'}">${hasErrors ? `${summary.error_requests} errors` : '100% succeeded'}</span>
    </header>

    <section class="kpis">
      <div class="kpi">
        <div class="k">Transactions</div>
        <div class="v">${summary.total_requests.toLocaleString()}</div>
        <div class="s">${okPct}% succeeded · ${summary.error_requests} failed</div>
      </div>
      <div class="kpi">
        <div class="k">Actual throughput</div>
        <div class="v">${summary.achieved_rps} tx/s</div>
        <div class="s">Including wait delay (${summary.config.delay_ms || 0} ms)</div>
      </div>
      <div class="kpi">
        <div class="k">Est. max E2E (no wait)</div>
        <div class="v">~${estE2e} tx/s</div>
        <div class="s">Based on ${roundMs(e2eMean)} ms avg E2E</div>
      </div>
      <div class="kpi">
        <div class="k">Est. decision rate</div>
        <div class="v">~${estDec} eval/s</div>
        <div class="s">Based on ${roundMs(decMean)} ms avg decision</div>
      </div>
      ${estSrvE2e ? `
      <div class="kpi">
        <div class="k">Est. server E2E (no network)</div>
        <div class="v">~${estSrvE2e} tx/s</div>
        <div class="s">Based on ${srvE2eMean.toFixed(2)} ms avg Server-Timing</div>
      </div>` : ''}
    </section>

    <section class="card">
      <h2>Response time breakdown</h2>
      <div class="table-wrap">
        <table>
          <thead>
            <tr>
              <th>Step</th>
              <th>Count</th>
              <th>Fastest</th>
              <th>Average</th>
              <th>Typical (p50)</th>
              <th>Slowest 5% (p95)</th>
              <th>Slowest 1% (p99)</th>
              <th>Slowest (max)</th>
            </tr>
          </thead>
          <tbody>${rows || '<tr><td colspan="8">No requests recorded.</td></tr>'}</tbody>
        </table>
      </div>
    </section>
    ${serverRows ? `
    <section class="card" style="margin-top: 16px;">
      <h2>Server-side stage breakdown (Server-Timing)</h2>
      <div class="table-wrap">
        <table>
          <thead>
            <tr>
              <th>Stage</th>
              <th>Count</th>
              <th>Fastest</th>
              <th>Average</th>
              <th>Typical (p50)</th>
              <th>Slowest 5% (p95)</th>
              <th>Slowest 1% (p99)</th>
              <th>Slowest (max)</th>
            </tr>
          </thead>
          <tbody>${serverRows}</tbody>
        </table>
      </div>
    </section>` : ''}

    <footer>Generated by tools/stress-test/app.mjs · Device: ${esc(summary.hostname)}</footer>
  </div>
</body>
</html>
`;
}

export class ClientSession {
  constructor(origin, tenantId, clientId, keyDir, connectHost = null) {
    this.origin = origin.replace(/\/+$/, '');
    this.tenantId = tenantId;
    this.clientId = clientId;
    this.keyDir = keyDir;
    this.fetch = connectHost ? (url, options) => {
      const target = new URL(url);
      if (target.protocol !== 'http:' || target.origin !== this.origin) {
        throw new Error('Private gateway transport is restricted to the configured HTTP origin');
      }
      // Native fetch may replace Host with the connection address. Use HTTP
      // directly for this private hop; never follow redirects with credentials.
      return new Promise((resolve, reject) => {
        const req = http.request({ hostname: connectHost, port: target.port || 80,
          path: target.pathname + target.search, method: options.method, signal: options.signal,
          headers: { ...options.headers, Host: target.host } }, (res) => {
          const status = res.statusCode;
          if (status >= 300 && status < 400 && res.headers.location) {
            res.destroy();
            reject(new Error(`Unexpected redirect from private gateway (HTTP ${status})`));
            return;
          }
          const bodyless = [204, 205, 304].includes(status);
          if (bodyless) res.resume();
          resolve(new Response(bodyless ? null : Readable.toWeb(res), { status, headers: res.headers }));
        });
        req.on('error', reject);
        req.end(options.body instanceof URLSearchParams ? options.body.toString() : options.body);
      });
    } : fetch;
    this.cachedToken = '';
    this.expiresAt = 0;
  }

  async token() {
    const now = Date.now();
    if (this.cachedToken && now < this.expiresAt - 15_000) return this.cachedToken;
    // Concurrent workers can share a session. Refresh once for everyone.
    this.refresh ??= exchangeClientProofDetails(this.keyDir, this.clientId, `${this.origin}/oauth/token`, SCOPES, this.fetch)
      .then((res) => {
        this.cachedToken = res.access_token;
        this.expiresAt = Date.now() + res.expires_in * 1000;
        return this.cachedToken;
      })
      .finally(() => { this.refresh = null; });
    return this.refresh;
  }

  async postWithTiming(service, apiPath, body) {
    for (const attempt of [1, 2]) {
      const tok = await this.token();
      const res = await this.fetch(`${this.origin}/services/${service}${apiPath}`, {
        method: 'POST',
        headers: {
          Authorization: `Bearer ${tok}`,
          'Content-Type': 'application/json',
          Accept: 'application/json',
        },
        body: JSON.stringify(body),
      });
      if (res.status === 401 && attempt === 1) {
        if (this.cachedToken === tok) {
          this.cachedToken = '';
          this.expiresAt = 0;
        }
        await res.body?.cancel();
        continue;
      }
      const text = await res.text();
      if (!res.ok) {
        throw new Error(`HTTP ${res.status}: ${text.slice(0, 300)}`);
      }
      return {
        data: text ? JSON.parse(text) : {},
        serverTiming: parseServerTiming(res.headers.get('server-timing')),
      };
    }
    throw new Error('Unauthorized after retry');
  }

  async post(service, apiPath, body) {
    const { data } = await this.postWithTiming(service, apiPath, body);
    return data;
  }
}

export class LocalApp {
  constructor(keysDir, statePath, outDir) {
    this.keysDir = keysDir;
    this.statePath = statePath;
    this.outDir = outDir;
    mkdirSync(this.outDir, { recursive: true });
    this.hostname = os.hostname();
    this.running = false;
    this.stopRequested = false;
    this.lastError = null;
    this.live = null;
  }

  buildSummary(cfg, startedMs, legs, total, ok, err, serverLegs = {}) {
    const dur = Math.max(0.001, (Date.now() - startedMs) / 1000);
    const serverLatencies = {};
    for (const [k, vals] of Object.entries(serverLegs)) {
      if (vals.length > 0) serverLatencies[k] = summarize(vals);
    }
    return {
      device_id: `${this.hostname}-mjs`,
      hostname: this.hostname,
      config: cfg,
      duration_seconds: Math.round(dur * 100) / 100,
      total_requests: total,
      ok_requests: ok,
      error_requests: err,
      error_rate_pct: total ? Math.round((err / total) * 10000) / 100 : 0,
      achieved_rps: Math.round((ok / dur) * 100) / 100,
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

  async start(body) {
    if (this.running) throw new Error('A test is already running.');
    const target = String(body.target || '').trim().replace(/\/+$/, '');
    if (!target) throw new Error('Hosted server URL is required.');
    if (!existsSync(this.statePath)) throw new Error(`Missing state.json at ${this.statePath}`);

    const stateJson = JSON.parse(readFileSync(this.statePath, 'utf8'));
    const tenantMode = body.tenant || 'wallet-api';
    const wanted = tenantMode === 'both' ? ['wallet-api', 'disbursements'] : [tenantMode];
    const clients = {};
    for (const slug of wanted) {
      const t = stateJson.tenants?.[slug];
      if (!t) throw new Error(`Tenant ${slug} not found in state.json`);
      clients[slug] = {
        api: new ClientSession(target, t.tenant_id || t.id, t.client_id, path.join(this.keysDir, slug)),
        trigger: slug === 'wallet-api' ? 'wallet_transactions' : 'disbursement_payouts',
      };
    }

    const count = Math.max(1, Number(body.count) || 20);
    const delayMs = Math.max(0, Number(body.delay_ms) || 0);
    const runId = new Date().toISOString().replace(/[-:]/g, '').replace(/\..+/, '').replace('T', '-');
    const cfg = { run_id: runId, target, tenant: tenantMode, workload: 'e2e', count, delay_ms: delayMs };

    this.running = true;
    this.stopRequested = false;
    this.lastError = null;

    (async () => {
      const startedMs = Date.now();
      const legs = { token: [], ingest: [], decide: [], e2e: [] };
      const serverLegs = {};
      const recent = [];
      let total = 0;
      let ok = 0;
      let err = 0;

      const updateLive = () => {
        this.live = {
          summary: this.buildSummary(cfg, startedMs, legs, total, ok, err, serverLegs),
          recent_records: recent.slice(0, 25),
        };
      };

      try {
        for (let seq = 1; seq <= count; seq += 1) {
          if (this.stopRequested) break;
          const slug = pick(wanted);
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
            recordServerLeg(serverLegs, 'ingest', ingSt, ingMs);

            const fields = Object.fromEntries(Object.entries(record).filter(([k]) => k !== 'object_id'));
            const decT0 = performance.now();
            const decRes = await api.postWithTiming('decisions', `/v1/tenants/${api.tenantId}/decisions/all`, {
              object_id: record.object_id,
              object_type: trigger,
              fields,
            });
            const resp = decRes.data;
            const decMs = performance.now() - decT0;
            const e2eMs = performance.now() - t0;
            legs.decide.push(decMs);
            legs.e2e.push(e2eMs);
            const decSt = decRes.serverTiming;
            recordServerLeg(serverLegs, 'decide', decSt, decMs);
            const serverE2eMs = recordServerE2e(serverLegs, ingSt, decSt);
            ok += 1;

            const info = extractDecisionInfo(resp);
            recent.unshift({
              seq,
              object_id: record.object_id,
              tenant: slug,
              amount: record.amount,
              status: 'ok',
              outcome: info.outcome,
              score: info.score,
              rules: info.rules,
              ingest_ms: Math.round(ingMs * 10) / 10,
              decide_ms: Math.round(decMs * 10) / 10,
              e2e_ms: Math.round(e2eMs * 10) / 10,
              server_e2e_ms: serverE2eMs !== null ? Math.round(serverE2eMs * 100) / 100 : null,
              ingest_server_timing: ingSt,
              decide_server_timing: decSt,
              request: record,
              response: resp,
            });
          } catch (e) {
            err += 1;
            this.lastError = e.message;
            recent.unshift({
              seq,
              object_id: record.object_id,
              tenant: slug,
              amount: record.amount,
              status: 'error',
              outcome: e.message.slice(0, 40),
              ingest_ms: null,
              decide_ms: null,
              e2e_ms: null,
            });
          }
          updateLive();
          if (delayMs > 0 && seq < count && !this.stopRequested) {
            await new Promise((r) => setTimeout(r, delayMs));
          }
        }

        const finalSummary = this.buildSummary(cfg, startedMs, legs, total, ok, err, serverLegs);
        const runDir = path.join(this.outDir, `${runId}-${this.hostname}`);
        mkdirSync(runDir, { recursive: true });
        writeFileSync(path.join(runDir, 'summary.json'), JSON.stringify(finalSummary, null, 2) + '\n');
        writeFileSync(path.join(runDir, 'report.html'), renderHtmlReport(`Stress Test — ${this.hostname} (${runId})`, finalSummary));
        this.live = { summary: finalSummary, recent_records: recent.slice(0, 25) };
      } catch (e) {
        this.lastError = e.message;
      } finally {
        this.running = false;
      }
    })();

    return { run_id: runId, status: 'running' };
  }

  stop() {
    this.stopRequested = true;
    return { status: 'stopping' };
  }

  listReports() {
    const out = [];
    for (const name of readdirSync(this.outDir).sort().reverse()) {
      const dir = path.join(this.outDir, name);
      const sf = path.join(dir, 'summary.json');
      if (!statSync(dir).isDirectory() || !existsSync(sf)) continue;
      try {
        const d = JSON.parse(readFileSync(sf, 'utf8'));
        const e2e = d.latencies_ms?.e2e || {};
        out.push({
          folder: name,
          tenant: d.config?.tenant || '—',
          total_requests: d.total_requests || 0,
          p50_ms: Math.round(e2e.p50 || 0),
          p95_ms: Math.round(e2e.p95 || 0),
        });
      } catch { /* ignore */ }
    }
    return out;
  }

  snapshot() {
    return {
      hostname: this.hostname,
      running: this.running,
      live: this.live,
      last_error: this.lastError,
      reports: this.listReports(),
    };
  }
}

function parsePort(args) {
  const idx = args.indexOf('--port');
  return idx >= 0 && args[idx + 1] ? Number(args[idx + 1]) : 8099;
}

if (process.argv[1] && pathToFileURL(path.resolve(process.argv[1])).href === import.meta.url) {
  const port = parsePort(process.argv.slice(2));
  const keysDir = existsSync(path.join(HERE, 'client-keys')) ? path.join(HERE, 'client-keys') : path.join(REPO_ROOT, '.local/demo/client-keys');
  const statePath = existsSync(path.join(HERE, 'state.json')) ? path.join(HERE, 'state.json') : path.join(REPO_ROOT, '.local/demo/state.json');
  const outDir = IN_REPO ? path.join(REPO_ROOT, 'stress-tests/device-runs') : path.join(HERE, 'device-runs');

  const app = new LocalApp(keysDir, statePath, outDir);
  const uiHtml = readFileSync(path.join(HERE, 'local_ui.html'), 'utf8');

  const server = http.createServer(async (req, res) => {
    const urlPath = new URL(req.url, `http://127.0.0.1:${port}`).pathname;
    const json = (status, data) => {
      const buf = Buffer.from(JSON.stringify(data));
      res.writeHead(status, { 'Content-Type': 'application/json; charset=utf-8', 'Content-Length': buf.length });
      res.end(buf);
    };

    if (req.method === 'GET' && (urlPath === '/' || urlPath === '/index.html')) {
      const buf = Buffer.from(uiHtml);
      res.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8', 'Content-Length': buf.length });
      res.end(buf);
      return;
    }
    if (req.method === 'GET' && urlPath === '/api/state') {
      json(200, app.snapshot());
      return;
    }
    if (req.method === 'GET' && urlPath.startsWith('/api/reports/')) {
      const parts = urlPath.replace(/^\/+|\/+$/g, '').split('/');
      if (parts.length === 4 && ['report.html', 'summary.json'].includes(parts[3]) && !parts[2].includes('..')) {
        const file = path.join(outDir, parts[2], parts[3]);
        if (existsSync(file)) {
          const buf = readFileSync(file);
          res.writeHead(200, { 'Content-Type': parts[3].endsWith('.html') ? 'text/html; charset=utf-8' : 'application/json; charset=utf-8', 'Content-Length': buf.length });
          res.end(buf);
          return;
        }
      }
    }
    if (req.method === 'POST' && urlPath === '/api/start') {
      const chunks = [];
      for await (const c of req) chunks.push(c);
      try {
        const body = JSON.parse(Buffer.concat(chunks).toString('utf8') || '{}');
        json(201, await app.start(body));
      } catch (e) {
        json(400, { error: e.message });
      }
      return;
    }
    if (req.method === 'POST' && urlPath === '/api/stop') {
      json(200, app.stop());
      return;
    }
    json(404, { error: 'not found' });
  });

  server.listen(port, '127.0.0.1', () => {
    console.log(`[stress-test] Open http://localhost:${port} in your browser`);
    console.log(`[stress-test] Reports saved to: ${outDir}`);
  });
}
