# Open fraud workspace

This branch is for an isolated network. Anyone who reaches the gateway or an API can read and change any tenant, including rules, records, cases and administrative settings. Never expose it to the public internet. A case profile is self-reported and cannot establish who made a change. Use a separate database and synthetic data when evaluating it.

## Implementation plan

- [x] Replace login, bearer tokens, signed service calls and membership lookups with explicit tenant selection. Retain tenant and resource consistency, input validation and transactions.
- [x] Move case attribution into Case Manager. Accept optional name, email and profile picture URL. Keep anonymous actions possible and validate supplied profiles.
- [x] Replace the sign-in flow with a directory of all tenants and a tenant switcher. Clear tenant-specific client state on switch and forward the selected tenant to APIs.
- [x] Remove Auth, Keycloak, signing key setup and login routes from the running stack. Keep outbound provider credentials separate.
- [x] Exercise the stack with a disposable database. Check tenant switching, case creation, actor display, conflicting tenant IDs, background processing and startup without the identity schema.

## Start locally

For [one-command monitoring](scaling/start.md), add `--monitor` to the application startup command. To try changes in a separate project, follow the [autoscaling lab setup](scaling/getting-started.md). If monitoring is already running, start with the [Grafana tour](scaling/grafana.md).

Run these commands from the repository root with Docker Compose and Node.js installed.

```sh
node docker/setup-postgres.mjs
node tools/local-demo/open.mjs seed
```

Open [the tenant directory](http://localhost:8088/tenants). The setup command uses the `fraud-open` Compose project, its own network and the `fraud-open_postgres_data` volume. The seeder creates two synthetic tenants and an investigation inbox for each. It can run again. For another port, pass `--port` to setup and set `POSTGRES_GATEWAY_PORT` to the same port for the seeder and browser tests.

For the full synthetic traffic demo on Linux, use `tools/local-demo/demo.sh up` and `tools/local-demo/demo.sh seed`. That separate project uses `.local/demo-open`, port 8099 and a dedicated volume. It provisions a read-only database role for the optional anomaly trainer. No accounts or application credentials are needed.

## Open workspace behavior

- The directory reads `GET /services/data-model/v1/tenants`. Search by name or tenant ID and select a tenant to open its dashboard. Use **Switch tenant** under the sidebar logo to search and switch directly. **View all tenants** opens the full directory and optional profile form. Switching from the sidebar clears the previous case profile. A new workspace resets the browser query cache. Browser tabs share the selection, so refresh older tabs after switching.
- The gateway exposes Data Model, Ingestion, Decision Engine, Screening and Case Manager under `/services/`. Use `/v1/tenants/{tenantId}/…` within a service. Send `X-Tenant-ID` on tenant-specific routes without a tenant in the path, such as manual screening. A conflicting path, header or callback body is rejected.
- Tenant boundaries still apply to model resources, case links and inboxes. Choosing another tenant is unrestricted. Access to information, exports, uploads and changes is open to everyone who can reach these services. An actor ID is only an attribution key. It cannot prove authorship or independent approval. Screening still requires a separate approval or rejection action for private list imports and reviewed notices. The same visitor can submit and review an import.
- The optional browser profile lasts for the selected workspace. Reopening a tenant with blank fields clears it. Prior case actions retain their profile. Loading a remote picture contacts its host from the viewer's browser.
- Keep database credentials, third-party provider keys, outbound webhook configuration and job leases. These serve different purposes from platform login. Avoid configuring real integrations for a publicly reachable demo.

## Create a case

Send `POST /services/cases/v1/tenants/{tenantId}/cases` with a case name and the ID of an inbox in that tenant. The optional `actor` object accepts a name, email and optional HTTPS picture URL.

```json
{
  "name": "Review a flagged payment",
  "inbox_id": "<inbox UUID>",
  "actor": {
    "name": "Demo Reviewer",
    "email": "reviewer@example.test",
    "profile_picture_url": "https://example.test/reviewer.png"
  }
}
```

Omit `actor` for anonymous creation. The frontend sends the same profile as base64url-encoded JSON in `X-Case-Profile` on case changes. Supply only one source. Invalid fields or duplicate sources return HTTP 400. The profile is inserted with the case mutation and rolls back with it. Identical details reuse an ID within one tenant. Changing the details creates a new profile to preserve earlier attribution. A case detail response includes `contributors`. Profile data is visible to all viewers.

## Acceptance checks

Use only a disposable local stack. The verification command creates synthetic cases each time it runs.

```sh
node tools/local-demo/open.mjs verify
cd frontend
npx playwright test --config playwright.open.config.ts
```

The API check covers the five services, simultaneous submissions, anonymous creation, invalid profiles, mismatched tenant headers and attempts to reuse another tenant's inbox. The browser tests cover search, case attribution, direct switching, profile clearing, directory recovery, stale selections, the collapsed sidebar and mobile layouts.

## Deployment and rollback

The EC2 scripts use `.local/ec2-open` and the `fraud-open-ec2` project. The connection budget reads PostgreSQL limits from the Data Model migration image. Verify that the network is isolated and the database is dedicated to this branch before starting it. No EC2 or RDS deployment is needed for local use.

Use separate volumes and databases for the open and authenticated versions. Case Manager migration 19 installs the open case linkage function and stores unverified profiles. Screening migration 25 allows workspace reviews by the same actor. Reversing it fails if such reviews exist. Do not point a secured installation at a database migrated by this branch. Return to the original branch and its original database for rollback. No login accounts, salts, tokens or sessions need to be copied.
