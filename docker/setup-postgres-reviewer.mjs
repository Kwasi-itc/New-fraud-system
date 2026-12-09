import { chmodSync, closeSync, existsSync, mkdirSync, openSync, readFileSync, statSync, writeFileSync } from 'node:fs';
import { spawn, spawnSync } from 'node:child_process';
import { hostname } from 'node:os';
import path from 'node:path';
import { setTimeout as delay } from 'node:timers/promises';

export function reviewerEnvironment(root, config, signing) {
  const port = (name, fallback) => {
    const value = Number(process.env[name] ?? config[name] ?? fallback);
    if (!Number.isInteger(value) || value < 1024 || value > 65535) throw new Error(`${name} must be a port between 1024 and 65535.`);
    return value;
  };
  if (!signing.PLATFORM_AUTH_SIGNING_KEY_ID) throw new Error('The adaptation-review signing key ID is missing.');
  return {
    DATABASE_URL: `postgres://fraud:fraud@127.0.0.1:${port('ADAPTATION_POSTGRES_PORT', 5433)}/fraud?sslmode=disable`,
    DATA_MODEL_SERVICE_URL: `http://127.0.0.1:${port('ADAPTATION_DATA_MODEL_PORT', 8080)}`,
    PLATFORM_AUTH_SERVICE_ID: 'adaptation-review',
    PLATFORM_AUTH_SIGNING_KEY_FILE: path.join(root, '.local/auth-provider/adaptation-review-private.pem'),
    PLATFORM_AUTH_SIGNING_KEY_ID: signing.PLATFORM_AUTH_SIGNING_KEY_ID,
    AGGREGATE_PUSHDOWN_MODE: process.env.AGGREGATE_PUSHDOWN_MODE ?? config.AGGREGATE_PUSHDOWN_MODE ?? 'enabled',
    AGGREGATE_PUSHDOWN_AGGREGATES: process.env.AGGREGATE_PUSHDOWN_AGGREGATES ?? config.AGGREGATE_PUSHDOWN_AGGREGATES ?? 'count,sum,avg,count_distinct',
  };
}

function run(command, args, options) {
  const result = spawnSync(command, args, { ...options, encoding: 'utf8' });
  if (result.error) throw new Error(`Could not start ${path.basename(command)}: ${result.error.message}`);
  return result;
}

export function hostReviewerPaths(root) {
  const worker = path.join(root, 'backend/decision-engine-service/tools/adaptation-review');
  const workerConfig = path.join(worker, 'config.local.json');
  const python = path.join(worker, '.venv', process.platform === 'win32' ? 'Scripts/python.exe' : 'bin/python');
  if (!existsSync(workerConfig) || !existsSync(python)) {
    throw new Error('Prepare the host reviewer config.local.json and .venv first; see docker/POSTGRES_GATEWAY.md.');
  }
  return { worker, workerConfig, python };
}

export async function startHostReviewer({ root, config, parse }) {
  const { worker, workerConfig, python } = hostReviewerPaths(root);
  const settings = JSON.parse(readFileSync(workerConfig, 'utf8'));
  const signing = parse(path.join(root, '.local/auth-provider/adaptation-review.env'));
  const values = reviewerEnvironment(root, config, signing);
  const directory = path.join(root, '.local/postgres-dev');
  const envFile = path.join(directory, 'adaptation-review.env.json');
  mkdirSync(directory, { recursive: true });
  if (process.platform !== 'win32' && existsSync(envFile)) chmodSync(envFile, 0o600);
  writeFileSync(envFile, JSON.stringify(values, null, 2) + '\n', { mode: 0o600 });
  if (process.platform !== 'win32') chmodSync(envFile, 0o600);
  const env = { ...process.env, ...values, PATH: `${path.dirname(process.execPath)}${path.delimiter}${process.env.PATH ?? ''}` };
  const launcher = path.join(worker, 'run_service.py');
  const args = ['--config', workerConfig, '--env-file', envFile];
  const check = run(python, [launcher, ...args, '--check'], { cwd: worker, env });
  if (check.status !== 0) throw new Error(`Reviewer setup check failed: ${check.stderr.trim() || 'check the host runtime.'}`);
  const connectionCheck = `
import os, socket, time
import psycopg
from urllib.parse import urlsplit
url = urlsplit(os.environ["DATA_MODEL_SERVICE_URL"])
deadline = time.monotonic() + 20
while True:
    try:
        with psycopg.connect(os.environ["DATABASE_URL"], connect_timeout=3) as connection:
            connection.execute("SELECT 1")
        with socket.create_connection((url.hostname, url.port), timeout=3):
            pass
        break
    except (psycopg.OperationalError, OSError):
        if time.monotonic() >= deadline:
            raise SystemExit(1)
        time.sleep(1)
`;
  const connectivity = run(python, ['-c', connectionCheck], { cwd: worker, env, timeout: 30000 });
  if (connectivity.status !== 0) throw new Error('Reviewer cannot reach the local PostgreSQL database or data-model service.');

  const inspection = `
import json, os, psutil, sys
config = os.path.realpath(sys.argv[1])
expected = json.load(open(sys.argv[2], encoding="utf-8"))
found = []
for p in psutil.process_iter(["pid", "cmdline"]):
    try:
        cmd = p.info["cmdline"] or []
        if "adaptation_review.service" not in cmd or "--config" not in cmd:
            continue
        i = cmd.index("--config")
        if i + 1 >= len(cmd) or os.path.realpath(cmd[i + 1]) != config:
            continue
        actual = p.environ()
        found.append({"pid": p.pid, "matches": all(actual.get(k) == v for k, v in expected.items())})
    except psutil.NoSuchProcess:
        continue
    except psutil.AccessDenied:
        raise RuntimeError("Cannot inspect a running reviewer process.")
print(json.dumps(found))
`;
  const inspected = run(python, ['-c', inspection, workerConfig, envFile], { cwd: worker, env });
  if (inspected.status !== 0) throw new Error('Could not inspect running reviewer processes; no additional reviewer was started.');
  const existing = JSON.parse(inspected.stdout);
  if (existing.length) {
    if (existing.length !== 1 || !existing[0].matches) throw new Error('A reviewer with different settings is already running. Stop it before running setup.');
    const deadline = Date.now() + 30000;
    while (Date.now() < deadline) {
      try { process.kill(existing[0].pid, 0); } catch { throw new Error('The existing reviewer exited during setup. Rerun setup to start it.'); }
      const health = run(python, ['-m', 'adaptation_review.service', '--config', workerConfig, '--healthcheck'], { cwd: worker, env });
      if (health.status === 0) {
        console.log('The existing host reviewer is running and healthy.');
        return;
      }
      await delay(1000);
    }
    throw new Error('The existing reviewer is not healthy. Inspect its logs before restarting it.');
  }

  if (!process.env.CODEX_API_KEY) {
    const codexEnv = Object.fromEntries(Object.entries(env).filter(([key]) =>
      ['PATH', 'PATHEXT', 'SYSTEMROOT', 'WINDIR', 'COMSPEC', 'TEMP', 'TMP', 'TMPDIR', 'SSL_CERT_FILE', 'SSL_CERT_DIR'].includes(key.toUpperCase())));
    for (const key of ['CODEX_HOME', 'HOME', 'USERPROFILE', 'APPDATA', 'LOCALAPPDATA']) codexEnv[key] = settings.codex_home;
    const login = run(settings.codex_command[0], [...settings.codex_command.slice(1), 'login', 'status'], { cwd: worker, env: codexEnv });
    if (login.status !== 0) throw new Error('The dedicated reviewer Codex home is not authenticated. Sign in there before starting the reviewer.');
  }
  const log = path.join(directory, 'adaptation-review.log');
  const fd = openSync(log, 'a', 0o600);
  if (process.platform !== 'win32') chmodSync(log, 0o600);
  const started = Date.now();
  let child;
  try {
    child = spawn(python, [launcher, ...args], { cwd: worker, env, detached: true, stdio: ['ignore', fd, fd] });
  } finally {
    closeSync(fd);
  }
  let spawnError;
  child.once('error', error => { spawnError = error; });
  child.unref();
  const statusFile = path.join(settings.artifact_directory, 'services', hostname(), 'status.json');
  const deadline = Date.now() + 30000;
  while (Date.now() < deadline) {
    await delay(500);
    if (spawnError) throw new Error(`Could not start the reviewer: ${spawnError.message}`);
    if (child.exitCode !== null || child.signalCode !== null) throw new Error(`Reviewer exited during startup. Inspect ${log}.`);
    if (existsSync(statusFile) && statSync(statusFile).mtimeMs >= started) {
      const health = run(python, ['-m', 'adaptation_review.service', '--config', workerConfig, '--healthcheck'], { cwd: worker, env });
      if (health.status === 0) {
        console.log(`Host reviewer started (PID ${child.pid}); log: ${log}`);
        return;
      }
    }
  }
  throw new Error(`Reviewer did not report healthy within 30 seconds; it may still be starting. Inspect ${log} before retrying.`);
}
