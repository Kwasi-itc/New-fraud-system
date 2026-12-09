"""Read-only access to the decision engine's trainer views.

Only the documented v1 views are read (decision-engine README, "Trainer
contract" and "Trainer protocol"):

- core.anomaly_training_queue_v1: which tenants have claimable requests;
- core.anomaly_feature_set_versions_v1: cross-check of the claimed version;
- core.anomaly_feature_log_v1: logged vectors with exclusions applied.

Connections are autocommit and read-only (default_transaction_read_only),
with a statement timeout; each keyset batch is its own short statement, so no
transaction or snapshot is held while training. The batch statement keeps the
shape whose plan is pinned in documentation/anomaly-query-plans.txt (index
range over each partition's primary key, keyset on (evaluated_at,
decision_id), LIMIT); only the projection differs (backfilled added, unused
columns dropped), which does not change the plan.
"""
from __future__ import annotations

from dataclasses import dataclass
from datetime import datetime
import uuid

import numpy as np

from . import SERVICE_NAME
from .features import ContractError, FeatureSetVersion

NIL_UUID = uuid.UUID(int=0)

DISCOVER_TENANTS_SQL = """
SELECT tenant_id::text
FROM core.anomaly_training_queue_v1
GROUP BY tenant_id
ORDER BY min(requested_at), tenant_id
LIMIT %s
"""

VERSION_SQL = """
SELECT content_hash, input_names, status, object_type
FROM core.anomaly_feature_set_versions_v1
WHERE tenant_id = %s AND feature_set_version_id = %s
"""

BATCH_SQL = """
SELECT decision_id, evaluated_at, feature_values, excluded, backfilled
FROM core.anomaly_feature_log_v1
WHERE tenant_id = %s AND feature_set_version_id = %s
  AND evaluated_at >= %s AND evaluated_at < %s
  AND (evaluated_at, decision_id) > (%s, %s::uuid)
ORDER BY tenant_id, feature_set_version_id, evaluated_at, decision_id
LIMIT %s
"""


def connect(dsn: str, *, sql_timeout_seconds: int, application_name: str = SERVICE_NAME, autocommit: bool = True):
    import psycopg
    return psycopg.connect(dsn, autocommit=autocommit, connect_timeout=10, application_name=application_name,
                           options=f"-c statement_timeout={sql_timeout_seconds * 1000} "
                                   f"-c default_transaction_read_only=on -c timezone=UTC")


def discover_tenants(conn, limit: int) -> list[str]:
    return [row[0] for row in conn.execute(DISCOVER_TENANTS_SQL, (limit,)).fetchall()]


def verify_version(conn, tenant: str, version: FeatureSetVersion) -> None:
    """The claimed version must exist in the database the trainer reads, with
    the same content hash and inputs. A mismatch means the trainer's database
    and the API are not the same logical database (or the contract drifted)."""
    row = conn.execute(VERSION_SQL, (tenant, version.id)).fetchone()
    if row is None:
        raise ContractError("the claimed feature set version is not visible in anomaly_feature_set_versions_v1")
    content_hash, input_names, status, _object_type = row
    if content_hash != version.content_hash or list(input_names) != version.input_names:
        raise ContractError("anomaly_feature_set_versions_v1 disagrees with the claimed version (hash or inputs)")
    if status == "disabled":
        raise ContractError("the feature set version is disabled")


@dataclass
class ReadStats:
    rows_seen: int = 0
    rows_excluded: int = 0
    rows_usable: int = 0
    rows_backfilled_usable: int = 0
    batches: int = 0


def read_vectors(conn, tenant: str, version: FeatureSetVersion, window_start: datetime, window_end: datetime,
                 batch_rows: int, on_batch, should_stop=None) -> ReadStats:
    """Keyset over the window; for each batch call on_batch(decision_ids,
    values (m, n_features) float64 with NaN for missing, backfilled bool) with
    the usable (NOT excluded) rows. Excluded rows are only counted.
    """
    stats = ReadStats()
    cursor_at, cursor_id = window_start, NIL_UUID
    width = version.n_features
    while True:
        if should_stop is not None and should_stop():
            raise InterruptedError("read stopped")
        rows = conn.execute(BATCH_SQL, (tenant, version.id, window_start, window_end, cursor_at, cursor_id,
                                        batch_rows)).fetchall()
        if not rows:
            return stats
        stats.batches += 1
        stats.rows_seen += len(rows)
        cursor_at, cursor_id = rows[-1][1], rows[-1][0]
        usable = [r for r in rows if not r[3]]
        stats.rows_excluded += len(rows) - len(usable)
        if usable:
            for r in usable:
                if r[2] is None or len(r[2]) != width:
                    raise ContractError("a logged vector does not have one value per feature")
            values = np.array([r[2] for r in usable], dtype=np.float64).reshape(len(usable), width)
            backfilled = np.fromiter((bool(r[4]) for r in usable), dtype=bool, count=len(usable))
            stats.rows_usable += len(usable)
            stats.rows_backfilled_usable += int(backfilled.sum())
            on_batch([r[0] for r in usable], values, backfilled)
        if len(rows) < batch_rows:
            return stats
