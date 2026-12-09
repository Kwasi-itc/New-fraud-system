"""Bounded shared-PostgreSQL reads and decision-engine-owned worker writes.

See README for the cross-owner read contract. No tenant/business tables are
mutated. Every query and relationship includes tenant identity.
"""
from __future__ import annotations

from datetime import datetime, timedelta, timezone
from decimal import Decimal, localcontext
import json
import re
import time
from uuid import UUID, uuid4

from .config import cutoff, window
from .schema import canonical, digest, fingerprint
from .logging import NullLog, stage
from .budget import fit_bundle
from .review_bundle import annotate_expressions
from .rule_outcomes import LIMITATIONS as RULE_OUTCOME_LIMITATIONS, collect as collect_rule_outcomes


def json_default(value):
    if isinstance(value, (datetime, UUID)):
        return value.isoformat() if isinstance(value, datetime) else str(value)
    if isinstance(value, Decimal):
        return str(value)  # Preserve database numeric precision.
    raise TypeError(type(value).__name__)


class Busy(Exception):
    pass


class InactiveTenant(Exception):
    pass


class ModelCallsDisabled(Exception):
    """Model calls are not enabled for the tenant: AI Assist is opt-in, so a
    tenant without a core.adaptation_tenant_settings row, or with
    model_calls_enabled=false, is refused at claim. A manual or setup request
    is failed with failure_code model_calls_disabled; nothing is sent to a
    model provider. Collection-only runs make no model calls and may run."""
    code = "model_calls_disabled"


class ModelCallsDisabledDuringRun(RuntimeError):
    """Model calls were turned off after the claim; raised by the recheck
    immediately before each model call. The run and any request fail with
    model_calls_disabled before the attempt sends data."""
    code = "model_calls_disabled"


class Store:
    def __init__(self, dsn, config, tenant, log=None, trigger_source="cli", request_id=None):
        import psycopg
        from psycopg.rows import dict_row
        from psycopg.types.json import Jsonb
        self.Jsonb = Jsonb
        self.config, self.tenant = config, tenant
        self.request_id = request_id
        self.trigger_source = "manual" if request_id else trigger_source
        if self.trigger_source not in ("cli", "scheduled", "manual"):
            raise ValueError("invalid review trigger")
        self.checkpoint_advanced = False
        self.log = log or NullLog()
        self.token = str(uuid4())
        self.lease_seconds = max(120, config.sql_timeout_seconds * 4)
        self.conn = psycopg.connect(dsn, autocommit=True, row_factory=dict_row, application_name="fraud-adaptation-review",
                                   connect_timeout=10, options=f"-c statement_timeout={config.sql_timeout_seconds * 1000} -c lock_timeout=5000 -c timezone=UTC")
        self.run_id = None
        self.completion_status = None
        # 'review' (hourly/manual window review) or 'setup' (tenant setup
        # assistant); a setup request sets it during claim.
        self.mode = "review"
        self.setup_description = None
        self.allow_without_model = False

    def close(self):
        self.conn.close()

    def progress(self, event, fields):
        if not self.run_id or event.startswith(("query.", "lease.", "invocation.")):
            return
        allowed = {"attempt", "valid", "warning_count", "elapsed_seconds", "elapsed_ms", "kind", "observations_returned", "proposals_returned", "checkpoint_advanced", "provider", "error_code", "retry", "trimmed", "trimmed_rows", "payloads_omitted", "collected_bytes", "bundle_bytes", "max_bundle_bytes",
                   # Tenant setup attempts (setup_runner): kind, requested items, caps and per-item outcome counts.
                   "attempt_kind", "items_requested", "items_valid", "items_failing", "items_unverified", "items_dropped",
                   "definitions", "features", "rules", "truncated", "max_definitions", "max_features", "max_rules",
                   # Review attempts (runner): per-section counts and caps of the response being corrected.
                   "proposals", "observations", "proposals_failing", "observations_failing", "max_proposals",
                   "max_observations", "max_new_rules", "response_schema_version", "rendered", "canonical_only"}
        metadata = {k: v for k, v in fields.items() if k in allowed and isinstance(v, (str, int, float, bool))}
        # Progress failures are explicit. No prompts, paths or exception messages
        # enter browser-visible storage. Heartbeats coalesce into run metadata.
        changed=self.conn.execute("""UPDATE core.adaptation_runs SET stage=CASE WHEN %s LIKE 'process.%%' THEN stage ELSE %s END,stage_updated_at=clock_timestamp()
            WHERE tenant_id=%s AND id=%s AND (%s OR EXISTS(SELECT 1 FROM core.adaptation_state s
              WHERE s.tenant_id=%s AND s.lease_token=%s AND s.lease_until>clock_timestamp()))""",
            (event,event,self.tenant,self.run_id,self.completion_status=='completed' or self.completion_status=='collected',self.tenant,self.token)).rowcount
        if not changed: raise Busy('progress worker lease lost')
        if event != "process.progress":
            inserted=self.conn.execute("""INSERT INTO core.adaptation_run_events(tenant_id,run_id,event,metadata)
                SELECT %s,%s,%s,%s WHERE (SELECT count(*) FROM core.adaptation_run_events WHERE tenant_id=%s AND run_id=%s)<512""",
                (self.tenant, self.run_id, event, self.Jsonb(metadata), self.tenant, self.run_id)).rowcount
            if not inserted:
                self.conn.execute('UPDATE core.adaptation_runs SET events_compacted=true WHERE tenant_id=%s AND id=%s',(self.tenant,self.run_id))

    def claim(self, start_at=None):
        self.completion_status = None
        self.checkpoint_advanced = False
        self.log.emit("lease.claim.started")
        with self.conn.transaction():
            tenant = self.conn.execute("SELECT status FROM core.tenants WHERE id=%s", (self.tenant,)).fetchone()
            if tenant is None:
                raise ValueError("tenant unavailable")
            if tenant['status'] != 'active':
                raise InactiveTenant("tenant is not active")
            disabled = self._model_calls_disabled()
            if disabled and self.request_id:
                self.conn.execute("""UPDATE core.adaptation_run_requests SET status='failed',failure_code='model_calls_disabled',finished_at=clock_timestamp()
                    WHERE tenant_id=%s AND id=%s AND status='queued'""", (self.tenant, self.request_id))
        # Collection-only invocations send nothing to a provider and may run.
        if disabled and (self.request_id or not self.allow_without_model):
            self.log.emit("lease.claim.model_calls_disabled")
            raise ModelCallsDisabled("model calls are disabled for this tenant")
        with self.conn.transaction():
            self.conn.execute("INSERT INTO core.adaptation_state(tenant_id) VALUES(%s) ON CONFLICT DO NOTHING", (self.tenant,))
            state = self.conn.execute("""
                UPDATE core.adaptation_state SET lease_token=%s, lease_until=clock_timestamp()+%s*interval '1 second'
                WHERE tenant_id=%s AND (lease_until IS NULL OR lease_until<clock_timestamp())
                RETURNING last_completed_end, clock_timestamp() AS now
            """, (self.token, self.lease_seconds, self.tenant)).fetchone()
            if state is None:
                raise Busy("another reviewer holds this tenant's lease")
            # Recover expired work before checking the normal checkpoint. Manual
            # requests are terminal on worker loss; a new human request can retry.
            self.conn.execute("""UPDATE core.adaptation_run_requests q SET status='failed',failure_code='lease_expired',finished_at=clock_timestamp()
                WHERE q.tenant_id=%s AND q.status='running' AND EXISTS(SELECT 1 FROM core.adaptation_runs r
                  WHERE r.tenant_id=q.tenant_id AND r.id=q.run_id AND r.status='running')""", (self.tenant,))
            self.conn.execute("UPDATE core.adaptation_runs SET status='failed',safe_failure_code='lease_expired',error='worker lease expired',updated_at=clock_timestamp() WHERE tenant_id=%s AND status='running'", (self.tenant,))
            if self.request_id:
                request = self.conn.execute("SELECT status,created_at,window_start,window_end,mode,setup_description FROM core.adaptation_run_requests WHERE tenant_id=%s AND id=%s FOR UPDATE", (self.tenant,self.request_id)).fetchone()
                if request is None or request['status'] != 'queued':
                    period = None
                elif request['mode'] == 'setup':
                    # The setup sample window: the last setup_sample_days
                    # complete hours before the request, per ingestion delay.
                    self.mode, self.setup_description = 'setup', request['setup_description']
                    end = cutoff(request['created_at'], self.config.ingestion_delay_minutes)
                    period = (end - timedelta(days=self.config.setup_sample_days), end)
                elif request['window_start'] is not None:
                    # Explicit ranges wait for ingestion readiness, then retain
                    # exactly the requested bounds regardless of queue delay.
                    period = (request['window_start'],request['window_end']) if request['window_end'] <= cutoff(state['now'],self.config.ingestion_delay_minutes) else None
                else:
                    end = cutoff(request['created_at'], self.config.ingestion_delay_minutes)
                    period = (end-timedelta(hours=1), end)
            else:
                period = window(state["now"], state["last_completed_end"] or start_at, self.config.ingestion_delay_minutes)
            if period is None:
                self.conn.execute("UPDATE core.adaptation_state SET lease_token=NULL,lease_until=NULL WHERE tenant_id=%s AND lease_token=%s", (self.tenant, self.token))
                return None
            self.start, self.end = period
            # A historical manual window must still consider human feedback
            # available when it was requested, including later rejections.
            self.feedback_end = request['created_at'] if self.request_id else self.end
            self.run_id = str(uuid4())
            self.conn.execute("INSERT INTO core.adaptation_runs(tenant_id,id,window_start,window_end,status,trigger_source,request_id,mode) VALUES(%s,%s,%s,%s,'running',%s,%s,%s)", (self.tenant, self.run_id, self.start, self.end,self.trigger_source,self.request_id,self.mode))
            if self.request_id:
                self.conn.execute("UPDATE core.adaptation_run_requests SET status='running',run_id=%s,started_at=clock_timestamp() WHERE tenant_id=%s AND id=%s",(self.run_id,self.tenant,self.request_id))
        return self.start, self.end

    def _model_calls_disabled(self):
        # Opt-in (migration 000056): only an explicit enabled row allows model
        # calls; no row means disabled.
        row = self.conn.execute("SELECT model_calls_enabled FROM core.adaptation_tenant_settings WHERE tenant_id=%s", (self.tenant,)).fetchone()
        return row is None or not row["model_calls_enabled"]

    def model_calls_allowed(self):
        """Rechecked immediately before each model call."""
        return not self._model_calls_disabled()

    def renew(self):
        changed = self.conn.execute("""
            UPDATE core.adaptation_state SET lease_until=clock_timestamp()+%s*interval '1 second'
            WHERE tenant_id=%s AND lease_token=%s AND lease_until>clock_timestamp()
        """, (self.lease_seconds, self.tenant, self.token)).rowcount
        if changed != 1:
            raise Busy("reviewer lease was lost")

    def rows(self, query, params, limit=None):
        self.renew()
        limit = self.config.metadata_limit if limit is None else limit
        match = re.search(r"\bFROM\s+([a-z_]+\.[a-z_]+)", query, re.I)
        with stage(self.log, "query", relation=match.group(1) if match else "derived", row_limit=limit) as details:
            with self.conn.cursor() as cursor:
                cursor.execute(query, params)
                value = cursor.fetchmany(limit + 1)
            details["row_count"] = len(value)
            details["limit_exceeded"] = len(value) > limit
        if len(value) > limit:
            raise ValueError("evidence query exceeded configured limit; narrow scope or raise the explicit budget")
        return json.loads(json.dumps(value, default=json_default))

    def _summary(self, hour):
        started = time.monotonic()
        self.log.emit("hourly_summary.started", hour=hour.isoformat())
        params = (self.tenant, hour, hour + timedelta(hours=1))
        c = self.config.metadata_limit + 1
        ingestion = self.rows("""
            SELECT 'events' AS record_kind, object_type,mode,status,count(*) AS count,count(DISTINCT object_id) AS distinct_objects
            FROM core_ingestion.ingestion_audit WHERE tenant_id=%s AND created_at>=%s AND created_at<%s
            GROUP BY object_type,mode,status ORDER BY object_type,mode,status LIMIT %s
        """, (*params, c))
        numeric = self.rows("""
            SELECT 'numeric_observations' AS record_kind,a.object_type,a.mode,k.key AS field,
                CASE WHEN jsonb_exists(coalesce(%s::jsonb->a.object_type,'[]'::jsonb),'currency') THEN a.payload->>'currency' END AS currency,
                count(*) AS count,sum((k.value#>>'{}')::numeric)::text AS numeric_sum,
                min((k.value#>>'{}')::numeric)::text AS numeric_min,max((k.value#>>'{}')::numeric)::text AS numeric_max
            FROM core_ingestion.ingestion_audit a CROSS JOIN LATERAL jsonb_each(a.payload) k
            WHERE a.tenant_id=%s AND a.created_at>=%s AND a.created_at<%s AND a.status='succeeded'
              AND jsonb_typeof(k.value)='number' AND jsonb_exists(coalesce(%s::jsonb->a.object_type,'[]'::jsonb),k.key)
            GROUP BY a.object_type,a.mode,k.key,currency ORDER BY a.object_type,a.mode,k.key,currency LIMIT %s
        """, (canonical(self.config.evidence_fields), *params, canonical(self.config.evidence_fields), c))
        decisions = self.rows("""
            SELECT scenario_id::text,scenario_iteration_id::text,object_type,outcome,count(*) AS count,sum(score)::text AS score_sum
            FROM core.decisions WHERE tenant_id=%s AND created_at>=%s AND created_at<%s
            GROUP BY scenario_id,scenario_iteration_id,object_type,outcome ORDER BY scenario_id,scenario_iteration_id,object_type,outcome LIMIT %s
        """, (*params, c))
        rules = self.rows("""
            SELECT d.scenario_id::text,d.scenario_iteration_id::text,r.rule_id::text,r.outcome,count(*) AS count
            FROM core.decisions d JOIN core.rule_executions r ON r.decision_id=d.id
            WHERE d.tenant_id=%s AND d.created_at>=%s AND d.created_at<%s
            GROUP BY d.scenario_id,d.scenario_iteration_id,r.rule_id,r.outcome
            ORDER BY d.scenario_id,d.scenario_iteration_id,r.rule_id,r.outcome LIMIT %s
        """, (*params, c))
        reviews = self.rows("""
            SELECT status,count(*) AS count FROM core.investigator_reviews
            WHERE tenant_id=%s AND created_at>=%s AND created_at<%s GROUP BY status ORDER BY status LIMIT %s
        """, (*params, c))
        self.renew()
        with self.conn.transaction():
            self._lock_lease()
            for source, data in (("ingestion", ingestion + numeric), ("decisions", decisions), ("rules", rules), ("investigator_reviews", reviews)):
                self.conn.execute("""
                    INSERT INTO core.adaptation_hourly_summaries(tenant_id,source,hour,summary) VALUES(%s,%s,%s,%s)
                    ON CONFLICT(tenant_id,source,hour) DO UPDATE SET summary=excluded.summary,computed_at=clock_timestamp()
                """, (self.tenant, source, hour, self.Jsonb(data)))
        self.log.emit("hourly_summary.completed", hour=hour.isoformat(), elapsed_ms=round((time.monotonic()-started)*1000, 2),
                      ingestion_events=sum(r["count"] for r in ingestion), decisions=sum(r["count"] for r in decisions),
                      rule_executions=sum(r["count"] for r in rules), investigator_reviews=sum(r["count"] for r in reviews))

    def _lock_lease(self):
        if self.conn.execute("SELECT 1 FROM core.adaptation_state WHERE tenant_id=%s AND lease_token=%s AND lease_until>clock_timestamp() FOR UPDATE", (self.tenant, self.token)).fetchone() is None:
            raise Busy("reviewer lease was lost")

    def collect(self, contract):
        scan_start = self.start - timedelta(hours=self.config.overlap_hours)
        # Recompute overlapping buckets, replacing rather than adding counts.
        hour = scan_start
        while hour < self.end:
            self._summary(hour)
            hour += timedelta(hours=1)
        analysis_start = self.end - timedelta(days=self.config.analysis_days)
        baseline_start = analysis_start - timedelta(days=self.config.baseline_days)
        self.renew()
        # Server-side cursor bounds memory even when historical buckets have
        # many dimensions. No application rows are locked during this read.
        with self.conn.transaction():
            self.conn.execute("SET TRANSACTION READ ONLY")
            with self.conn.cursor(name="adaptation_history") as cursor:
                cursor.itersize = 16
                cursor.execute("""
                    SELECT source,hour,summary FROM core.adaptation_hourly_summaries
                    WHERE tenant_id=%s AND hour>=%s AND hour<%s ORDER BY hour,source
                """, (self.tenant, baseline_start, self.end))
                statistics = history_statistics(cursor, analysis_start, self.config.metadata_limit)
        metadata_limit = self.config.metadata_limit + 1
        active = self.rows("""
            SELECT s.id::text,s.name,s.description,s.trigger_object_type,s.live_iteration_id::text,
                i.trigger_formula,i.score_review_threshold,i.score_block_and_review_threshold,i.score_decline_threshold,i.schedule,i.evaluation_semantics
            FROM core.scenarios s JOIN core.scenario_iterations i ON i.id=s.live_iteration_id AND i.tenant_id=s.tenant_id
            WHERE s.tenant_id=%s ORDER BY s.id LIMIT %s
        """, (self.tenant, metadata_limit))
        rules = self.rows("""
            SELECT r.id::text,r.iteration_id::text,r.name,r.description,r.formula,r.score_modifier,r.stable_rule_id,r.display_order
            FROM core.rules r JOIN core.scenarios s ON s.live_iteration_id=r.iteration_id AND s.tenant_id=r.tenant_id
            WHERE r.tenant_id=%s ORDER BY r.iteration_id,r.display_order,r.id LIMIT %s
        """, (self.tenant, metadata_limit))
        # Four fixed, indexed outcome slices; no per-transaction detail calls.
        examples = []
        per_outcome = max(1, self.config.sample_limit // 4)
        for outcome in ("approve", "review", "block_and_review", "decline"):
            examples += self.rows("""
                SELECT id::text,object_id,object_type,scenario_id::text,scenario_iteration_id::text,outcome,score,created_at,
                    octet_length(request_body::text)>65536 AS payload_omitted,
                    CASE WHEN octet_length(request_body::text)<=65536 THEN request_body ELSE '{}'::jsonb END AS request_body
                FROM core.decisions WHERE tenant_id=%s AND created_at>=%s AND created_at<%s AND outcome=%s
                ORDER BY created_at DESC,id DESC LIMIT %s
            """, (self.tenant, scan_start, self.end, outcome, per_outcome), per_outcome)
        for row in examples:
            body = row.pop("request_body")
            fields = body.get("fields", {})
            row["model_revision"] = body.get("model_revision")
            row["request_body_available"] = "fields" in body
            row["fields"] = {key: value for key, value in fields.items() if key in self.config.evidence_fields.get(row["object_type"], [])}
            row["evidence_id"] = "decision:" + row["id"]
        ingestion = self.rows("""
            SELECT id::text,object_id,object_type,mode,revision_id,created_at,
                octet_length(payload::text)>65536 AS payload_omitted,
                CASE WHEN octet_length(payload::text)<=65536 THEN payload ELSE '{}'::jsonb END AS fields
            FROM core_ingestion.ingestion_audit WHERE tenant_id=%s AND created_at>=%s AND created_at<%s AND status='succeeded'
            ORDER BY created_at DESC,id DESC LIMIT %s
        """, (self.tenant, scan_start, self.end, self.config.sample_limit), self.config.sample_limit)
        for row in ingestion:
            row["fields"] = {key: value for key, value in row["fields"].items() if key in self.config.evidence_fields.get(row["object_type"], [])}
            row["evidence_id"] = "ingestion:" + row["id"]
        ids = [row["id"] for row in examples]
        # Sampled decisions x rules per scenario can exceed metadata_limit.
        # Matched, skipped and errored results come before no_hit ones, so a
        # truncated read drops the least informative rows first; truncation is
        # recorded like the history sections instead of failing the run.
        executions = self.rows("""
            SELECT r.id::text,r.decision_id::text,r.rule_id::text,r.rule_name,r.outcome,r.score_modifier,coalesce(r.skip_reason,'') AS skip_reason
            FROM core.rule_executions r JOIN core.decisions d ON d.id=r.decision_id
            WHERE d.tenant_id=%s AND d.id=ANY(%s::uuid[]) ORDER BY r.outcome='no_hit',r.decision_id,r.id LIMIT %s
        """, (self.tenant, ids, metadata_limit), metadata_limit) if ids else []
        executions_truncated = len(executions) > self.config.metadata_limit
        executions = sorted(executions[:self.config.metadata_limit], key=lambda row: (row["decision_id"], row["id"]))
        iterations = self.rows("""
            SELECT i.id::text,i.scenario_id::text,i.version,i.trigger_formula,i.score_review_threshold,
              i.score_block_and_review_threshold,i.score_decline_threshold,i.evaluation_semantics
            FROM core.scenario_iterations i WHERE i.tenant_id=%s AND i.id=ANY(%s::uuid[]) ORDER BY i.id LIMIT %s
        """, (self.tenant, list({r["scenario_iteration_id"] for r in examples}), metadata_limit)) if examples else []
        historical_rules = self.rows("""
            SELECT id::text,iteration_id::text,name,formula,score_modifier,stable_rule_id FROM core.rules
            WHERE tenant_id=%s AND iteration_id=ANY(%s::uuid[]) ORDER BY iteration_id,display_order,id LIMIT %s
        """, (self.tenant, [r["id"] for r in iterations], metadata_limit)) if iterations else []
        reviews = self.rows("""
            SELECT event_id::text AS id,resource_id,status,findings,created_at FROM core.investigator_reviews
            WHERE tenant_id=%s AND created_at>=%s AND created_at<%s ORDER BY created_at DESC,event_id DESC LIMIT %s
        """, (self.tenant, scan_start, self.end, self.config.history_limit + 1), self.config.history_limit + 1)
        feedback = self.rows("""
            SELECT id::text,proposal_id::text,revision,action,reason_code,explanation,created_at FROM core.adaptation_feedback
            WHERE tenant_id=%s AND created_at<%s ORDER BY created_at DESC,id DESC LIMIT %s
        """, (self.tenant, self.feedback_end, self.config.history_limit + 1), self.config.history_limit + 1)
        prior = self.rows("""
            SELECT p.id::text,p.status,r.revision,r.content FROM core.adaptation_proposals p
            JOIN LATERAL (SELECT revision,content FROM core.adaptation_proposal_revisions
                WHERE tenant_id=p.tenant_id AND proposal_id=p.id ORDER BY revision DESC LIMIT 1) r ON true
            WHERE p.tenant_id=%s ORDER BY p.created_at DESC,p.id DESC LIMIT %s
        """, (self.tenant, self.config.history_limit + 1), self.config.history_limit + 1)
        # Detection signals of statistical monitors (decision-engine Phase 6),
        # bounded by history_limit through the (tenant_id, updated_at DESC, id
        # DESC) index and reconstructed as of the window end, the same rules
        # as decision-engine's case evidence route (README "Monitors"): a
        # signal not resolved by then is open, its current values come from
        # the latest observation ending by then and its breach count, peak and
        # last breach from the breached observations ending by then, using an
        # observation's first values when a late-data revision changed it
        # afterwards. Two probes of monitor_signal_observations_signal_idx per
        # signal. summary, evidence and case_id are the latest values.
        monitor_signals = self.rows("""
            WITH sig AS (
                SELECT s.*, m.name AS monitor_name, m.kind AS monitor_kind, %s::timestamptz AS as_of
                FROM core.monitor_signals s JOIN core.monitors m ON m.tenant_id=s.tenant_id AND m.id=s.monitor_id
                WHERE s.tenant_id=%s AND s.updated_at>=%s AND s.opened_at<%s AND s.kind='detection'
                ORDER BY s.updated_at DESC,s.id DESC LIMIT %s)
            SELECT sig.id::text,sig.monitor_id::text,sig.monitor_name,sig.monitor_kind,sig.code,sig.group_key,
                CASE WHEN r.done THEN sig.state ELSE 'open' END AS state,sig.severity,sig.first_window_start,
                CASE WHEN r.done OR l.window_end IS NULL THEN sig.last_window_end ELSE l.window_end END AS last_window_end,
                CASE WHEN r.done THEN sig.windows_breached ELSE b.n END AS windows_breached,
                CASE WHEN r.done OR l.window_end IS NULL THEN sig.observed ELSE l.observed END AS observed,
                CASE WHEN r.done OR l.window_end IS NULL THEN sig.expected ELSE l.expected END AS expected,
                CASE WHEN r.done OR l.window_end IS NULL THEN sig.statistic ELSE l.statistic END AS statistic,
                CASE WHEN r.done OR l.window_end IS NULL THEN sig.threshold ELSE l.threshold END AS threshold,
                CASE WHEN r.done THEN sig.peak_observed ELSE b.peak END AS peak_observed,
                CASE WHEN r.done THEN sig.last_breach_window_end ELSE b.last_breach END AS last_breach_window_end,
                coalesce(sig.detail->>'summary','') AS summary,sig.detail AS evidence,sig.case_id::text,sig.opened_at,
                least(sig.updated_at, sig.as_of) AS updated_at,
                CASE WHEN r.done THEN sig.resolved_at END AS resolved_at,CASE WHEN r.done THEN sig.resolution END AS resolution,
                sig.as_of
            FROM sig
            CROSS JOIN LATERAL (SELECT sig.resolved_at IS NOT NULL AND sig.resolved_at<=sig.as_of AS done) r
            LEFT JOIN LATERAL (
                SELECT o.window_end,
                    CASE WHEN o.revised_at>sig.as_of THEN o.original_observed ELSE o.observed END AS observed,
                    CASE WHEN o.revised_at>sig.as_of THEN o.original_expected ELSE o.expected END AS expected,
                    CASE WHEN o.revised_at>sig.as_of THEN o.original_statistic ELSE o.statistic END AS statistic,
                    CASE WHEN o.revised_at>sig.as_of THEN o.original_threshold ELSE o.threshold END AS threshold
                FROM core.monitor_signal_observations o
                WHERE o.tenant_id=sig.tenant_id AND o.signal_id=sig.id AND o.window_end<=sig.as_of
                  AND (o.revised_at IS NULL OR o.revised_at<=sig.as_of OR o.original_breached IS NOT NULL)
                ORDER BY o.window_start DESC LIMIT 1) l ON true
            CROSS JOIN LATERAL (
                SELECT count(*)::int AS n,max(v.observed) AS peak,max(o.window_end) AS last_breach
                FROM core.monitor_signal_observations o
                CROSS JOIN LATERAL (SELECT CASE WHEN o.revised_at>sig.as_of THEN o.original_breached ELSE o.breached END AS breached,
                    CASE WHEN o.revised_at>sig.as_of THEN o.original_observed ELSE o.observed END AS observed) v
                WHERE o.tenant_id=sig.tenant_id AND o.signal_id=sig.id AND o.window_end<=sig.as_of AND v.breached) b
            ORDER BY sig.updated_at DESC,sig.id DESC
        """, (self.end, self.tenant, scan_start, self.end, self.config.history_limit + 1), self.config.history_limit + 1)
        for row in monitor_signals:
            row["evidence_id"] = "monitor_signal:" + row["id"]
        # Investigator-labelled rule outcomes over the analysis period, from the
        # decision-engine rule performance read models (rule_outcomes.py).
        rule_outcomes, rule_outcomes_truncated = collect_rule_outcomes(self, analysis_start, self.end)
        history_truncated = {"reviews": len(reviews) > self.config.history_limit, "feedback": len(feedback) > self.config.history_limit, "prior_proposals": len(prior) > self.config.history_limit,
                             "monitor_signals": len(monitor_signals) > self.config.history_limit, "rule_executions": executions_truncated,
                             "rule_outcomes": rule_outcomes_truncated}
        requests = self.rows("""
            SELECT f.id::text AS feedback_id,f.proposal_id::text,f.revision,f.action,f.reason_code,f.explanation,f.created_at,r.content
            FROM core.adaptation_feedback f JOIN core.adaptation_proposals p ON p.tenant_id=f.tenant_id AND p.id=f.proposal_id
            JOIN core.adaptation_proposal_revisions r ON r.tenant_id=f.tenant_id AND r.proposal_id=f.proposal_id AND r.revision=f.revision
            WHERE f.tenant_id=%s AND f.action='request_revision' AND p.status='revision_requested' AND f.created_at<%s
              AND NOT EXISTS(SELECT 1 FROM core.adaptation_revision_outcomes o WHERE o.tenant_id=f.tenant_id AND o.feedback_id=f.id)
            ORDER BY f.created_at,f.id LIMIT %s
        """, (self.tenant,self.feedback_end,self.config.history_limit),self.config.history_limit)
        priority = [{k: v for k, v in row.items() if k != 'content'} | {'id': row['feedback_id']} for row in requests]
        feedback = priority + [row for row in feedback if row['id'] not in {r['id'] for r in priority}]
        history_truncated['feedback'] = len(feedback)>self.config.history_limit
        bundle = {
            "contract_version": 4, "response_schema_version": 5, "tenant_id": self.tenant, "run_id": self.run_id,
            "revision_requests": requests,
            "scoring_policy": self.config.scoring_policy,
            "window": {"from": self.start.isoformat(), "to": self.end.isoformat(), "collection_from": scan_start.isoformat(), "feedback_as_of": self.feedback_end.isoformat()},
            "contract": contract, "active_scenarios": active, "active_rules": rules,
            "historical_iterations": iterations, "historical_rules": historical_rules,
            "decisions": examples, "ingestion_examples": ingestion, "rule_executions": executions,
            "investigator_reviews": reviews[:self.config.history_limit], "monitor_signals": monitor_signals[:self.config.history_limit], "feedback": feedback[:self.config.history_limit], "prior_proposals": prior[:self.config.history_limit],
            "statistics": statistics, "rule_outcomes": rule_outcomes,
            "coverage": {"analysis_from": analysis_start.isoformat(), "baseline_from": baseline_start.isoformat(),
                         "expected_history_hours": (self.config.analysis_days + self.config.baseline_days)*24,
                         "available_history_hours": len({r["hour"] for r in statistics["hourly_totals"]}), "history_truncated": history_truncated,
                         "sampling": "most recent successful ingestions; most recent decisions per outcome; counts include all rows in summary buckets",
                         "limitations": ["No historical context before collected summary buckets; missing buckets are unknown, not zero.",
                             "Overlapping collection windows are intentional; summary buckets are replaced, never added twice.",
                             "Ingestion events and numeric observations include updates/PATCH; sums are not settled transaction volume.",
                             "Per-hour distinct object counts are not additive across hours or groups.",
                             "No decision does not prove evaluation returned false. Machine outcomes are not fraud labels.",
                             "Only allowlisted payload fields are included; evaluation value trees are omitted.",
                             "Raw evidence is a recency-biased sample, not a population or historical replay.",
                             "Late commits older than the configured overlap require reconciliation.",
                             "Monitor signals are detections of statistical monitors (thresholds and seasonal change points over aggregates), not fraud labels; state, values, breach counts and peak are as of the window end (as_of), while summary, evidence and case_id are the latest values.",
                             *RULE_OUTCOME_LIMITATIONS]},
        }
        # Make bounded historical feedback context complete for referenced proposals.
        missing = list({r["proposal_id"] for r in bundle["feedback"]} - {r["id"] for r in bundle["prior_proposals"]})
        if missing:
            bundle["feedback_proposals"] = self.rows("""
                SELECT r.proposal_id::text,r.revision,r.content FROM core.adaptation_proposal_revisions r
                WHERE r.tenant_id=%s AND EXISTS(SELECT 1 FROM core.adaptation_feedback f
                    WHERE f.tenant_id=r.tenant_id AND f.proposal_id=r.proposal_id AND f.revision=r.revision AND f.id=ANY(%s::uuid[]))
                ORDER BY r.proposal_id,r.revision LIMIT %s
            """, (self.tenant, [r["id"] for r in bundle["feedback"] if r["proposal_id"] in missing], metadata_limit))
        for index, row in enumerate(bundle["statistics"]["groups"]):
            row["evidence_id"] = "statistic:" + digest(row)
        # Existing expressions also in the compact text the model writes
        # (review_bundle.py); added before the byte budget so it is counted.
        expressions = annotate_expressions(bundle)
        self.log.emit("evidence.expressions", rendered=expressions["rendered"], canonical_only=expressions["canonical_only"])
        # Row limits do not bound bytes; trim lowest-priority content to the
        # byte budget and record what was trimmed (budget.py). This also
        # computes evidence_ids from the rows that remain.
        bundle, budget = fit_bundle(bundle, self.config.max_bundle_bytes)
        trimmed_rows = sum(row["collected"] - row["kept"] for row in budget["sections"])
        self.log.emit("evidence.budget", trimmed=budget["trimmed"], trimmed_rows=trimmed_rows,
                      payloads_omitted=sum(row["rows"] for row in budget["payloads_omitted"]),
                      collected_bytes=budget["collected_bytes"], bundle_bytes=len(canonical(bundle).encode()),
                      max_bundle_bytes=self.config.max_bundle_bytes)
        self.renew()
        self.conn.execute("UPDATE core.adaptation_runs SET evidence=%s,updated_at=clock_timestamp() WHERE tenant_id=%s AND id=%s", (self.Jsonb(bundle), self.tenant, self.run_id))
        return bundle

    def attempt(self, number, response, validation, generator=None):
        self.renew()
        with self.conn.transaction():
            self._lock_lease()
            self.conn.execute("INSERT INTO core.adaptation_attempts(tenant_id,run_id,attempt,response,validation,generator) VALUES(%s,%s,%s,%s,%s,%s)", (self.tenant, self.run_id, number, self.Jsonb(response), self.Jsonb(validation), self.Jsonb(generator) if generator is not None else None))

    def finish(self, response, validations, collected=False, generator=None):
        inserted_count, duplicate_count = 0, 0
        proposal_occurrences = []
        self.renew()
        with self.conn.transaction():
            self._lock_lease()
            # Current live pointers must still match the evidence baseline.
            for proposal in response.get("proposals", []):
                if proposal["kind"] == "revise_scenario":
                    current = self.conn.execute("SELECT live_iteration_id FROM core.scenarios WHERE tenant_id=%s AND id=%s FOR SHARE", (self.tenant, proposal["scenario_id"])).fetchone()
                    if current is None or str(current["live_iteration_id"]) != proposal["baseline_iteration_id"]:
                        raise ValueError("scenario baseline changed during review")
            occurrences = []
            for position, (proposal, validation) in enumerate(zip(response.get("proposals", []), validations, strict=True)):
                proposal_id = str(uuid4())
                inserted = self.conn.execute("""
                    INSERT INTO core.adaptation_proposals(tenant_id,id,run_id,fingerprint) VALUES(%s,%s,%s,%s)
                    ON CONFLICT(tenant_id,fingerprint) DO NOTHING RETURNING id
                """, (self.tenant, proposal_id, self.run_id, fingerprint(proposal))).fetchone()
                if inserted:
                    inserted_count += 1
                    self.conn.execute("INSERT INTO core.adaptation_proposal_revisions(tenant_id,proposal_id,revision,content,validation,generator_provider,generator_model) VALUES(%s,%s,1,%s,%s,%s,%s)", (self.tenant, proposal_id, self.Jsonb(proposal), self.Jsonb(validation), (generator or {}).get("provider"), (generator or {}).get("model")))
                else:
                    duplicate_count += 1
                    proposal_id = str(self.conn.execute("SELECT id FROM core.adaptation_proposals WHERE tenant_id=%s AND fingerprint=%s", (self.tenant, fingerprint(proposal))).fetchone()['id'])
                self.conn.execute("INSERT INTO core.adaptation_run_proposals(tenant_id,run_id,position,proposal_id,revision,duplicate,observation_ids) VALUES(%s,%s,%s,%s,1,%s,%s)", (self.tenant,self.run_id,position,proposal_id,not bool(inserted),self.Jsonb(proposal.get('observation_ids',[]))))
                occurrences.append((proposal_id,not bool(inserted)))
                proposal_occurrences.append({"position": position, "proposal_id": proposal_id, "revision": 1,
                                             "duplicate": not bool(inserted), "observation_ids": proposal.get("observation_ids", [])})
            for outcome in response.get('revision_responses', []):
                feedback_id=outcome['feedback_id']
                target=self.conn.execute("SELECT proposal_id FROM core.adaptation_feedback WHERE tenant_id=%s AND id=%s AND action='request_revision'",(self.tenant,feedback_id)).fetchone()
                if not target: raise ValueError('revision feedback unavailable')
                proposed=None
                kind='no_change'
                if outcome['proposal_index'] is not None:
                    proposed,duplicate=occurrences[outcome['proposal_index']]
                    kind='duplicate' if duplicate else 'new_proposal'
                    if not duplicate:
                        self.conn.execute("INSERT INTO core.adaptation_proposal_lineage(tenant_id,proposal_id,parent_proposal_id,feedback_id) VALUES(%s,%s,%s,%s)",(self.tenant,proposed,target['proposal_id'],feedback_id))
                self.conn.execute("INSERT INTO core.adaptation_revision_outcomes(tenant_id,feedback_id,run_id,outcome,explanation,proposal_id) VALUES(%s,%s,%s,%s,%s,%s)",(self.tenant,feedback_id,self.run_id,kind,outcome['explanation'],proposed))
            self.conn.execute("UPDATE core.adaptation_runs SET status=%s,result=%s,updated_at=clock_timestamp() WHERE tenant_id=%s AND id=%s", ("collected" if collected else "completed", self.Jsonb(response), self.tenant, self.run_id))
            if self.request_id:
                changed=self.conn.execute("UPDATE core.adaptation_run_requests SET status='completed',finished_at=clock_timestamp() WHERE tenant_id=%s AND id=%s AND run_id=%s AND status='running'",(self.tenant,self.request_id,self.run_id)).rowcount
                if changed != 1: raise ValueError('manual request no longer owns this run')
            self.conn.execute("""
                UPDATE core.adaptation_state SET last_completed_end=CASE WHEN %s THEN last_completed_end ELSE %s END,
                    lease_token=NULL,lease_until=NULL WHERE tenant_id=%s AND lease_token=%s
            """, (collected or bool(self.request_id), self.end, self.tenant, self.token))
        self.completion_status = "collected" if collected else "completed"
        self.checkpoint_advanced = not collected and not self.request_id
        return {"proposals_inserted": inserted_count, "duplicates_suppressed": duplicate_count, "checkpoint_advanced": bool(self.checkpoint_advanced),
                "trigger_source":self.trigger_source,"request_id":self.request_id,
                "proposal_occurrences": proposal_occurrences}

    def fail(self, message, invalid=False, code=None):
        # `code` is a safe, browser-visible failure code (provider error codes).
        code = code or ("validation_failed" if invalid else "runtime_failure")
        with self.conn.transaction():
            self._lock_lease()
            self.conn.execute("UPDATE core.adaptation_runs SET status=%s,safe_failure_code=%s,error=%s,updated_at=clock_timestamp() WHERE tenant_id=%s AND id=%s", ("validation_failed" if invalid else "failed", code, message[:2000], self.tenant, self.run_id))
            if self.request_id:
                self.conn.execute("UPDATE core.adaptation_run_requests SET status='failed',failure_code=%s,finished_at=clock_timestamp() WHERE tenant_id=%s AND id=%s AND run_id=%s AND status='running'",(code,self.tenant,self.request_id,self.run_id))
            self.conn.execute("UPDATE core.adaptation_state SET lease_token=NULL,lease_until=NULL WHERE tenant_id=%s AND lease_token=%s", (self.tenant, self.token))


def history_statistics(rows, analysis_start, max_groups=10000):
    groups, totals = {}, []
    excluded = {"count", "distinct_objects", "score_sum", "numeric_sum", "numeric_min", "numeric_max"}
    for row in rows:
        stamp = datetime.fromisoformat(row["hour"]) if isinstance(row["hour"], str) else row["hour"]
        period = "analysis" if stamp >= analysis_start else "baseline"
        total = 0
        for value in row["summary"]:
            dims = {key: val for key, val in value.items() if key not in excluded}
            key = canonical([period, row["source"], dims])
            target = groups.setdefault(key, {"period": period, "source": row["source"], **dims, "count": 0})
            if len(groups) > max_groups:
                raise ValueError("historical summary dimensions exceed metadata_limit")
            target["count"] += value["count"]
            if value.get("record_kind") != "numeric_observations":
                total += value["count"]
            for metric in ("score_sum", "numeric_sum"):
                if metric in value:
                    left, right = Decimal(target.get(metric, "0")), Decimal(value[metric])
                    with localcontext() as context:
                        context.prec = max(28, max(left.adjusted(), right.adjusted()) - min(left.as_tuple().exponent, right.as_tuple().exponent) + 3)
                        target[metric] = str(left + right)
            for metric, compare in (("numeric_min", min), ("numeric_max", max)):
                if metric in value:
                    target[metric] = str(compare(Decimal(target.get(metric, value[metric])), Decimal(value[metric])))
        totals.append({"source": row["source"], "hour": stamp.isoformat(), "count": total})
    return {"groups": list(groups.values()), "hourly_totals": totals}
