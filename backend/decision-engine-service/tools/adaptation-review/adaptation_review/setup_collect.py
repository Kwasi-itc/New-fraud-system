"""Bounded, allow-listed evidence for the tenant setup assistant.

Read contracts (all tenant-scoped, indexed, bounded):
- data model, rule catalogue, feature allow-list, name rules: the read-only
  decision contract (signed data-model client) and the ingestion
  definition-contract (name rules);
- existing statistical definitions: ingestion's documented v1 views
  core_ingestion.profile_definitions_v1 / seen_value_definitions_v1;
- existing feature sets and scenarios: decision-engine-owned
  core.anomaly_feature_sets/_versions and core.scenarios (names only);
- the ingestion sample: core_ingestion.ingestion_audit, at most
  setup_sample_limit most recent succeeded rows per object type in the sample
  window, through ingestion_audit_tenant_object_type_created_idx.

What leaves the deployment (see docs/AI_ASSIST_TENANT_SETUP.md): schema
metadata, definition/feature-set/scenario names, the admin's description and
aggregate statistics. Field values appear only for fields allow-listed in
evidence_fields[object_type]: numeric ranges and the top values of
low-cardinality strings. No record identifiers or payloads are exported.
"""
from __future__ import annotations

from .schema import canonical
from .setup_schema import SCHEMA_NAME

MAX_OBJECT_TYPES = 50
MAX_FIELDS = 200
MAX_ENUM_VALUES = 50
TOP_VALUES = 10
LOW_CARDINALITY = 20

LIMITATIONS = [
    "The sample is the most recent successful ingestions of each object type in the window, not a population; zero records means only the data model is known.",
    "Fill rates and cardinalities describe the sample only. Updates (PATCH) count as separate observations.",
    "Values are exported only for allow-listed fields (numeric ranges and top values of low-cardinality strings); other fields contribute counts only.",
    "Proposals are validated for syntax and type correctness by the product's validators, not for fraud effectiveness.",
]


def data_model(model):
    """Allow-listed schema metadata: names, types, nullability, enum values and links."""
    tables = {}
    for name, table in sorted((model.get("Tables") or {}).items())[:MAX_OBJECT_TYPES]:
        if table.get("Archived"):
            continue
        fields = {}
        for field_name, field in sorted((table.get("Fields") or {}).items())[:MAX_FIELDS]:
            if field.get("Archived"):
                continue
            entry = {"type": field.get("Type"), "nullable": bool(field.get("Nullable"))}
            if field.get("IsEnum"):
                entry["enum_values"] = list(field.get("EnumValues") or [])[:MAX_ENUM_VALUES]
            fields[field_name] = entry
        links = [{"name": link_name, "parent_table": link.get("ParentTableName"), "parent_field": link.get("ParentFieldName"),
                  "child_field": link.get("ChildFieldName")}
                 for link_name, link in sorted((table.get("LinksToSingle") or {}).items())]
        tables[name] = {"fields": fields, "links": links}
    return {"revision_id": model.get("RevisionID"), "record_lookup_field": model.get("RecordLookupField"),
            "managed_system_fields": list(model.get("ManagedSystemFields") or []), "object_types": tables}


def existing_definitions(store):
    profiles = store.rows("""
        SELECT 'profile' AS kind,profile_name AS name,definition_status AS status,table_name,entity_field,time_field,value_field,
            value_type,coalesce(partition_field,'') AS partition_field,coalesce(segment_field,'') AS segment_field
        FROM core_ingestion.profile_definitions_v1 WHERE tenant_id=%s AND profile_scope='entity' ORDER BY profile_name LIMIT %s
    """, (store.tenant, store.config.metadata_limit + 1))
    sets = store.rows("""
        SELECT 'seen_value_set' AS kind,set_name AS name,definition_status AS status,table_name,entity_field,value_field
        FROM core_ingestion.seen_value_definitions_v1 WHERE tenant_id=%s ORDER BY set_name LIMIT %s
    """, (store.tenant, store.config.metadata_limit + 1))
    return profiles + sets


def existing_feature_sets(store):
    return store.rows("""
        SELECT s.name,s.object_type,s.latest_version,v.status AS latest_status
        FROM core.anomaly_feature_sets s
        LEFT JOIN core.anomaly_feature_set_versions v ON v.tenant_id=s.tenant_id AND v.feature_set_id=s.id AND v.version=s.latest_version
        WHERE s.tenant_id=%s ORDER BY s.name LIMIT %s
    """, (store.tenant, store.config.metadata_limit + 1))


def existing_scenarios(store):
    return store.rows("""
        SELECT name,trigger_object_type AS object_type,live_iteration_id IS NOT NULL AS live
        FROM core.scenarios WHERE tenant_id=%s ORDER BY name,id LIMIT %s
    """, (store.tenant, store.config.metadata_limit + 1))


FIELD_STATS_SQL = """
    WITH s AS (
        SELECT payload FROM core_ingestion.ingestion_audit
        WHERE tenant_id=%s AND object_type=%s AND status='succeeded' AND created_at>=%s AND created_at<%s
        ORDER BY created_at DESC LIMIT %s)
    SELECT k.key AS field,count(*) FILTER (WHERE jsonb_typeof(k.value)<>'null') AS non_null,
        count(DISTINCT k.value) FILTER (WHERE jsonb_typeof(k.value)<>'null') AS distinct_count,
        mode() WITHIN GROUP (ORDER BY jsonb_typeof(k.value)) AS json_type,
        CASE WHEN k.key=ANY(%s) THEN min(CASE WHEN jsonb_typeof(k.value)='number' THEN (k.value#>>'{}')::numeric END)::text END AS numeric_min,
        CASE WHEN k.key=ANY(%s) THEN max(CASE WHEN jsonb_typeof(k.value)='number' THEN (k.value#>>'{}')::numeric END)::text END AS numeric_max,
        CASE WHEN k.key=ANY(%s) THEN (percentile_cont(0.5) WITHIN GROUP (ORDER BY CASE WHEN jsonb_typeof(k.value)='number' THEN (k.value#>>'{}')::float8 END))::text END AS numeric_p50,
        CASE WHEN k.key=ANY(%s) THEN (percentile_cont(0.95) WITHIN GROUP (ORDER BY CASE WHEN jsonb_typeof(k.value)='number' THEN (k.value#>>'{}')::float8 END))::text END AS numeric_p95,
        (SELECT count(*) FROM s) AS records
    FROM s CROSS JOIN LATERAL jsonb_each(s.payload) k
    WHERE k.key=ANY(%s)
    GROUP BY k.key ORDER BY k.key LIMIT %s
"""

TOP_VALUES_SQL = """
    WITH s AS (
        SELECT payload FROM core_ingestion.ingestion_audit
        WHERE tenant_id=%s AND object_type=%s AND status='succeeded' AND created_at>=%s AND created_at<%s
        ORDER BY created_at DESC LIMIT %s)
    SELECT k.key AS field,k.value#>>'{}' AS value,count(*) AS count
    FROM s CROSS JOIN LATERAL jsonb_each(s.payload) k
    WHERE k.key=ANY(%s) AND jsonb_typeof(k.value)='string'
    GROUP BY 1,2 ORDER BY 1,3 DESC,2 LIMIT %s
"""

RECORD_COUNT_SQL = """
    SELECT count(*) AS records FROM (SELECT 1 FROM core_ingestion.ingestion_audit
        WHERE tenant_id=%s AND object_type=%s AND status='succeeded' AND created_at>=%s AND created_at<%s
        ORDER BY created_at DESC LIMIT %s) s
"""


def sample(store, model_tables):
    """Per object type aggregate statistics of the bounded recent sample."""
    limit = store.config.setup_sample_limit
    allow = store.config.evidence_fields
    out = {}
    for object_type, table in model_tables.items():
        fields = sorted(table["fields"])
        allowed = sorted(set(allow.get(object_type, [])) & set(fields))
        params = (store.tenant, object_type, store.start, store.end, limit)
        records = store.rows(RECORD_COUNT_SQL, params, 1)[0]["records"]
        entry = {"records_sampled": records, "fields": {}, "allow_listed_fields": allowed}
        if records:
            rows = store.rows(FIELD_STATS_SQL, (*params, allowed, allowed, allowed, allowed, fields, MAX_FIELDS), MAX_FIELDS)
            for row in rows:
                stats = {"fill_rate": round(row["non_null"] / records, 4), "distinct_count": row["distinct_count"],
                         "json_type": row["json_type"]}
                if row["field"] in allowed and row["numeric_min"] is not None:
                    stats["numeric"] = {key: row["numeric_" + key] for key in ("min", "max", "p50", "p95")}
                entry["fields"][row["field"]] = stats
            low = [name for name in allowed if 0 < entry["fields"].get(name, {}).get("distinct_count", 0) <= LOW_CARDINALITY
                   and entry["fields"][name].get("json_type") == "string"]
            if low:
                for row in store.rows(TOP_VALUES_SQL, (*params, low, len(low) * LOW_CARDINALITY), len(low) * LOW_CARDINALITY):
                    top = entry["fields"][row["field"]].setdefault("top_values", [])
                    if len(top) < TOP_VALUES:
                        top.append({"value": row["value"], "count": row["count"]})
        out[object_type] = entry
    return out


def collect_setup(store, contract, name_constraints):
    """Build, bound and persist the setup evidence bundle."""
    model = data_model(contract["model"])
    definitions = existing_definitions(store)
    bundle = {
        "contract_version": "setup-2", "response_schema": SCHEMA_NAME, "mode": "setup",
        "tenant_id": store.tenant, "run_id": store.run_id,
        "window": {"from": store.start.isoformat(), "to": store.end.isoformat()},
        "data_model": model,
        "rule_functions": contract.get("rule_functions", []),
        "feature_functions": contract.get("feature_functions", []),
        "aggregate_policy": contract.get("aggregate_policy", {}),
        "name_constraints": {**contract.get("name_constraints", {}), **name_constraints},
        "scoring_policy": store.config.scoring_policy,
        "existing": {"statistical_definitions": definitions, "feature_sets": existing_feature_sets(store),
                     "scenarios": existing_scenarios(store)},
        "business_description": store.setup_description,
        "sample": sample(store, model["object_types"]),
        "limitations": LIMITATIONS,
    }
    if len(canonical(bundle).encode()) > store.config.max_bundle_bytes:
        raise ValueError("setup evidence bundle exceeds max_bundle_bytes; reduce the model size or raise the explicit budget")
    store.renew()
    store.conn.execute("UPDATE core.adaptation_runs SET evidence=%s,updated_at=clock_timestamp() WHERE tenant_id=%s AND id=%s",
                       (store.Jsonb(bundle), store.tenant, store.run_id))
    return bundle
