# Third-party data notices

Runtime data files that the deployment mounts but this repository does not
contain. Each operator must confirm the licence of the exact file they deploy
and keep the attribution it requires. No licence text for these databases is
shipped in this repository, so the terms below are **to be confirmed by the
operator**; they are not asserted here.

## IP geolocation (city) database

- **File:** DB-IP "IP to City Lite" in MMDB format; compose expects
  `./dbip-city-lite-2026-08.mmdb` (override with `GEOIP_MMDB_HOST_PATH`), mounted
  read-only at `/data/geoip/dbip-city-lite.mmdb` in the decision-engine API and
  worker. `*.mmdb` is git-ignored.
- **Used by:** `IPCountry`, `IPCountryCode`, `IPRegion`, `IPRegionCode`,
  `IPContinentCode`, `IPGeoFound` (decision-engine README, "IP geolocation").
- **Licence:** the project README and decision-engine README describe DB-IP Lite
  data as distributed under Creative Commons Attribution 4.0 (CC BY 4.0), which
  requires attribution. To be confirmed by the operator against the licence
  published with the downloaded file
  (https://db-ip.com/db/download/ip-to-city-lite).
- **Attribution in the product:** the frontend links to DB-IP wherever derived
  IP geolocation accessors are shown
  (`frontend/src/components/detection/rule-detail-page.tsx`). Keep an equivalent
  attribution in any other surface that displays these values.
- **Recorded for this deployment** (fill in): source URL, release
  (e.g. 2026-08), download date, licence version confirmed by, date.

## IP network owner (ASN) database

- **File:** optional; any MMDB with the GeoLite2-ASN record layout
  (`autonomous_system_number`, `autonomous_system_organization`), placed in
  `GEOIP_ASN_MMDB_HOST_DIR` (default `./.local/geoip-asn`) and enabled with
  `GEOIP_ASN_MMDB_PATH` (see `docs/statistical-intelligence-deployment.md`,
  section 6.1). None is bundled; the services never download one.
- **Used by:** `IPASN`, `IPASOrg` (decision-engine README, "IP network owner
  (ASN)").
- **Licence:** depends on the provider chosen (for example MaxMind GeoLite2-ASN
  or DB-IP "IP to ASN Lite"); to be confirmed by the operator before production
  use. The decision-engine checklist still lists this as open.
- **Recorded for this deployment** (fill in): provider, product, release,
  download date, licence and attribution requirement, confirmed by, date.
