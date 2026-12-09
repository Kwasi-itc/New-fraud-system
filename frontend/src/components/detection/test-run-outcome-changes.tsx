"use client";

import { useState } from "react";
import { useInfiniteQuery, useQuery } from "@tanstack/react-query";
import { Card, CardContent } from "@/components/ui/card";
import {
  decisionEngineApi,
  TEST_RUN_OUTCOME_CHANGE_CATEGORIES,
  type PhantomRuleExecution,
  type TestRunComparison,
  type TestRunLiveComparison,
  type TestRunOutcomeChangeCategory,
} from "@/lib/decision-engine-api";
import {
  changedRuleExecutions,
  comparisonOutcomeLabel,
  omittedEvaluation,
  omittedEvaluationText,
  OUTCOME_CHANGE_LABELS,
} from "@/lib/test-run-comparison";
import { cn } from "@/lib/utils";
import { EvidenceNode } from "./rule-execution-inspector";
import { ruleOutcomeLabel } from "./rule-outcome";

// Draft-against-live comparison of a test run: category counts, a keyset-paged
// list of evaluations per category, and per decision the rules whose outcome
// changed with the draft's stored evaluation tree.

export const OUTCOME_CHANGES_PAGE_SIZE = 25;

const errorMessage = (error: unknown) => (error instanceof Error ? error.message : "The request failed.");
const decisionText = (triggered: boolean, outcome: string | undefined, score: number) =>
  triggered ? `${outcome || "no outcome"} · score ${score}` : "did not trigger";

function DraftEvidence({ execution }: { execution: PhantomRuleExecution }) {
  const omitted = omittedEvaluation(execution.evaluation);
  if (omitted) {
    return (
      <div role="note" aria-label="Evaluation tree not stored" className="space-y-1 rounded-lg border border-dashed border-slate-300 bg-slate-50 p-3 text-[13px] text-slate-700">
        <p>{omittedEvaluationText(omitted)}</p>
        <p>Recorded result: <strong>{ruleOutcomeLabel(execution.outcome)}</strong></p>
      </div>
    );
  }
  if (!execution.evaluation) return <p className="text-[13px] text-slate-600">No evaluation tree was stored for this rule.</p>;
  return <EvidenceNode node={execution.evaluation} />;
}

function RuleChange({ execution, liveSemantics, draftSemantics }: { execution: PhantomRuleExecution; liveSemantics: string; draftSemantics: string }) {
  return (
    <li className="space-y-3 rounded-xl border border-slate-200 p-4" aria-label={`Rule ${execution.rule_name}`}>
      <h5 className="text-[14px] font-semibold text-slate-950">{execution.rule_name}</h5>
      <div className="grid gap-3 lg:grid-cols-2">
        <section aria-label="Live" className="space-y-2">
          <p className="text-[12px] font-semibold uppercase text-slate-500">Live ({liveSemantics})</p>
          <p className="text-[13px] font-medium text-slate-900">{comparisonOutcomeLabel(execution.live_outcome, ruleOutcomeLabel)}</p>
          <p className="text-[12px] text-slate-500">Test runs store only the live rule&apos;s outcome, not its evaluation tree.</p>
        </section>
        <section aria-label="Draft" className="space-y-2">
          <p className="text-[12px] font-semibold uppercase text-slate-500">Draft ({draftSemantics})</p>
          <p className="text-[13px] font-medium text-slate-900">{ruleOutcomeLabel(execution.outcome)}{execution.skip_reason ? ` · ${execution.skip_reason}` : ""}</p>
          <DraftEvidence execution={execution} />
        </section>
      </div>
    </li>
  );
}

function DecisionRuleChanges({ tenantId, testRunId, comparison }: { tenantId: string; testRunId: string; comparison: TestRunComparison }) {
  const phantomId = comparison.phantom_decision_id;
  const executions = useQuery({
    queryKey: ["decision-engine", "phantom-rule-executions", tenantId, testRunId, phantomId],
    queryFn: () => decisionEngineApi.listPhantomRuleExecutions(tenantId, testRunId, phantomId!),
    enabled: Boolean(phantomId),
  });
  if (!phantomId) {
    return <p className="text-[13px] text-slate-600">The draft did not trigger for this record, so no draft decision or rule evidence was stored.</p>;
  }
  if (executions.isPending) return <p className="text-[13px] text-slate-500">Loading rule changes…</p>;
  if (executions.error) return <p role="alert" className="text-[13px] text-red-700">Rule changes could not be loaded: {errorMessage(executions.error)}</p>;
  const changed = changedRuleExecutions(executions.data.rule_executions);
  const liveOnly = Math.max(0, comparison.changed_rule_count - changed.length);
  if (!changed.length && !liveOnly) return <p className="text-[13px] text-slate-600">No rule outcome differs between live and draft for this decision.</p>;
  return (
    <div className="space-y-3">
      {changed.length ? (
        <ul aria-label="Rule changes" className="space-y-3">
          {changed.map((execution) => <RuleChange key={execution.id} execution={execution} liveSemantics={comparison.live_semantics} draftSemantics={comparison.draft_semantics} />)}
        </ul>
      ) : null}
      {liveOnly ? (
        <p className="text-[13px] text-slate-600">
          {liveOnly} changed rule{liveOnly === 1 ? " exists" : "s exist"} only in the live version; the draft stores no execution for {liveOnly === 1 ? "it" : "them"}.
        </p>
      ) : null}
    </div>
  );
}

function ComparisonRow({ tenantId, testRunId, comparison }: { tenantId: string; testRunId: string; comparison: TestRunComparison }) {
  const [open, setOpen] = useState(false);
  return (
    <li className="rounded-xl border border-slate-200">
      <button type="button" aria-expanded={open} onClick={() => setOpen((value) => !value)} className="flex w-full flex-wrap items-center justify-between gap-3 px-4 py-3 text-left">
        <span className="text-[13px] font-medium text-slate-950">{comparison.object_id}</span>
        <span className="text-[12px] text-slate-600">
          Live: {decisionText(comparison.live_triggered, comparison.live_outcome, comparison.live_score)} → Draft: {decisionText(comparison.draft_triggered, comparison.draft_outcome, comparison.draft_score)}
          {comparison.changed_rule_count ? ` · ${comparison.changed_rule_count} rule${comparison.changed_rule_count === 1 ? "" : "s"} changed` : ""}
        </span>
      </button>
      {open ? (
        <div className="border-t border-slate-200 p-4">
          <DecisionRuleChanges tenantId={tenantId} testRunId={testRunId} comparison={comparison} />
        </div>
      ) : null}
    </li>
  );
}

export function TestRunOutcomeChanges({ tenantId, testRunId }: { tenantId: string; testRunId: string }) {
  const [chosen, setChosen] = useState<TestRunOutcomeChangeCategory | null>(null);
  const counts = useQuery({
    queryKey: ["decision-engine", "test-run-outcome-changes", tenantId, testRunId, "counts"],
    queryFn: () => decisionEngineApi.getTestRunOutcomeChanges(tenantId, testRunId),
  });
  const firstChanged = TEST_RUN_OUTCOME_CHANGE_CATEGORIES.find((category) => category !== "unchanged" && (counts.data?.counts[category] ?? 0) > 0);
  const category = chosen ?? firstChanged ?? "trigger_changed";
  const list = useInfiniteQuery({
    queryKey: ["decision-engine", "test-run-outcome-changes", tenantId, testRunId, category],
    queryFn: ({ pageParam }) =>
      decisionEngineApi.getTestRunOutcomeChanges(tenantId, testRunId, { category, limit: OUTCOME_CHANGES_PAGE_SIZE, cursor: pageParam }),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (page) => page.next_cursor || undefined,
    enabled: counts.isSuccess,
  });
  const items = list.data?.pages.flatMap((page) => page.items ?? []) ?? [];

  return (
    <Card id="outcome-changes" className="scroll-mt-6 rounded-2xl border border-slate-200 shadow-none">
      <CardContent className="space-y-4 p-5">
        <div>
          <h3 className="text-[16px] font-semibold text-slate-950">Outcome changes</h3>
          <p className="text-[13px] text-slate-600">Every record evaluated in this test run, draft against live, by its largest change.</p>
        </div>
        {counts.isPending ? <p className="text-[13px] text-slate-500">Loading outcome changes…</p> : counts.error ? (
          <p role="alert" className="text-[13px] text-red-700">Outcome changes could not be loaded: {errorMessage(counts.error)}</p>
        ) : (
          <>
            <div role="radiogroup" aria-label="Outcome change category" className="grid gap-2 sm:grid-cols-3 xl:grid-cols-5">
              {TEST_RUN_OUTCOME_CHANGE_CATEGORIES.map((item) => (
                <button
                  key={item}
                  type="button"
                  role="radio"
                  aria-checked={item === category}
                  title={OUTCOME_CHANGE_LABELS[item].help}
                  onClick={() => setChosen(item)}
                  className={cn("rounded-xl border px-3 py-2 text-left", item === category ? "border-[#1f4f96] bg-blue-50" : "border-slate-200 bg-white")}
                >
                  <span className="block text-[12px] text-slate-600">{OUTCOME_CHANGE_LABELS[item].label}</span>
                  <span className="block text-[18px] font-semibold text-slate-950">{counts.data.counts[item].toLocaleString("en-US")}</span>
                </button>
              ))}
            </div>
            <p className="text-[12px] text-slate-500">{counts.data.total.toLocaleString("en-US")} evaluations in total. {OUTCOME_CHANGE_LABELS[category].help}</p>
            {list.isPending ? <p className="text-[13px] text-slate-500">Loading evaluations…</p> : list.error ? (
              <p role="alert" className="text-[13px] text-red-700">Evaluations could not be loaded: {errorMessage(list.error)}</p>
            ) : items.length === 0 ? (
              <p className="text-[13px] text-slate-500">No evaluations in this category.</p>
            ) : (
              <ul aria-label={`${OUTCOME_CHANGE_LABELS[category].label} evaluations`} className="space-y-2">
                {items.map((comparison) => <ComparisonRow key={comparison.id} tenantId={tenantId} testRunId={testRunId} comparison={comparison} />)}
              </ul>
            )}
            {list.hasNextPage ? (
              <button type="button" disabled={list.isFetchingNextPage} onClick={() => void list.fetchNextPage()} className="rounded-lg border border-slate-300 px-3 py-2 text-[13px] font-medium text-slate-800">
                {list.isFetchingNextPage ? "Loading…" : "Load more"}
              </button>
            ) : null}
          </>
        )}
      </CardContent>
    </Card>
  );
}

/** The live-vs-draft comparison of a single compared payload (semantics_parity.live_vs_draft). */
export function LiveVsDraftSummary({ comparison, parityError }: { comparison: TestRunLiveComparison | undefined; parityError?: string }) {
  if (!comparison && !parityError) return null;
  return (
    <Card className="rounded-2xl border border-slate-200 shadow-none">
      <CardContent aria-label="Live against draft" role="region" className="space-y-3 p-5">
        <h3 className="text-[16px] font-semibold text-slate-950">Live against draft</h3>
        {parityError ? <p className="text-[13px] text-amber-800">The per-semantics comparison could not be computed: {parityError}</p> : null}
        {comparison ? (
          <>
            <p className="text-[13px] text-slate-700">
              <strong>{OUTCOME_CHANGE_LABELS[comparison.category].label}.</strong> Live ({comparison.live_semantics}): {decisionText(comparison.live_triggered, comparison.live_outcome, comparison.live_score)}. Draft ({comparison.draft_semantics}): {decisionText(comparison.draft_triggered, comparison.draft_outcome, comparison.draft_score)}.
            </p>
            {comparison.rule_changes.length ? (
              <ul className="space-y-1 text-[13px] text-slate-700">
                {comparison.rule_changes.map((change) => (
                  <li key={`${change.rule_name}-${change.draft_rule_id ?? change.live_rule_id ?? ""}`}>
                    {change.rule_name}: {comparisonOutcomeLabel(change.live_outcome, ruleOutcomeLabel)} → {comparisonOutcomeLabel(change.draft_outcome, ruleOutcomeLabel)}
                    {change.matched_by === "name" ? " (matched by name)" : ""}
                  </li>
                ))}
              </ul>
            ) : null}
          </>
        ) : null}
      </CardContent>
    </Card>
  );
}
