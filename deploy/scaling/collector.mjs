import { spawn } from 'node:child_process';
import { readFileSync } from 'node:fs';
import { apiWindow, usage } from './measure.mjs';
import { sql } from './queue.mjs';
import { names, ports } from './policy.mjs';

const probe = readFileSync(new URL('probe.mjs', import.meta.url), 'utf8');
const lines = (text) => text.trim().split(/\r?\n/).filter(Boolean);
const label = (c, key) => c.Config.Labels['com.docker.compose.' + key];
const mib = 1048576;

// No shell, no secrets in logs. Never publish Compose config, inspect output,
// the Docker socket or an HTTP control endpoint to the application network.
function docker(args, input = '', timeout = 20000) {
  return new Promise((resolve, reject) => {
    const child = spawn('docker', args, { timeout, windowsHide: true, stdio: ['pipe', 'pipe', 'pipe'] });
    let out = '',
      err = '';
    child.stdout.setEncoding('utf8').on('data', (s) => {
      out += s;
      if (out.length > 16 * mib) child.kill();
    });
    child.stderr.setEncoding('utf8').on('data', (s) => {
      if (err.length < 500) err += s;
    });
    child.on('error', reject);
    child.stdin.on('error', () => {}); // Exit status below covers a closed pipe.
    child.on('close', (code) =>
      code === 0
        ? resolve(out.trim())
        : reject(
            Error(
              'Docker ' +
                (args[0] === 'exec' ? (args.includes('psql') ? 'PostgreSQL check' : 'API probe') : args[0]) +
                ' failed (' +
                (code ?? 'timeout') +
                '). ' +
                (err.match(
                  /statement timeout|lock timeout|TimeoutError|ECONNREFUSED|returned \d{3}|unhealthy|denied/i,
                )?.[0] ?? ''),
            ),
          ),
    );
    child.stdin.end(input);
  });
}

export async function connect(args) {
  const compose = (...cmd) => docker(['compose', ...args, ...cmd], '', 120000);
  const {
    services: model,
    name: project,
    networks,
  } = JSON.parse(await compose('config', '--format', 'json'));
  if (!/^[a-z0-9][a-z0-9_-]*$/.test(project) || !model.postgres || !model.frontend || !model['api-gateway'])
    throw Error('Expected an explicit project with gateway and local PostgreSQL');
  const network = networks.default.name;
  const hashes = Object.fromEntries(lines(await compose('config', '--hash', '*')).map((l) => l.split(/\s+/)));

  async function inventory() {
    const ids = lines(
      await docker(['ps', '-aq', '--no-trunc', '--filter', 'label=com.docker.compose.project=' + project]),
    );
    if (!ids.length) throw Error('No containers for ' + project);
    const containers = JSON.parse(await docker(['inspect', ...ids]));
    const members = {};
    for (const c of containers) {
      const service = label(c, 'service');
      if (service?.endsWith('-migrate') && !c.State.Running) continue;
      if (
        !Object.hasOwn(model, service) ||
        label(c, 'oneoff')?.toLowerCase() === 'true' ||
        !c.State.Running ||
        c.State.Restarting ||
        c.State.Paused ||
        (c.State.Health && c.State.Health.Status !== 'healthy')
      )
        throw Error('Check running project services and profiles: ' + service);
      if (!hashes[service] || hashes[service] !== label(c, 'config-hash'))
        throw Error('Live Compose configuration differs for ' + service);
      const ip = c.NetworkSettings.Networks[network]?.IPAddress;
      if (ports[service] && !ip) throw Error('Missing internal IP for ' + service);
      if (
        names.includes(service) &&
        (c.HostConfig.NanoCpus !== Number(model[service].cpus) * 1e9 ||
          c.HostConfig.Memory !== Number(model[service].mem_limit))
      )
        throw Error('Live resource limits differ for ' + service);
      (members[service] ??= []).push({ id: c.Id, ip, port: ports[service], started: c.State.StartedAt });
    }
    for (const k of Object.keys(model)) {
      if (k.endsWith('-migrate')) continue;
      if (!members[k]?.length) throw Error('Missing service ' + k);
      if (!names.includes(k) && members[k].length !== (model[k].scale ?? model[k].deploy?.replicas ?? 1))
        throw Error('Unexpected replica count outside controller scope: ' + k);
    }
    return members;
  }
  function readApis(members) {
    const targets = Object.keys(ports).flatMap((n) => members[n]);
    return docker(
      ['exec', '-i', members.frontend[0].id, 'node', '--input-type=module', '-', JSON.stringify(targets)],
      probe,
    ).then(JSON.parse);
  }
  async function collect(previous) {
    const start = Date.now() / 1000;
    const members = await inventory();
    const ids = Object.values(members)
      .flat()
      .map((x) => x.id);
    const [stats, db, { readings, host }] = await Promise.all([
      docker(['stats', '--no-stream', '--no-trunc', '--format', '{{json .}}', ...ids]),
      docker(
        [
          'exec',
          '-i',
          members.postgres[0].id,
          'psql',
          '-X',
          '-qAt',
          '-v',
          'ON_ERROR_STOP=1',
          '-U',
          'fraud',
          '-d',
          'fraud',
        ],
        sql,
      ).then(JSON.parse),
      readApis(members),
    ]);
    const byId = new Map(
      lines(stats).map((line) => {
        const row = JSON.parse(line);
        return [row.ID, usage(row)];
      }),
    );
    const { queues, ...pg } = db;
    const delta = host.ticks - (previous?.host.ticks ?? host.ticks);
    host.cpuPercent = delta > 0 ? 100 * (1 - (host.idle - previous.host.idle) / delta) : 0;
    host.memoryPercent = 100 * (1 - host.freeMemory / host.memory);
    host.databaseCpus = byId.get(members.postgres[0].id).cpu;
    Object.assign(host, pg);
    if (Object.values(host).some((n) => !Number.isFinite(n) || n < 0) || (previous && delta <= 0))
      throw Error('Invalid host sample');
    const time = Date.now() / 1000;
    if (time - start > 25) throw Error('Telemetry collection took too long');
    const services = {};
    for (const name of names) {
      const list = members[name];
      const identity = list
        .map((c) => c.id + ':' + c.started)
        .sort()
        .join(',');
      const cpu = list.reduce((sum, c) => sum + byId.get(c.id).cpu, 0);
      const memory = list.reduce((sum, c) => sum + byId.get(c.id).memory, 0);
      const count = list.length;
      const common = {
        identity,
        cpu,
        memory,
        count,
        ready: true,
        cpuPercent: (100 * cpu) / (count * Number(model[name].cpus)),
      };
      if (ports[name]) {
        const rows = list.map((c) => ({ id: c.id, ...readings[c.id] }));
        services[name] = { ...common, ...apiWindow(rows, previous?.readings, time - previous?.time) };
      } else {
        const q = queues[name];
        if (![q?.due, q?.running, q?.oldest].every((v) => Number.isFinite(v) && v >= 0))
          throw Error('Missing queue snapshot for ' + name);
        services[name] = { ...common, due: q.due, oldest: q.oldest, running: q.running };
      }
    }
    return { time, host, readings, services, members };
  }
  async function scale(name, count) {
    if (!names.includes(name) || !Number.isSafeInteger(count) || count < 1)
      throw Error('Invalid scale target');
    await compose('scale', '--no-deps', name + '=' + count);
  }
  return { project, model, inventory, readApis, collect, scale };
}
