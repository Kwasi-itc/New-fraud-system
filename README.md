# Fraud platform · open workspace

**This branch permits anyone who can reach the application to read and modify every tenant.** Use synthetic data and an isolated network. Keep the authenticated deployment on a separate database.

## Quick start

```sh
node docker/setup-postgres.mjs
node tools/local-demo/open.mjs seed
```

Open [localhost:8088/tenants](http://localhost:8088/tenants) to choose a tenant. Leave the optional case profile blank to work anonymously.

See the [open workspace guide](docs/no-auth.md) for case attribution, API conventions, Docker testing, the full traffic demo and EC2 configuration. The five Go services and their workers share PostgreSQL. Next.js provides the browser workspace. The gateway runs on loopback by default. Auth and Keycloak are absent from this stack.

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
