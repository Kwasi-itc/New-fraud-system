import { execFile } from 'node:child_process';
import { mkdirSync, openSync, closeSync, writeFileSync, unlinkSync, existsSync } from 'node:fs';
import { resolve } from 'node:path';
import { promisify } from 'node:util';
import { connect } from '../collector.mjs';
import { names } from '../policy.mjs';

const exec = promisify(execFile);
export const root = resolve(import.meta.dirname, '../../..');

async function command(file, args, timeout = 120000) {
  try {
    const r = await exec(file, args, { cwd: root, timeout, windowsHide: true, maxBuffer: 8 * 1024 * 1024 });
    return r.stdout.trim();
  } catch (error) {
    // CLI arguments and rendered config can contain deployment secrets.
    const detail = error.stderr?.trim().split(/\r?\n/).at(-1) ?? '';
    const safe = detail.replace(/\b\w+:\/\/\S+/g, '[URL]').slice(0, 200);
    throw Error(
      file +
        ' ' +
        (args[0] === 'compose' ? 'compose' : 'lab command') +
        ' failed (' +
        (error.killed ? 'timeout' : error.code) +
        ') ' +
        safe,
    );
  }
}
const docker = (...args) => command('docker', args);

export function verifyIsolation(model, project, port) {
  if (
    !/^fraud-cal-[a-z0-9-]{1,32}$/.test(project) ||
    model.name !== project ||
    !Number.isInteger(port) ||
    port < 1024 ||
    port > 65535
  )
    throw Error('Expected a dedicated fraud-cal-* project and local port');
  const volume = project + '-data',
    network = project + '_internal';
  const { services } = model;
  const ports = services['api-gateway']?.ports;
  if (
    ports?.length !== 1 ||
    ports[0].host_ip !== '127.0.0.1' ||
    +ports[0].published !== port ||
    +ports[0].target !== 8080
  )
    throw Error('Expected only the dedicated loopback gateway');
  if (
    model.volumes?.postgres_data?.name !== volume ||
    model.volumes.postgres_data.external ||
    !services.postgres?.volumes?.some(
      (v) => v.type === 'volume' && v.source === 'postgres_data' && v.target === '/var/lib/postgresql/data',
    ) ||
    model.networks?.default?.name !== network ||
    model.networks.default.external
  )
    throw Error('Expected project-specific PostgreSQL volume and network');
  for (const [name, service] of Object.entries(services)) {
    if (
      service.network_mode ||
      Object.keys(service.networks ?? {}).some((n) => n !== 'default') ||
      (name !== 'api-gateway' && service.ports?.length)
    )
      throw Error('Unexpected network or published port for ' + name);
    if (names.includes(name) && (service.scale ?? service.deploy?.replicas ?? 1) !== 1)
      throw Error('Start each service at one replica');
    for (const [key, value] of Object.entries(service.environment ?? {})) {
      if (!value) continue;
      if (
        /DATABASE_URL_FILE$/.test(key) ||
        /^(SCREENING_PROVIDER_URLS?|OPENSANCTIONS_API_(HOST|KEY))$/.test(key)
      )
        throw Error('Calibration requires isolated lab dependencies: ' + key);
      if (/DATABASE_URL$/.test(key)) {
        const url = new URL(value);
        if (
          url.hostname !== 'postgres' ||
          url.pathname !== '/fraud' ||
          (url.port && url.port !== '5432') ||
          [...url.searchParams.keys()].some((k) => !k.startsWith('pool_') && k !== 'sslmode')
        )
          throw Error('Non-lab database configured for ' + name);
      }
    }
  }
}

export async function lab({ project, port, reuse, overlay, full, signal }, run) {
  if (!/^fraud-cal-[a-z0-9-]{1,32}$/.test(project) || !Number.isInteger(port) || port < 1024 || port > 65535)
    throw Error('Use --project fraud-cal-<name> and a local --port between 1024 and 65535');
  const dir = resolve(root, '.local/scaling', project);
  mkdirSync(dir, { recursive: true });
  const lock = resolve(dir, 'controller.lock');
  const fd = openSync(lock, 'wx', 0o600);
  try {
    writeFileSync(fd, String(process.pid));
    if (existsSync(resolve(dir, 'stop'))) throw Error('The project has a stop marker');
    Object.assign(process.env, {
      COMPOSE_PROJECT_NAME: project,
      POSTGRES_GATEWAY_PORT: String(port),
      FRAUD_INTERNAL_NETWORK: project + '_internal',
      POSTGRES_DATA_VOLUME_NAME: project + '-data',
      COMPOSE_PROFILES: 'screening-worker',
    });
    const args = [
      '-p',
      project,
      '-f',
      'docker-compose.yml',
      '-f',
      'docker-compose.gateway.yml',
      '-f',
      'deploy/scaling/services.yml',
    ];
    if (process.env.SCALING_POSTGRES_MAX_CONNECTIONS) args.push('-f', 'deploy/scaling/postgres-lab.yml');
    if (overlay) args.push('-f', resolve(overlay));
    args.push('-f', 'deploy/scaling/calibration/isolated.yml', '--profile', 'screening-worker');
    const compose = (...cmd) => docker('compose', ...args, ...cmd);
    const model = JSON.parse(await compose('config', '--format', 'json'));
    verifyIsolation(model, project, port);
    const client = await connect(args);
    if (!reuse) {
      const resources = await Promise.all([
        docker('ps', '-aq', '--filter', 'label=com.docker.compose.project=' + project),
        docker('volume', 'ls', '-q', '--filter', 'name=^' + project + '-data$'),
        docker('network', 'ls', '-q', '--filter', 'name=^' + project + '_internal$'),
      ]);
      if (resources.some(Boolean))
        throw Error('Choose a fresh project name or explicitly reuse an existing calibration lab');
      signal.throwIfAborted();
      console.log('Building a new isolated project', project);
      await command(
        'docker',
        ['compose', ...args, 'up', '-d', '--build', '--wait', '--wait-timeout', '600'],
        2400000,
      );
    }
    signal.throwIfAborted();
    const initial = await client.inventory();
    if (names.some((k) => initial[k].length !== 1))
      throw Error('Restore the lab to one replica per service before calibration');
    const [gw, db] = JSON.parse(
      await docker('inspect', initial['api-gateway'][0].id, initial.postgres[0].id),
    );
    const binding = gw.NetworkSettings.Ports['8080/tcp'];
    if (
      binding?.length !== 1 ||
      binding[0].HostIp !== '127.0.0.1' ||
      +binding[0].HostPort !== port ||
      !db.Mounts.some((m) => m.Name === project + '-data' && m.Destination === '/var/lib/postgresql/data')
    )
      throw Error('Actual gateway or database differs from the isolated project');
    const [network] = JSON.parse(await docker('network', 'inspect', project + '_internal'));
    if (
      network.Labels?.['com.docker.compose.project'] !== project ||
      Object.values(initial)
        .flat()
        .some((member) => !network.Containers?.[member.id])
    )
      throw Error('Database and services must share the dedicated project network');
    const [volume] = JSON.parse(await docker('volume', 'inspect', project + '-data'));
    if (volume.Labels?.['com.docker.compose.project'] !== project)
      throw Error('Database volume ownership mismatch');
    console.log('Preparing synthetic Wallet fixture through the gateway');
    const fixture = await command(
      process.platform === 'win32' ? 'python' : 'python3',
      [
        '-B',
        'tools/local-demo/seed_calibration.py',
        '--project',
        project,
        '--port',
        String(port),
        ...(full ? ['--full'] : []),
      ],
      1200000,
    );
    const tenant = JSON.parse(fixture.split(/\r?\n/).at(-1));
    signal.throwIfAborted();
    return await run({ client, tenant, dir, origin: 'http://127.0.0.1:' + port, compose });
  } finally {
    closeSync(fd);
    unlinkSync(lock);
  }
}
