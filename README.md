# New Workspace

For a separate EC2 installation with a configurable HTTPS domain, see the
[EC2 deployment setup](deploy/ec2/README.md). It includes an optional instance
template, Docker bootstrap, private configuration, deployment/backups and HTTPS
verification. No AWS resources are created by the local development setup.

Rolling out the `statistical-intelligence` branch (rollups and profiles,
statistical rule functions, monitors, anomaly models, per-service River queues):
follow the [statistical-intelligence deployment guide](docs/statistical-intelligence-deployment.md)
for migration and binary order, new settings, the database-wide connection
budget and the runbooks for the network-owner database, the anomaly trainer and
case training-state callbacks.

This directory is now the workspace root for the extracted system.

## Local Docker stack

For the PostgreSQL stack with the retained screening UI and a single local
frontend/API origin, run `node docker/setup-postgres.mjs` and open
http://localhost:8088. See [PostgreSQL gateway setup](docker/POSTGRES_GATEWAY.md)
for prerequisites, private backups, API documentation and data-preservation details.
The internal screening data provider remains planned work; start with its
[PostgreSQL implementation plan](backend/screening-service/INTERNAL_PROVIDER_PLAN.md).

The root `docker-compose.yml` runs the local/dev stack with one shared
Postgres container, one-shot migration jobs, backend APIs, default workers, and
the Next frontend.

Authentication uses signed human, client and per-service JWTs. Tenant Admins
receive every tenant capability; custom roles contain explicit capabilities and
cannot manage or assign roles. See the [current authentication guide](docs/authentication/README.md)
and [migration/key operations](docs/authentication/operations.md) before rebuilding
an existing installation. Static platform bearer tokens and tenant allowlists
are retired.

For local development, generate the provider and platform trust once:

```sh
node backend/auth-service/scripts/setup-local-provider.mjs
node backend/auth-service/scripts/setup-platform.mjs
```

The platform script stores private material in ignored `.local/auth-provider/`,
sets the API public-key trust, and configures opaque browser sessions. Auth now
provides real login, tenant roles and current-state permission checks. Follow
[operator provisioning and login](backend/auth-service/PLATFORM_AUTH.md) to bind
a provider user to an existing Data Model tenant. No default application account
or password is created. Historical case actor mapping and remaining directory/
production requirements are tracked in the [auth roadmap](backend/auth-service/IMPLEMENTATION_TODO.md).

If the local GeoIP MMDB file is absent, set `GEOIP_MMDB_PATH=` in `.env` to disable
optional GeoIP lookup until a valid file is mounted; other decision behavior remains
available. To enable it, set the host path and remove that empty override.

Enable the local provider once with `node backend/auth-service/scripts/setup-local-provider.mjs`,
then run `docker compose up -d keycloak`. Its administration console is at
`http://localhost:8090/admin/`; generated credentials stay in ignored local files.

Start the default stack:

```sh
docker compose up --build
```

The default stack starts:

- Postgres on `localhost:5432`
- data-model-service on `http://localhost:8080`
- ingestion-service on `http://localhost:8081`
- decision-engine-service on `http://localhost:8082`
- screening-service on `http://localhost:8085`
- case-manager-service on `http://localhost:8086`
- frontend on `http://localhost:3000`
- data-model, ingestion, and decision-engine workers
- screening case-callback delivery worker (two database connections)

Migrations run data-model → ingestion → decision-engine → screening → case-manager
against the same database. Case-manager exposes `/healthz` and `/readyz`, and its
dependent delivery workers wait for readiness. The case-manager worker runs
assignment and snooze maintenance by default. Outbound event delivery requires
`CASE_OUTBOX_PUBLISHER_URL`; without it, events remain pending.

Decision workers dispatch case workflows to the authenticated case intake route.
Screening reviews and file metadata atomically enqueue callbacks for durable
delivery. Workflow and review receipts prevent duplicate effects on retry;
unsupported evidence callbacks return 501 and remain visible in delivery state.
See the [intake and retry contract](backend/case-manager-service/INTAKE_CONTRACT.md)
for payloads, action behavior, retry recovery, and migration compatibility.

The screening worker is profile-gated because it needs provider configuration
before it can process real screening jobs safely:

```sh
docker compose --profile screening-worker up --build
```

Health checks:

```sh
curl http://localhost:8080/healthz
curl http://localhost:8081/healthz
curl http://localhost:8082/healthz
curl http://localhost:8085/healthz
curl http://localhost:8086/readyz
```

Stop the stack:

```sh
docker compose down
```

Reset the local database volume:

```sh
docker compose down -v
```

Compose injects local/dev environment values directly. The checked-in service
`.env.example` files remain useful for non-Docker local runs, but they are not
the source of truth for the Docker stack.

## Local IP geolocation database

The decision engine and its worker mount a DB-IP City Lite MMDB file read-only.
By default Compose expects this file at:

```text
./dbip-city-lite-2026-08.mmdb
```

To use another host path, set `GEOIP_MMDB_HOST_PATH`. The MMDB file is local
runtime data and is ignored by Git. The project documentation describes DB-IP
Lite data as licensed under CC BY 4.0, and the frontend includes a DB-IP
attribution wherever its derived IP geolocation accessors are available; no
licence text ships with this repository, so confirm the terms of the file you
deploy (see [third-party data notices](THIRD_PARTY_NOTICES.md)).

An optional second database for network-owner lookups (`IPASN`, `IPASOrg`) is
read from the directory `GEOIP_ASN_MMDB_HOST_DIR` (default `./.local/geoip-asn`,
mounted read-only at `/data/geoip-asn`) when `GEOIP_ASN_MMDB_PATH` names a file
there, e.g. `GEOIP_ASN_MMDB_PATH=/data/geoip-asn/asn.mmdb`. It is off by default
and never downloaded; see the [deployment guide](docs/statistical-intelligence-deployment.md#61-network-owner-asn-database).

## Layout

```text
new/
  backend/
    data-model-service/   current Go backend service
  frontend/               Next.js application
```

## Current backend

All backend work completed so far lives in:

- `backend/data-model-service`

That service contains:

- the Go module
- the HTTP API
- metadata migrations
- tenant schema management
- Docker and local run files
- service docs and handoff notes

## Frontend

The frontend directory has been created as the next workspace area:

- `frontend/`

It contains the Next.js application, including data-model, detection, decision,
and live case-investigation views. Cases require a signed investigator session;
identity-provider integration remains a deployment prerequisite.

## Next step

If you want to work on the current service, use:

```powershell
Set-Location "<repository-root>\backend\data-model-service"
```

Case investigator workspace configuration and acceptance limits are documented in the [investigator contract](backend/case-manager-service/INVESTIGATOR_CONTRACT.md). The Cases UI uses live APIs; an identity provider or gateway must establish its signed investigator session.
