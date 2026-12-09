"""Read-mostly access to the disposable benchmark database through psql.

Standard library only: SQL runs through a local `psql` binary, or through
`docker exec <container> psql` when the disposable PostgreSQL runs in a
container (the same approach as high_load_aggregates/run_benchmark.py).

The harness never runs DDL or DML here. EXPLAIN ANALYZE statements run inside a
READ ONLY transaction that is rolled back.
"""

from __future__ import annotations

import json
import shutil
import subprocess
from dataclasses import dataclass
from typing import Any, Sequence
from urllib.parse import unquote, urlsplit

from bench_core import (
    assert_connected_database_matches,
    assert_disposable_database,
    summarize_explain_plan,
)


class SqlError(RuntimeError):
    pass


def quote_literal(value: str) -> str:
    return "'" + str(value).replace("'", "''") + "'"


def quote_ident(value: str) -> str:
    return '"' + str(value).replace('"', '""') + '"'


@dataclass
class PsqlRunner:
    """Runs one SQL script per call and returns stdout (unaligned, tuples only)."""

    database_url: str
    container: str | None = None
    psql_bin: str = "psql"
    timeout_s: float = 120.0

    def __post_init__(self) -> None:
        self.database_name = assert_disposable_database(self.database_url)
        if self.container is None and shutil.which(self.psql_bin) is None:
            raise SqlError(
                f"'{self.psql_bin}' not found. Install a PostgreSQL client or pass --psql-container "
                "with the name of the disposable PostgreSQL container."
            )

    def _command(self) -> list[str]:
        if self.container:
            parts = urlsplit(self.database_url)
            user = unquote(parts.username or "postgres")
            # Inside the container the server listens on its default local socket.
            return ["docker", "exec", "-i", self.container, "psql", "-X", "-U", user, "-d", self.database_name,
                    "-v", "ON_ERROR_STOP=1", "-At"]
        return [self.psql_bin, "-X", "-d", self.database_url, "-v", "ON_ERROR_STOP=1", "-At"]

    def run(self, sql: str) -> str:
        try:
            result = subprocess.run(self._command(), input=sql, text=True, capture_output=True, timeout=self.timeout_s, check=False)
        except subprocess.TimeoutExpired as exc:
            raise SqlError(f"psql timed out after {self.timeout_s}s") from exc
        if result.returncode != 0:
            raise SqlError(f"psql failed ({result.returncode}): {result.stderr.strip()[:2000]}")
        return result.stdout

    def scalar(self, sql: str) -> str:
        return self.run(sql).strip()

    def json_value(self, sql: str) -> Any:
        return json.loads(self.scalar(sql))


class BenchDatabase:
    def __init__(self, runner: PsqlRunner) -> None:
        self.runner = runner

    def verify_identity(self) -> str:
        connected = self.runner.scalar("SELECT current_database();")
        assert_connected_database_matches(self.runner.database_name, connected)
        return connected

    def tenant_ids(self) -> list[str]:
        exists = self.runner.scalar("SELECT to_regclass('core.tenants') IS NOT NULL;")
        if exists != "t":
            raise SqlError("core.tenants does not exist in the target database; run the service migrations first")
        out = self.runner.run("SELECT id::text FROM core.tenants ORDER BY id;")
        return [line.strip() for line in out.splitlines() if line.strip()]

    def tenant_schema_exists(self, schema: str) -> bool:
        return self.runner.scalar(f"SELECT EXISTS(SELECT 1 FROM pg_namespace WHERE nspname = {quote_literal(schema)});") == "t"

    def scenario_exists(self, scenario_id: str) -> bool:
        return self.runner.scalar(f"SELECT EXISTS(SELECT 1 FROM core.scenarios WHERE id::text = {quote_literal(scenario_id)});") == "t"

    def table_rows(self, schema: str, table: str) -> int:
        return int(self.runner.scalar(f"SELECT count(*) FROM {quote_ident(schema)}.{quote_ident(table)};"))

    def environment(self) -> dict[str, Any]:
        return self.runner.json_value(
            """
            SELECT json_build_object(
              'name', current_database(),
              'server_version', current_setting('server_version'),
              'size_bytes', pg_database_size(current_database()),
              'size_pretty', pg_size_pretty(pg_database_size(current_database())),
              'max_connections', current_setting('max_connections'),
              'shared_buffers', current_setting('shared_buffers'),
              'work_mem', current_setting('work_mem'),
              'active_connections', (SELECT count(*) FROM pg_stat_activity WHERE datname = current_database())
            )::text;
            """
        )

    def table_stats(self, schema: str, table: str, tenant_id: str) -> dict[str, Any]:
        qualified = quote_literal(quote_ident(schema) + "." + quote_ident(table))
        return self.runner.json_value(
            f"""
            SELECT json_build_object(
              'rows', (SELECT count(*) FROM {quote_ident(schema)}.{quote_ident(table)}),
              'table_size', pg_size_pretty(pg_total_relation_size({qualified}::regclass)),
              'indexes', (SELECT coalesce(json_agg(indexdef ORDER BY indexname), '[]'::json) FROM pg_indexes
                          WHERE schemaname = {quote_literal(schema)} AND tablename = {quote_literal(table)}),
              'decisions_for_tenant', (SELECT count(*) FROM core.decisions WHERE tenant_id::text = {quote_literal(tenant_id)}),
              'database_size', pg_size_pretty(pg_database_size(current_database()))
            )::text;
            """
        )

    # --- statistical fixtures (read-only views and counts) -------------------------------------

    def profile_state(self, tenant_id: str, profile_name: str) -> dict[str, Any]:
        """Definition status and row counts of one profile (entity scope), via the read views."""
        tenant, name = quote_literal(tenant_id), quote_literal(profile_name)
        return self.runner.json_value(
            f"""
            SELECT coalesce((
              SELECT json_build_object(
                'definition_id', d.definition_id, 'status', d.definition_status, 'last_refreshed_at', d.last_refreshed_at,
                'rows', (SELECT count(*) FROM core_ingestion.entity_profiles p
                          WHERE p.tenant_id = d.tenant_id AND p.definition_id = d.definition_id),
                'sufficient_rows', (SELECT count(*) FROM core_ingestion.entity_profiles_v1 p
                          WHERE p.tenant_id = d.tenant_id AND p.definition_id = d.definition_id AND p.sufficient_history),
                'max_computed_at', (SELECT max(computed_at) FROM core_ingestion.entity_profiles p
                          WHERE p.tenant_id = d.tenant_id AND p.definition_id = d.definition_id))
              FROM core_ingestion.profile_definitions_v1 d
              WHERE d.tenant_id = {tenant}::uuid AND d.profile_name = {name} AND d.profile_scope = 'entity'
            ), '{{}}'::json)::text;
            """
        )

    def seen_set_state(self, tenant_id: str, set_name: str) -> dict[str, Any]:
        tenant, name = quote_literal(tenant_id), quote_literal(set_name)
        return self.runner.json_value(
            f"""
            SELECT coalesce((
              SELECT json_build_object(
                'definition_id', d.definition_id, 'status', d.definition_status, 'coverage_start_at', d.coverage_start_at,
                'sightings', (SELECT count(*) FROM core_ingestion.entity_seen_values v
                              WHERE v.tenant_id = d.tenant_id AND v.definition_id = d.definition_id),
                'entities', (SELECT count(*) FROM core_ingestion.entity_seen_value_entities e
                             WHERE e.tenant_id = d.tenant_id AND e.definition_id = d.definition_id))
              FROM core_ingestion.seen_value_definitions_v1 d
              WHERE d.tenant_id = {tenant}::uuid AND d.set_name = {name}
            ), '{{}}'::json)::text;
            """
        )

    def risk_signal_count(self, tenant_id: str) -> int:
        return int(self.runner.scalar(
            f"SELECT count(*) FROM core.risk_signals WHERE tenant_id = {quote_literal(tenant_id)}::uuid AND expires_at > now();"))

    def rollup_backlog(self, tenant_id: str) -> dict[str, int]:
        """Asynchronous profile work still pending for a tenant: unapplied deltas and dirty entities."""
        tenant = quote_literal(tenant_id)
        return self.runner.json_value(
            f"""
            SELECT json_build_object(
              'rollup_deltas', (SELECT count(*) FROM core_ingestion.rollup_deltas WHERE tenant_id = {tenant}::uuid),
              'profile_dirty_entities', (SELECT count(*) FROM core_ingestion.profile_dirty_entities WHERE tenant_id = {tenant}::uuid)
            )::text;
            """
        )

    def statistical_totals(self) -> dict[str, Any]:
        """Database-wide row counts of the tables the statistical reads probe (all tenants)."""
        return self.runner.json_value(
            """
            SELECT json_build_object(
              'tenants', (SELECT count(*) FROM core.tenants),
              'profile_definitions', (SELECT count(*) FROM core_ingestion.profile_definitions),
              'entity_profiles', (SELECT count(*) FROM core_ingestion.entity_profiles),
              'seen_value_definitions', (SELECT count(*) FROM core_ingestion.seen_value_definitions),
              'entity_seen_values', (SELECT count(*) FROM core_ingestion.entity_seen_values),
              'entity_seen_value_entities', (SELECT count(*) FROM core_ingestion.entity_seen_value_entities),
              'risk_signals', (SELECT count(*) FROM core.risk_signals),
              'rollup_buckets', (SELECT count(*) FROM core_ingestion.rollup_buckets),
              'rollup_histograms', (SELECT count(*) FROM core_ingestion.rollup_histograms),
              'decisions', (SELECT count(*) FROM core.decisions)
            )::text;
            """
        )

    def explain(self, sql: str) -> dict[str, Any]:
        statement = sql.strip().rstrip(";")
        out = self.runner.run(
            "BEGIN READ ONLY;\nSET LOCAL statement_timeout = '30s';\n"
            f"EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) {statement};\nROLLBACK;\n"
        )
        # Output contains BEGIN/SET/ROLLBACK command tags only with -At when echoing is on; pick the JSON line.
        start = out.find("[")
        if start < 0:
            raise SqlError(f"EXPLAIN produced no JSON: {out[:500]}")
        payload = json.loads(out[start:out.rfind("]") + 1])[0]
        return summarize_explain_plan(payload) | {"plan": payload}


def capture_explains(
    database: BenchDatabase,
    phase: str,
    queries: Sequence[Any],
    samples: Sequence[dict[str, str]],
    literals: dict[str, str],
) -> list[dict[str, Any]]:
    """Run every named query for every sample; failures are recorded, not hidden."""
    results: list[dict[str, Any]] = []
    for query in queries:
        for sample in samples:
            values = dict(literals)
            values["ip"] = quote_literal(sample["ip"])
            values["key_id"] = quote_literal(sample["key_id"])
            entry: dict[str, Any] = {"phase": phase, "name": query.name, "sample": sample["label"]}
            try:
                sql = query.sql.format_map(values)
                entry["sql"] = sql
                entry.update(database.explain(sql))
            except (SqlError, KeyError, ValueError) as exc:
                entry["error"] = str(exc)
            results.append(entry)
    return results
