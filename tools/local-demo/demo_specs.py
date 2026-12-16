"""What the demo creates for its two tenants: data models, statistical definitions, scenarios and
rules, workflows, anomaly feature sets and monitors. Pure data (no I/O).

Identifiers are neutral (slugs `wallet-api` and `disbursements`); display names come from the
git-ignored .local/demo-open/demo.env. All merchants, clients, people, wallets and IPs are synthetic
(IPs from the documentation ranges 192.0.2.0/24, 198.51.100.0/24 and 203.0.113.0/24).
"""

from __future__ import annotations

from dataclasses import dataclass, field
from typing import Any

# --- AST helpers (the node shapes the rule editor and the bench harness use) -------------------


def const(value: Any) -> dict[str, Any]:
    return {"constant": value}


def ref(name: str) -> dict[str, Any]:
    return {"function": "field_ref", "named_children": {"field": const(name)}}


def fn(name: str, *children: dict[str, Any], **named: dict[str, Any]) -> dict[str, Any]:
    node: dict[str, Any] = {"function": name}
    if children:
        node["children"] = list(children)
    if named:
        node["named_children"] = named
    return node


def and_(*children: dict[str, Any]) -> dict[str, Any]:
    return fn("and", *children)


def or_(*children: dict[str, Any]) -> dict[str, Any]:
    return fn("or", *children)


def gte(left: dict[str, Any], right: Any) -> dict[str, Any]:
    return fn("gte", left, right if isinstance(right, dict) else const(right))


def lte(left: dict[str, Any], right: Any) -> dict[str, Any]:
    return fn("lte", left, right if isinstance(right, dict) else const(right))


def eq(left: dict[str, Any], right: Any) -> dict[str, Any]:
    return fn("eq", left, right if isinstance(right, dict) else const(right))


def filt(table: str, field_name: str, operator: str, value: dict[str, Any]) -> dict[str, Any]:
    return fn("Filter", tableName=const(table), fieldName=const(field_name), operator=const(operator), value=value)


def within(table: str, time_field: str, duration: str) -> tuple[dict[str, Any], dict[str, Any]]:
    """Filters for records in the `duration` up to and including the trigger record's own time.

    Both bounds matter: with only the lower bound, deciding an older record (for example when the
    history is decided again to log anomaly feature vectors) would also count every later record."""
    return (filt(table, time_field, ">=", fn("TimeAdd", timestampField=ref(time_field), duration=const(duration), sign=const("-"))),
            filt(table, time_field, "<=", ref(time_field)))


def agg(table: str, field_name: str, aggregator: str, *filters: dict[str, Any]) -> dict[str, Any]:
    return fn("Aggregator", tableName=const(table), fieldName=const(field_name), aggregator=const(aggregator),
              filters=fn("List", *filters))


def z_score(value: dict[str, Any], profile: str) -> dict[str, Any]:
    return fn("z_score", value=value, profile=const(profile))


def percentile_rank(value: dict[str, Any], profile: str) -> dict[str, Any]:
    return fn("percentile_rank", value=value, profile=const(profile))


def ratio_to_baseline(aggregate: dict[str, Any], profile: str, stat: str) -> dict[str, Any]:
    return fn("ratio_to_baseline", aggregate=aggregate, profile=const(profile), stat=const(stat))


def is_novel(set_name: str, value: dict[str, Any], lookback: str) -> dict[str, Any]:
    return fn("is_novel", set=const(set_name), value=value, lookback=const(lookback))


def time_of_day_rarity(profile: str, timestamp: dict[str, Any]) -> dict[str, Any]:
    return fn("time_of_day_rarity", profile=const(profile), timestamp=timestamp)


def matches_pattern(value: dict[str, Any], pattern: str) -> dict[str, Any]:
    return fn("matches_pattern", value, const(pattern))  # positional only (value, pattern)


def has_risk_signal(subject_type: str, value: dict[str, Any], signal: str) -> dict[str, Any]:
    return fn("has_risk_signal", subject_type=const(subject_type), value=value, signal=const(signal))


def risk_signal_score(subject_type: str, value: dict[str, Any]) -> dict[str, Any]:
    return fn("risk_signal_score", subject_type=const(subject_type), value=value)


def anomaly_score(alias: str) -> dict[str, Any]:
    return fn("anomaly_score", alias=const(alias))


# --- Specs --------------------------------------------------------------------------------------


@dataclass
class FieldSpec:
    name: str
    data_type: str
    description: str = ""
    nullable: bool = False
    enum: list[str] | None = None

    def body(self) -> dict[str, Any]:
        body: dict[str, Any] = {"name": self.name, "data_type": self.data_type, "description": self.description,
                                "nullable": self.nullable, "is_enum": bool(self.enum), "is_unique": False}
        if self.enum:
            body["enum_values"] = [{"value": v, "label": v, "sort_order": i + 1} for i, v in enumerate(self.enum)]
        return body


@dataclass
class TableSpec:
    name: str
    alias: str
    description: str
    semantic_type: str
    fields: list[FieldSpec]


@dataclass
class LinkSpec:
    name: str
    parent_table: str
    child_table: str
    child_field: str  # links child.child_field -> parent.object_id


@dataclass
class RuleSpec:
    stable_id: str
    name: str
    description: str
    score: int
    formula: dict[str, Any]
    group: str


@dataclass
class TenantSpec:
    slug: str
    default_name: str
    name_env: str
    trigger: str
    time_field: str
    tables: list[TableSpec]
    links: list[LinkSpec]
    profiles: list[dict[str, Any]]
    seen_sets: list[dict[str, Any]]
    scenario_name: str
    scenario_description: str
    rules: list[RuleSpec]
    risk_signal_subject: dict[str, str]
    inbox_name: str
    feature_set: dict[str, Any]
    alias: str
    monitors: list[dict[str, Any]] = field(default_factory=list)
    entity_tables: dict[str, str] = field(default_factory=dict)  # entity table -> generator kind


SCRIPTING_UA = r"(?i)(curl|python-requests|go-http-client|wget|httpie|libwww|okhttp-scripted|postman)"
PROBE_NARRATION = r"(?i)\b(test|testing|probe|ping|check|verify)\b"
SIGNAL = "flagged_by_rules"
THRESHOLDS = {"score_review_threshold": 30, "score_block_and_review_threshold": 60, "score_decline_threshold": 100}


def wallet_api(novelty_lookback: str) -> TenantSpec:
    t = "wallet_transactions"
    tf = "created_at"
    key = ref("key_id")
    rules = [
        RuleSpec("wa_large_payout", "Large payout", "Plain comparison: a payout of GHS 20,000 or more.", 30,
                 and_(eq(ref("txn_type"), "payout"), gte(ref("amount"), 20000)), "amount"),
        RuleSpec("wa_amount_zscore_key", "Amount far above the key's baseline",
                 "z_score of the amount against the key's own profile (separate baselines for collections and payouts) is 4 or more.",
                 40, gte(z_score(ref("amount"), "wa_key_amount"), 4), "statistical"),
        RuleSpec("wa_merchant_percentile", "Top-percentile amount for the merchant",
                 "percentile_rank of the amount within the merchant's profile (peer group by category when the merchant has little history) is 99 or more and the amount is at least GHS 5,000.",
                 25, and_(gte(percentile_rank(ref("amount"), "wa_merchant_amount"), 99), gte(ref("amount"), 5000)), "statistical"),
        RuleSpec("wa_merchant_hourly_burst", "Merchant payout volume far above its hourly baseline",
                 "ratio_to_baseline: the merchant's payout sum over the last hour divided by its p95 hourly sum is 4 or more.",
                 35, gte(ratio_to_baseline(agg(t, "amount", "SUM", filt(t, "merchant_id", "=", ref("merchant_id")),
                                                   filt(t, "txn_type", "=", const("payout")), *within(t, tf, "PT1H")),
                                               "wa_merchant_amount", "hourly_sum_p95"), 4), "statistical"),
        RuleSpec("wa_dormant_merchant_payout", "Dormant merchant sends a large payout",
                 "Aggregate: the merchant made 5 or fewer transactions in the previous 14 days and this is a payout of GHS 5,000 or more.",
                 45, and_(eq(ref("txn_type"), "payout"), gte(ref("amount"), 5000),
                          lte(agg(t, "object_id", "COUNT", filt(t, "merchant_id", "=", ref("merchant_id")), *within(t, tf, "P14D")), 5)),
                 "behaviour"),
        RuleSpec("wa_new_ip_scripting_client", "Key used from a new IP with a new scripting client",
                 f"is_novel: the key never used this source IP nor this user agent in the last {novelty_lookback}, and the user agent looks like a script.",
                 50, and_(is_novel("wa_key_ips", ref("source_ip"), novelty_lookback),
                          is_novel("wa_key_agents", ref("user_agent"), novelty_lookback),
                          matches_pattern(ref("user_agent"), SCRIPTING_UA)), "novelty"),
        RuleSpec("wa_scripting_client", "Scripting HTTP client", "matches_pattern: the user agent is a generic scripting client.",
                 15, matches_pattern(ref("user_agent"), SCRIPTING_UA), "pattern"),
        RuleSpec("wa_ip_many_merchant_keys", "One source IP presents several merchants' keys",
                 "Aggregate: 3 or more distinct API keys were used from this source IP in the last hour.",
                 60, gte(agg(t, "key_id", "COUNT_DISTINCT", filt(t, "source_ip", "=", ref("source_ip")), *within(t, tf, "PT1H")), 3),
                 "behaviour"),
        RuleSpec("wa_probe_debit", "Probe or test debit",
                 "matches_pattern on the narration (test, ping, probe...) or a trivial collection of GHS 1 or less.",
                 15, or_(matches_pattern(ref("narration"), PROBE_NARRATION), and_(eq(ref("txn_type"), "collection"), lte(ref("amount"), 1))),
                 "pattern"),
        RuleSpec("wa_probe_burst", "Burst of trivial debits on one key",
                 "Aggregate: 3 or more collections of GHS 1 or less on this key in the last 30 minutes.",
                 20, gte(agg(t, "object_id", "COUNT", filt(t, "key_id", "=", key), filt(t, "amount", "<=", const(1)),
                             *within(t, tf, "PT30M")), 3), "behaviour"),
        RuleSpec("wa_key_carries_signal", "Key carries a risk signal from earlier decisions",
                 f"has_risk_signal: an earlier blocked or declined transaction flagged this API key ('{SIGNAL}'). "
                 "Weighted below the review threshold so a flag alone never re-flags (no feedback loop).",
                 25, has_risk_signal("api_key", key, SIGNAL), "carried risk"),
        RuleSpec("wa_wallet_risk_score", "Customer wallet risk score",
                 "risk_signal_score of the customer wallet (flags carried from earlier decisions) is 30 or more.",
                 10, gte(risk_signal_score("wallet", ref("customer_wallet")), 30), "carried risk"),
        RuleSpec("wa_anomaly", "Anomaly model: unusual transaction",
                 "anomaly_score of the Isolation Forest model behind alias wa_txn_anomaly is 99 or more (about 1% of normal traffic).",
                 30, gte(anomaly_score("wa_txn_anomaly"), 99), "anomaly"),
    ]
    features = [
        {"name": "amount", "kind": "numeric", "expression": ref("amount")},
        {"name": "is_payout", "kind": "boolean", "expression": eq(ref("txn_type"), "payout")},
        {"name": "amount_z_key", "kind": "numeric", "expression": z_score(ref("amount"), "wa_key_amount"),
         "null_policy": {"impute": 0, "missing_indicator": True}},
        {"name": "amount_pct_merchant", "kind": "numeric", "expression": percentile_rank(ref("amount"), "wa_merchant_amount"),
         "null_policy": {"impute": 50, "missing_indicator": True}},
        {"name": "hour_rarity", "kind": "numeric", "expression": time_of_day_rarity("wa_merchant_amount", ref(tf)),
         "null_policy": {"impute": 0.5}},
        {"name": "scripting_agent", "kind": "boolean", "expression": matches_pattern(ref("user_agent"), SCRIPTING_UA)},
        {"name": "key_txn_1h", "kind": "numeric", "expression": agg(t, "object_id", "COUNT", filt(t, "key_id", "=", key), *within(t, tf, "PT1H")),
         "null_policy": {"impute": 0}},
        {"name": "keys_per_ip_1h", "kind": "numeric",
         "expression": agg(t, "key_id", "COUNT_DISTINCT", filt(t, "source_ip", "=", ref("source_ip")), *within(t, tf, "PT1H")),
         "null_policy": {"impute": 1}},
        {"name": "network", "kind": "categorical", "expression": ref("network"), "categories": ["network_a", "network_b", "network_c"]},
    ]
    return TenantSpec(
        slug="wallet-api", default_name="Wallet API", name_env="DEMO_TENANT_A_NAME", trigger=t, time_field=tf,
        tables=[
            TableSpec("merchants", "Merchants", "Merchants integrated with the payments API.", "entity", [
                FieldSpec("merchant_name", "string", "Synthetic display name"),
                FieldSpec("category", "string", "Business category", enum=["retail", "food", "transport", "utilities", "gaming", "services"]),
                FieldSpec("status", "string", "Account status", enum=["active", "suspended"]),
                FieldSpec("onboarded_at", "timestamp", "Onboarding time"),
            ]),
            TableSpec("api_keys", "API keys", "Merchant API keys used to call the payments API.", "entity", [
                FieldSpec("merchant_id", "string", "Owning merchant"),
                FieldSpec("label", "string", "Key label"),
                FieldSpec("environment", "string", "Environment", enum=["live", "sandbox"]),
                FieldSpec("created_at", "timestamp", "Creation time"),
            ]),
            TableSpec(t, "Wallet transactions",
                      "One record per API call that moves money: collections debit a customer wallet, payouts credit one.", "event", [
                FieldSpec("merchant_id", "string", "Merchant that owns the API key"),
                FieldSpec("merchant_category", "string", "Merchant category (peer group for baselines)"),
                FieldSpec("key_id", "string", "API key presented"),
                FieldSpec("txn_type", "string", "collection (debit a wallet) or payout (credit a wallet)", enum=["collection", "payout"]),
                FieldSpec("amount", "float", "Amount in GHS"),
                FieldSpec("currency", "string", "ISO currency", enum=["GHS"]),
                FieldSpec("customer_wallet", "string", "Customer mobile wallet number (synthetic)"),
                FieldSpec("network", "string", "Mobile network", enum=["network_a", "network_b", "network_c"]),
                FieldSpec("source_ip", "ip_address", "Caller IP address"),
                FieldSpec("user_agent", "string", "Caller user agent"),
                FieldSpec("route", "string", "API route"),
                FieldSpec("narration", "string", "Narration or reference"),
                FieldSpec("status", "string", "Processing status", enum=["success", "failed", "pending"]),
                FieldSpec("created_at", "timestamp", "Event time"),
            ]),
        ],
        links=[LinkSpec("transaction_merchant", "merchants", t, "merchant_id"),
               LinkSpec("transaction_api_key", "api_keys", t, "key_id"),
               LinkSpec("api_key_merchant", "merchants", "api_keys", "merchant_id")],
        profiles=[
            {"name": "wa_key_amount", "table_name": t, "entity_field": "key_id", "time_field": tf, "value_field": "amount",
             "partition_field": "txn_type", "value_window_days": 30, "hourly_window_days": 30, "min_samples": 20},
            {"name": "wa_merchant_amount", "table_name": t, "entity_field": "merchant_id", "time_field": tf, "value_field": "amount",
             "segment_field": "merchant_category", "value_window_days": 30, "hourly_window_days": 30, "min_samples": 30},
        ],
        seen_sets=[
            {"name": "wa_key_ips", "table_name": t, "entity_field": "key_id", "value_field": "source_ip", "retention_days": 90},
            {"name": "wa_key_agents", "table_name": t, "entity_field": "key_id", "value_field": "user_agent", "retention_days": 90},
        ],
        scenario_name="Wallet API transaction risk",
        scenario_description="Real-time scoring of merchant collections and payouts (demo).",
        rules=rules,
        risk_signal_subject={"subject_type": "api_key", "subject_field": "key_id"},
        inbox_name="Wallet API alerts",
        feature_set={"name": "wa_txn_features", "object_type": t, "description": "Per-transaction features of the wallet API (demo).",
                     "features": features},
        alias="wa_txn_anomaly",
        entity_tables={"merchants": "merchant", "api_keys": "api_key"},
    )


def disbursements(novelty_lookback: str) -> TenantSpec:
    t = "disbursement_payouts"
    tf = "created_at"
    rules = [
        RuleSpec("db_oversized_batch", "Batch far larger than the client's baseline",
                 "z_score of the batch size against the client's batch-size profile is 4 or more.", 40,
                 gte(z_score(ref("batch_size"), "db_client_batch_size"), 4), "statistical"),
        RuleSpec("db_very_large_batch", "Very large batch", "Plain comparison: the batch has 500 or more payouts.", 20,
                 gte(ref("batch_size"), 500), "amount"),
        RuleSpec("db_amount_percentile", "Top-percentile payout for the client",
                 "percentile_rank of the payout within the client's amount profile is 99 or more.", 20,
                 gte(percentile_rank(ref("amount"), "db_client_amount"), 99), "statistical"),
        RuleSpec("db_hourly_burst", "Client's payout volume far above its hourly baseline",
                 "ratio_to_baseline: the client's payout sum over the last hour divided by its p99 hourly sum is 3 or more "
                 "(p99, because clients pay out in under 5% of hours, so their p95 hourly sum is 0).", 35,
                 gte(ratio_to_baseline(agg(t, "amount", "SUM", filt(t, "client_id", "=", ref("client_id")), *within(t, tf, "PT1H")),
                                       "db_client_amount", "hourly_sum_p99"), 3), "statistical"),
        RuleSpec("db_float_drain", "One client drains most of a shared float",
                 "Aggregate and arithmetic: this client's payouts from this float in the last hour exceed 60% of the float balance before the payout.",
                 50, gte(fn("divide", agg(t, "amount", "SUM", filt(t, "client_id", "=", ref("client_id")),
                                          filt(t, "float_account_id", "=", ref("float_account_id")), *within(t, tf, "PT1H")),
                            ref("float_balance_before")), 0.6), "behaviour"),
        RuleSpec("db_new_beneficiary_unusual_hour", "Never-seen beneficiary at an unusual hour",
                 f"is_novel beneficiary for the client in the last {novelty_lookback} and time_of_day_rarity of the payout time for the client is 0.9 or more.",
                 45, and_(is_novel("db_client_beneficiaries", ref("beneficiary_account"), novelty_lookback),
                          gte(time_of_day_rarity("db_client_amount", ref(tf)), 0.9)), "novelty"),
        RuleSpec("db_unusual_hour", "Payout at an unusual hour for the client",
                 "time_of_day_rarity of the payout time within the client's activity profile is 0.95 or more.", 15,
                 gte(time_of_day_rarity("db_client_amount", ref(tf)), 0.95), "statistical"),
        RuleSpec("db_maker_checker", "Same user initiated and approved",
                 "Plain comparison of two fields: initiated_by equals approved_by (maker-checker bypass).", 30,
                 eq(ref("initiated_by"), ref("approved_by")), "control"),
        RuleSpec("db_new_beneficiary_self_approved", "Never-seen beneficiary on a self-approved batch",
                 f"is_novel beneficiary (lookback {novelty_lookback}) on a batch its initiator approved.", 25,
                 and_(is_novel("db_client_beneficiaries", ref("beneficiary_account"), novelty_lookback),
                      eq(ref("initiated_by"), ref("approved_by"))), "novelty"),
        RuleSpec("db_client_carries_signal", "Client carries a risk signal from earlier decisions",
                 f"has_risk_signal: an earlier blocked or declined payout flagged this client ('{SIGNAL}').", 20,
                 has_risk_signal("client", ref("client_id"), SIGNAL), "carried risk"),
        RuleSpec("db_anomaly", "Anomaly model: unusual payout",
                 "anomaly_score of the Isolation Forest model behind alias db_payout_anomaly is 99 or more (about 1% of normal traffic).", 30,
                 gte(anomaly_score("db_payout_anomaly"), 99), "anomaly"),
    ]
    features = [
        {"name": "amount", "kind": "numeric", "expression": ref("amount")},
        {"name": "batch_size", "kind": "numeric", "expression": ref("batch_size")},
        {"name": "batch_z_client", "kind": "numeric", "expression": z_score(ref("batch_size"), "db_client_batch_size"),
         "null_policy": {"impute": 0, "missing_indicator": True}},
        {"name": "amount_pct_client", "kind": "numeric", "expression": percentile_rank(ref("amount"), "db_client_amount"),
         "null_policy": {"impute": 50, "missing_indicator": True}},
        {"name": "hour_rarity", "kind": "numeric", "expression": time_of_day_rarity("db_client_amount", ref(tf)),
         "null_policy": {"impute": 0.5}},
        {"name": "self_approved", "kind": "boolean", "expression": eq(ref("initiated_by"), ref("approved_by"))},
        {"name": "client_float_share_1h", "kind": "numeric",
         "expression": fn("divide", agg(t, "amount", "SUM", filt(t, "client_id", "=", ref("client_id")),
                                        filt(t, "float_account_id", "=", ref("float_account_id")), *within(t, tf, "PT1H")),
                          ref("float_balance_before")),
         "null_policy": {"impute": 0}},
        {"name": "channel", "kind": "categorical", "expression": ref("channel"), "categories": ["portal", "api", "sftp"]},
    ]
    return TenantSpec(
        slug="disbursements", default_name="Disbursements", name_env="DEMO_TENANT_B_NAME", trigger=t, time_field=tf,
        tables=[
            TableSpec("clients", "Clients", "Corporate clients that upload disbursement batches.", "entity", [
                FieldSpec("client_name", "string", "Synthetic display name"),
                FieldSpec("sector", "string", "Sector", enum=["agriculture", "logistics", "education", "health", "retail", "ngo"]),
                FieldSpec("status", "string", "Account status", enum=["active", "suspended"]),
            ]),
            TableSpec("float_accounts", "Float accounts", "Prefunded float accounts; several clients may share one.", "entity", [
                FieldSpec("label", "string", "Float label"),
                FieldSpec("currency", "string", "Currency", enum=["GHS"]),
            ]),
            TableSpec(t, "Disbursement payouts", "One record per payout line of an uploaded batch.", "event", [
                FieldSpec("client_id", "string", "Client that uploaded the batch"),
                FieldSpec("batch_id", "string", "Batch identifier"),
                FieldSpec("batch_size", "int", "Number of payouts in the batch"),
                FieldSpec("amount", "float", "Payout amount in GHS"),
                FieldSpec("currency", "string", "ISO currency", enum=["GHS"]),
                FieldSpec("beneficiary_account", "string", "Beneficiary wallet or account (synthetic)"),
                FieldSpec("beneficiary_name", "string", "Beneficiary name (synthetic)"),
                FieldSpec("float_account_id", "string", "Float account funding the payout"),
                FieldSpec("float_balance_before", "float", "Float balance before this payout (GHS)"),
                FieldSpec("initiated_by", "string", "User who initiated the batch"),
                FieldSpec("approved_by", "string", "User who approved the batch"),
                FieldSpec("channel", "string", "Upload channel", enum=["portal", "api", "sftp"]),
                FieldSpec("status", "string", "Processing status", enum=["success", "failed", "pending"]),
                FieldSpec("created_at", "timestamp", "Event time"),
            ]),
        ],
        links=[LinkSpec("payout_client", "clients", t, "client_id"),
               LinkSpec("payout_float_account", "float_accounts", t, "float_account_id")],
        profiles=[
            {"name": "db_client_amount", "table_name": t, "entity_field": "client_id", "time_field": tf, "value_field": "amount",
             "value_window_days": 30, "hourly_window_days": 30, "min_samples": 30},
            {"name": "db_client_batch_size", "table_name": t, "entity_field": "client_id", "time_field": tf, "value_field": "batch_size",
             "value_window_days": 30, "hourly_window_days": 30, "min_samples": 30},
            {"name": "db_float_amount", "table_name": t, "entity_field": "float_account_id", "time_field": tf, "value_field": "amount",
             "value_window_days": 30, "hourly_window_days": 30, "min_samples": 30},
        ],
        seen_sets=[
            {"name": "db_client_beneficiaries", "table_name": t, "entity_field": "client_id", "value_field": "beneficiary_account",
             "retention_days": 90, "cardinality_cap": 5000},
        ],
        scenario_name="Bulk disbursement risk",
        scenario_description="Real-time scoring of every payout line of uploaded disbursement batches (demo).",
        rules=rules,
        risk_signal_subject={"subject_type": "client", "subject_field": "client_id"},
        inbox_name="Disbursement alerts",
        feature_set={"name": "db_payout_features", "object_type": t, "description": "Per-payout features of bulk disbursements (demo).",
                     "features": features},
        alias="db_payout_anomaly",
        entity_tables={"clients": "client", "float_accounts": "float"},
    )


def wallet_monitors(inbox_id: str) -> list[dict[str, Any]]:
    """Decision-count threshold monitor: 3+ blocked or declined decisions in a 15-minute window."""
    return [{
        "name": "wa_blocked_decision_spike", "severity": "high",
        "description": "Three or more block-and-review or decline decisions in a 15-minute window (demo).",
        "spec": {"kind": "threshold", "source": {"type": "decision_counts"}, "group_by": "none",
                 "metric": {"aggregate": "count", "filter": {"outcomes": ["block_and_review", "decline"]}},
                 "window": {"minutes": 15, "step_minutes": 15, "settle_seconds": 60},
                 "threshold": {"operator": ">=", "value": 3},
                 "confirmation": {"consecutive_windows": 1, "resolve_after_windows": 4, "update_cooldown_minutes": 15},
                 "case": {"inbox_id": inbox_id, "title_template": "Monitor {monitor_name}: {window_start}"}},
    }]


def disbursement_monitors(inbox_id: str, float_rollup_id: str) -> list[dict[str, Any]]:
    """Rollup threshold monitor: payouts from one float account sum above GHS 150,000 within 15 minutes."""
    return [{
        "name": "db_float_outflow_spike", "severity": "critical",
        "description": "Payout outflow from one float account above GHS 150,000 within a 15-minute window (demo).",
        "spec": {"kind": "threshold",
                 # all_activity: the payouts that rules decline still leave the float and open cases, which puts
                 # them under training exclusion; an operational alarm must count them (baseline_eligible would not).
                 "source": {"type": "rollup", "rollup_definition_id": float_rollup_id, "population": "all_activity"},
                 "group_by": "group",
                 "metric": {"aggregate": "sum"},
                 "window": {"minutes": 15, "step_minutes": 15, "settle_seconds": 60},
                 "threshold": {"operator": ">", "value": 150000},
                 "confirmation": {"consecutive_windows": 1, "resolve_after_windows": 4, "update_cooldown_minutes": 15},
                 "case": {"inbox_id": inbox_id, "title_template": "Float outflow spike on {group}: {window_start}"}},
    }]


def tenants(novelty_lookback: str) -> list[TenantSpec]:
    return [wallet_api(novelty_lookback), disbursements(novelty_lookback)]
