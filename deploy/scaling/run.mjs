import {
  chmodSync,
  existsSync,
  mkdirSync,
  openSync,
  readFileSync,
  renameSync,
  writeFileSync,
  closeSync,
  unlinkSync,
} from 'node:fs';
import { resolve } from 'node:path';
import { pathToFileURL } from 'node:url';
import { parseArgs } from 'node:util';
import { setTimeout as wait } from 'node:timers/promises';
import { connect } from './collector.mjs';
import { validate, evaluate } from './policy.mjs';
import { change, exposition } from './control.mjs';
import { monitoring, checkMonitoring, startMonitoring } from './monitoring.mjs';

function writeAtomic(file, data) {
  writeFileSync(file + '.tmp', data);
  if (file.endsWith('.prom') && process.platform !== 'win32') chmodSync(file + '.tmp', 0o644);
  renameSync(file + '.tmp', file);
}
function read(file) {
  return JSON.parse(readFileSync(file, 'utf8').replace(/^\uFEFF/, ''));
}

// Request a graceful stop through the existing marker. Never signal a PID
// from a potentially stale lock, or clear a marker left by an operator.
export async function pauseController(root, timeout = 180000) {
  const lock = resolve(root, 'controller.lock');
  if (!existsSync(lock)) return;
  const marker = resolve(root, 'stop');
  const token = 'pause ' + process.pid;
  writeFileSync(marker, token, { flag: 'wx', mode: 0o600 });
  const until = Date.now() + timeout;
  while (existsSync(lock)) {
    if (Date.now() >= until)
      throw Error('Controller lock still present. Check the process and stop marker in ' + root);
    await wait(500);
  }
  if (existsSync(marker) && readFileSync(marker, 'utf8') === token) unlinkSync(marker);
  console.log('Controller stopped. Running replicas and monitoring history are preserved.');
}

export async function runController(args) {
  if (args?.[0] === '--pause') {
    if (args.length !== 2 || !/^[a-z0-9][a-z0-9_-]*$/.test(args[1])) throw Error('Expected --pause PROJECT');
    return pauseController(resolve(import.meta.dirname, '../../.local/scaling', args[1]));
  }
  const { values, positionals } = parseArgs({
    args,
    allowPositionals: true,
    options: {
      policy: { type: 'string' },
      apply: { type: 'boolean' },
      once: { type: 'boolean' },
      samples: { type: 'string' },
      monitor: { type: 'boolean' },
      preflight: { type: 'boolean' },
    },
  });
  if (!positionals.includes('-p') || !positionals.includes('-f'))
    throw Error('Pass the exact Compose project and files after --, including -p and -f.');
  const policy = read(values.policy ?? new URL('policy.json', import.meta.url));
  const auto = Boolean(values.apply);
  if (auto && (!values.policy || policy.mode !== 'auto' || values.once))
    throw Error('Apply requires mode auto in a custom policy and continuous samples');
  const rounds = values.once ? 1 : values.samples === undefined ? Infinity : Number(values.samples);
  if (values.samples !== undefined && (!Number.isSafeInteger(rounds) || rounds < 1))
    throw Error('Expected a positive sample count');
  const limits = {
    liveReserve: process.env.EC2_LIVE_CONNECTION_RESERVE,
    reportingBudget: process.env.EC2_REPORTING_CONNECTION_BUDGET,
    decisionJobBudget: process.env.EC2_DECISION_JOB_BUDGET,
  };
  const client = await connect(positionals);
  validate(policy, client.model);
  const dashboard = values.monitor ? monitoring(client.project) : null;
  const root = resolve(import.meta.dirname, '../../.local/scaling', client.project);
  const metrics = root + '/metrics/fraud.prom';
  mkdirSync(root + '/metrics', { recursive: true });
  // The exporter mounts only this directory. EC2 uses a restrictive umask.
  if (process.platform !== 'win32') chmodSync(root + '/metrics', 0o755);
  const lock = root + '/controller.lock',
    stateFile = root + '/last-change.json';
  if (existsSync(lock))
    throw Error('A controller lock exists for ' + client.project + '. Stop the controller or check ' + lock);
  if (dashboard && existsSync(root + '/stop')) throw Error('Remove the stop marker after checking ' + root);
  if (dashboard) await checkMonitoring(dashboard, client.model);
  const fd = openSync(lock, 'wx', 0o600);
  let running = false;
  try {
    writeFileSync(fd, String(process.pid));
    let previous;
    const saved = existsSync(stateFile) ? read(stateFile) : { changedAt: 0 };
    if (auto && saved.pending)
      throw Error('Unresolved scale operation. Verify counts and health before reconciling ' + stateFile);
    let state = { changedAt: saved.changedAt };
    if (!Number.isFinite(state.changedAt)) throw Error('Invalid last change timestamp');
    if (values.preflight) return;
    const stop = new AbortController();
    for (const signal of ['SIGTERM', 'SIGINT']) process.on(signal, () => stop.abort());
    console.log(JSON.stringify({ project: client.project, mode: auto ? 'auto' : 'observe' }));
    const stopping = () => stop.signal.aborted || existsSync(root + '/stop');
    if (dashboard) {
      running = true;
      const initial = await client.collect();
      const initialDecision = evaluate(client.model, initial, policy, limits);
      writeAtomic(metrics, exposition(initial, initialDecision, false));
      if (stopping()) return;
      try {
        await startMonitoring(dashboard, initial.time, stop.signal);
      } catch (error) {
        if (stop.signal.aborted) return;
        throw error;
      }
      if (stopping()) return;
      console.log('Grafana ready at ' + dashboard.url);
      console.log(
        'Controller mode ' +
          (auto ? 'AUTOMATIC' : 'OBSERVE') +
          '. Keep this terminal open. Ctrl+C stops the controller and preserves replica counts.',
      );
      // Monitoring can take longer than one interval. Sample again before
      // considering changes and never reuse the pre-startup snapshot.
    }
    for (let i = 0; i < rounds && !stopping(); i++) {
      const start = Date.now();
      let sample, decision;
      try {
        sample = await client.collect(previous);
        decision = evaluate(client.model, sample, policy, limits, state);
        writeAtomic(metrics, exposition(sample, decision, auto));
      } catch (error) {
        decision = undefined;
        writeAtomic(metrics, 'fraud_collector_healthy 0\n');
        console.error(JSON.stringify({ time: Date.now() / 1000, hold: error.message }));
        previous = undefined;
        state = { changedAt: state.changedAt };
        if (rounds !== Infinity || (dashboard && i === 0)) throw error;
      }
      if (decision) {
        const { blocked, action, current } = decision;
        console.log(
          JSON.stringify({
            time: sample.time,
            connections: current.required,
            ceiling: current.ceiling,
            cpu: current.cpu,
            blocked,
            action,
          }),
        );
        previous = sample;
        state = decision.state;
        if (auto && action && !stopping()) {
          const record = { ...action, changedAt: Date.now() / 1000, pending: true };
          writeAtomic(stateFile, JSON.stringify(record));
          const changed = await change(client, sample, action);
          if (!changed)
            console.log(JSON.stringify({ skipped: action, reason: 'Work resumed before scale-in' }));
          state = { changedAt: Date.now() / 1000 };
          previous = undefined;
          writeAtomic(stateFile, JSON.stringify({ ...action, ...state, pending: false, applied: changed }));
          if (changed) console.log(JSON.stringify({ changed: action }));
        }
      }
      if (i + 1 < rounds) {
        const delay = Math.max(0, policy.intervalSeconds * 1000 - (Date.now() - start));
        try {
          await wait(delay, undefined, { signal: stop.signal });
        } catch (error) {
          if (error.name !== 'AbortError') throw error;
        }
      }
    }
  } finally {
    try {
      if (running) writeAtomic(metrics, 'fraud_collector_healthy 0\nfraud_automatic 0\n');
    } finally {
      closeSync(fd);
      unlinkSync(lock);
    }
  }
}

if (process.argv[1] && pathToFileURL(resolve(process.argv[1])).href === import.meta.url) {
  runController(process.argv.slice(2)).catch((error) => {
    console.error(error.message);
    process.exitCode = 1;
  });
}
