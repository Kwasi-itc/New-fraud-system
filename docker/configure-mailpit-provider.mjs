#!/usr/bin/env node

import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { parseArgs } from 'node:util';
import { readEnv } from './setup-mailpit.mjs';

const repository = fileURLToPath(new URL('../', import.meta.url));
const captureSMTP = Object.freeze({ host: 'mailpit', port: '1025', from: 'access@example.test',
  fromDisplayName: 'ITC Fraud System (Mailpit)', auth: 'false', starttls: 'false', ssl: 'false' });

export async function configureProviderMailpit({ origin, username, password, verifyEmail, fetchImpl = fetch }) {
  const url = new URL(origin);
  if (!['http:', 'https:'].includes(url.protocol) || url.username || url.password || url.search || url.hash || url.pathname !== '/') {
    throw new Error('Provider origin must be an HTTP(S) browser origin without credentials or a path');
  }
  if (!username || !password) throw new Error('Existing Keycloak bootstrap administrator credentials are required');
  if (verifyEmail && (!/^[^\s@]+@[^\s@]+$/.test(verifyEmail) || verifyEmail.length > 254)) throw new Error('A valid recipient email is required');
  const base = `${url.origin}/identity`;
  const request = async (endpoint, init, label) => {
    let response;
    try { response = await fetchImpl(`${base}${endpoint}`, { ...init, redirect: 'error', signal: AbortSignal.timeout(15000) }); }
    catch { throw new Error(`Keycloak ${label} request failed; check gateway connectivity`); }
    if (!response.ok) throw new Error(`Keycloak ${label} failed (HTTP ${response.status})`);
    return response;
  };
  const login = await request('/realms/master/protocol/openid-connect/token', { method: 'POST',
    body: new URLSearchParams({ grant_type: 'password', client_id: 'admin-cli', username, password }) }, 'administrator authentication');
  const token = await login.json();
  if (typeof token.access_token !== 'string' || !token.access_token) throw new Error('Keycloak returned an invalid administrator token');
  const headers = { Authorization: `Bearer ${token.access_token}`, 'Content-Type': 'application/json' };
  const realm = await (await request('/admin/realms/fraud', { headers }, 'realm read')).json();
  if (realm.smtpServer?.host && realm.smtpServer.host !== captureSMTP.host) {
    throw new Error('Keycloak already uses another SMTP server; capture setup did not replace it');
  }
  let user;
  if (verifyEmail) {
    const users = await (await request(`/admin/realms/fraud/users?email=${encodeURIComponent(verifyEmail)}&exact=true&max=2`, { headers }, 'recipient lookup')).json();
    if (!Array.isArray(users) || users.length !== 1 || users[0].email !== verifyEmail || users[0].enabled !== true || !/^[0-9a-f-]{36}$/i.test(users[0].id ?? '')) {
      throw new Error('Recipient must match exactly one enabled Keycloak account; no account was created or changed');
    }
    [user] = users;
  }
  if (!Object.entries(captureSMTP).every(([key, value]) => realm.smtpServer?.[key] === value)) {
    await request('/admin/realms/fraud', { method: 'PUT', headers, body: JSON.stringify({ smtpServer: captureSMTP }) }, 'SMTP configuration');
  }
  const updated = await (await request('/admin/realms/fraud', { headers }, 'SMTP verification')).json();
  if (!Object.entries(captureSMTP).every(([key, value]) => updated.smtpServer?.[key] === value) ||
      updated.registrationAllowed !== realm.registrationAllowed || updated.verifyEmail !== realm.verifyEmail) {
    throw new Error('Keycloak SMTP settings or preserved realm policies did not verify; no verification email was requested');
  }
  let verificationRequested = false;
  if (user && !user.emailVerified) {
    await request(`/admin/realms/fraud/users/${encodeURIComponent(user.id)}/send-verify-email`, { method: 'PUT', headers }, 'verification email');
    verificationRequested = true;
  }
  return { smtpHost: captureSMTP.host, smtpPort: captureSMTP.port, verificationRequested, alreadyVerified: user?.emailVerified === true };
}

export async function main(args = process.argv.slice(2)) {
  const { values } = parseArgs({ args, options: {
    ec2: { type: 'boolean', default: false }, project: { type: 'string', default: 'new-fraud-system' },
    'env-file': { type: 'string' }, 'verify-email': { type: 'string' }, help: { type: 'boolean' },
  } });
  if (values.help) {
    console.log('Usage: node docker/configure-mailpit-provider.mjs [--ec2] [--project NAME] [--env-file PATH] [--verify-email ADDRESS]');
    return;
  }
  if (!/^[a-z0-9][a-z0-9_-]*$/.test(values.project)) throw new Error('Invalid Compose project name');
  const base = readEnv(path.resolve(repository, values['env-file'] ?? (values.ec2 ? `.local/${values.project}/compose.env` : '.local/postgres-dev/compose.env')));
  if (base.COMPOSE_PROJECT_NAME !== values.project) throw new Error('The active Compose env file must match the requested project');
  const capture = readEnv(path.join(repository, '.local', values.project, 'mailpit.env'));
  if (!capture.MAILPIT_APP_ORIGIN) throw new Error('Run setup-mailpit.mjs and start Mailpit first');
  const directory = values.ec2 ? path.join(repository, '.local', values.project) : path.resolve(repository, base.PLATFORM_AUTH_DIRECTORY || '.local/auth-provider');
  const provider = readEnv(path.join(directory, 'keycloak.env'));
  const result = await configureProviderMailpit({ origin: capture.MAILPIT_APP_ORIGIN, username: provider.KC_BOOTSTRAP_ADMIN_USERNAME,
    password: provider.KC_BOOTSTRAP_ADMIN_PASSWORD, verifyEmail: values['verify-email'] });
  console.log('Keycloak verification email now uses Mailpit capture at mailpit:1025.');
  if (result.verificationRequested) console.log(`Verification email requested for ${values['verify-email']}. Open it in Mailpit, verify, then reopen the original invitation link.`);
  if (result.alreadyVerified) console.log('The provider email is already verified. Reopen the original invitation link to complete onboarding.');
}

if (process.argv[1] && import.meta.url === pathToFileURL(path.resolve(process.argv[1])).href) {
  main().catch(error => { console.error(`Provider Mailpit setup failed: ${error.message}`); process.exitCode = 1; });
}
