"""Resumable tenant-scoped projections; never advances review checkpoints."""
import argparse
import json
import os
from uuid import UUID

from .schema import fingerprint


def backfill(db, tenant, limit=1000):
    """At most limit runs and limit proposal headers; one transaction per run."""
    from psycopg.types.json import Jsonb
    rows = db.execute("""SELECT id FROM core.adaptation_runs
        WHERE tenant_id=%s AND status='completed' AND projection_version=0
        ORDER BY created_at,id LIMIT %s""", (tenant, limit)).fetchall()
    unresolved = 0
    for (run_id,) in rows:
        with db.transaction():
            db.execute('SELECT core.project_adaptation_run(%s,%s)', (tenant, run_id))
            result = db.execute('SELECT result FROM core.adaptation_runs WHERE tenant_id=%s AND id=%s',
                                (tenant, run_id)).fetchone()[0]
            for position, content in enumerate(result.get('proposals', [])):
                try:
                    digest = fingerprint(content)
                except (ValueError, KeyError, TypeError):
                    unresolved += 1
                    continue  # Legacy configuration cannot be identified faithfully.
                changed = db.execute("""INSERT INTO core.adaptation_run_proposals
                    (tenant_id,run_id,position,proposal_id,revision,duplicate,observation_ids)
                    SELECT %s,%s,%s,p.id,1,p.run_id<>%s,%s FROM core.adaptation_proposals p
                    WHERE p.tenant_id=%s AND p.fingerprint=%s ON CONFLICT DO NOTHING""",
                    (tenant, run_id, position, run_id, Jsonb(content.get('observation_ids', [])), tenant, digest)).rowcount
                if not changed and not db.execute("SELECT 1 FROM core.adaptation_run_proposals WHERE tenant_id=%s AND run_id=%s AND position=%s", (tenant, run_id, position)).fetchone():
                    unresolved += 1
    proposals = db.execute("""WITH batch AS(
        SELECT id FROM core.adaptation_proposals WHERE tenant_id=%s AND title=''
        ORDER BY created_at,id LIMIT %s)
        UPDATE core.adaptation_proposals p SET title=r.content->>'title',kind=r.content->>'kind',
          object_type=r.content->>'object_type',scenario_id=nullif(r.content->>'scenario_id','')::uuid,
          baseline_iteration_id=nullif(r.content->>'baseline_iteration_id','')::uuid
        FROM core.adaptation_proposal_revisions r,batch WHERE p.id=batch.id AND p.tenant_id=%s
          AND r.tenant_id=p.tenant_id AND r.proposal_id=p.id AND r.revision=1""",
        (tenant, limit, tenant)).rowcount
    return {'runs_projected': len(rows), 'proposal_headers_projected': proposals,
            'legacy_occurrences_unresolved': unresolved}


def main():
    import psycopg
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--tenant', required=True, type=UUID)
    parser.add_argument('--limit', type=int, default=1000)
    args = parser.parse_args()
    if not 1 <= args.limit <= 10000 or not args.tenant.int:
        parser.error('limit must be 1..10000 and tenant must be nonzero')
    with psycopg.connect(os.environ['DATABASE_URL'], autocommit=True,
                        options='-c statement_timeout=30000 -c lock_timeout=5000') as db:
        print(json.dumps(backfill(db, str(args.tenant), args.limit)))


if __name__ == '__main__':
    main()
