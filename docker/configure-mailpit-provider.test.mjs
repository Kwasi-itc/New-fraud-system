import test from 'node:test';
import assert from 'node:assert/strict';
import { configureProviderMailpit } from './configure-mailpit-provider.mjs';

const user = { id: 'ce4c5b7d-56a5-461c-b9ee-06198f683a81', email: 'recipient@example.test', enabled: true, emailVerified: false };
function fixture({ smtpServer = {}, users = [user], failSend = false, ignoreUpdate = false } = {}) {
  const calls = [];
  const realm = { smtpServer, registrationAllowed: false, verifyEmail: false, displayName: 'Existing realm' };
  const fetchImpl = async (url, init) => {
    const endpoint = new URL(url).pathname;
    calls.push({ url, init });
    assert.equal(init.redirect, 'error');
    let data;
    if (endpoint.endsWith('/protocol/openid-connect/token')) data = { access_token: 'test-admin-token' };
    else {
      assert.equal(init.headers.Authorization, 'Bearer test-admin-token');
      if (endpoint.endsWith('/realms/fraud')) {
        if (init.method === 'PUT') {
          const body = JSON.parse(init.body);
          assert.deepEqual(Object.keys(body), ['smtpServer'], 'realm update must only change SMTP');
          if (!ignoreUpdate) realm.smtpServer = body.smtpServer;
          return new Response(null, { status: 204 });
        }
        data = realm;
      } else if (endpoint.endsWith('/users')) {
        assert.equal(new URL(url).searchParams.get('exact'), 'true');
        assert.equal(new URL(url).searchParams.get('max'), '2');
        data = users;
      } else if (endpoint.endsWith('/send-verify-email')) {
        assert.equal(init.method, 'PUT');
        return new Response(null, { status: failSend ? 500 : 204 });
      } else throw new Error('Unexpected endpoint');
    }
    return new Response(JSON.stringify(data));
  };
  return { calls, realm, options: { origin: 'http://localhost:8088', username: 'test-admin', password: 'test-password', fetchImpl } };
}

test('provider capture configures only SMTP and requests email verification without granting access or marking email verified', async () => {
  const { calls, realm, options } = fixture();
  const result = await configureProviderMailpit({ ...options, verifyEmail: user.email });
  assert.equal(result.verificationRequested, true);
  assert.equal(realm.smtpServer.host, 'mailpit');
  assert.equal(realm.smtpServer.port, '1025');
  assert.equal(realm.smtpServer.auth, 'false');
  assert.equal(realm.smtpServer.starttls, 'false');
  assert.equal(realm.registrationAllowed, false);
  assert.equal(realm.verifyEmail, false);
  assert.equal(calls.filter(c => c.init.method === 'PUT').length, 2);
  assert.ok(!calls.some(c => c.init.method === 'PUT' && new URL(c.url).pathname.endsWith(`/users/${user.id}`)));
});

test('repeated provider capture setup is idempotent and an already verified recipient gets no extra mail', async () => {
  const { calls, options, realm } = fixture({ users: [{ ...user, emailVerified: true }] });
  await configureProviderMailpit(options);
  calls.length = 0;
  const result = await configureProviderMailpit({ ...options, verifyEmail: user.email });
  assert.equal(result.alreadyVerified, true);
  assert.equal(result.verificationRequested, false);
  assert.equal(calls.filter(c => c.init.method === 'PUT').length, 0);
  assert.equal(realm.displayName, 'Existing realm');
});

test('an existing real SMTP server is preserved', async () => {
  const { calls, options, realm } = fixture({ smtpServer: { host: 'real-relay.example.test', password: 'existing-private-value' } });
  await assert.rejects(configureProviderMailpit(options), /another SMTP server/);
  assert.equal(calls.filter(c => c.init.method === 'PUT').length, 0);
  assert.equal(realm.smtpServer.password, 'existing-private-value');
});

test('missing, ambiguous, wrong-email and disabled provider users fail before any configuration or email mutation', async () => {
  for (const users of [[], [user, user], [{ ...user, enabled: false }], [{ ...user, email: 'other@example.test' }]]) {
    const { options, calls } = fixture({ users });
    await assert.rejects(configureProviderMailpit({ ...options, verifyEmail: user.email }), /exactly one enabled/);
    assert.equal(calls.filter(c => c.init.method === 'PUT').length, 0);
  }
});

test('failed SMTP configuration verification or email delivery cannot report success', async () => {
  const ignored = fixture({ ignoreUpdate: true });
  await assert.rejects(configureProviderMailpit({ ...ignored.options, verifyEmail: user.email }), /did not verify/);
  assert.ok(!ignored.calls.some(c => c.url.endsWith('/send-verify-email')));
  const failure = fixture({ failSend: true });
  await assert.rejects(configureProviderMailpit({ ...failure.options, verifyEmail: user.email }), /verification email failed \(HTTP 500\)/);
});

test('invalid configuration is rejected before any network request', async () => {
  const { options, calls } = fixture();
  for (const change of [{ origin: 'https://user:password@example.test' }, { origin: 'http://localhost:8088/path' },
    { username: '' }, { password: '' }, { verifyEmail: 'bad\r\nrecipient' }]) {
    await assert.rejects(configureProviderMailpit({ ...options, ...change }));
  }
  assert.equal(calls.length, 0);
});
