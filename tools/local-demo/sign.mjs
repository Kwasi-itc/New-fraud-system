// Prints a short-lived (60 s) platform-admin-cli service bearer for the demo's control-plane calls
// (tenant creation and provisioning in data-model-service), signed with the demo's own key.
//   node tools/local-demo/sign.mjs admin [TENANT_UUID]
// The receiving service enforces the key's service identity, audience and maximum capabilities.
import { readFileSync } from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { serviceBearer } from '../../docker/service-identity.mjs';

const root = fileURLToPath(new URL('../../', import.meta.url));
let dir = path.join(root, '.local', 'demo', 'auth-provider');
const [kind, ...args] = process.argv.slice(2);
const tenant = args[0]?.startsWith('--') ? undefined : args.shift();
if (kind !== 'admin' || (args.length && (args.length !== 2 || args[0] !== '--identity-dir' || !args[1]))) {
  throw new Error('Usage: node tools/local-demo/sign.mjs admin [TENANT_UUID] [--identity-dir PATH]');
}
if (args.length) dir = args[1];
const env = Object.fromEntries(readFileSync(path.join(dir, 'platform-admin-cli.env'), 'utf8').split(/\r?\n/)
  .filter(line => line.includes('=')).map(line => [line.slice(0, line.indexOf('=')), line.slice(line.indexOf('=') + 1)]));
const nil = '00000000-0000-0000-0000-000000000000';
process.stdout.write(serviceBearer(path.join(dir, 'platform-admin-cli-private.pem'), env.PLATFORM_AUTH_SIGNING_KEY_ID,
  'platform-admin-cli', 'urn:fraud:data-model-service', ['tenants:provision'], tenant || nil));
