import { fileURLToPath } from 'node:url';
import path from 'node:path';
import { checkConfiguration } from './configure.mjs';
import { prepareMailpit, readEnv } from '../../docker/setup-mailpit.mjs';
import { configureProviderMailpit } from '../../docker/configure-mailpit-provider.mjs';

const root = fileURLToPath(new URL('../../', import.meta.url));
try {
  if (process.argv[2] === 'prepare') {
    const config = checkConfiguration(root);
    // This runner uses .local/auth-provider, including for EC2, so use the
    // helper's platform identity lookup rather than its legacy EC2 layout.
    prepareMailpit({ root, project: 'fraud-ec2', envFile: '.local/ec2/compose.env',
      appOrigin: config.EC2_PUBLIC_ORIGIN, bind: '127.0.0.1', port: 8025 });
    console.log('Prepared loopback-only Mailpit capture. Existing invitation key preserved.');
  } else if (process.argv[2] === 'configure-provider') {
    const credentials = readEnv(path.join(root, '.local/auth-provider/keycloak.env'));
    await configureProviderMailpit({ origin: 'http://keycloak:8080',
      username: credentials.KC_BOOTSTRAP_ADMIN_USERNAME, password: credentials.KC_BOOTSTRAP_ADMIN_PASSWORD });
    console.log('Verified Keycloak realm SMTP configuration for Mailpit capture.');
  } else {
    throw new Error('Expected prepare or configure-provider');
  }
} catch (error) {
  console.error(`Mailpit: ${error.message}`);
  process.exitCode = 1;
}
