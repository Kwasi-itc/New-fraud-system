"""Persistence of a validated tenant setup suggestion (decision-engine-owned
core.adaptation_* tables only; nothing is created in ingestion, the anomaly
registry or the scenario tables)."""
from __future__ import annotations

from uuid import uuid4

from .setup_schema import setup_fingerprint


def finish_setup(store, content, validation, generator=None):
    """One short transaction under the tenant lease: the proposal (kind
    tenant_setup, revision 1, generator recorded), the run occurrence, the run
    result and the request completion. The review checkpoint never moves."""
    generator = generator or {}
    fingerprint = setup_fingerprint(content)
    store.renew()
    with store.conn.transaction():
        store._lock_lease()
        proposal_id = str(uuid4())
        inserted = store.conn.execute("""
            INSERT INTO core.adaptation_proposals(tenant_id,id,run_id,fingerprint) VALUES(%s,%s,%s,%s)
            ON CONFLICT(tenant_id,fingerprint) DO NOTHING RETURNING id
        """, (store.tenant, proposal_id, store.run_id, fingerprint)).fetchone()
        if inserted:
            store.conn.execute("""INSERT INTO core.adaptation_proposal_revisions(tenant_id,proposal_id,revision,content,validation,generator_provider,generator_model)
                VALUES(%s,%s,1,%s,%s,%s,%s)""", (store.tenant, proposal_id, store.Jsonb(content), store.Jsonb(validation),
                                                 generator.get("provider"), generator.get("model")))
        else:
            proposal_id = str(store.conn.execute("SELECT id FROM core.adaptation_proposals WHERE tenant_id=%s AND fingerprint=%s",
                                                 (store.tenant, fingerprint)).fetchone()["id"])
        store.conn.execute("""INSERT INTO core.adaptation_run_proposals(tenant_id,run_id,position,proposal_id,revision,duplicate,observation_ids)
            VALUES(%s,%s,0,%s,1,%s,'[]')""", (store.tenant, store.run_id, proposal_id, not bool(inserted)))
        # No integer schema_version: the observation projection does not apply.
        result = {"setup_schema_version": 1, "mode": "setup", "summary": content["summary"],
                  "limitations": content["limitations"], "proposals": [content]}
        store.conn.execute("UPDATE core.adaptation_runs SET status='completed',result=%s,updated_at=clock_timestamp() WHERE tenant_id=%s AND id=%s",
                           (store.Jsonb(result), store.tenant, store.run_id))
        if store.request_id:
            changed = store.conn.execute("""UPDATE core.adaptation_run_requests SET status='completed',finished_at=clock_timestamp()
                WHERE tenant_id=%s AND id=%s AND run_id=%s AND status='running'""", (store.tenant, store.request_id, store.run_id)).rowcount
            if changed != 1:
                raise ValueError("setup request no longer owns this run")
        store.conn.execute("UPDATE core.adaptation_state SET lease_token=NULL,lease_until=NULL WHERE tenant_id=%s AND lease_token=%s",
                           (store.tenant, store.token))
    store.completion_status = "completed"
    store.checkpoint_advanced = False
    return {"proposal_id": proposal_id, "duplicate": not bool(inserted), "checkpoint_advanced": False,
            "trigger_source": store.trigger_source, "request_id": store.request_id}
