// Prepares the private, git-ignored configuration of the local demo stack under
// .local/demo (compose project "fraud-demo"). It never touches the repository's
// root .env, .local/auth-provider or any other project's identity material, and
// it never rotates a secret that already exists: re-running only fills gaps.
//
//   node tools/local-demo/bootstrap.mjs [--port 8098]
//
// Writes (all mode 0600, directories 0700):
//   .local/demo/demo.env               display names and local login credentials (owner-editable)
//   .local/demo/compose.env            the compose --env-file of the demo project
//   .local/demo/auth-provider/         Keycloak/auth provider config + platform and per-service signing keys
//   .local/demo/geoip-disabled/        empty directory mounted where the GeoIP database would be
import { randomBytes } from 'node:crypto';
import { existsSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { provisionPlatformKeys } from '../../backend/auth-service/scripts/platform-keys.mjs';

const root = fileURLToPath(new URL('../../', import.meta.url));
const demoDir = path.join(root, '.local', 'demo');
const authDir = path.join(demoDir, 'auth-provider');
const secret = (bytes = 32) => randomBytes(bytes).toString('hex');

function parseArgs(argv) {
  const options = {};
  for (let i = 0; i < argv.length; i++) {
    if (argv[i] === '--port' && argv[i + 1]) options.port = argv[++i];
    else throw new Error('Usage: node tools/local-demo/bootstrap.mjs [--port 8098]');
  }
  return options;
}

function parseEnv(file) {
  if (!existsSync(file)) return {};
  return Object.fromEntries(readFileSync(file, 'utf8').split(/\r?\n/).flatMap(line => {
    const match = line.match(/^([A-Z][A-Z0-9_]*)=(.*)$/);
    if (!match) return [];
    let value = match[2].trim();
    if (/^(['"]).*\1$/.test(value)) value = value.slice(1, -1);
    return [[match[1], value]];
  }));
}

function writeEnv(file, values, header = '') {
  const body = Object.entries(values).map(([key, value]) => `${key}=${value}`).join('\n');
  writeFileSync(file, `${header}${body}\n`, { mode: 0o600 });
}

// Writes the file only when it does not exist (never rotates an existing secret).
function createOnce(file, content) {
  if (!existsSync(file)) writeFileSync(file, content, { mode: 0o600, flag: 'wx' });
}

const options = parseArgs(process.argv.slice(2));
mkdirSync(authDir, { recursive: true, mode: 0o700 });
for (const dir of ['geoip-disabled', 'geoip-asn-disabled', 'client-keys']) mkdirSync(path.join(demoDir, dir), { recursive: true, mode: 0o700 });

// 1. Owner-editable demo settings. Display names live only here (git-ignored).
const demoEnvPath = path.join(demoDir, 'demo.env');
const existingDemo = parseEnv(demoEnvPath);
const demo = {
  DEMO_TENANT_A_NAME: existingDemo.DEMO_TENANT_A_NAME ?? 'Wallet API',
  DEMO_TENANT_B_NAME: existingDemo.DEMO_TENANT_B_NAME ?? 'Disbursements',
  DEMO_PORT: options.port ?? existingDemo.DEMO_PORT ?? '8098',
  DEMO_ADMIN_A_EMAIL: existingDemo.DEMO_ADMIN_A_EMAIL ?? 'admin.wallet@demo.local',
  DEMO_ADMIN_B_EMAIL: existingDemo.DEMO_ADMIN_B_EMAIL ?? 'admin.disbursements@demo.local',
  DEMO_ANALYST_A_EMAIL: existingDemo.DEMO_ANALYST_A_EMAIL ?? 'analyst.wallet@demo.local',
  DEMO_ANALYST_B_EMAIL: existingDemo.DEMO_ANALYST_B_EMAIL ?? 'analyst.disbursements@demo.local',
  // Each account has its own password so browser autofill cannot mix them up. A demo.env from before
  // per-account passwords keeps its shared DEMO_USER_PASSWORD as demo.py's fallback until these exist;
  // `demo.sh up` ends with sync-identity, which applies them to the existing Keycloak users.
  DEMO_ADMIN_A_PASSWORD: existingDemo.DEMO_ADMIN_A_PASSWORD ?? `Demo-${secret(9)}`,
  DEMO_ANALYST_A_PASSWORD: existingDemo.DEMO_ANALYST_A_PASSWORD ?? `Demo-${secret(9)}`,
  DEMO_ADMIN_B_PASSWORD: existingDemo.DEMO_ADMIN_B_PASSWORD ?? `Demo-${secret(9)}`,
  DEMO_ANALYST_B_PASSWORD: existingDemo.DEMO_ANALYST_B_PASSWORD ?? `Demo-${secret(9)}`,
  ...(existingDemo.DEMO_USER_PASSWORD ? { DEMO_USER_PASSWORD: existingDemo.DEMO_USER_PASSWORD } : {}),
  DEMO_TRAINER_DB_PASSWORD: existingDemo.DEMO_TRAINER_DB_PASSWORD ?? secret(),
  // The empty third tenant for starter rule packs (demo_starter.py); its display name is optional.
  DEMO_TENANT_C_NAME: existingDemo.DEMO_TENANT_C_NAME ?? 'Starter payments',
  DEMO_ADMIN_C_EMAIL: existingDemo.DEMO_ADMIN_C_EMAIL ?? 'admin.starter@demo.local',
  DEMO_ADMIN_C_PASSWORD: existingDemo.DEMO_ADMIN_C_PASSWORD ?? `Demo-${secret(9)}`,
};
if (!/^\d{4,5}$/.test(demo.DEMO_PORT) || Number(demo.DEMO_PORT) < 1024 || Number(demo.DEMO_PORT) > 65535) {
  throw new Error('DEMO_PORT must be a port between 1024 and 65535.');
}
writeEnv(demoEnvPath, demo, '# Local demo settings (git-ignored). Display names and local-only credentials.\n');
const port = demo.DEMO_PORT;
const origin = `http://localhost:${port}`;

// 2. Local identity provider configuration (mirrors backend/auth-service/scripts/setup-local-provider.mjs,
//    but in the demo's own directory so the default .local/auth-provider and root .env stay untouched).
const keycloakPath = path.join(authDir, 'keycloak.env');
const authPath = path.join(authDir, 'auth.env');
if (existsSync(keycloakPath) !== existsSync(authPath)) {
  throw new Error('Incomplete demo provider configuration in .local/demo/auth-provider; restore it or remove the demo with `tools/local-demo/demo.sh down --purge-config`.');
}
if (!existsSync(keycloakPath)) {
  const clientSecret = secret();
  createOnce(keycloakPath, [
    'KC_BOOTSTRAP_ADMIN_USERNAME=local-admin',
    `KC_BOOTSTRAP_ADMIN_PASSWORD=${secret()}`,
    `KC_DB_PASSWORD=${secret()}`,
    `FRAUD_OIDC_CLIENT_SECRET=${clientSecret}`,
    `FRAUD_AUTH_REDIRECT_URI=${origin}/api/auth/callback`,
    `FRAUD_AUTH_POST_LOGOUT_REDIRECT_URI=${origin}/api/auth/logged-out`,
    '',
  ].join('\n'));
  createOnce(authPath, [
    'AUTH_ENV=development',
    `OIDC_ISSUER_URL=${origin}/identity/realms/fraud`,
    'OIDC_BACKCHANNEL_ORIGIN=http://keycloak:8080',
    'OIDC_CLIENT_ID=fraud-auth',
    `OIDC_CLIENT_SECRET=${clientSecret}`,
    `OIDC_REDIRECT_URL=${origin}/api/auth/callback`,
    `OIDC_POST_LOGOUT_REDIRECT_URL=${origin}/api/auth/logged-out`,
    '',
  ].join('\n'));
}
// Demo configuration created before sign-out ended the provider session lacks the
// post-logout redirect; add it without rotating anything. The compose gateway file
// also sets both values; demo.sh registers the URI on the existing Keycloak client.
for (const [file, key] of [[authPath, 'OIDC_POST_LOGOUT_REDIRECT_URL'], [keycloakPath, 'FRAUD_AUTH_POST_LOGOUT_REDIRECT_URI']]) {
  const current = readFileSync(file, 'utf8');
  if (!new RegExp(`^${key}=`, 'm').test(current)) writeFileSync(file, `${current.trimEnd()}\n${key}=${origin}/api/auth/logged-out\n`, { mode: 0o600 });
}
const kcPassword = readFileSync(keycloakPath, 'utf8').match(/^KC_DB_PASSWORD=([a-f0-9]{64})$/m)?.[1];
if (!kcPassword) throw new Error('Demo provider database credential missing or invalid.');
createOnce(path.join(authDir, 'database.env'), `KC_DB_PASSWORD=${kcPassword}\n`);

// 3. Platform signing key, per-service signing identities (including anomaly-trainer and
//    platform-admin-cli) and the public trust ring. Existing keys are preserved.
provisionPlatformKeys(authDir, { tokenEndpointURL: `${origin}/oauth/token` });
createOnce(path.join(authDir, 'invitations.env'),
  `AUTH_INVITATIONS_ENABLED=false\nAUTH_INVITATION_KEY=${randomBytes(32).toString('base64')}\nAUTH_APP_ORIGIN=${origin}\nAUTH_SMTP_ADDR=mailpit:1025\nAUTH_SMTP_FROM=access@example.test\nAUTH_SMTP_LOCAL_CAPTURE=true\n`);

// 4. Compose environment of the demo project (its own project name, network and volume).
writeEnv(path.join(demoDir, 'compose.env'), {
  COMPOSE_PROJECT_NAME: 'fraud-demo',
  COMPOSE_PROFILES: 'local-idp,anomaly-trainer',
  FRAUD_INTERNAL_NETWORK: 'fraud-demo_internal',
  POSTGRES_DATA_VOLUME_NAME: 'fraud-demo_postgres_data',
  POSTGRES_GATEWAY_PORT: port,
  PLATFORM_AUTH_DIRECTORY: './.local/demo/auth-provider',
  PLATFORM_AUTH_KEYS_FILE: './.local/demo/auth-provider/public-keys.json',
  // Plain-HTTP localhost: browsers must keep the login cookies. The distinct cookie name keeps the
  // demo session separate from any other local stack on another localhost port.
  AUTH_COOKIE_SECURE: 'false',
  CASE_SESSION_COOKIE: 'fraud_demo_session',
  AUTH_DEFAULT_TENANT_ID: '',
  NEXT_PUBLIC_DATA_MODEL_TENANT_ID: '',
  // No GeoIP database is shipped or downloaded: city and ASN lookups stay disabled.
  GEOIP_MMDB_PATH: '',
  GEOIP_MMDB_HOST_PATH: './.local/demo/geoip-disabled',
  GEOIP_ASN_MMDB_PATH: '',
  GEOIP_ASN_MMDB_HOST_DIR: './.local/demo/geoip-asn-disabled',
  // Statistical rollups, profiles and seen-value sets (API and worker must agree).
  ENABLE_ROLLUP_AGGREGATES: 'true',
  DECISION_ENGINE_LOG_LEVEL: 'info',
  ANOMALY_TRAINER_DATABASE_URL: `postgresql://anomaly_trainer_ro:${demo.DEMO_TRAINER_DB_PASSWORD}@postgres:5432/fraud?sslmode=disable`,
  CASE_TRAINING_STATE_DECISION_ENGINE_URL: 'http://decision-engine-service:8082',
}, '# Generated by tools/local-demo/bootstrap.mjs. Regenerated on every run; edit .local/demo/demo.env instead.\n');

console.log(`Demo configuration ready in .local/demo (gateway ${origin}). Existing secrets preserved.`);
