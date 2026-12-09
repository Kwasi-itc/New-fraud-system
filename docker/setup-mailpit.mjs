#!/usr/bin/env node

import { randomBytes } from 'node:crypto';
import { existsSync, readFileSync, mkdirSync, writeFileSync, renameSync, rmSync } from 'node:fs';
import { isIP } from 'node:net';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { parseArgs } from 'node:util';

const repository = fileURLToPath(new URL('../', import.meta.url));

export function readEnv(file) {
  if (!existsSync(file)) return {};
  return Object.fromEntries(readFileSync(file, 'utf8').split(/\r?\n/).flatMap(line => {
    const match = /^([A-Z][A-Z0-9_]*)=(.*)$/.exec(line);
    if (!match) return [];
    let value = match[2].trim();
    if (value.startsWith("'") && value.endsWith("'")) value = value.slice(1, -1).replaceAll("\\'", "'");
    else if (value.startsWith('"') && value.endsWith('"')) value = value.slice(1, -1);
    return [[match[1], value]];
  }));
}

function origin(value) {
  const url = new URL(value);
  if (!['http:', 'https:'].includes(url.protocol) || url.username || url.password || url.search || url.hash ||
      (url.pathname !== '' && url.pathname !== '/')) throw new Error('--app-origin must be the browser HTTP(S) origin without a path');
  return url.origin;
}

export function prepareMailpit({ root = repository, ec2 = false, project, envFile, bind, port, appOrigin } = {}) {
  project ??= 'new-fraud-system';
  if (!/^[a-z0-9][a-z0-9_-]*$/.test(project)) throw new Error('Invalid Compose project name');
  const baseEnvFile = path.resolve(root, envFile ?? (ec2 ? `.local/${project}/compose.env` : '.local/postgres-dev/compose.env'));
  if (!existsSync(baseEnvFile)) throw new Error(`Missing ${baseEnvFile}; prepare the existing gateway deployment first, or use --env-file`);
  const base = readEnv(baseEnvFile);
  if (base.COMPOSE_PROJECT_NAME && base.COMPOSE_PROJECT_NAME !== project) {
    throw new Error(`The active env file belongs to project ${base.COMPOSE_PROJECT_NAME}; pass --project with that name`);
  }
  const directory = path.join(root, '.local', project);
  mkdirSync(directory, { recursive: true });
  const lock = path.join(directory, '.mailpit-setup.lock');
  try { mkdirSync(lock); } catch (error) {
    if (error.code === 'EEXIST') throw new Error('Another Mailpit setup owns .mailpit-setup.lock; remove a stale lock only after that process exits');
    throw error;
  }
  const mailpitEnvFile = path.join(directory, 'mailpit.env');
  let temporary;
  try {
    const previous = readEnv(mailpitEnvFile);
    const authDirectory = ec2 ? directory : path.resolve(root, base.PLATFORM_AUTH_DIRECTORY || '.local/auth-provider');
    const invitations = readEnv(path.join(authDirectory, 'invitations.env'));
    if (previous.AUTH_INVITATION_KEY && invitations.AUTH_INVITATION_KEY && previous.AUTH_INVITATION_KEY !== invitations.AUTH_INVITATION_KEY) {
      throw new Error('Mailpit and invitations.env encryption keys differ; reconcile the active key before setup. No key was changed.');
    }
    const key = previous.AUTH_INVITATION_KEY || invitations.AUTH_INVITATION_KEY || randomBytes(32).toString('base64');
    if (!/^[A-Za-z0-9+/]{43}=$/.test(key) || Buffer.from(key, 'base64').length !== 32) throw new Error('Existing invitation encryption key must encode 32 bytes; it was not replaced');
    const password = previous.MAILPIT_UI_PASSWORD || randomBytes(24).toString('base64url');
    if (!/^[A-Za-z0-9_-]{24,128}$/.test(password)) throw new Error('Existing Mailpit UI password is invalid; expected 24-128 URL-safe characters');
    bind ??= previous.MAILPIT_UI_BIND || '127.0.0.1';
    port = Number(port ?? previous.MAILPIT_UI_PORT ?? 8025);
    if (isIP(bind) !== 4) throw new Error('--bind must be an IPv4 address, e.g. 127.0.0.1 or 0.0.0.0');
    if (!Number.isInteger(port) || port < 1024 || port > 65535) throw new Error('--port must be between 1024 and 65535');
    const browserOrigin = origin(appOrigin || base.GATEWAY_PUBLIC_ORIGIN || previous.MAILPIT_APP_ORIGIN || `http://localhost:${base.POSTGRES_GATEWAY_PORT || 8088}`);
    const settings = { AUTH_INVITATION_KEY: key, MAILPIT_UI_PASSWORD: password,
      MAILPIT_UI_BIND: bind, MAILPIT_UI_PORT: String(port), MAILPIT_APP_ORIGIN: browserOrigin };
    temporary = `${mailpitEnvFile}.${randomBytes(8).toString('hex')}.tmp`;
    writeFileSync(temporary, Object.entries(settings).map(([name, value]) => `${name}='${value.replaceAll("'", "\\'")}'`).join('\n') + '\n', { mode: 0o600, flag: 'wx' });
    renameSync(temporary, mailpitEnvFile);
    temporary = undefined;
    const composeArgs = ['compose', '--env-file', baseEnvFile, '--env-file', mailpitEnvFile, '-p', project,
      '-f', ec2 ? 'docker-compose.ec2.yml' : 'docker-compose.yml',
      '-f', ec2 ? 'docker-compose.gateway.ec2.yml' : 'docker-compose.gateway.yml', '-f', 'docker-compose.mailpit.yml'];
    return { mailpitEnvFile, composeArgs, browserOrigin, bind, port };
  } finally {
    if (temporary) rmSync(temporary, { force: true });
    rmSync(lock, { recursive: true });
  }
}

function shellQuote(value) { return `'${value.replaceAll("'", "'\\''")}'`; }

export function main(args = process.argv.slice(2)) {
  const { values } = parseArgs({ args, options: {
    ec2: { type: 'boolean', default: false }, project: { type: 'string' }, 'env-file': { type: 'string' },
    bind: { type: 'string' }, port: { type: 'string' }, 'app-origin': { type: 'string' }, help: { type: 'boolean' },
  } });
  if (values.help) {
    console.log('Usage: node docker/setup-mailpit.mjs [--ec2] [--project new-fraud-system] [--env-file PATH] [--bind 127.0.0.1] [--port 8025] [--app-origin http://localhost:8088]');
    return;
  }
  const result = prepareMailpit({ ec2: values.ec2, project: values.project, envFile: values['env-file'],
    bind: values.bind, port: values.port, appOrigin: values['app-origin'] });
  console.log(`Mailpit capture configuration ready: ${path.relative(repository, result.mailpitEnvFile)}`);
  console.log(`Invitation links use ${result.browserOrigin}. Existing invitation keys and Mailpit credentials are preserved.`);
  console.log('Start Mailpit and rebuild/recreate auth with the capture override:');
  console.log(`docker ${[...result.composeArgs, 'up', '-d', '--no-deps', '--wait', 'mailpit'].map(shellQuote).join(' ')}`);
  console.log(`docker ${[...result.composeArgs, 'up', '-d', '--build', '--no-deps', 'auth-service'].map(shellQuote).join(' ')}`);
  const providerArgs = ['docker/configure-mailpit-provider.mjs', ...(values.ec2 ? ['--ec2'] : []),
    ...(values.project ? ['--project', values.project] : []), ...(values['env-file'] ? ['--env-file', values['env-file']] : [])];
  console.log('Connect provider verification emails to Mailpit after the existing Keycloak service is healthy:');
  console.log(`node ${providerArgs.map(shellQuote).join(' ')}`);
  console.log(`Inbox: http://${result.bind === '0.0.0.0' ? new URL(result.browserOrigin).hostname : result.bind}:${result.port}`);
  console.log(`Username: capture. Password: MAILPIT_UI_PASSWORD in ${path.relative(repository, result.mailpitEnvFile)}.`);
  console.log('Keep this last Compose overlay and both env-file options on subsequent commands while capture is enabled.');
}

if (process.argv[1] && import.meta.url === pathToFileURL(path.resolve(process.argv[1])).href) {
  try { main(); } catch (error) { console.error(`Mailpit setup failed: ${error.message}`); process.exitCode = 1; }
}
