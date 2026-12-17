# Open workspace

On a configured host with local PostgreSQL, run `bash deploy/ec2/run.sh up --monitor` to include Grafana, Prometheus and the controller. See [one-command startup](../../docs/scaling/start.md) for the SSH tunnel, automatic changes and maintenance.

Use the [open workspace guide](../../docs/no-auth.md) for this branch. It uses separate configuration, database volumes and a tenant directory. Anyone with network access can modify every tenant.

<details>
<summary>Historical instructions for the authenticated branch only</summary>

> Authentication now uses per-service signing identities; see [migration and key operations](../../docs/authentication/operations.md). `--case-tenants` is retired.

# EC2 deployment with a configurable HTTPS domain

This deployment extends the PostgreSQL stack from `main`. It runs the frontend,
APIs, workers and Keycloak on one Ubuntu amd64 EC2 instance, sharing one logical
PostgreSQL database. Only the HTTPS edge publishes application ports. The local
development stack and its data are not modified by these deployment files.

## Files

| File | Purpose |
| --- | --- |
| `instance.json` | Optional CloudFormation instance, security group, encrypted retained root disk, Elastic IP and Systems Manager role |
| `bootstrap-ubuntu.sh` | Install Docker Engine/Compose from Docker's Ubuntu repository; preserve an existing installation |
| `run.sh` | Configure, deploy, back up, verify, stop and invoke auth administration |
| `configure.mjs` | Generate private configuration once, preserve matching keys/credentials and reject accidental origin/volume changes |
| `compose.yml` | HTTPS/runtime overlay, private database/API ports and restart policies |
| `Caddyfile` | Automatic certificates, HTTPS redirects and public identity administration restrictions |
| `probe.mjs` | Verify trusted TLS, public OIDC discovery, service readiness and login initiation |

## Instance and DNS prerequisites

Use an existing Ubuntu amd64 instance, or review `instance.json` and deploy it
through CloudFormation with `CAPABILITY_IAM`. Select your VPC, public subnet,
trusted Ubuntu 24.04 LTS amd64 AMI, key pair, instance type and operator SSH CIDR.
No instance type is selected automatically and no throughput is promised. Size
the host and disk for all services, image builds, database growth and backups.

The optional template allows TCP 80/443 publicly and restricts SSH to the operator
CIDR. It requires IMDSv2 and does not publish database/backend ports. Its root
EBS disk is encrypted and retained when the instance terminates; that retained
disk requires operator lifecycle management and is not a backup.

Point the chosen hostname's DNS A record at the instance's stable public address.
Allow inbound 80 and 443 for certificate validation, redirects and HTTPS. Avoid
an AAAA record unless IPv6 routing is actually configured. This configuration
assumes Caddy receives traffic directly; an ALB/CDN needs its own reviewed proxy
and trust configuration.

Clone this repository on the instance using your normal private-repository access.
From the `New-fraud-system` repository root:

```bash
sudo bash deploy/ec2/bootstrap-ubuntu.sh
sudo bash deploy/ec2/run.sh configure \
  --domain fraud.example.com \
  --email ops@example.com
sudo bash deploy/ec2/run.sh check
sudo bash deploy/ec2/run.sh up
```

Replace the example hostname/email and UUIDs. The case allowlist must refer to
tenants your installation already owns or is restoring. This tooling configures
infrastructure and services; it does not create customers, provider users or
grant memberships. Initial business onboarding remains an explicit owner/API
and auth-administration operation. Never use placeholder UUIDs as real tenants.

The default data volume is `fraud-ec2_postgres_data`, separate from the local
development volume. `configure --volume CUSTOM_NAME` selects a name on first
setup. If that volume already contains data, restore its matching deployment
configuration and credentials first; newly generated passwords cannot adopt an
existing database. Subsequent origin/volume changes are rejected rather than
silently switching data or creating a replacement identity.

## Runtime and identity behavior

The browser uses `https://YOUR_DOMAIN`; login uses
`https://YOUR_DOMAIN/identity/realms/fraud`, and the callback is
`https://YOUR_DOMAIN/api/auth/callback`. Sign-out ends the provider session and
returns to `https://YOUR_DOMAIN/api/auth/logged-out`, which must be registered as
the client's post-logout redirect: new realms get it from `fraud-realm.json`, and
`keycloak.sh` (run by `run.sh`) sets it on an existing client. Frontend workspaces come from the current
session; no public build-time tenant setting is needed.

Caddy terminates TLS and forwards to the private nginx gateway. Nginx fixes the
forwarded host/scheme/identity port to the configured HTTPS origin and discards
client-supplied `Forwarded`. Auth uses production OIDC validation, including
certificate and issuer checks. Docker DNS resolves the public hostname to the
TLS edge internally, so auth does not downgrade to an HTTP backchannel.

Keycloak runs `start`, with HTTP only on the private proxy network, an explicit
HTTPS hostname and the real `/identity` context. Its public admin/master realm
routes are blocked at the edge; use SSH/container administration for operators.
Updating a persisted realm changes the callback allowlist and SSL requirement,
while preserving users, passwords and application memberships.

First-administrator provisioning remains explicit. After verifying the actual
provider subject and existing tenant, use the auth-owned command, for example:

```bash
sudo bash deploy/ec2/run.sh auth-admin -action provision \
  -tenant EXISTING_TENANT_UUID \
  -issuer https://fraud.example.com/identity/realms/fraud \
  -subject VERIFIED_PROVIDER_SUBJECT -name 'Platform operator' \
  -roles tenant_admin,platform_admin,case_manager_admin,case_investigator
```

This command does not create a Keycloak account. Follow the
[platform identity contract](../../backend/auth-service/PLATFORM_AUTH.md).
Moving an existing realm to another hostname also requires an explicit issuer
binding repair; matching email addresses are not identity proof.

## Secrets, data and redeployment

Private files are generated under ignored `.local/auth-provider/` and
`.local/ec2/`. Configuration is not sourced as shell code, credentials are not
printed, and an incomplete/mismatched bundle is rejected. Do not run the EC2
configuration command over a development checkout's existing identity files.

For an existing database migration, carry the matching identity keys, OIDC client
secret, provider/database credentials and membership data through a separate
reviewed migration. Restoring only the PostgreSQL dump into a new random-secret
installation is insufficient. The configure command deliberately refuses to
invent replacements for missing keys or automatically adopt another environment.

Deployment builds sequentially, starts PostgreSQL, creates a private database and
identity backup, then starts the router/TLS/Keycloak before auth discovery. It
checks the real HTTPS issuer before starting the full stack, then checks health
and login initiation. Changing code/migrations requires a new deployment:

```bash
sudo bash deploy/ec2/run.sh up
sudo bash deploy/ec2/run.sh up --skip-build  # Only for already built images
sudo bash deploy/ec2/run.sh verify
sudo bash deploy/ec2/run.sh status
sudo bash deploy/ec2/run.sh backup
sudo bash deploy/ec2/run.sh stop
```

Deploy/configure/backup/stop operations share a lock. Backups are written under
`.local/ec2/backups/`; incomplete outputs keep a `.partial` suffix. Keep this
directory private, monitor free disk space and establish encrypted off-instance
copies/retention and restore tests. Neither `stop` nor deployment removes volumes.
Do not use `down -v` or delete Docker's storage to repair a deployment.

### Private HTTP access without DNS or browser TLS

On a fresh deployment that is reachable only through an internal network or
VPN, configure the private IPv4 address assigned to the EC2 host instead of a
domain and email. The gateway binds to just this address and port; the HTTPS
edge is disabled. For example:

```bash
sudo bash deploy/ec2/run.sh configure --private-ip 10.20.1.8 --http-port 8088
sudo python3 deploy/ec2/rds.py up --database-url-file /secure/rds-database.url
```

Open `http://10.20.1.8:8088/login` from the private network. Only allow inbound
TCP on the selected port from the internal/VPN sources. HTTP does not encrypt
browser credentials or session cookies. Do not allow unrestricted internet access.
RDS traffic still uses hostname-verified TLS. Invitations and the in-app
“Manage sign-in” link are disabled in private HTTP mode. Changing the address,
port, or protocol on an existing deployment changes the OIDC issuer and requires
an explicit identity migration; `configure` will not silently make that change.

If office users connect to the EC2 **public** IP and your AWS ingress is
restricted to office egress IPs, pass `--public-ip` as well. EC2 translates the
public IP to the private IP, so the application advertises the public address
for browser and Keycloak redirects while Docker still binds to the private one.

```bash
sudo bash deploy/ec2/run.sh configure \
  --public-ip 203.0.113.10 --private-ip 10.20.1.8 --http-port 8088
```

Use the instance's actual paired public/private addresses and open
`http://PUBLIC_IP:8088/login` from the office. Ensure the EC2 security group
allows that TCP port only from office egress CIDRs, not all internet sources.
To use ordinary HTTP without a port in the browser URL, select `--http-port 80`
and restrict port 80 in the same way. Use a stable IPv4 address because a
change to the browser URL also changes the OIDC issuer.

### Use RDS in place of the local PostgreSQL container

For the isolated Docker results, optional historical read replica, AWS sizing
checks and controlled failover observer, see the
[PostgreSQL qualification runbook](../../docs/postgresql-qualification.md).
The deployment uses the writer by default. Enabling the reader requires both
`--reporting-database-url-file` and `--reporting-connection-budget`.

Keep the configured EC2 access mode, gateway, Keycloak container, and identity setup.
Run the usual `configure` step first. Provision one RDS PostgreSQL database
reachable from the EC2 Docker host. Use the writer endpoint and a CA bundle
readable by the application container users.

- The application role owns the application schemas (or owns the empty database
  on a fresh install) and can run the normal platform migrations. The screening
  migration uses `pg_trgm` and `unaccent` in `public`; if the app role cannot
  create them, have the RDS database operator install them first.
- On a fresh RDS database, the application login also needs `CREATEROLE` and
  `CREATE` on the target database for initial setup. The script creates the
  `fraud_keycloak` login and its `keycloak` schema using the password already
  generated by EC2 `configure`. If both exist, it verifies the existing login
  and ownership without rotating passwords. `CREATEROLE` is not needed on reruns
  once the Keycloak role and schema are in place. The database itself must exist.

Take a recoverable RDS backup/snapshot and separately back up the existing
private deployment and identity files. For a move from local PostgreSQL, take
the existing local stack offline and migrate the data and compatible ownership
(including Keycloak's schema and pre-existing identity material) before pointing
services at RDS. `up` does not copy data. It refuses to switch while the EC2
project's local PostgreSQL container is running.

```bash
sudo python3 deploy/ec2/rds.py up --database-url "$RDS_DATABASE_URL"
# Avoid passing a password in argv:
sudo python3 deploy/ec2/rds.py up --database-url-file /secure/rds-database.url
```

Use a PostgreSQL URI with the app username and password, database name, and
`sslrootcert` pointing to the CA file on the Docker host. For example, the shape
is `postgresql://USER:PASSWORD@HOST:5432/fraud?sslmode=verify-full&sslrootcert=/path/to/rds-ca.pem`.
Percent-encode reserved characters in credentials. A URL file must be
owner-only and contain one URI. Do not share Compose config/inspect output:
runtime credentials are passed to containers. Both services verify the server's
TLS certificate and hostname. The `postgres:16` preflight is a short-lived
client, not a database server.

Use the same connection flag with `check`, `verify`, `status`, or `stop`.
`check` renders/validates configuration without
contacting RDS. For `auth-admin`, put the admin CLI's arguments after `--`.
Use `--skip-build` for already built images. If running the optional anomaly
trainer, pass `--trainer-database-url-file` for its dedicated read-only role in
the same database. On a new installation, apply the
documented view grants after core migrations and before bringing up the trainer.
RDS backups are owned by the RDS operator; this mode never removes local volumes.
The first start records a non-secret RDS target marker so later invocations
cannot silently return to local PostgreSQL or switch to a different RDS target.

### Start RDS with the demo add-ons

Prepare an owner-only trainer URL file for the read-only role on the same RDS
database. Apply the grants in [Anomaly trainer, section 6.2](../../docs/statistical-intelligence-deployment.md#62-anomaly-trainer)
by connecting to RDS as the database owner, not by running the local PostgreSQL example.

For AI Assist, prepare a private directory such as `.local/ec2/ai-assist/` with
`config.json` and `service.json`. Use the reviewer’s `config.container.example.json`
and [provider guide](../../backend/decision-engine-service/tools/adaptation-review/docs/AI_ASSIST_MODEL_PROVIDERS.md).
Put provider credentials, if needed, in owner-only `provider.env` in that directory
(or `runtime.env` for the existing Codex configuration). For a small demo, set
`{"scheduled_reviews_enabled":false,"max_concurrent_tenants":1}` in `service.json`.
Provider calls still require tenant opt-in; starting the container does not opt in tenants.
The reviewer uses the application connection to the same RDS database over verified TLS.

```sh
sudo python3 deploy/ec2/rds.py up \
  --database-url-file /secure/rds-database.url \
  --trainer-database-url-file /secure/anomaly-trainer-rds.url \
  --ai-assist-config-dir .local/ec2/ai-assist \
  --with-mailpit
```

Omit `--skip-build` on the first run so the two worker images can be built.
Repeat the same add-on flags for subsequent `up`, `status` and `stop` commands.
If the deployment keys predate either service identity, rerun `configure` with
the existing origin before `up` and reload the affected APIs when the trust ring changes.

Mailpit is test email capture, not real delivery. It uses the existing invitation
key and refuses to replace an unrelated Keycloak SMTP server. The inbox listens
only on EC2 loopback; do not open port 8025 in the security group. To view it, use
`ssh -N -L 8025:127.0.0.1:8025 ubuntu@EC2_PUBLIC_IP` and open
`http://localhost:8025`. Sign in as `capture` with `MAILPIT_UI_PASSWORD` stored in
`.local/fraud-ec2/mailpit.env`. When retiring Mailpit, explicitly stop it and review
the Keycloak SMTP setting before switching to real mail delivery.

Default pgx pools are bounded to four connections per process where the service
respects the shared connection options; auth and Keycloak retain their explicit
five-connection limits. Review the combined pool/concurrency budget against the
actual workload. This is one host with local PostgreSQL, not a highly available
release: service-specific database roles, off-instance recovery, live-domain
acceptance and workload measurements remain operational work. Screening source
providers and decision-time forced outcomes remain subject to the
[existing PostgreSQL limitations](../../backend/screening-service/POSTGRESQL_PORT_STATUS.md).

## Statistical-intelligence components

Rolling out the `statistical-intelligence` branch on this deployment follows
[the deployment guide](../../docs/statistical-intelligence-deployment.md):
migration/binary order, River queue cut-over, new settings and the connection
budget (section 4 lists this deployment's pool values). Optional components are
enabled through `.local/ec2/compose.env`, which `configure` preserves:

- `ENABLE_ROLLUP_AGGREGATES='true'` turns on ingestion rollups and profiles.
- `PROFILE_REFRESH_INTERVAL` defaults to `1h`. For a demo deployment, use `30s`
  so `tools/local-demo/demo.sh seed` can observe the first profile refresh
  after backfill, before its 10-minute wait expires.
- `GEOIP_ASN_MMDB_PATH` (plus the file in `GEOIP_ASN_MMDB_HOST_DIR`): network-owner
  lookups (guide section 6.1).
- `ANOMALY_TRAINER_DATABASE_URL`: when nonempty, `run.sh` adds
  `docker-compose.anomaly-trainer.yml` and its profile (guide section 6.2; the
  signing key comes from `run.sh configure`).
- `CASE_TRAINING_STATE_DECISION_ENGINE_URL`: case training-state callbacks (guide
  section 6.3).

`configure` pins the pool sizes it manages (`*_DATABASE_MAX_CONNS`,
`CASE_DB_POOL_MAX_CONNS`, the `pool_max_conns` of `EC2_DATABASE_URL`); the
ingestion worker's is now 5, the rollup pipeline's minimum. It also pins the
decision-engine worker's River queue concurrency (`DECISION_*_QUEUE_WORKERS`) and
sizes its pool to match: 20 queue workers + LISTEN + maintenance = 22 (guide
section 4.3). The database-wide total is 71 (74 with the anomaly trainer) of
the 80 left after a 20-connection reserve.

## Scaling application services

The standard EC2 Compose deployment runs on one host and uses one logical
PostgreSQL database. Qualify additional replicas on the intended staging
topology. Extra containers can add capacity within the host's CPU and memory
limits. The [EC2 availability review](availability.md) covers the staging
topology and tests for host failover.

Keep one Auth replica for the first v9 release. Use the cutover command below
in a maintenance window. For RDS, keep the same database and add-on options
as the running deployment.

```bash
sudo bash deploy/ec2/run.sh up --auth-v9-cutover
# RDS deployment
sudo python3 deploy/ec2/rds.py up --database-url-file /secure/rds-database.url --auth-v9-cutover
```

Increase the desired replica count for one service at a time in the host's
`.local/ec2/compose.env`, then run the usual `up` and `verify` commands. Every
setting defaults to `1`. To revert a canary, restore its prior count and run
`up`.

| Setting | Process |
| --- | --- |
| `EC2_FRONTEND_REPLICAS` | Frontend and browser API |
| `EC2_AUTH_REPLICAS` | Auth API |
| `EC2_DATA_MODEL_REPLICAS` | Data Model API |
| `EC2_DATA_MODEL_WORKER_REPLICAS` | Data Model index worker |
| `EC2_INGESTION_REPLICAS` | Ingestion API |
| `EC2_INGESTION_WORKER_REPLICAS` | Ingestion worker |
| `EC2_DECISION_REPLICAS` | Decision Engine API |
| `EC2_DECISION_WORKER_REPLICAS` | Decision Engine worker |
| `EC2_SCREENING_REPLICAS` | Screening API |
| `EC2_SCREENING_WORKER_REPLICAS` | Screening job worker |
| `EC2_SCREENING_CASE_DELIVERY_REPLICAS` | Screening-to-Case callback worker |
| `EC2_CASE_MANAGER_REPLICAS` | Case Manager API |
| `EC2_CASE_MANAGER_WORKER_REPLICAS` | Case Manager worker |

Every `up`, including one replica of each service, checks resolved pools against the
database's current connection limit with a reserve of at least 20. The runner
reports the requested count and the highest count verified in local failover
tests, currently two replicas per service. Larger counts can proceed if the
database budget fits and the Auth cutover is complete when scaling Auth.
Measure load and failover in the target environment before relying on the new
count. The budget uses the configured trainer and AI Assist concurrency for
service config files in the checkout. For external config files, it budgets the
maximum supported concurrency. Include consumers outside this Compose project
in the host budget review, including independently deployed source publication
jobs.

Each extra Ingestion API and worker pair adds nine connections at the
reference caps. Each extra Data Model pair adds eight. Frontend replicas
share the Auth service for browser sessions and use no direct PostgreSQL
connections. In canary tests, start and finish a login on different frontend
replicas. Exercise record reads, writes and CSV jobs for Ingestion, and catalog
reads and index builds for Data Model.

A Decision Engine API replica adds four connections at the reference caps.
A second default worker adds 22, bringing the reference stack from 71 to 93 against
80 available. The deployment reserves at least 20 connections for operations and
protects the greater of the configured live pools and `EC2_LIVE_CONNECTION_RESERVE`
(default 30). Worker pools, trainer and AI Assist must fit in the remainder.
Set `EC2_DECISION_JOB_BUDGET` to limit the sum of active Decision Engine handlers.
Each process enforces `DECISION_WORKER_ACTIVE_JOB_LIMIT` (default 20) across all
queues and must leave two connections in `DECISION_WORKER_DATABASE_MAX_CONNS`
(default 22) for River. These settings apply to a single deployment. Supply the
same launcher environment on every `up`, including RDS. Direct Compose scaling
bypasses the aggregate check.

For a staged rollup rollout, use `EC2_ROLLUP_MODE=raw` during capture and
backfill, then `shadow` to compare results while serving the raw reads. Use
`serve` only after verifying the definitions are ready and the comparison passes.
All three modes select direct writer reads for the API and worker, and enable
Ingestion capture and application. Roll back to `raw` to keep capturing changes.
Omitting the mode preserves the individual Compose flag settings. Confirm that
the writer has Ingestion's migrations before enabling these reads.

### Scaling Auth, Screening, and Case Management

1. **Record the baseline and budget.** Capture the deployed revision, active
   profiles, database server connection limit and API/worker pool maxima.
   Include the private-list writer pool, Keycloak, the trainer, migrations and
   old/new replica overlap during a rollout. The documented reference stack
   uses 74 of 80 steady-state connections with the trainer. A second Auth
   process adds 5 and a second Case Manager API or worker adds 4 each at the
   default caps. A screening case-delivery worker adds 2 when the configured
   pool cap is 2. Check actual caps after all Compose overrides. Measure pool
   wait, database CPU and I/O, queue age, failed attempts and recovery time
   during the same interval.
2. **Cut over Auth to identity v9.** The runner detects a legacy Auth schema
   or legacy Auth containers and requires `--auth-v9-cutover`. It stops all
   Auth processes in the EC2 Compose project and waits **75 seconds** before
   allowing migrations and the new Auth process to start. Retire any legacy
   Auth writers outside that project before starting the window. Synchronized
   clocks let legacy proofs expire during the wait. Cached access tokens keep
   their existing expiry. Check `/readyz`, a fresh token exchange, replay
   rejection after restart and human sign-in. If failover or a restore can
   lose committed receipts, pause
   exchanges for the same proof window before reopening them. Preserve the
   schema and use a compatible build for recovery. A rollback to a v8 binary
   also requires a coordinated legacy cutover and schema compatibility review.
3. **Validate Auth replication.** When the pool budget fits, route to two v9
   replicas with common issuer, signing settings, provider and database. Submit
   one valid proof concurrently to both and require one token issuance with
   one audit event. Exercise browser sign-in and logout across replicas, then
   repeat under load with one replica removed. Check token exchange rate and
   receipt cleanup under the intended ingress limits.
4. **Add one Screening or Case Manager replica at a time.** Remove a retiring
   API replica from traffic first and let it drain. Both APIs support up to 25
   seconds of graceful shutdown. For Screening, measure search and decision-time
   screening against representative datasets with source publication enabled.
   For Case Manager, include inbox reads, hot-inbox edits, evidence transfer and
   assignment. Require tenant isolation and stable latency during replacement.
5. **Add a worker only where queue age exceeds its target.** Treat Screening's
   provider jobs, Screening-to-Case callbacks, Case Manager maintenance and
   outbound/training-state callbacks as distinct workloads. Verify fence and
   retry behavior with two consumers by terminating one during delivery and
   checking that committed events settle without duplicate case effects. Keep
   source publication concurrency at its existing setting until separately
   qualified. Increase one queue or replica at a time and verify producer
   throughput, oldest pending age, retry counts and eventual backlog recovery.

Use the exact deployed Compose overlays and environment for each canary. Check
readiness and run a fixed-arrival-rate, mixed-tenant workload with API and
background effects counted separately. Agree latency, queue-age and recovery
objectives before declaring a larger replica count ready. Revert a failed
canary to the previously qualified replica count and let leased work recover.

## Optional worker qualification

| Process | Local integration coverage | Stage with the target configuration |
| --- | --- | --- |
| Screening source worker | An interrupted import recovered through its authorized owner path. Concurrent retries used one lease, and a 40,000-record synthetic publication ran while searches continued. | Test two source workers against the allowed upstream fixtures and measure publication lag and database load. |
| Anomaly trainer | Two trainers competed through separate Decision Engine APIs. One held the claim, the other recovered it, and the training request produced one model. Tests also covered lease fencing and recovery after submission. | Measure memory, read queries and lease recovery with two trainer processes and representative training windows. |
| AI Assist | Two dispatchers reserved one manual request. The Linux integration suite covered exported review artifacts, checkpoints, tenant isolation and stale leases with synthetic reviews. | Verify a two-process canary with the intended provider, review rate, database connections and shared artifact retention. |

The optional workers have local integration evidence. Their production
profiles and replica counts still require the staging checks above.

## Verification and current status

- [x] Nine configuration/template/Compose tests passed, including secret continuity,
  origin/volume rejection, port isolation and dependency-cycle checks.
- [x] Caddy configuration validated in the pinned official image.
- [x] Bash syntax and ShellCheck passed; CloudFormation passed `cfn-lint`.
- [x] Isolated HTTPS fixture passed certificate verification, redirects, all six
  API prefixes, identity forwarding, anti-spoofing, admin restrictions and
  callback-query log checks.
- [x] Disposable PostgreSQL accepted its file-based credential and an authenticated
  TCP connection; no application database was used for this check.
- [ ] Launch/reconfigure an actual EC2 instance using the chosen domain.
- [ ] Validate live public certificate issuance and real user sign-in.
- [ ] Complete deployment-specific tenant/user onboarding, restore and load tests.

Reproduce configuration checks from a host with Node and Docker:

```bash
EC2_COMPOSE_TESTS=true node --test deploy/ec2/configure.test.mjs
```

Transport fixtures have their own network, temporary CA and no application data:

```bash
node deploy/ec2/prepare-test.mjs
docker compose -f deploy/ec2/compose.test.yml up -d --wait
node deploy/ec2/gateway-contract.mjs
docker compose -f deploy/ec2/compose.test.yml down
```

The fixture trusts only its generated local CA; production probes use normal
certificate verification. Gateway access logs omit queries, cookies and bodies.
Caddy filters request URIs/headers from diagnostics; generated nginx uses critical
diagnostic logging because ordinary nginx error logs can include OAuth callback
queries. Use sanitized access status/timing and health probes for routine checks.

Reference contracts: [Docker Ubuntu installation](https://docs.docker.com/engine/install/ubuntu/),
[Caddy automatic HTTPS](https://caddyserver.com/docs/automatic-https),
[Caddy forwarding](https://caddyserver.com/docs/caddyfile/directives/reverse_proxy),
[Keycloak reverse proxy](https://www.keycloak.org/server/reverseproxy),
[AWS security groups](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/security-group-rules-reference.html)
and [IMDSv2](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/configuring-instance-metadata-service.html).

</details>
