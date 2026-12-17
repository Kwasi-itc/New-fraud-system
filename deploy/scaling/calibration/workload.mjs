import { setTimeout as wait } from 'node:timers/promises';
import { runStep } from '../../../tools/stress-test/find-breaking-point.mjs';
import { summarize, walletRecord } from '../../../tools/stress-test/app.mjs';
import { OpenWalletSession } from '../../../tools/stress-test/open-wallet.mjs';
import { measure, checkCapacity } from './advisor.mjs';

const reads = {
  'data-model-service': ['data-model', 'tables'],
  'case-manager-service': ['cases', 'cases'],
  'screening-service': ['screening', 'dataset-update-jobs'],
};
export const workloadFor = (name) => (Object.hasOwn(reads, name) ? name : 'wallet');

// Replay the same traffic mix for each concurrency, with new object IDs
// and timestamps so that ingestion still exercises real writes.
export function records(seed) {
  let state = seed;
  const random = () => (state = (Math.imul(state, 1664525) + 1013904223) >>> 0) / 2 ** 32;
  let index = 0;
  return (options) => {
    const record = walletRecord({ ...options, random });
    // Exercise the demo's GHS 20,000 large-payout rule on a fixed cadence.
    if (++index % 20 === 0)
      Object.assign(record, { txn_type: 'payout', route: '/v1/payouts', amount: 25000 });
    return record;
  };
}

async function exerciseReads(api, names, workers, opts) {
  const start = Date.now(),
    end = start + opts.stepSeconds * 1000;
  const times = [],
    byService = Object.fromEntries(names.map((name) => [name, []]));
  let total = 0;
  async function reader() {
    while (!opts.signal.aborted && Date.now() < end && total < opts.attemptLimit) {
      const name = names[total++ % names.length];
      const [service, path] = reads[name];
      const before = performance.now();
      try {
        const { data } = await api.request(service, '/v1/tenants/' + api.tenantId + '/' + path);
        const emptyInbox = service === 'cases' && data.cases === null;
        if (!emptyInbox && !Array.isArray(service === 'screening' ? data : data[path]))
          throw Error('Unexpected list response');
        const ms = performance.now() - before;
        times.push(ms);
        byService[name].push(ms);
      } catch (err) {
        opts.signal.throwIfAborted();
        throw Error(name + ' read failed: ' + err.message);
      }
      if (opts.workerDelayMs) await wait(opts.workerDelayMs, undefined, { signal: opts.signal });
    }
  }
  await Promise.all(Array.from({ length: workers }, reader));
  const duration = (Date.now() - start) / 1000;
  return {
    workers,
    total_requests: total,
    ok_requests: times.length,
    error_requests: total - times.length,
    started_at: new Date(start).toISOString(),
    ended_at: new Date().toISOString(),
    duration_seconds: duration,
    latencies_ms: { e2e: summarize(times) },
    achieved_rps: times.length / duration,
    routes: Object.fromEntries(names.map((name) => [name, summarize(byService[name])])),
  };
}

export async function generate({ origin, tenant, plan }, kind, workers, seconds, signal) {
  const api = new OpenWalletSession(origin, tenant.tenantId, { signal });
  const opts = {
    signal,
    attemptLimit: plan.maxRequests,
    stepSeconds: seconds,
    workerDelayMs: plan.workerDelayMs,
    largePayoutEvery: null,
    merchantPayouts: false,
    makeRecord: records(workers),
  };
  if (Object.hasOwn(reads, kind)) return exerciseReads(api, [kind], workers, opts);
  if (!['wallet', 'mixed'].includes(kind)) throw Error('Unknown workload');
  const [wallet, side] = await Promise.all([
    runStep(workers, opts, api),
    kind === 'mixed' && plan.readClients
      ? exerciseReads(api, Object.keys(reads), plan.readClients, opts)
      : null,
  ]);
  return { ...wallet, side };
}

// Start with a fresh counter snapshot so warm-up, restart and earlier steps
// cannot contribute requests. Keep at most one Docker probe in flight.
export async function window(ctx, { kind, workers, seconds, counts, warmup = false }) {
  const { client, policy, plan, limits, signal, publish, record } = ctx;
  const controller = new AbortController();
  const stop = AbortSignal.any([signal, controller.signal]);
  const samples = [];
  let previous = await client.collect();
  const pre = checkCapacity(client.model, counts, counts, previous.host, policy, limits);
  if (pre.reason) throw Error('Preflight blocked by ' + pre.reason);
  signal.throwIfAborted();
  const start = Date.now();
  let done = false,
    guard;
  async function observe() {
    for (let due = start + plan.sampleSeconds * 1000; due <= start + seconds * 1000; ) {
      await wait(Math.max(0, due - Date.now()), undefined, { signal: stop });
      if (done || Date.now() > start + seconds * 1000 + 100) break;
      const sample = await client.collect(previous);
      samples.push(sample);
      publish(sample);
      const status = checkCapacity(client.model, counts, counts, sample.host, policy, limits);
      if (status.reason) {
        guard = status.reason;
        controller.abort();
        break;
      }
      previous = sample;
      due = Math.max(due + plan.sampleSeconds * 1000, Date.now());
    }
  }
  const load = generate(ctx, kind, workers, seconds, stop).finally(() => {
    done = true;
  });
  const sampler = observe();
  try {
    const [step] = await Promise.all([load, sampler]);
    signal.throwIfAborted();
    if (guard) throw Error('Load stopped by ' + guard);
    if (warmup) {
      if (step.error_requests || !step.ok_requests) throw Error('Warm-up failed');
      return;
    }
    const result = measure(
      { ...step, kind, expectedSeconds: seconds },
      samples,
      client.model,
      counts,
      policy,
      limits,
      plan,
    );
    if (step.side) {
      if (
        step.side.duration_seconds + 0.05 < seconds ||
        Object.values(step.side.routes).some(
          (route) => route.count < plan.minCompleted || route.p95 > plan.maxP95Ms,
        )
      )
        result.holds.push('mixed read volume or latency');
    }
    return result;
  } catch (error) {
    controller.abort();
    await Promise.allSettled([load, sampler]);
    record({
      type: 'interrupted',
      kind,
      workers,
      counts,
      samples: samples.length,
      reason: guard ?? error.message,
    });
    throw guard ? Error('Load stopped by ' + guard) : error;
  }
}
