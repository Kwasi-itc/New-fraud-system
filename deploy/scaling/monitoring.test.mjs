import assert from 'node:assert/strict';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { monitoring, checkMonitoring, verifyMonitoring, startMonitoring } from './monitoring.mjs';
import { runController, pauseController } from './run.mjs';
import { mkdtempSync, existsSync, readFileSync, writeFileSync, unlinkSync, rmdirSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';

test('pause waits for the lock, preserves an operator stop and never signals a stale PID', async (t) => {
  const dir = mkdtempSync(join(tmpdir(), 'fraud-monitor-'));
  const lock = join(dir, 'controller.lock'),
    marker = join(dir, 'stop');
  t.after(() => {
    for (const path of [marker, lock]) if (existsSync(path)) unlinkSync(path);
    rmdirSync(dir);
  });
  await pauseController(dir);
  assert.equal(existsSync(marker), false);
  writeFileSync(lock, '1234');
  writeFileSync(marker, 'operator');
  await assert.rejects(pauseController(dir), /EEXIST/);
  assert.equal(readFileSync(marker, 'utf8'), 'operator');
  unlinkSync(marker);
  const paused = pauseController(dir);
  assert.equal(existsSync(marker), true);
  unlinkSync(lock);
  await paused;
  assert.equal(existsSync(marker), false);
  writeFileSync(lock, '9999999');
  await assert.rejects(pauseController(dir, 0), /lock still present/);
  assert.equal(existsSync(lock), true);
  await assert.rejects(runController(['--pause', '../other']), /PROJECT/);
});

const settings = monitoring('fraud-open-demo', {});
const respond = (data) => ({ ok: true, json: async () => data });
const sample = (t) => respond({ status: 'success', data: { result: [{ value: [200, String(t)] }] } });
test('each application gets an isolated monitor mapped to its own snapshots', () => {
  const ec2 = monitoring('fraud-open-ec2', { SCALING_PROJECT: 'another' });
  assert.deepEqual(ec2.args.slice(0, 3), ['compose', '-p', 'fraud-open-ec2-monitor']);
  assert.equal(ec2.env.SCALING_PROJECT, 'fraud-open-ec2');
  assert.equal(ec2.url, 'http://127.0.0.1:13000/d/fraud-scaling');
  assert.equal(settings.grafana, 13001);
  assert.equal(settings.prometheus, 19091);
  const custom = monitoring('fraud-open', {
    SCALING_GRAFANA_PORT: '14555',
    SCALING_PROMETHEUS_PORT: '14556',
  });
  assert.equal(custom.url, 'http://127.0.0.1:14555/d/fraud-scaling');
  assert.equal(custom.prometheus, 14556);
  for (const value of ['127.0.0.1:1234', '-1', '443', '19091', '66000', '12s4'])
    assert.throws(() => monitoring(settings.project, { SCALING_GRAFANA_PORT: value }));
  assert.throws(() => monitoring('../x'));
});
test('preflight rejects overlapping application ports and invalid policy before starting anything', async () => {
  await assert.rejects(
    checkMonitoring(settings, { gateway: { ports: [{ published: '13001' }] } }),
    /overlaps/,
  );
  const args = ['--monitor', '--preflight', '--apply', '--', '-p', 'test', '-f', 'demo.yml'];
  await assert.rejects(runController(args), /Apply requires/);
  await assert.rejects(
    runController(['--policy', fileURLToPath(new URL('policy.json', import.meta.url)), ...args]),
    /Apply requires/,
  );
});
test('a reachable dashboard and a stale or mismatched scrape never signal readiness', async () => {
  const get =
    (timestamp, proxyTime, uid = 'fraud-scaling') =>
    async (url) => {
      if (url.includes('/dashboards/')) return respond({ dashboard: { uid } });
      return sample(url.includes('/proxy/') ? proxyTime : timestamp);
    };
  assert.equal(await verifyMonitoring(settings, 100.25, get(100.25, 100.25)), true);
  assert.equal(await verifyMonitoring(settings, 100.25, get(100.25, 100)), false);
  assert.equal(await verifyMonitoring(settings, 100.25, get(100, 100.25)), false);
  assert.equal(await verifyMonitoring(settings, 100.25, get(100.25, 100.25, 'old')), false);
});
test('startup waits for the scrape, retries temporary errors, and stops on failure or cancellation', async () => {
  let tries = 0;
  const stop = new AbortController();
  const mock = {
    run: async (config, ...args) => assert.deepEqual(args.slice(0, 3), ['up', '-d', '--wait']),
    verify: async () => {
      if (++tries === 1) throw Error('starting');
      return tries === 3;
    },
    pause: async () => {},
    attempts: 3,
  };
  await startMonitoring(settings, 200, stop.signal, mock);
  assert.equal(tries, 3);
  await assert.rejects(startMonitoring(settings, 200, stop.signal, mock), /did not become ready/);
  await assert.rejects(
    startMonitoring(settings, 200, stop.signal, {
      ...mock,
      run: async () => {
        throw Error('port busy');
      },
    }),
    /port busy/,
  );
  stop.abort();
  await assert.rejects(startMonitoring(settings, 200, stop.signal, mock), /abort/i);
});
