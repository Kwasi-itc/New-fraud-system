"use client";
import {
  adaptationApi,
  type AssistFeedback,
  type AssistProposal,
  type ReviewCommand,
} from "@/lib/adaptation-api";
import { DecisionEngineApiError } from "@/lib/decision-engine-api";
import { useQueryClient } from "@tanstack/react-query";
import { ArrowLeft, Check, Info } from "lucide-react";
import Link from "next/link";
import { useRouter } from "next/navigation";
import { useContext, useEffect, useState } from "react";
import {
  actionClass,
  AssistContext,
  Badge,
  Card,
  date,
  Empty,
  enc,
  ErrorState,
  Fields,
  Json,
  label,
  Loading,
  Modal,
  Notice,
  observationPath,
  proposalPath,
  runPath,
  parseFormula,
  pretty,
  root,
  TextList,
  useFilters,
  useRead,
  type Pagination,
} from "./shared";

export function Formula({ value }: { value: string }) {
  let text = value;
  try {
    const render = (v: unknown, depth = 0): string => {
      if (depth > 12) return "…";
      if (!v || typeof v !== "object" || Array.isArray(v)) return pretty(v);
      const n = v as Record<string, unknown>;
      if ("constant" in n) return pretty(n.constant);
      const children = Array.isArray(n.children)
        ? n.children.map((c) => render(c, depth + 1))
        : [];
      const named =
        n.named_children && typeof n.named_children === "object"
          ? Object.entries(n.named_children).map(
              ([k, v]) => `${label(k)}: ${render(v, depth + 1)}`,
            )
          : [];
      return `${label(String(n.function ?? "condition"))}(${[...children, ...named].join(", ")})`;
    };
    text = render(JSON.parse(value));
  } catch {
    /* Legacy invalid AST remains visible as supplied text. */
  }
  return (
    <p className="break-words rounded-lg bg-slate-50 p-3 font-mono text-xs leading-6 [overflow-wrap:anywhere]">
      {text}
    </p>
  );
}

export function ScoreBands({ proposal }: { proposal: AssistProposal }) {
  const d = proposal.content?.definition;
  if (!d) return null;
  return (
    <div>
      <div
        className="grid grid-cols-4 gap-1"
        role="img"
        aria-label={`Review at ${d.score_review_threshold}, block and review at ${d.score_block_and_review_threshold}, decline at ${d.score_decline_threshold}`}
      >
        {["bg-emerald-200", "bg-amber-200", "bg-orange-300", "bg-red-200"].map(
          (c) => (
            <span key={c} className={`h-2 rounded-sm ${c}`} />
          ),
        )}
      </div>
      <div className="mt-4 space-y-2 text-xs">
        <p>Approve below {d.score_review_threshold}</p>
        <p>Review ≥ {d.score_review_threshold}</p>
        <p>Block and review ≥ {d.score_block_and_review_threshold}</p>
        <p>Decline ≥ {d.score_decline_threshold}</p>
      </div>
      <p className="mt-4 text-xs text-slate-500">
        Matching rules add points. These points decide the action; they are not
        the chance of fraud. The colours do not show the size of each score range.
      </p>
      <div className="mt-4">
        <Badge value={d.scoring_calibration?.status ?? "unavailable"} />
      </div>
    </div>
  );
}

function ProposedChanges({ proposal: p }: { proposal: AssistProposal }) {
  const rules = p.content?.definition.rules ?? [];
  const preserved = p.comparison?.rules.filter((r) => r.change === "preserved").length ?? 0;
  return (
    <Card title="What will change">
      <p className="text-sm leading-7">{p.content?.expected_impact}</p>
      <div className="mt-4 divide-y divide-slate-100">
        {rules.map((rule, index) => {
          const change = p.comparison?.rules.find((r) => r.index === index);
          if (change?.change === "preserved") return null;
          const baseline = p.baseline?.rules?.find(
            (r) => (r.stable_rule_id || r.id) === rule.stable_rule_id,
          );
          const oldDescription = baseline?.description;
          return (
            <div key={index} className="space-y-2 py-4">
              <h3 className="text-sm font-semibold">
                {p.kind === "new_scenario" || change?.change === "added"
                  ? "New rule"
                  : change?.change === "changed" ? "Update rule" : "Proposed rule"}: {rule.name}
              </h3>
              {typeof oldDescription === "string" && oldDescription && oldDescription !== rule.description ? (
                <p className="text-sm leading-6 text-slate-600">
                  <strong>Currently: </strong>{oldDescription}
                </p>
              ) : null}
              <p className="text-sm leading-6"><strong>Proposed: </strong>{rule.description || "A description was not recorded."}</p>
              <p className="text-sm text-slate-600">
                {change?.before_score != null
                  ? change.before_score === rule.score_modifier
                    ? `Keeps the existing ${rule.score_modifier} points.`
                    : `Points change from ${change.before_score} to ${rule.score_modifier}.`
                  : `${rule.score_modifier} points when this rule matches.`}
              </p>
            </div>
          );
        })}
      </div>
      {preserved > 0 ? <p className="mt-3 text-sm text-slate-600">{preserved} existing {preserved === 1 ? "rule stays" : "rules stay"} the same.</p> : null}
      {p.comparison?.trigger_changed ? <p className="mt-3 text-sm">The condition for running this scenario will also change. See Rules for the exact condition.</p> : null}
      {p.comparison?.thresholds.length ? (
        <div className="mt-4 space-y-2 text-sm">
          {p.comparison.thresholds.map((t) => (
            <p key={t.name}>
              {({score_review_threshold: "Review", score_block_and_review_threshold: "Block and review", score_decline_threshold: "Decline"} as Record<string, string>)[t.name] ?? label(t.name)}:
              {" "}{t.before == null ? `${t.after} points` : t.before === t.after ? `stays at ${t.after} points` : `${t.before} → ${t.after} points`}.
            </p>
          ))}
        </div>
      ) : null}
      <p className="mt-4 text-xs leading-6 text-slate-500">Approval creates a draft for you to check and test. It does not switch on these changes.</p>
    </Card>
  );
}

export function ReviewDialog({
  proposal,
  action,
  onClose,
}: {
  proposal: AssistProposal;
  action: "approve" | "reject" | "request_revision";
  onClose: () => void;
}) {
  const { tenant, scope } = useContext(AssistContext);
  const client = useQueryClient();
  const router = useRouter();
  const [reason, setReason] = useState("");
  const [explanation, setExplanation] = useState("");
  const [key] = useState(() => crypto.randomUUID());
  const [pending, setPending] = useState(false);
  const [error, setError] = useState<unknown>();
  const [submitted, setSubmitted] = useState(false);
  async function submit() {
    if (pending) return;
    setPending(true);
    setError(undefined);
    const command: ReviewCommand = {
      revision: proposal.revision ?? 1,
      expected_review_version: proposal.review_version,
      ...(action === "approve"
        ? {}
        : { action, reason_code: reason, explanation }),
    };
    try {
      setSubmitted(true);
      const result = await adaptationApi.review(
        tenant,
        proposal.id,
        command,
        action === "approve",
        key,
      );
      await client.invalidateQueries({
        queryKey: ["adaptation", scope, tenant],
      });
      if (result.draft) router.push(result.draft.editor_path);
      onClose();
    } catch (e) {
      setError(e);
      if (e instanceof DecisionEngineApiError && e.status === 409)
        await client.invalidateQueries({
          queryKey: ["adaptation", scope, tenant],
        });
    } finally {
      setPending(false);
    }
  }
  return (
    <Modal
      title={
        action === "approve"
          ? "Approve and create draft"
          : action === "reject"
            ? "Reject proposal"
            : "Request revision"
      }
      onClose={() => {
        if (!pending) onClose();
      }}
    >
      <p className="text-sm leading-7">
        {action === "approve"
          ? `Create an editable, unpublished ${proposal.kind === "new_scenario" ? "new scenario" : "scenario revision"} from “${proposal.title}”. The current model and baseline will be checked again.`
          : "Give a specific reason so subsequent reviews can take your feedback into account."}
      </p>
      {action !== "approve" ? (
        <>
          <label className="block text-sm font-semibold">
            Reason
            <select
              disabled={submitted}
              aria-label="Reason"
              className="mt-2 block w-full rounded-lg border border-slate-200 p-3"
              value={reason}
              onChange={(e) => setReason(e.target.value)}
            >
              <option value="">Select a reason</option>
              {[
                "insufficient_evidence",
                "legitimate_pattern",
                "false_positive_risk",
                "duplicate_coverage",
                "score_not_justified",
                "unsupported_data",
                "other",
              ].map((v) => (
                <option key={v} value={v}>
                  {label(v)}
                </option>
              ))}
            </select>
          </label>
          <label className="block text-sm font-semibold">
            Explanation
            <textarea
              disabled={submitted}
              aria-label="Explanation"
              maxLength={10000}
              rows={4}
              className="mt-2 block w-full rounded-lg border border-slate-200 p-3 font-normal"
              value={explanation}
              onChange={(e) => setExplanation(e.target.value)}
            />
          </label>
          {action === "request_revision" ? (
            <Notice>
              Your request will be considered in a subsequent scheduled review.
              No model job starts from this dialog.
            </Notice>
          ) : null}
        </>
      ) : null}
      {error ? (
        <div role="alert" className="text-sm text-red-800">
          {error instanceof Error ? error.message : "Review failed."}
          {error instanceof DecisionEngineApiError && error.status === 409 ? (
            <p className="mt-2">
              The proposal was refreshed. Close this dialog to inspect its
              current state. Your explanation remains here.
            </p>
          ) : null}
        </div>
      ) : null}
      <div className="flex justify-end gap-2">
        <button className={actionClass} disabled={pending} onClick={onClose}>
          Cancel
        </button>
        <button
          className={`${actionClass} primary`}
          disabled={
            pending ||
            (action !== "approve" && (!reason || !explanation.trim())) ||
            (error instanceof DecisionEngineApiError && error.status === 409)
          }
          onClick={() => void submit()}
        >
          {pending
            ? "Saving…"
            : error
              ? "Retry same command"
              : action === "approve"
                ? "Create draft"
                : "Save feedback"}
          <Check className="size-4" />
        </button>
      </div>
    </Modal>
  );
}

export function ProposalEntry({ id }: { id: string }) {
  const query = useRead<AssistProposal>(`proposals/${enc(id)}`);
  const router = useRouter();
  useEffect(() => {
    if (query.data) router.replace(proposalPath(query.data.run_id, id));
  }, [query.data, id, router]);
  return query.error ? (
    <ErrorState error={query.error} retry={() => void query.refetch()} />
  ) : (
    <Loading />
  );
}

export function ProposalDetail({
  id,
  contextRunId,
}: {
  id: string;
  contextRunId: string;
}) {
  const router = useRouter();
  const query = useRead<AssistProposal>(`proposals/${enc(id)}`);
  const occurrence = useRead<{ proposal_id: string }[]>(
    `runs/${enc(contextRunId)}/proposals`,
  );
  const feedback = useRead<{
    feedback: AssistFeedback[];
    pagination: Pagination;
  }>(`proposals/${enc(id)}/feedback`);
  const { capabilities } = useContext(AssistContext);
  const [action, setAction] = useState<
    "approve" | "reject" | "request_revision" | null
  >(null);
  const { search, set } = useFilters();
  const tab = search.get("tab") ?? "rules";
  const [technicalOpen, setTechnicalOpen] = useState(false);
  if (query.isPending || occurrence.isPending) return <Loading />;
  if (query.error)
    return (
      <ErrorState error={query.error} retry={() => void query.refetch()} />
    );
  const p = query.data;
  if (occurrence.error) return <ErrorState error={occurrence.error} retry={() => void occurrence.refetch()} />;
  if (!occurrence.data.some(item => item.proposal_id === id)) return <Empty>This proposal was not recorded in the selected run.</Empty>;
  const content = p.content;
  const d = content?.definition;
  return (
    <div className="ai-stack">
      <Link className="ai-link" href={`${runPath(contextRunId)}/proposals`}>
        <ArrowLeft className="size-4" />
        All proposals in this run
      </Link>
      <div className="ai-row">
        <Badge value={p.status} />
        <Badge value={p.kind} />
        {p.run_id !== contextRunId ? (
          <Link className="ai-link ml-auto" href={runPath(p.run_id)}>
            Originally proposed in run {p.run_id.slice(0, 8)}
          </Link>
        ) : null}
      </div>
      {p.baseline_current === false ? (
        <Notice>
          The live baseline changed after this proposal was generated. Request a
          fresh proposal before approving.
        </Notice>
      ) : null}
      <section className="ai-frame">
        <div className="p-6">
          <h2 className="text-lg font-semibold tracking-tight">
            {p.title || "Proposal details"}
          </h2>
          <p className="mt-3 text-sm leading-7 text-slate-600">
            {content?.rationale}
          </p>
          <p className="mt-3 text-xs text-slate-500">
            Revision {p.revision} · {p.object_type} · {date(p.created_at)}
          </p>
        </div>
      </section>
      <ProposedChanges proposal={p} />
      <Card title="Proposed rule change">
        <details>
          <summary className="cursor-pointer text-sm font-semibold">View technical rule details</summary>
        {d?.rules.length ? (
          d.rules.map((rule, index) => {
            const before = p.baseline?.rules?.find(
              (item) =>
                (item.stable_rule_id || item.id) === rule.stable_rule_id &&
                rule.stable_rule_id,
            );
            return (
              <div key={index} className={index ? "mt-6" : ""}>
                <h3>{rule.name}</h3>
                <p className="ai-copy mt-2">{rule.description}</p>
                <div className="ai-change">
                  <div>
                    <small>
                      {p.kind === "new_scenario"
                        ? "New rule"
                        : "Current · captured baseline"}
                    </small>
                    {before?.formula ? (
                      <Formula
                        value={
                          typeof before.formula === "string"
                            ? before.formula
                            : JSON.stringify(before.formula)
                        }
                      />
                    ) : (
                      <p className="ai-copy">
                        {p.kind === "new_scenario"
                          ? "No existing rule"
                          : "Baseline rule was not captured."}
                      </p>
                    )}
                  </div>
                  <ArrowLeft className="size-4 rotate-180" />
                  <div>
                    <small>Proposed · unpublished</small>
                    <Formula value={rule.formula_json} />
                    <p className="ai-cell-sub">
                      {rule.score_modifier > 0 ? "+" : ""}
                      {rule.score_modifier} points
                    </p>
                  </div>
                </div>
                <p className="ai-copy">{rule.score_justification?.rationale}</p>
              </div>
            );
          })
        ) : (
          <Empty>No structured rule definition was recorded.</Empty>
        )}
        </details>
      </Card>
      <Card title="Supporting observations" flush>
        {content?.observation_ids?.length ? (
          <div className="ai-findings">
            {content.observation_ids.map((o) => (
              <div
                className="ai-click-row"
                key={o}
                onClick={() => router.push(observationPath(p.run_id, o))}
              >
                <button type="button" className="ai-row-title">
                  {o}
                </button>
                <Badge value="observation" />
              </div>
            ))}
          </div>
        ) : (
          <Empty>No linked findings were recorded.</Empty>
        )}
      </Card>
      {p.scenario_id ? (
        <Card title="Source scenario">
          <Link className="ai-link" href={`/detection/${enc(p.scenario_id)}`}>
            Open the scenario behind this proposal
          </Link>
          {p.baseline_iteration_id ? (
            <p className="ai-cell-sub">
              Captured iteration {p.baseline_iteration_id.slice(0, 8)}.
              Comparisons use this saved version.
            </p>
          ) : null}
        </Card>
      ) : null}
      <Card title="Validation before publishing">
        <TextList items={content?.validation_plan} />
        {content?.limitations?.length ? (
          <>
            <h3 className="mt-5 mb-3">Limitations</h3>
            <TextList items={content.limitations} />
          </>
        ) : null}
      </Card>
      <div className="ai-note amber">
        <Info className="size-4 shrink-0" />
        <span>
          Approval creates an editable draft. It does not publish the scenario
          or change live decisions.
        </span>
      </div>
      <div className="ai-dialog-actions">
        {p.draft?.available === false ? (
          <Notice>
            The created draft is no longer available. Its approval history is
            preserved.
          </Notice>
        ) : p.draft ? (
          <Link className={actionClass} href={p.draft.editor_path}>
            Open created draft
          </Link>
        ) : p.status === "pending" ? (
          <>
            {capabilities.includes("adaptation:approve") &&
            capabilities.includes("scenarios:write") ? (
              <button
                className={`${actionClass} primary`}
                disabled={p.baseline_current === false}
                onClick={() => setAction("approve")}
              >
                Approve and create draft
              </button>
            ) : null}
            {capabilities.includes("adaptation:review") ? (
              <>
                <button
                  className={actionClass}
                  onClick={() => setAction("request_revision")}
                >
                  Request revision
                </button>
                <button
                  className={actionClass}
                  onClick={() => setAction("reject")}
                >
                  Reject
                </button>
              </>
            ) : null}
          </>
        ) : null}
      </div>

      <details
        className="ai-frame ai-details"
        open={technicalOpen}
        onToggle={(event) => setTechnicalOpen(event.currentTarget.open)}
      >
        <summary>Scoring, validation, comparison, and review history</summary>
        {technicalOpen ? (
          <div className="ai-panel-body ai-stack">
            <nav
              aria-label="Proposal sections"
              className="flex flex-wrap gap-2"
            >
              {["rules", "comparison", "scoring", "validation", "history"].map(
                (t) => (
                  <button
                    key={t}
                    className={`${actionClass} ${tab === t ? "border-blue-200 bg-blue-50" : ""}`}
                    aria-current={tab === t ? "page" : undefined}
                    onClick={() => set("tab", t)}
                  >
                    {label(t)}
                  </button>
                ),
              )}
            </nav>
            {tab === "rules" ? (
              <>
                <Card title="Scenario trigger">
                  <Formula value={d?.trigger_formula_json ?? "Unavailable"} />
                </Card>
                {d?.rules.map((r, i) => (
                  <Card
                    key={i}
                    title={r.name}
                    subtitle={`${r.score_modifier > 0 ? "+" : ""}${r.score_modifier} points`}
                  >
                    <p className="mb-3 text-sm leading-6">{r.description}</p>
                    <Formula value={r.formula_json} />
                    <p className="mt-4 text-sm leading-7">
                      {r.score_justification?.rationale}
                    </p>
                    <p className="mt-3 text-sm leading-7 text-slate-600">
                      {r.score_justification?.relative_weight_explanation}
                    </p>
                    <p className="mt-3 text-xs text-slate-500">
                      Alone:{" "}
                      {label(
                        r.score_justification?.standalone_outcome ??
                          "unavailable",
                      )}
                    </p>
                    <Json
                      value={parseFormula(r.formula_json)}
                      title="View rule AST"
                    />
                  </Card>
                ))}
              </>
            ) : null}
            {tab === "comparison" ? (
              <Card
                title="Captured baseline compared with proposal"
                subtitle="The baseline is the version captured for this review, not today's mutable configuration"
              >
                {p.kind === "new_scenario" ? (
                  <Notice>
                    This proposal creates a new scenario. There is no existing
                    baseline to replace.
                  </Notice>
                ) : (
                  <>
                    <Fields
                      value={{
                        baseline_iteration: p.baseline_iteration_id,
                        live_baseline_unchanged: p.baseline_current,
                      }}
                    />
                    <div className="mt-5 grid gap-5 lg:grid-cols-2">
                      <div>
                        <h3 className="mb-3 font-semibold">
                          Captured configuration
                        </h3>
                        <Fields value={p.baseline?.scenario ?? {}} />
                        <Json
                          value={p.baseline?.rules}
                          title="Captured rules"
                        />
                      </div>
                      <div>
                        <h3 className="mb-3 font-semibold">
                          Proposed configuration
                        </h3>
                        <Fields
                          value={{
                            review_threshold: d?.score_review_threshold,
                            block_and_review_threshold:
                              d?.score_block_and_review_threshold,
                            decline_threshold: d?.score_decline_threshold,
                          }}
                        />
                        {d?.rules.map((r, i) => {
                          const baseline = p.baseline?.rules?.find(
                            (b) =>
                              (b.stable_rule_id || b.id) === r.stable_rule_id,
                          );
                          return (
                            <div
                              key={i}
                              className="mt-3 rounded-lg border border-slate-200 p-3"
                            >
                              <span className="text-sm font-semibold">
                                {r.name}
                              </span>
                              <div className="mt-2">
                                <Badge
                                  value={
                                    p.comparison?.rules.find(
                                      (item) => item.index === i,
                                    )?.change ??
                                    (baseline ? "changed" : "added")
                                  }
                                />
                              </div>
                              <p className="mt-2 text-xs text-slate-500">
                                Points:{" "}
                                {baseline
                                  ? String(baseline.score_modifier)
                                  : "new"}{" "}
                                → {r.score_modifier}
                              </p>
                            </div>
                          );
                        })}
                      </div>
                    </div>
                    <Notice>
                      Schedule, evaluation semantics and supported unrelated
                      rule configuration are inherited. Scenarios with side
                      configurations not covered by this proposal require manual
                      conversion.
                    </Notice>
                  </>
                )}
              </Card>
            ) : null}
            {tab === "scoring" ? (
              <>
                <Card title="Why these outcome boundaries?">
                  <div className="mb-5">
                    <ScoreBands proposal={p} />
                  </div>
                  <div className="grid gap-5 md:grid-cols-2">
                    {Object.entries(d?.outcome_justifications ?? {}).map(
                      ([name, j]) => (
                        <div
                          key={name}
                          className="rounded-lg border border-slate-200 p-4"
                        >
                          <Badge value={name} />
                          <p className="mt-3 text-sm leading-7">
                            {j.rationale}
                          </p>
                          <p className="mt-2 text-xs leading-6 text-slate-500">
                            {j.operational_effect}
                          </p>
                        </div>
                      ),
                    )}
                  </div>
                </Card>
                <Card title="Declared outcome examples">
                  <div className="divide-y">
                    {d?.outcome_examples?.map((e, i) => (
                      <div key={i} className="py-3">
                        <div className="flex justify-between">
                          <span className="text-sm font-semibold">
                            {e.total_score} points
                          </span>
                          <Badge value={e.expected_outcome} />
                        </div>
                        <p className="mt-2 text-sm text-slate-600">
                          {e.explanation}
                        </p>
                        <p className="mt-2 text-xs text-slate-500">
                          Matched rules:{" "}
                          {e.matched_rule_indexes
                            .map((n) => d.rules[n]?.name ?? n)
                            .join(", ") || "None"}
                        </p>
                      </div>
                    ))}
                  </div>
                  <TextList items={d?.scoring_calibration?.limitations} />
                  <Json
                    value={p.validation?.scoring_analysis}
                    title="Independently computed scoring analysis"
                  />
                </Card>
              </>
            ) : null}
            {tab === "validation" ? (
              <Card
                title="Saved validation"
                subtitle="AST validation establishes compatibility; it is not a historical fraud backtest"
              >
                <Json
                  value={p.validation}
                  title="Validation results and warnings"
                />
                <TextList items={content?.validation_plan} />
              </Card>
            ) : null}
            {tab === "history" ? (
              <Card title="Review history">
                {feedback.error ? (
                  <ErrorState
                    error={feedback.error}
                    retry={() => void feedback.refetch()}
                  />
                ) : feedback.isPending ? (
                  <Loading />
                ) : feedback.data.feedback.length ? (
                  <div className="divide-y">
                    {feedback.data.feedback.map((f) => (
                      <div key={f.id} className="space-y-2 py-4">
                        <div className="flex flex-wrap justify-between gap-2">
                          <Badge value={f.action} />
                          <span className="text-xs text-slate-500">
                            {date(f.created_at)}
                          </span>
                        </div>
                        <p className="text-xs text-slate-500">
                          Actor {f.actor_id} · Revision {f.revision} ·{" "}
                          {label(f.reason_code)}
                        </p>
                        <p className="whitespace-pre-wrap text-sm leading-7">
                          {f.explanation || "Approved into a scenario draft."}
                        </p>
                        {f.revision_outcome ? (
                          <Notice>
                            {label(f.revision_outcome)}:{" "}
                            {f.revision_explanation}
                          </Notice>
                        ) : null}
                        {f.updated_proposal_id ? (
                          <Link
                            className="text-sm text-[#1f4f96]"
                            href={`${root}/proposals/${f.updated_proposal_id}`}
                          >
                            Open related proposal →
                          </Link>
                        ) : null}
                      </div>
                    ))}
                  </div>
                ) : (
                  <Empty>No review action has been recorded.</Empty>
                )}
                {p.lineage?.map((l, i) => (
                  <Link
                    key={i}
                    className={`${actionClass} mr-2 mt-3`}
                    href={`${root}/proposals/${l.proposal_id === id ? l.parent_proposal_id : l.proposal_id}`}
                  >
                    Related proposal
                  </Link>
                ))}
              </Card>
            ) : null}
          </div>
        ) : null}
      </details>
      {action ? (
        <ReviewDialog
          proposal={p}
          action={action}
          onClose={() => setAction(null)}
        />
      ) : null}
    </div>
  );
}
