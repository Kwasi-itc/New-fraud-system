"""Provision a synthetic wallet fixture through the open demo's own service APIs."""
import argparse
from dataclasses import replace
from datetime import datetime, timezone
import json
import re

from demo import (BffSession, ClientApi, DemoError, admin_call, ingest_batch, items,
                  seed_anomaly, seed_data_model, seed_scenario, seed_statistics,
                  seed_workflows, specs, traffic, wait_for)


def seed(project: str, port: int, full: bool) -> dict:
    if not re.fullmatch(r"fraud-cal-[a-z0-9-]{1,32}", project) or not 1024 <= port <= 65535:
        raise DemoError("Use a dedicated calibration project and local port")
    origin = f"http://localhost:{port}"
    fixture = "full" if full else "core"
    name = f"Calibration {project} {fixture}"

    def tenant():
        tenants = admin_call(origin, "GET", "/v1/tenants")["tenants"]
        if any(t["external_key"] != project or t["name"] != name for t in tenants):
            raise DemoError("Calibration requires its own empty lab or matching fixture")
        return tenants[0] if tenants else None

    entry = tenant() or admin_call(origin, "POST", "/v1/tenants", {
        "external_key": project, "name": name})["tenant"]
    tid = entry["id"]
    if entry.get("status") != "active":
        admin_call(origin, "POST", f"/v1/tenants/{tid}/provision", {}, expected=(200, 201, 202))
        wait_for("calibration tenant", lambda: tenant()["status"] == "active", 120, 2)
    session = BffSession(origin, tid, "analyst@demo.local", "Lab Analyst")
    session.select_workspace()
    spec = specs.wallet_api("PT1M")
    if not full:
        # Include real aggregate, pattern, history and risk-signal rules without
        # depending on training data or precomputed statistical profiles.
        spec = replace(spec, rules=[r for r in spec.rules if r.group in
                                   {"amount", "behaviour", "pattern", "carried risk"}])
    state = {"tenant_id": tid}
    seed_data_model(session, state, spec)
    base = f"/api/cases/tenants/{tid}/inboxes"
    inboxes = items(session.call("GET", base), "inboxes")
    inbox = next((i for i in inboxes if i["name"] == spec.inbox_name), None)
    if not inbox:
        inbox = session.call("POST", base, {"name": spec.inbox_name})["inbox"]
    state["inbox_id"] = inbox["id"]
    if full:
        seed_statistics(session, state, spec)
        seed_anomaly(session, state, spec)
    seed_scenario(session, state, spec)
    seed_workflows(session, state, spec)
    api = ClientApi(origin, tid)
    for table, rows in traffic.entity_rows(spec.slug, datetime.now(timezone.utc)).items():
        ingest_batch(api, spec.slug, table, rows)
    return {"tenantId": tid, "inboxId": state["inbox_id"], "scenarioId": state["scenario_id"],
            "fixture": fixture, "rules": len(spec.rules)}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--project", required=True)
    parser.add_argument("--port", required=True, type=int)
    parser.add_argument("--full", action="store_true")
    args = parser.parse_args()
    print(json.dumps(seed(args.project, args.port, args.full)))
