"""AI Assist in the local demo: the reviewer worker, a provider check and the tenant setup assistant.

Run through `tools/local-demo/demo.sh ai-assist COMMAND`. The worker runs as the compose service
`adaptation-review-service` of the `fraud-demo` project (profile `ai-assist`), with the product's own
image, identity (`adaptation-review`, `models:read`) and configuration format.

Provider selection comes from the git-ignored `.local/ai-assist.env` (see the demo README):

  AI_ASSIST_PROVIDER=replay | openrouter | bedrock     (default replay: no data leaves the machine)
  OPENROUTER_API_KEY=...  OPENROUTER_MODEL=<provider/model slug>
  AWS_REGION=...  BEDROCK_MODEL_ID=<model or inference profile id>  plus AWS credentials
      (AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY / AWS_SESSION_TOKEN) or BEDROCK_ROLE_ARN

Secrets stay in that env file, which compose passes to the worker container as environment. They are
never written to config.json or printed. `replay` returns canned responses chosen by the request's
response schema: a tenant setup suggestion for `wallet-api` (`suggest`; first a response with deliberate
errors, then a correction) and an hourly-style review for `disbursements` (`review`; first a response
with one broken compact formula, then a correction of that proposal only), to show the per-item
correction loop without sending data anywhere.

AI Assist model calls are opt-in per tenant: a tenant's data goes to the model provider only after its
administrator enables AI Assist (`demo.sh ai-assist enable TENANT`), which is audited. `disable` turns it off.
"""

from __future__ import annotations

import argparse
import json
import sys
import time
import uuid
from pathlib import Path
from typing import Any

import demo_specs as specs
from demo import Config, load_state, tenant_state
from demo_http import ROOT, DemoError, HttpError, compose_cmd, read_env

DEMO_DIR = ROOT / ".local" / "demo"
DEPLOY_DIR = DEMO_DIR / "adaptation-review"
REPLAY_DIR = DEPLOY_DIR / "replay"
PROVIDER_ENV = ROOT / ".local" / "ai-assist.env"
CONTAINER_REPLAY = "/etc/adaptation-review/replay"
SERVICE = "adaptation-review-service"

# Payload fields whose values may appear in the setup sample (ranges and low-cardinality top values) and in
# hourly review evidence. Every other field only contributes fill rate and distinct count.
EVIDENCE_FIELDS = {
    "wallet_transactions": ["amount", "currency", "txn_type", "network", "merchant_category", "status"],
    "disbursement_payouts": ["amount", "currency", "batch_size", "channel"],
}


def ai_compose() -> list[str]:
    # No --profile flag: every command names the worker service, which activates its "ai-assist"
    # profile. Enabling the profile globally would also require the demo's "local-idp" profile,
    # because the gateway depends on keycloak.
    return compose_cmd() + ["-f", str(ROOT / "docker-compose.adaptation-review.yml"),
                            "-f", str(ROOT / "tools/local-demo/compose.ai-assist.yml")]


def run(argv: list[str], timeout: float = 1800, check: bool = True) -> str:
    import os
    import subprocess
    env = dict(os.environ, ADAPTATION_DEPLOYMENT_DIRECTORY=str(DEPLOY_DIR), ADAPTATION_PROVIDER_ENV_FILE=str(PROVIDER_ENV))
    result = subprocess.run(argv, capture_output=True, text=True, timeout=timeout, env=env, check=False)
    if check and result.returncode != 0:
        raise DemoError(f"{' '.join(argv[-4:])} failed: {(result.stderr or result.stdout).strip()[-1500:]}")
    return result.stdout + result.stderr


# --- configuration --------------------------------------------------------------------------------

def provider_settings(force_replay: bool = False) -> tuple[str, dict[str, Any]]:
    # --replay ignores .local/ai-assist.env entirely (no key is read), so a configured paid provider can be
    # switched to the canned responses for a free run and back with a plain `up`.
    env = read_env(PROVIDER_ENV) if PROVIDER_ENV.exists() and not force_replay else {}
    provider = env.get("AI_ASSIST_PROVIDER", "replay").strip() or "replay"
    if provider == "replay":
        # Setup requests fall back to `responses`; review requests read their own files by schema name.
        return provider, {"replay": {"responses": [f"{CONTAINER_REPLAY}/attempt-1.json", f"{CONTAINER_REPLAY}/attempt-2.json"],
                                     "responses_by_schema": {
                                         "adaptation_review_v5": [f"{CONTAINER_REPLAY}/review-attempt-1.json"],
                                         "adaptation_review_correction_v5": [f"{CONTAINER_REPLAY}/review-attempt-2.json"]},
                                     "model": "demo-canned-responses"}}
    if provider == "openrouter":
        if not env.get("OPENROUTER_MODEL") or not env.get("OPENROUTER_API_KEY"):
            raise DemoError("set OPENROUTER_API_KEY and OPENROUTER_MODEL in .local/ai-assist.env")
        return provider, {"openrouter": {"model": env["OPENROUTER_MODEL"], "api_key_env": "OPENROUTER_API_KEY",
                                         "max_tokens": 32000,
                                         "provider_routing": {"data_collection": "deny", "require_parameters": True}}}
    if provider == "bedrock":
        if not env.get("BEDROCK_MODEL_ID") or not env.get("AWS_REGION"):
            raise DemoError("set BEDROCK_MODEL_ID and AWS_REGION (and AWS credentials) in .local/ai-assist.env")
        bedrock: dict[str, Any] = {"model_id": env["BEDROCK_MODEL_ID"], "region": env["AWS_REGION"], "max_tokens": 16000}
        if env.get("BEDROCK_ROLE_ARN"):
            bedrock["role_arn"] = env["BEDROCK_ROLE_ARN"]
        return provider, {"bedrock": bedrock}
    raise DemoError(f"AI_ASSIST_PROVIDER must be replay, openrouter or bedrock (got {provider!r})")


def configure(force_replay: bool = False) -> str:
    provider, settings = provider_settings(force_replay)
    DEPLOY_DIR.mkdir(parents=True, exist_ok=True, mode=0o700)
    REPLAY_DIR.mkdir(exist_ok=True, mode=0o755)
    config = {
        "contract_command": ["/usr/local/bin/adaptation-contract"],
        "definition_contract_command": ["/usr/local/bin/definition-contract"],
        "artifact_directory": "/data/artifacts",
        "provider": provider, **settings,
        # Reasoning models answer a setup request in 2-3 minutes and more; see AI_ASSIST_MODEL_PROVIDERS.md.
        "codex_timeout_seconds": 300 if provider == "replay" else 600,
        "evidence_fields": EVIDENCE_FIELDS,
    }
    (DEPLOY_DIR / "config.json").write_text(json.dumps(config, indent=2) + "\n", encoding="utf-8")
    # One tenant at a time keeps the demo's small database budget. Scheduled review sweeps are off: the canned
    # replay answers only person-requested runs (`suggest`, `review`), and with a real provider every model call
    # should follow a person's request.
    service = {"scheduled_reviews_enabled": False, "schedule_interval_minutes": 60, "max_concurrent_tenants": 1, "tenant_page_size": 100, "poll_seconds": 5,
               "retry_seconds": 60, "tenant_timeout_seconds": 3600, "shutdown_grace_seconds": 30}
    (DEPLOY_DIR / "service.json").write_text(json.dumps(service, indent=2) + "\n", encoding="utf-8")
    for index, response in enumerate(wallet_setup_responses(), start=1):
        (REPLAY_DIR / f"attempt-{index}.json").write_text(json.dumps(response, indent=2) + "\n", encoding="utf-8")
    for index, response in enumerate(disbursement_review_responses(), start=1):
        (REPLAY_DIR / f"review-attempt-{index}.json").write_text(json.dumps(response, indent=2) + "\n", encoding="utf-8")
    return provider


def wallet_setup_responses() -> list[dict[str, Any]]:
    """Canned replay answers for wallet-api: attempt 1 is a full tenant_setup_v2 response with deliberate errors,
    attempt 2 a tenant_setup_correction_v2 that replaces the failing items and withdraws one (shown under
    "Dropped during validation"). Expressions use the compact text form of the setup assistant."""
    t, tf = "wallet_transactions", "created_at"
    # wa_key_amount is the per-key amount profile the demo seeds; the valid answer reuses it.
    key_profile, profile, seen = "wa_key_amount", "ai_setup_wallet_amount", "ai_setup_wallet_key_pairs"
    if "'" in specs.SCRIPTING_UA or "\\" in specs.SCRIPTING_UA:
        raise DemoError("SCRIPTING_UA needs escaping in the compact expression form")
    definitions = [
        {"item_id": "def-wallet-amount", "kind": "profile", "name": profile, "table_name": t, "entity_field": "customer_wallet",
         "time_field": tf, "value_field": "amount", "partition_field": None, "segment_field": None,
         "value_window_days": 30, "min_samples": 20, "cardinality_cap": None, "retention_days": None,
         "reason": "Each customer wallet has its own normal transaction amounts.",
         "fraud_pattern": "A taken-over wallet suddenly moving amounts far above its history"},
        {"item_id": "def-wallet-keys", "kind": "seen_value_set", "name": seen, "table_name": t, "entity_field": "customer_wallet",
         "time_field": None, "value_field": "key_id", "partition_field": None, "segment_field": None,
         "value_window_days": None, "min_samples": None, "cardinality_cap": 200, "retention_days": 90,
         "reason": "Remembers which merchant keys have paid or debited each customer wallet.",
         "fraud_pattern": "A wallet suddenly reached through keys it has never been used with"},
    ]

    def feature(item_id, name, kind, expression, reason, impute=0, indicator=False, categories=None):
        return {"item_id": item_id, "name": name, "kind": kind, "expression": expression,
                "categories": categories or [], "impute": impute, "missing_indicator": indicator, "reason": reason}

    def rule(item_id, name, description, formula, score, reason, pattern):
        return {"item_id": item_id, "name": name, "description": description, "formula": formula,
                "score_modifier": score, "reason": reason, "fraud_pattern": pattern}

    z_key = feature("feat-z-key", "amount_z_key", "numeric", f"z_score(value: $amount, profile: '{key_profile}')",
                    "How far the amount is from this key's own baseline (existing profile).", impute=0, indicator=True)
    large_payout = rule("rule-large-payout", "Large payout", "A payout of 20,000 or more.",
                        "and(eq($txn_type, 'payout'), gte($amount, 20000))", 30,
                        "Large payouts are where losses concentrate.", "Cash-out of stolen funds")
    z_wallet = rule("rule-z-wallet", "Amount far above the wallet's baseline", "z-score of the amount against the wallet's profile is 4 or more.",
                    f"gte(z_score(value: $amount, profile: '{profile}'), 4)", 30,
                    "A wallet moving far more than usual suggests takeover.", "Wallet account takeover")
    first = {
        "schema_version": 2,
        "summary": "Starter setup for wallet transactions: a per-wallet amount baseline, a wallet-to-key novelty set, "
                   "six model features (one reusing the existing per-key profile) and a five-rule starter scenario.",
        "limitations": ["Canned demo response (replay provider); no language model produced it.",
                        "Scores are provisional and need testing against labelled outcomes."],
        # Deliberate errors: a profile duplicating the seeded wa_key_amount (ingestion refuses it), a feature reading
        # a profile nobody proposed, a rule reading a field the model does not have and a rule with a missing comma.
        "definitions": [{
            "item_id": "def-key-amount", "kind": "profile", "name": "ai_setup_key_amount", "table_name": t, "entity_field": "key_id",
            "time_field": tf, "value_field": "amount", "partition_field": "txn_type", "segment_field": None,
            "value_window_days": 30, "min_samples": 20, "cardinality_cap": None, "retention_days": None,
            "reason": "Each API key has its own normal amounts, separately for collections and payouts.",
            "fraud_pattern": "A stolen or misused key moving unusually large amounts"}, *definitions],
        "feature_set": {
            "item_id": "feature_set", "name": "ai_setup_txn_features", "object_type": t,
            "description": "Starter per-transaction features suggested by AI Assist tenant setup.",
            "reason": "Amount, direction, deviation from the key's baseline and network describe most wallet abuse.",
            "features": [
                feature("feat-amount", "amount", "numeric", "$amount", "Raw amount in the transaction currency."),
                feature("feat-payout", "is_payout", "boolean", "eq($txn_type, 'payout')", "Payouts carry the cash-out risk."),
                {**z_key, "expression": "z_score(value: $amount, profile: 'ai_setup_merchant_amount')"},
                feature("feat-z-wallet", "amount_z_wallet", "numeric", f"z_score(value: $amount, profile: '{profile}')",
                        "How far the amount is from this wallet's own baseline.", impute=0, indicator=True),
                feature("feat-network", "network", "categorical", "$network", "Mobile network of the wallet.",
                        categories=["network_a", "network_b", "network_c"]),
                feature("feat-key-1h", "key_txn_1h", "numeric",
                        f"agg('{t}', 'object_id', 'COUNT', where('key_id', '=', $key_id), within('{tf}', 'PT1H'))",
                        "Velocity of the key over the last hour."),
            ],
        },
        "scenario": {
            "item_id": "scenario", "title": "Starter wallet transaction risk (AI setup suggestion)", "object_type": t,
            "description": "Starter rules suggested by AI Assist tenant setup; unpublished draft for review and testing.",
            "trigger_formula": "true",
            "score_review_threshold": 30, "score_block_and_review_threshold": 60, "score_decline_threshold": 100,
            "threshold_reason": "One strong signal reaches review; two block and review; decline needs three.",
            "rules": [
                {**large_payout, "formula": "gte($amount_usd, 20000)"},
                rule("rule-z-key", "Amount far above the key's baseline", "z-score of the amount against the key's profile is 4 or more.",
                     f"gte(z_score(value: $amount, profile: '{key_profile}'), 4)", 40,
                     "A key behaving unlike itself is a strong compromise signal.", "Compromised API key"),
                {**z_wallet, "formula": f"gte(z_score(value: $amount, profile: '{profile}') 4)"},
                rule("rule-new-wallet-key", "Wallet reached through a new key", "The wallet has not been used with this key in 30 days.",
                     f"is_novel(set: '{seen}', value: $key_id, lookback: 'P30D')", 20,
                     "New wallet-key pairs are normal at low rates; weighted below review on its own.", "Mule wallets fed by many keys"),
                rule("rule-scripting", "Scripting HTTP client", "The user agent is a generic scripting client.",
                     f"matches_pattern($user_agent, '{specs.SCRIPTING_UA}')", 15,
                     "Merchants integrate through their own software; generic clients suggest key misuse.", "Stolen key used from a script"),
            ],
        },
    }
    correction = {"schema_version": 2, "definitions": [], "features": [z_key], "rules": [large_payout, z_wallet],
                  "feature_set": None, "scenario": None, "withdraw_item_ids": ["def-key-amount"]}
    return [first, correction]


# The only evidence id a canned review can know in advance: every review bundle includes the configured
# scoring policy (the demo uses the worker default) as `scoring_policy:<policy_id>`. Decision, ingestion and
# scenario evidence ids are row ids of the collected window, so a canned answer cannot cite them.
REVIEW_EVIDENCE = "scoring_policy:reviewer-guardrails-v1"
BROKEN_BURST_FORMULA = ("gte(agg('disbursement_payouts', 'amount', 'SUM', where('client_id', '=', $client_id), "
                        "within('created_at', 'PT1H')), 200000")


def disbursement_review_responses() -> list[dict[str, Any]]:
    """Canned replay answers for a manual review of `disbursements`: attempt 1 is a full adaptation_review_v5
    response whose second proposal has a compact formula with a missing closing parenthesis (rejected with its
    position and snippet; the first proposal and both observations are kept), attempt 2 an
    adaptation_review_correction_v5 that replaces only that proposal. Both proposals are new, unpublished
    scenario drafts for review. They cite only the scoring policy (REVIEW_EVIDENCE), so they validate whatever
    window the request reviews; they do not analyse the window's records, and say so."""
    t = "disbursement_payouts"
    canned = "Canned demo response (replay provider); no language model produced it and it does not analyse this window's records."
    cite = [REVIEW_EVIDENCE]

    def observation(key, title, details, action):
        return {"observation_id": key, "title": title, "category": "coverage_gap", "details": details,
                "analysis": "The guardrails in the cited scoring policy bound any rule proposed for this gap; whether the gap "
                            "matters in practice needs the tenant's own decisions and investigator outcomes.",
                "why_suspicious": "An operational coverage concern, not evidence of fraud: no transaction in this window is "
                                  "claimed to be fraudulent.",
                "confidence": "low", "relevant_entities": [],
                "evidence": [{"evidence_id": REVIEW_EVIDENCE,
                              "explanation": "The scoring guardrails a proposed rule must respect: minimum rule score and review threshold."}],
                "facts": [{"evidence_id": REVIEW_EVIDENCE, "field_path": "minimum_review_threshold", "value_json": "10"}],
                "alternative_explanations": ["The existing scenario may already cover this pattern through its other rules."],
                "limitations": [canned], "recommended_action": action}

    def proposal(title, observation_id, rule_name, description, formula, score):
        boundary = {action: {"rationale": f"Provisional {action.replace('_', ' ')} boundary for a single-rule demo scenario.",
                             "evidence_ids": cite,
                             "operational_effect": "Review at 30; block and decline need stronger combined evidence than this rule alone."}
                    for action in ("approve", "review", "block_and_review", "decline")}
        return {
            "kind": "new_scenario", "title": title, "object_type": t, "scenario_id": None, "baseline_iteration_id": None,
            "rationale": f"{description} Proposed as an unpublished draft to test against the tenant's own traffic.",
            "evidence_ids": cite, "observation_ids": [observation_id], "prior_feedback_ids": [], "feedback_response": "",
            "expected_impact": "Sends matching payouts to review; the volume is unknown until the draft is tested.",
            "limitations": [canned, "Thresholds are provisional; no labelled outcomes were available."],
            "validation_plan": ["Run the draft against recent payouts and count how many would be sent to review.",
                                "Check matches with investigators before publishing."],
            "definition": {
                "trigger_formula": "true",
                "score_review_threshold": 30, "score_block_and_review_threshold": 60, "score_decline_threshold": 100,
                "rules": [{"name": rule_name, "description": description, "stable_rule_id": "", "formula": formula,
                           "score_modifier": score,
                           "score_justification": {
                               "rationale": "A provisional review signal for a pattern the cited observation describes.",
                               "evidence_ids": cite, "reference_rule_ids": [],
                               "relative_weight_explanation": f"{score} reaches review (30) alone but not block and review (60).",
                               "standalone_outcome": "review", "calibration_status": "provisional",
                               "limitations": ["Not calibrated against labelled outcomes."]}}],
                "outcome_justifications": boundary,
                "scoring_calibration": {"status": "provisional", "reference_scenario_ids": [],
                                        "limitations": ["No labelled outcomes; boundaries follow the demo scenario's scale."]},
                "outcome_examples": [
                    {"matched_rule_indexes": [], "total_score": 0, "expected_outcome": "approve", "explanation": "The rule does not match."},
                    {"matched_rule_indexes": [0], "total_score": score, "expected_outcome": "review",
                     "explanation": "The rule matches: review only."}],
            },
        }

    self_approved = proposal(
        "Self-approved large payouts (AI review demo)", "self-approved-large-payouts", "Self-approved payout of 5000 GHS or more",
        "The initiator approved their own batch and the payout is 5000 GHS or more.",
        "and(eq($initiated_by, $approved_by), gte($amount, 5000))", 40)
    burst = proposal(
        "Client payout burst within an hour (AI review demo)", "client-hourly-burst", "Client paid out 200000 GHS or more in an hour",
        "The client's payouts in the hour up to and including this payout sum to 200000 GHS or more.",
        BROKEN_BURST_FORMULA, 35)
    first = {
        "schema_version": 5,
        "summary": "Two draft scenarios are proposed for review: self-approved large payouts and hourly payout bursts per client. "
                   "This is a canned demo answer from the replay provider.",
        "limitations": [canned],
        "revision_responses": [],
        "observations": [
            observation("self-approved-large-payouts", "Self-approved large payouts have no dedicated rule",
                        "A batch initiated and approved by the same user is scored like any other batch unless other rules match.",
                        "Test the proposed draft that reviews self-approved payouts of 5000 GHS or more."),
            observation("client-hourly-burst", "No fixed ceiling on a client's hourly payout total",
                        "A client's payouts in one hour are compared with its own baseline only, never with a fixed amount.",
                        "Test the proposed draft that reviews a client's hourly payout total of 200000 GHS or more."),
        ],
        "proposals": [self_approved, burst],
    }
    fixed = json.loads(json.dumps(burst))
    fixed["definition"]["rules"][0]["formula"] = BROKEN_BURST_FORMULA + ")"
    correction = {"schema_version": 5, "proposals": [{"proposal_index": 1, "proposal": fixed}], "observations": [],
                  "revision_responses": [], "withdraw_proposal_indexes": [], "withdraw_observation_indexes": []}
    return [first, correction]


# --- commands ------------------------------------------------------------------------------------

def up(args: argparse.Namespace) -> None:
    provider = configure(args.replay)
    print(f"AI Assist worker config written (provider {provider}); building the worker image (first time: several minutes)")
    run(ai_compose() + ["build", SERVICE], timeout=3600)
    # Always recreate: the config is a bind mount, so a provider change alone would leave the running service
    # with its old settings (and its old reported provider) while each request re-reads the new file.
    run(ai_compose() + ["up", "-d", "--force-recreate", "--wait", "--wait-timeout", "300", "--no-deps", SERVICE], timeout=600)
    print(f"{SERVICE} is running. Check the provider: tools/local-demo/demo.sh ai-assist check, then enable "
          "AI Assist for a tenant: tools/local-demo/demo.sh ai-assist enable wallet-api")


def check(_: argparse.Namespace) -> None:
    out = run(ai_compose() + ["exec", "-T", SERVICE, "python", "-m", "adaptation_review", "--config",
                              "/etc/adaptation-review/config.json", "--check-provider"], timeout=600, check=False)
    print(out.strip())
    if '"status": "ok"' not in out:
        raise DemoError("the provider check failed; see the error_code and message above")


def session_for(cfg: Config, slug: str):
    spec = next((s for s in cfg.tenants if s.slug == slug), None)
    if spec is None:
        raise DemoError(f"unknown tenant {slug!r}; use wallet-api or disbursements")
    tid = tenant_state(load_state(), slug)["tenant_id"]
    admin = cfg.users(spec)[0][0]
    session = cfg.session(admin)
    session.login()
    return tid, session


def base(tid: str) -> str:
    return f"/api/decisions/tenants/{tid}/adaptation"


def destination(settings: dict[str, Any]) -> str:
    """Provider and model the worker reported, as shown in the UI's enable confirmation."""
    deployment = settings.get("deployment")
    if not deployment:
        return "the configured model provider (no AI Assist worker has reported its provider yet; run `up` first)"
    model = deployment.get("model") or "no model id configured"
    return f"{deployment['provider']} ({model})"


def disabled_message(tenant: str, settings: dict[str, Any]) -> str:
    return (f"AI Assist model calls are off for {tenant}; nothing was sent to a model provider. As the tenant "
            f"administrator, enable them first (this sends {tenant}'s data to {destination(settings)}):\n"
            f"  tools/local-demo/demo.sh ai-assist enable {tenant} --reason \"Local demo\"")


def set_model_calls(args: argparse.Namespace, enabled: bool) -> None:
    cfg = Config()
    tid, session = session_for(cfg, args.tenant)
    current = session.call("GET", f"{base(tid)}/settings")
    if current["model_calls_enabled"] == enabled and current.get("explicit"):
        print(f"AI Assist model calls are already {'enabled' if enabled else 'disabled'} for {args.tenant} "
              f"(version {current['version']}); nothing changed")
        return
    body = {"model_calls_enabled": enabled, "reason": args.reason, "expected_version": current["version"]}
    try:
        saved = session.call("PUT", f"{base(tid)}/settings", body, expected=(200,))
    except HttpError as exc:
        if exc.status == 409:
            raise DemoError("the settings changed while this command ran; run it again") from exc
        if exc.status == 403:
            raise DemoError("the tenant administrator lacks clients:approve-sensitive, which enabling requires") from exc
        raise
    if enabled:
        print(f"AI Assist model calls enabled for {args.tenant} (version {saved['version']}); its data may now be "
              f"sent to {destination(saved)}")
    else:
        print(f"AI Assist model calls disabled for {args.tenant} (version {saved['version']}); no data is sent to a "
              f"model provider")


def queue_and_wait(args: argparse.Namespace, body: dict[str, Any], what: str) -> None:
    """Queue a run request as the tenant administrator (after checking the tenant's AI Assist opt-in), print its
    progress until it finishes and then its attempts, proposals and dropped items."""
    cfg = Config()
    tid, session = session_for(cfg, args.tenant)
    settings = session.call("GET", f"{base(tid)}/settings")
    if not settings["model_calls_enabled"]:
        raise DemoError(disabled_message(args.tenant, settings))
    try:
        request = session.call("POST", f"{base(tid)}/run-requests", body, expected=(202,),
                               headers={"Idempotency-Key": str(uuid.uuid4())})
    except HttpError as exc:
        # Disabled between the read and the request (for example from the UI).
        if exc.status == 409 and ((exc.json() or {}).get("error") or {}).get("code") == "model_calls_disabled":
            raise DemoError(disabled_message(args.tenant, settings)) from exc
        raise
    print(f"sending {args.tenant}'s data to {destination(settings)}")
    print(f"{what} request {request['id']} queued for {args.tenant}; waiting for the worker")
    deadline = time.monotonic() + args.timeout
    sequence = 0
    while True:
        state = session.call("GET", f"{base(tid)}/run-requests/{request['id']}")
        if state.get("run_id"):
            sequence = print_progress(session, tid, state["run_id"], sequence)
        if state["status"] in ("completed", "failed"):
            break
        if time.monotonic() > deadline:
            raise DemoError(f"request still {state['status']} after {args.timeout}s; see `demo.sh ai-assist logs`")
        time.sleep(3)
    print(f"request {state['status']}" + (f" ({state.get('failure_code')})" if state.get("failure_code") else ""))
    if state.get("run_id"):
        show_run(session, tid, state["run_id"])
    if state["status"] != "completed":
        raise DemoError(f"{what} did not complete")


def suggest(args: argparse.Namespace) -> None:
    body: dict[str, Any] = {"mode": "setup"}
    if args.description:
        body["description"] = args.description
    queue_and_wait(args, body, "setup")


def review(args: argparse.Namespace) -> None:
    """A manual review of the latest complete hour (the same run the UI's "Run review" queues)."""
    queue_and_wait(args, {"mode": "review"}, "review")


def print_progress(session, tid: str, run_id: str, after: int) -> int:
    """Print the setup or review attempt events persisted since `after`; returns the last sequence seen."""
    try:
        events = session.call("GET", f"{base(tid)}/runs/{run_id}/events?after_sequence={after}&limit=100")
    except HttpError:
        return after
    for event in events:
        m, name = event.get("metadata") or {}, event.get("event")
        if name == "setup.attempt.started":
            print(f"  attempt {m.get('attempt')} started: {m.get('attempt_kind')} request for {m.get('items_requested')} item(s) "
                  f"(caps {m.get('max_definitions')} definitions / {m.get('max_features')} features / {m.get('max_rules')} rules)")
        elif name == "review.attempt.started":
            print(f"  attempt {m.get('attempt')} started: {m.get('attempt_kind')} request for {m.get('items_requested')} item(s) "
                  f"(caps {m.get('max_proposals')} proposals / {m.get('max_observations')} observations / "
                  f"{m.get('max_new_rules')} new rules per proposal)")
        elif name == "validation.verdict" and "definitions" in m:
            print(f"  attempt {m.get('attempt')} validated: {m.get('items_valid', 0)} valid, {m.get('items_failing', 0)} failing"
                  + (", output truncated" if m.get("truncated") else "") + f" ({m.get('definitions', 0)} definitions, "
                  f"{m.get('features', 0)} features, {m.get('rules', 0)} rules)")
        elif name == "validation.verdict":
            print(f"  attempt {m.get('attempt')} validated: {m.get('items_valid', 0)} valid, {m.get('items_failing', 0)} failing"
                  + (", output truncated" if m.get("truncated") else "") + f" ({m.get('proposals', 0)} proposals, "
                  f"{m.get('proposals_failing', 0)} failing; {m.get('observations', 0)} observations, "
                  f"{m.get('observations_failing', 0)} failing)")
        elif name in ("setup.items_dropped", "review.items_dropped"):
            print(f"  dropped {m.get('items_dropped')} item(s) still invalid after the last attempt")
        after = max(after, int(event.get("sequence") or after))
    return after


def show_run(session, tid: str, run_id: str) -> None:
    attempts = session.call("GET", f"{base(tid)}/runs/{run_id}/attempts")
    for attempt in attempts:
        v, g = attempt.get("validation") or {}, attempt.get("generator") or {}
        errors = v.get("errors") or []
        print(f"  attempt {attempt['attempt']} ({v.get('attempt_kind', 'full')}): valid={v.get('valid')} provider={g.get('provider')} "
              f"model={g.get('model')} latency_ms={g.get('latency_ms')} errors={len(errors)}")
        for e in errors[:6]:
            if isinstance(e, dict):
                print(f"      - {e.get('item_id')} [{e.get('source')}/{e.get('code')}] {str(e.get('message'))[:160]}")
            else:
                print(f"      - {str(e)[:160]}")
    run = session.call("GET", f"{base(tid)}/runs/{run_id}")
    for occurrence in session.call("GET", f"{base(tid)}/runs/{run_id}/proposals"):
        if run.get("mode") == "setup":
            show_proposal(session, tid, occurrence["proposal_id"])
        else:
            show_review_proposal(session, tid, occurrence["proposal_id"], occurrence.get("duplicate", False))
    if run.get("mode") != "setup":
        print(f"  {run.get('observation_count', 0)} observation(s), {run.get('proposal_count', 0)} proposal(s) "
              f"(answer schema_version {run.get('response_schema_version')})")
        show_dropped(run.get("dropped_items"), "not part of this review")


def show_dropped(items: list[dict[str, Any]] | None, scope: str) -> None:
    if items:
        print(f"   Dropped during validation ({scope})")
        for d in items:
            label = f"{d.get('item_id')} ({d.get('section')}" + (f": {d['name']}" if d.get("name") else "") + ")"
            print(f"    [{d.get('cause', ''):10}] {label}: {'; '.join(d.get('reasons') or [])[:240]}")


def show_review_proposal(session, tid: str, proposal_id: str, duplicate: bool) -> None:
    p = session.call("GET", f"{base(tid)}/proposals/{proposal_id}")
    g, content = p.get("generator") or {}, p.get("content") or {}
    definition = content.get("definition") or {}
    print(f"  proposal {p['id']} {p['kind']} '{p.get('title')}' status={p['status']}"
          + (" (duplicate of an earlier proposal)" if duplicate else "") + f" generated by {g.get('provider')} / {g.get('model')}")
    print(f"    trigger: {definition.get('trigger_formula_text') or definition.get('trigger_formula_json')}; review "
          f"{definition.get('score_review_threshold')}, block {definition.get('score_block_and_review_threshold')}, "
          f"decline {definition.get('score_decline_threshold')}")
    for rule in definition.get("rules", []):
        print(f"    rule '{rule['name']}' (+{rule['score_modifier']}): {rule.get('formula_text') or rule.get('formula_json')}")


def show_proposal(session, tid: str, proposal_id: str) -> dict[str, Any]:
    p = session.call("GET", f"{base(tid)}/proposals/{proposal_id}")
    g = p.get("generator") or {}
    print(f"  proposal {p['id']} kind={p['kind']} status={p['status']} generated by {g.get('provider')} / {g.get('model')}")
    content, states = p["content"], {i["item_id"]: i for i in (p.get("setup") or {}).get("items", [])}

    def line(item_id, label, deps=None):
        s = states.get(item_id, {})
        dep = ", ".join(f"{d['kind']}:{d['name']}({d['source']})" for d in (deps or []))
        print(f"    [{s.get('status', 'pending'):8}] {item_id}: {label}" + (f"  depends on {dep}" if dep else ""))
    print("   Definitions")
    for d in content.get("definitions", []):
        line(d["item_id"], f"{d['kind']} {d['name']} ({d['table_name']}.{d['entity_field']} -> {d['value_field']})")
    if content.get("feature_set"):
        fs = content["feature_set"]
        print(f"   Model features ({fs['name']})")
        for f in fs["features"]:
            line(f["item_id"], f"{f['kind']} {f['name']}", f.get("depends_on"))
    if content.get("scenario"):
        sc = content["scenario"]
        print(f"   Rules ({sc['title']}; review {sc['score_review_threshold']}, block {sc['score_block_and_review_threshold']}, "
              f"decline {sc['score_decline_threshold']})")
        line(sc["item_id"], "trigger and thresholds", sc.get("depends_on"))
        for r in sc["rules"]:
            line(r["item_id"], f"{r['name']} (+{r['score_modifier']})", r.get("depends_on"))
    if content.get("dropped_items"):
        print("   Dropped during validation (not part of the suggestion)")
        for d in content["dropped_items"]:
            print(f"    [{d.get('cause', ''):8}] {d.get('item_id')} ({d.get('section')}): {'; '.join(d.get('reasons') or [])[:200]}")
    return p


def latest_setup(session, tid: str) -> dict[str, Any]:
    page = session.call("GET", f"{base(tid)}/proposals?kind=tenant_setup&limit=1")
    if not page.get("proposals"):
        raise DemoError("no tenant setup suggestion yet; run `demo.sh ai-assist suggest TENANT` first")
    return session.call("GET", f"{base(tid)}/proposals/{page['proposals'][0]['id']}")


def show(args: argparse.Namespace) -> None:
    tid, session = session_for(Config(), args.tenant)
    show_proposal(session, tid, latest_setup(session, tid)["id"])


def accept_and_apply(args: argparse.Namespace) -> None:
    """Accept every pending item of the latest suggestion as the tenant admin and apply it, in the same order as the
    UI: definitions through ingestion's own API, then the feature set (created disabled), then an unpublished
    scenario draft. Nothing is published, bound to an alias or trained."""
    tid, session = session_for(Config(), args.tenant)
    p = latest_setup(session, tid)
    pid, revision, content = p["id"], p["revision"], p["content"]
    for item in p["setup"]["items"]:
        if item["status"] == "pending" and item.get("section") != "feature_set":
            session.call("POST", f"{base(tid)}/proposals/{pid}/setup-items/{item['item_id']}/decision",
                         {"revision": revision, "decision": "accept", "expected_version": item["version"]},
                         headers={"Idempotency-Key": str(uuid.uuid4())})
    print(f"accepted the pending items of {pid}")
    for d in content.get("definitions", []):
        body = {k: v for k, v in d.items() if k in ("name", "table_name", "entity_field", "time_field", "value_field", "partition_field",
                                                    "segment_field", "value_window_days", "min_samples", "cardinality_cap",
                                                    "retention_days") and v is not None}
        if d["kind"] == "seen_value_set":
            body.pop("time_field", None)
        path = "profiles" if d["kind"] == "profile" else "seen-value-sets"
        try:
            session.call("POST", f"/api/ingestion/tenants/{tid}/{path}", body,
                         headers={"Idempotency-Key": f"ai-setup:{pid}:{revision}:{d['item_id']}"})
            print(f"  ingestion created {d['kind']} {d['name']}")
        except HttpError as exc:
            print(f"  ingestion {d['kind']} {d['name']}: HTTP {exc.status} {exc.body[:200]}")
    for section in ("definitions", "feature_set", "scenario"):
        deadline = time.monotonic() + args.wait
        while True:
            try:
                result = session.call("POST", f"{base(tid)}/proposals/{pid}/setup-apply", {"revision": revision, "section": section},
                                      headers={"Idempotency-Key": str(uuid.uuid4())})
                print(f"  applied {section}: {json.dumps({k: v for k, v in result.items() if k != 'proposal_id'})[:400]}")
                break
            except HttpError as exc:
                code = (exc.json() or {}).get("error", {}).get("code") if exc.body.startswith("{") else None
                if code == "dependencies_not_ready" and time.monotonic() < deadline:
                    print(f"  {section}: ingestion is still building a definition; retrying in 15 s")
                    time.sleep(15)
                    continue
                print(f"  {section}: HTTP {exc.status} {exc.body[:400]}")
                break
    show_proposal(session, tid, pid)


def logs(_: argparse.Namespace) -> None:
    print(run(ai_compose() + ["logs", "--tail", "120", SERVICE], check=False))


def down(_: argparse.Namespace) -> None:
    run(ai_compose() + ["rm", "-sf", SERVICE], check=False)
    print(f"{SERVICE} stopped and removed (its artifact volume is kept)")


def main() -> int:
    parser = argparse.ArgumentParser(prog="demo.sh ai-assist")
    sub = parser.add_subparsers(dest="cmd", required=True)
    for name, text in (("configure", "write .local/demo/adaptation-review config from .local/ai-assist.env"),
                       ("up", "configure, build and start the AI Assist worker")):
        c = sub.add_parser(name, help=text)
        c.add_argument("--replay", action="store_true",
                       help="use the canned replay provider regardless of .local/ai-assist.env (nothing leaves the machine)")
    sub.add_parser("check", help="run --check-provider in the worker container (one minimal model call)")
    for name, text in (("enable", "enable AI Assist model calls for a tenant as its administrator (audited; its data "
                                   "is then sent to the configured model provider)"),
                       ("disable", "disable AI Assist model calls for a tenant as its administrator (audited)")):
        e = sub.add_parser(name, help=text)
        e.add_argument("tenant", choices=["wallet-api", "disbursements"])
        e.add_argument("--reason", default="", help="recorded in the audit history (at most 2000 bytes)")
    s = sub.add_parser("suggest", help="queue a tenant setup suggestion as the tenant admin and wait for it")
    s.add_argument("tenant", choices=["wallet-api", "disbursements"])
    s.add_argument("--description", default="")
    s.add_argument("--timeout", type=int, default=900)
    rv = sub.add_parser("review", help="queue a manual review of the latest complete hour as the tenant admin and wait for "
                                       "it (with the replay provider: a canned review of disbursements showing a per-item correction)")
    rv.add_argument("tenant", choices=["wallet-api", "disbursements"])
    rv.add_argument("--timeout", type=int, default=900)
    sh = sub.add_parser("show", help="print the latest setup suggestion of a tenant")
    sh.add_argument("tenant", choices=["wallet-api", "disbursements"])
    ap = sub.add_parser("accept-all", help="accept every pending item of the latest suggestion and apply it (creates "
                                           "definitions, a disabled feature set and an unpublished scenario draft)")
    ap.add_argument("tenant", choices=["wallet-api", "disbursements"])
    ap.add_argument("--wait", type=int, default=600, help="seconds to wait for new definitions to become ready")
    sub.add_parser("logs")
    sub.add_parser("down", help="stop and remove the worker container")
    args = parser.parse_args()
    handlers = {"configure": lambda a: print(f"provider {configure(a.replay)}"), "up": up, "check": check,
                "enable": lambda a: set_model_calls(a, True), "disable": lambda a: set_model_calls(a, False), "suggest": suggest,
                "review": review,
                "show": show, "accept-all": accept_and_apply, "logs": logs, "down": down}
    try:
        handlers[args.cmd](args)
    except DemoError as exc:
        print(f"FAILED: {exc}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
