# Capture invitation email with Mailpit

The opt-in `docker-compose.mailpit.yml` overlay adds the SMTP capture service that the default invitation settings refer to. It enables invitation creation, routes auth to `mailpit:1025`, and provides a password-protected inbox on port 8025. SMTP is reachable only inside the project's Docker network. Messages stay in Mailpit; no real SMTP relay or forwarding is configured.

## Existing EC2 gateway deployment

From the repository root, prepare capture using the existing project's Compose configuration:

```sh
node docker/setup-mailpit.mjs --ec2 --project new-fraud-system --bind 0.0.0.0
```

Replace `new-fraud-system` with the actual project name. Setup reads `.local/<project>/compose.env`, preserves the invitation key from `.local/<project>/invitations.env`, and writes `.local/<project>/mailpit.env` with mode 0600. It does not modify the original invitation settings, database settings, registered clients or signing keys. If no invitation encryption key exists, a new key is created for capture. Subsequent setup runs preserve it and the generated inbox password.

Setup prints the complete startup commands, including the existing env file and the new capture env file. For the default project:

```sh
docker compose \
  --env-file .local/new-fraud-system/compose.env \
  --env-file .local/new-fraud-system/mailpit.env \
  -p new-fraud-system \
  -f docker-compose.ec2.yml \
  -f docker-compose.gateway.ec2.yml \
  -f docker-compose.mailpit.yml \
  up -d --no-deps --wait mailpit

docker compose \
  --env-file .local/new-fraud-system/compose.env \
  --env-file .local/new-fraud-system/mailpit.env \
  -p new-fraud-system \
  -f docker-compose.ec2.yml \
  -f docker-compose.gateway.ec2.yml \
  -f docker-compose.mailpit.yml \
  up -d --build --no-deps auth-service
```

The first command waits for a healthy Mailpit before recreating auth. The second rebuilds auth for the explicit HTTP capture support and starts only auth; it does not run application migrations or recreate other services. Keep the same env-file options and the final Mailpit overlay on subsequent Compose commands while capture is active. The normal PostgreSQL setup commands do not automatically include this opt-in overlay.

Connect Keycloak verification emails to the same capture inbox after Keycloak is healthy:

```sh
node docker/configure-mailpit-provider.mjs --ec2 --project new-fraud-system
```

This changes only the fraud realm's SMTP settings to `mailpit:1025`, preserving registration and verification policies and existing users. It refuses to replace another SMTP host. For a local deployment, omit `--ec2`. Setup also prints this command. The settings are stored in Keycloak's existing database and survive ordinary container restarts.

Open `http://<ec2-address>:8025`. The username is **`capture`**. Read the generated password on the host:

```sh
grep '^MAILPIT_UI_PASSWORD=' .local/new-fraud-system/mailpit.env
```

The surrounding single quotes are env-file syntax, not part of the password. For direct EC2 browser access, permit the chosen UI port from your workstation in the host/network access rules. Mailpit contains invitation links, so keep inbox credentials private. No SSH tunnel is required. By default setup binds to `127.0.0.1`; `--bind 0.0.0.0` explicitly enables direct remote access. `--port 18025` changes the UI port.

Setup derives invitation links from `GATEWAY_PUBLIC_ORIGIN` in the active Compose env file. If necessary, select the actual browser origin explicitly:

```sh
node docker/setup-mailpit.mjs --ec2 --project new-fraud-system \
  --bind 0.0.0.0 --app-origin http://<ec2-public-host>:8088
```

Changing it requires recreating auth using the printed commands. The origin must agree with the application's existing browser/login configuration; this helper does not change OIDC issuers, callbacks, cookie settings or token audiences.

## Existing local gateway deployment

```sh
node docker/setup-mailpit.mjs
```

This reads `.local/postgres-dev/compose.env` and the existing `PLATFORM_AUTH_DIRECTORY` (default `.local/auth-provider`). Follow the two printed commands. Open `http://localhost:8025` and sign in as `capture` with the password from the generated env file. A custom deployment can use `--env-file PATH`; its project name must match `--project`.

## Verify invitation capture

1. Sign in to the application as a Tenant Administrator and invite a test address, for example `recipient@example.test`.
2. Open Mailpit and locate the message. The address is just a recipient label: the message is captured even if that mailbox does not exist.
3. In the application, refresh invitation status; **Accepted by mail server** means Mailpit accepted the SMTP message.
4. Check that the link points to your browser-facing application origin and contains `/invite#…`. Opening it starts the normal invitation acceptance flow. Acceptance still requires the matching verified provider email; capture does not create a Keycloak account.
5. If a previous invitation exhausted its five delivery attempts, use **Resend** after Mailpit/auth are running. Its old delivery payload has been cleared; it cannot be recovered just by restarting Mailpit. Resend issues a fresh link. Queued retries run when their existing retry time is due.

### Invited sign-in prerequisites

The recipient must have an enabled Keycloak account with the exact invited email. Invitations do not create provider accounts or enable public registration. Use the provider's account administration to provision an account if needed. Invitation acceptance also requires a verified email. To capture a verification message for an existing local account:

```sh
node docker/configure-mailpit-provider.mjs --verify-email recipient@example.test
```

For EC2, add `--ec2 --project <project>`. Open the **email verification** message in Mailpit and complete verification. Then reopen the original **application invitation** message and choose **Continue to sign in and accept**. Use a private window if Keycloak has another account signed in. Normal sign-in does not carry invitation proof and cannot create a platform membership for a new provider account. The helper requests verification through Keycloak; it does not set `emailVerified`, change roles, or create platform access.

The inbox is stored in the project's `mailpit_data` volume and retains at most 500 messages, with a seven-day age limit. Normal restarts retain mail. Avoid deleting project volumes as a troubleshooting step.

## Capture-only HTTP behavior

Normal invitations continue to require HTTPS for non-loopback origins. The capture overlay explicitly sets **both** `AUTH_SMTP_LOCAL_CAPTURE=true` and `AUTH_INVITATION_ALLOW_HTTP_CAPTURE=true`, allowing invitation links to an EC2 HTTP origin for this test flow. Auth rejects the HTTP override unless local capture is enabled. Credentials for upstream SMTP are cleared by the overlay. Removing the capture overlay restores the original SMTP/invitation configuration; rebuild/recreate auth accordingly. Real email delivery is a separate configuration step.

## Automated verification

```sh
node --test docker/setup-mailpit.test.mjs
node --test docker/configure-mailpit-provider.test.mjs
node --test docker/mailpit.integration.test.mjs
```

The integration test creates its own Docker network, Mailpit and PostgreSQL containers with no published ports. Auth tests create and migrate disposable databases inside that PostgreSQL instance. It verifies real SMTP capture, inbox authentication, link contents, resend invalidation, one-time acceptance, tenant/role assignment, and existing invitation rollback/isolation/retry tests. It removes those owned containers and their network afterward. The two named Go build/module cache volumes are retained for later test runs. It never uses the application's database or a real email relay.
