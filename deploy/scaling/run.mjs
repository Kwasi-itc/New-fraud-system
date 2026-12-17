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
import { parseArgs } from 'node:util';
import { setTimeout as wait } from 'node:timers/promises';
import { connect } from './collector.mjs';
import { validate, evaluate } from './policy.mjs';
import { change, exposition } from './control.mjs';

function writeAtomic(file, data) {
  writeFileSync(file + '.tmp', data);
  if (file.endsWith('.prom') && process.platform !== 'win32') chmodSync(file + '.tmp', 0o644);
  renameSync(file + '.tmp', file);
}
function read(file) {
  return JSON.parse(readFileSync(file, 'utf8').replace(/^\uFEFF/, ''));
}

async function main() {
  const { values, positionals } = parseArgs({
    allowPositionals: true,
    options: {
      policy: { type: 'string' },
      apply: { type: 'boolean' },
      once: { type: 'boolean' },
      samples: { type: 'string' },
    },
  });
  if (!positionals.includes('-p') || !positionals.includes('-f'))
    throw Error('Pass the exact Compose project and files after --, including -p and -f.');
  const policy = read(values.policy ?? new URL('policy.json', import.meta.url));
  const auto = Boolean(values.apply);
  if (auto && (policy.mode !== 'auto' || values.once))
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
  const root = resolve(import.meta.dirname, '../../.local/scaling', client.project);
  const metrics = root + '/metrics/fraud.prom';
  mkdirSync(root + '/metrics', { recursive: true });
  // The exporter mounts only this directory. EC2 uses a restrictive umask.
  if (process.platform !== 'win32') chmodSync(root + '/metrics', 0o755);
  const lock = root + '/controller.lock',
    stateFile = root + '/last-change.json';
  const fd = openSync(lock, 'wx', 0o600);
  try {
    writeFileSync(fd, String(process.pid));
    let previous;
    const saved = existsSync(stateFile) ? read(stateFile) : { changedAt: 0 };
    if (auto && saved.pending)
      throw Error('Unresolved scale operation. Verify counts and health before reconciling ' + stateFile);
    let state = { changedAt: saved.changedAt };
    if (!Number.isFinite(state.changedAt)) throw Error('Invalid last change timestamp');
    const stop = new AbortController();
    for (const signal of ['SIGTERM', 'SIGINT']) process.on(signal, () => stop.abort());
    console.log(JSON.stringify({ project: client.project, mode: auto ? 'auto' : 'observe' }));
    const stopping = () => stop.signal.aborted || existsSync(root + '/stop');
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
        if (rounds !== Infinity) throw error;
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
    closeSync(fd);
    unlinkSync(lock);
  }
}

main().catch((error) => {
  console.error(error.message);
  process.exitCode = 1;
});
