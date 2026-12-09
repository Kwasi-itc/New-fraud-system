"use client";

import Link from "next/link";
import { Fragment, useState, type ReactNode } from "react";
import { useInfiniteQuery, useQuery } from "@tanstack/react-query";
import { anomalyApi, type AnomalyComparison, type AnomalyDisagreement, type AnomalyGateTest, type AnomalyModel } from "@/lib/anomaly-api";
import { decisionEngineApi, DecisionEngineApiError } from "@/lib/decision-engine-api";
import { parseAnomalyExplanation } from "@/lib/anomaly-explanation";
import { AnomalyExplanationView } from "@/components/detection/anomaly-explanation";
import {
  APPROVAL_REASONS,
  formatInstant,
  formatNumber,
  formatPercent,
  GATE_TESTS,
  humanize,
  OPERATOR_SYMBOLS,
  shortId,
} from "@/lib/anomaly-presentation";
import { cn } from "@/lib/utils";
import { ApproximateBadge, DefinitionList, errorText, LoadMore, Notice, StatusBadge, useModels } from "./shared";

// Series colours, validated as a two-slot categorical palette on white
// (dataviz validate_palette: lightness, chroma, CVD and contrast all pass).
const ACTIVE_COLOR = "#d97706";
const CANDIDATE_COLOR = "#1f4f96";

function testValue(test: AnomalyGateTest) {
  if (test.name === "alert_rate_change") return formatPercent(test.value);
  return formatNumber(test.value, 3);
}

function testLimit(test: AnomalyGateTest) {
  if (test.name === "alert_rate_change") return formatPercent(test.limit);
  return formatNumber(test.limit, 3);
}

export function GateTests({ tests }: { tests: AnomalyGateTest[] }) {
  if (tests.length === 0) return <p className="text-sm text-slate-500">No gate tests were recorded.</p>;
  return (
    <table aria-label="Gate tests" className="w-full border-collapse text-left text-[13px]">
      <thead className="border-b border-slate-200 text-[11px] uppercase tracking-wide text-slate-500">
        <tr><th scope="col" className="py-2 pr-3">Test</th><th scope="col" className="py-2 pr-3">Value</th><th scope="col" className="py-2 pr-3">Limit</th><th scope="col" className="py-2">Result</th></tr>
      </thead>
      <tbody>
        {tests.map((test, index) => {
          const spec = test.name ? GATE_TESTS[test.name] : undefined;
          return (
            <tr key={`${test.name}-${index}`} className="border-b border-slate-100 align-top last:border-b-0">
              <th scope="row" className="py-2 pr-3 font-medium text-slate-900">
                {spec?.label ?? humanize(test.name ?? "test")}
                {spec ? <span className="mt-0.5 block text-xs font-normal text-slate-500">{spec.text}</span> : null}
                {test.note ? <span className="mt-0.5 block text-xs font-normal text-slate-600">{test.note}</span> : null}
              </th>
              <td className="py-2 pr-3">{test.value === null ? "undefined" : testValue(test)}</td>
              <td className="py-2 pr-3">{spec ? `${spec.comparison === "below" ? "at least" : "at most"} ${testLimit(test)}` : testLimit(test)}</td>
              <td className="py-2">
                {test.tripped
                  ? <span className="rounded-md border border-red-200 bg-red-50 px-2 py-[2px] text-[11px] font-semibold text-red-700">Tripped</span>
                  : <span className="rounded-md border border-slate-200 bg-slate-50 px-2 py-[2px] text-[11px] font-semibold text-slate-600">Within limit</span>}
              </td>
            </tr>
          );
        })}
      </tbody>
    </table>
  );
}

export function ThresholdTable({ comparison }: { comparison: AnomalyComparison }) {
  const thresholds = comparison.thresholds ?? [];
  return (
    <div className="space-y-2">
      <p className="text-xs text-slate-600">
        {comparison.threshold_source === "live_rule"
          ? "Thresholds are the constants that live rules compare anomaly_score of this alias with."
          : "No live rule compares this alias with a constant, so the configured fallback cut-offs (score ≥ cut-off) are used."}
        {comparison.threshold_note ? ` ${comparison.threshold_note}` : ""}
      </p>
      {thresholds.length === 0 ? <p className="text-sm text-slate-500">No thresholds were evaluated.</p> : (
        <div className="overflow-x-auto">
          <table aria-label="Alert rates at thresholds" className="w-full min-w-[640px] border-collapse text-left text-[13px]">
            <thead className="border-b border-slate-200 text-[11px] uppercase tracking-wide text-slate-500">
              <tr>
                <th scope="col" className="py-2 pr-3">Threshold</th>
                <th scope="col" className="py-2 pr-3">Source</th>
                <th scope="col" className="py-2 pr-3">Active alert rate</th>
                <th scope="col" className="py-2 pr-3">Candidate alert rate</th>
                <th scope="col" className="py-2 pr-3">Change</th>
                <th scope="col" className="py-2">Result</th>
              </tr>
            </thead>
            <tbody>
              {thresholds.map((threshold, index) => (
                <tr key={index} className="border-b border-slate-100 last:border-b-0">
                  <th scope="row" className="py-2 pr-3 font-medium">score {OPERATOR_SYMBOLS[threshold.operator ?? "gte"] ?? threshold.operator} {formatNumber(threshold.value, 2)}</th>
                  <td className="py-2 pr-3 text-slate-600">
                    {threshold.source === "live_rule"
                      ? threshold.scenario_id
                        ? <Link className="text-[#1f4f96] underline" href={`/detection/scenarios/${encodeURIComponent(threshold.scenario_id)}`}>{threshold.rule_name ?? "Live rule"}</Link>
                        : threshold.rule_name ?? "Live rule"
                      : "Configured cut-off"}
                  </td>
                  <td className="py-2 pr-3">{comparison.first_model ? "no active model" : formatPercent(threshold.active_alert_rate)}</td>
                  <td className="py-2 pr-3">{formatPercent(threshold.candidate_alert_rate)}</td>
                  <td className="py-2 pr-3">
                    {threshold.abs_change == null ? "—" : `${threshold.abs_change >= 0 ? "+" : ""}${formatPercent(threshold.abs_change)} absolute`}
                    {threshold.relative_tested && threshold.rel_change != null ? <span className="block text-xs text-slate-500">{formatPercent(threshold.rel_change)} relative</span> : null}
                  </td>
                  <td className="py-2">{threshold.tripped ? <span className="rounded-md border border-red-200 bg-red-50 px-2 py-[2px] text-[11px] font-semibold text-red-700">Tripped</span> : <span className="text-[12px] text-slate-600">Within limit</span>}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </div>
  );
}

/**
 * Score distributions of the active model and the candidate over the same
 * shadow sample: 20 bins of width 5 over 0–100, drawn as paired bars with a
 * shared count axis, a legend and an equivalent table.
 */
export function ScoreHistograms({ comparison }: { comparison: AnomalyComparison }) {
  const active = comparison.histograms?.active ?? [];
  const candidate = comparison.histograms?.candidate ?? [];
  const binWidth = comparison.histograms?.bin_width ?? 5;
  const bins = Math.max(active.length, candidate.length);
  if (bins === 0) return <p className="text-sm text-slate-500">No score distribution was recorded.</p>;
  const max = Math.max(1, ...active, ...candidate);
  const width = 640, height = 180, left = 40, bottom = 24, top = 8;
  const plotWidth = width - left - 8, plotHeight = height - bottom - top;
  const slot = plotWidth / bins;
  const bar = Math.max(2, (slot - 6) / 2);
  const y = (count: number) => top + plotHeight - (count / max) * plotHeight;
  const label = (index: number) => `${index * binWidth}–${(index + 1) * binWidth}`;
  const series = comparison.first_model ? [{ name: "Candidate", color: CANDIDATE_COLOR, values: candidate }] : [
    { name: "Active model", color: ACTIVE_COLOR, values: active },
    { name: "Candidate", color: CANDIDATE_COLOR, values: candidate },
  ];
  return (
    <figure className="space-y-2">
      <div className="flex flex-wrap gap-4 text-xs text-slate-700" aria-hidden="true">
        {series.map((item) => (
          <span key={item.name} className="inline-flex items-center gap-1.5"><span className="inline-block size-2.5 rounded-sm" style={{ background: item.color }} />{item.name}</span>
        ))}
      </div>
      <svg viewBox={`0 0 ${width} ${height}`} role="img" aria-label={`Score distribution of ${series.map((item) => item.name.toLowerCase()).join(" and ")} in ${bins} bins of ${binWidth} points. The table below lists every count.`} className="h-auto w-full max-w-[720px]">
        <line x1={left} x2={width - 8} y1={top + plotHeight} y2={top + plotHeight} stroke="#cbd5e1" />
        <line x1={left} x2={width - 8} y1={top} y2={top} stroke="#eef2f7" />
        <text x={left - 6} y={top + 4} textAnchor="end" fontSize="10" fill="#64748b">{max}</text>
        <text x={left - 6} y={top + plotHeight} textAnchor="end" fontSize="10" fill="#64748b">0</text>
        {Array.from({ length: bins }, (_, index) => {
          const x0 = left + index * slot + 2;
          return (
            <g key={index}>
              {series.map((item, s) => {
                const count = item.values[index] ?? 0;
                const x = series.length === 1 ? x0 + (slot - 4 - bar) / 2 : x0 + s * (bar + 2);
                return (
                  <rect key={item.name} x={x} y={y(count)} width={bar} height={Math.max(0, top + plotHeight - y(count))} rx={2} fill={item.color}>
                    <title>{`${item.name}, score ${label(index)}: ${count}`}</title>
                  </rect>
                );
              })}
              {index % 4 === 0 ? <text x={x0} y={height - 8} fontSize="10" fill="#64748b">{index * binWidth}</text> : null}
            </g>
          );
        })}
        <text x={width - 8} y={height - 8} textAnchor="end" fontSize="10" fill="#64748b">100</text>
      </svg>
      <details className="text-xs">
        <summary className="cursor-pointer font-semibold text-[#1f4f96]">Show distribution as a table</summary>
        <table aria-label="Score distribution" className="mt-2 w-full max-w-[480px] border-collapse text-left">
          <thead className="text-slate-500"><tr><th scope="col" className="py-1 pr-3">Score</th>{series.map((item) => <th key={item.name} scope="col" className="py-1 pr-3">{item.name}</th>)}</tr></thead>
          <tbody>{Array.from({ length: bins }, (_, index) => <tr key={index} className="border-t border-slate-100"><th scope="row" className="py-1 pr-3 font-normal">{label(index)}</th>{series.map((item) => <td key={item.name} className="py-1 pr-3">{item.values[index] ?? 0}</td>)}</tr>)}</tbody>
        </table>
      </details>
    </figure>
  );
}

function ModelColumn({ title, model, modelId, quantiles, approximate, color }: { title: string; model?: AnomalyModel; modelId?: string | null; quantiles?: { p50?: number; p90?: number; p99?: number }; approximate?: boolean; color: string }) {
  const metadata = model?.training_metadata ?? {};
  const rows: Array<[string, ReactNode]> = [
    ["Model", modelId ? <span className="font-mono text-xs">{modelId}</span> : "None"],
  ];
  if (model) {
    rows.push(["Status", <StatusBadge key="status" status={model.status} />]);
    rows.push(["Submitted", formatInstant(model.submitted_at)]);
    rows.push(["Trees / inputs", `${model.num_trees} trees · ${model.num_inputs} inputs`]);
    if (typeof metadata.rows === "number") rows.push(["Training rows", formatNumber(metadata.rows, 0)]);
  }
  if (quantiles) rows.push(["Score p50 / p90 / p99", `${formatNumber(quantiles.p50, 1)} / ${formatNumber(quantiles.p90, 1)} / ${formatNumber(quantiles.p99, 1)}`]);
  return (
    <div className="min-w-0 rounded-xl border border-slate-200 p-4" style={{ borderTop: `3px solid ${color}` }}>
      <div className="mb-3 flex flex-wrap items-center gap-2"><h3 className="text-sm font-semibold text-slate-950">{title}</h3>{approximate || model?.approximate ? <ApproximateBadge subject={title === "Candidate" ? "candidate" : "active model"} /> : null}</div>
      <DefinitionList rows={rows} />
    </div>
  );
}

export function ComparisonView({ comparison, provisional, candidate, active }: { comparison: AnomalyComparison; provisional: boolean; candidate?: AnomalyModel; active?: AnomalyModel }) {
  const sample = comparison.sample ?? {};
  const reason = comparison.approval_reason ? APPROVAL_REASONS[comparison.approval_reason] : undefined;
  return (
    <div className="space-y-5">
      {provisional ? (
        <Notice tone="warning" label="Provisional comparison">
          <strong>Provisional.</strong> The candidate is still shadowing. This comparison is computed now from at most its 5,000 newest usable shadow scores and is not stored; the gate has not decided yet.
        </Notice>
      ) : null}
      <div className="grid gap-4 md:grid-cols-2">
        <ModelColumn title="Active model" model={active} modelId={comparison.active_model_id ?? null} quantiles={comparison.first_model ? undefined : comparison.active_quantiles} approximate={comparison.active_approximate} color={ACTIVE_COLOR} />
        <ModelColumn title="Candidate" model={candidate} modelId={comparison.candidate_model_id} quantiles={comparison.candidate_quantiles} approximate={comparison.candidate_approximate} color={CANDIDATE_COLOR} />
      </div>
      {comparison.first_model ? <Notice tone="info">The alias has no active model: there is nothing to compare with, so only the candidate&apos;s scores are shown.</Notice> : null}
      <div className="grid gap-4 lg:grid-cols-2">
        <div className="space-y-2 rounded-xl border border-slate-200 p-4">
          <h3 className="text-sm font-semibold">Gate outcome</h3>
          <DefinitionList rows={[
            ["Outcome", humanize(comparison.outcome)],
            ["Material difference", comparison.material ? "Yes" : "No"],
            ...(reason ? [["Reason", <span key="reason"><strong>{reason.label}.</strong> {reason.text}</span>] as [string, ReactNode]] : []),
            ["Computed", formatInstant(comparison.computed_at)],
            ["Shadow period", `${formatNumber(comparison.shadow_hours, 1)} hours since ${formatInstant(comparison.shadow_started_at)}`],
            ...(comparison.first_model ? [] : [["Active model age", comparison.active_age_hours == null ? "—" : `${formatNumber(comparison.active_age_hours, 1)} hours${comparison.active_stale ? ` (stale: older than ${comparison.stale_model_age_hours} hours)` : ""}`] as [string, ReactNode]]),
          ]} />
          {comparison.reasons?.length ? <ul className="list-disc space-y-1 pl-5 text-[13px] text-slate-700">{comparison.reasons.map((item) => <li key={item}>{item}</li>)}</ul> : null}
        </div>
        <div className="space-y-2 rounded-xl border border-slate-200 p-4">
          <h3 className="text-sm font-semibold">Sample</h3>
          <DefinitionList rows={[
            ["Usable scores", `${formatNumber(sample.used, 0)} of ${formatNumber(sample.rows_read, 0)} read${sample.truncated ? ` (capped at ${formatNumber(sample.max_rows, 0)})` : ""}`],
            ["Sufficient sample", comparison.sufficient_sample ? "Yes" : "No"],
            ["Dropped", `${formatNumber(sample.excluded, 0)} training-excluded · ${formatNumber(sample.log_missing, 0)} missing vector · ${formatNumber(sample.candidate_null, 0)} candidate null · ${formatNumber(sample.active_null, 0)} active null · ${formatNumber(sample.other_active_model, 0)} other active model`],
            ["Mean absolute difference", formatNumber(comparison.mean_abs_difference, 2)],
            ["Top set", comparison.top_k != null ? `${formatNumber(comparison.top_k, 0)} records (${formatPercent(comparison.top_fraction)})` : "—"],
          ]} />
        </div>
      </div>
      <div className="space-y-2">
        <h3 className="text-sm font-semibold">Gate tests</h3>
        <GateTests tests={comparison.tests ?? []} />
      </div>
      <div className="space-y-2">
        <h3 className="text-sm font-semibold">Score distribution</h3>
        <ScoreHistograms comparison={comparison} />
      </div>
      <div className="space-y-2">
        <h3 className="text-sm font-semibold">Alert rate at the thresholds live rules use</h3>
        <ThresholdTable comparison={comparison} />
      </div>
    </div>
  );
}

/** Decisions where the two models disagree most (stored by the gate; needs decisions:read). */
export function Disagreements({ modelId, provisional }: { modelId: string; provisional: boolean }) {
  const { tenant, canReadDecisions } = useModels();
  const query = useInfiniteQuery({
    queryKey: ["anomaly", tenant, "disagreements", modelId],
    queryFn: ({ pageParam }) => anomalyApi.listDisagreements(tenant, modelId, { limit: 20, cursor: pageParam }),
    initialPageParam: null as string | null,
    getNextPageParam: (page) => page.next_cursor,
    enabled: Boolean(tenant && canReadDecisions),
  });
  if (!canReadDecisions) return <Notice tone="info">The disagreement sample names decisions, so it needs the decisions:read capability.</Notice>;
  if (query.isPending) return <p role="status" className="text-sm text-slate-500">Loading disagreements…</p>;
  if (query.isError) {
    const forbidden = query.error instanceof DecisionEngineApiError && query.error.status === 403;
    return <Notice tone={forbidden ? "info" : "error"}>{forbidden ? "The disagreement sample needs both anomaly-models:read and decisions:read." : errorText(query.error)}</Notice>;
  }
  const rows = query.data.pages.flatMap((page) => page.disagreements);
  if (rows.length === 0) return <p className="text-sm text-slate-500">{provisional ? "The gate stores the disagreement sample when it evaluates the candidate; none is available while it is still shadowing." : "No disagreements were stored for this candidate."}</p>;
  return (
    <div>
      <div className="overflow-x-auto">
        <table aria-label="Largest disagreements" className="w-full min-w-[560px] border-collapse text-left text-[13px]">
          <thead className="border-b border-slate-200 text-[11px] uppercase tracking-wide text-slate-500">
            <tr><th scope="col" className="py-2 pr-3">Decision</th><th scope="col" className="py-2 pr-3">Record</th><th scope="col" className="py-2 pr-3">Active</th><th scope="col" className="py-2 pr-3">Candidate</th><th scope="col" className="py-2 pr-3">Difference</th><th scope="col" className="py-2 pr-3">Evaluated</th><th scope="col" className="py-2"><span className="sr-only">Explanation</span></th></tr>
          </thead>
          <tbody>
            {rows.map((row) => <DisagreementRow key={`${row.decision_id}-${row.evaluated_at}`} row={row} candidateModelId={modelId} />)}
          </tbody>
        </table>
      </div>
      <LoadMore hasMore={Boolean(query.hasNextPage)} loading={query.isFetchingNextPage} onClick={() => void query.fetchNextPage()} />
    </div>
  );
}

/** One disagreement row with a "Why?" disclosure that loads the decision's explanation on demand. */
function DisagreementRow({ row, candidateModelId }: { row: AnomalyDisagreement; candidateModelId: string }) {
  const [open, setOpen] = useState(false);
  const detailsId = `disagreement-why-${row.decision_id}`;
  return (
    <Fragment>
      <tr className={cn("border-b border-slate-100", open ? "" : "last:border-b-0")}>
        <th scope="row" className="py-2 pr-3 font-normal"><Link className="font-mono text-xs text-[#1f4f96] underline" href={`/detection/decisions/${encodeURIComponent(row.decision_id)}`} aria-label={`Decision ${row.decision_id}`}>{shortId(row.decision_id)}</Link></th>
        <td className="break-all py-2 pr-3">{row.object_id}</td>
        <td className="py-2 pr-3">{formatNumber(row.active_score, 1)}</td>
        <td className="py-2 pr-3">{formatNumber(row.candidate_score, 1)}</td>
        <td className={cn("py-2 pr-3 font-semibold", row.difference > 0 ? "text-[#1f4f96]" : "text-slate-700")}>{row.difference > 0 ? "+" : ""}{formatNumber(row.difference, 1)}</td>
        <td className="py-2 pr-3 text-slate-600">{formatInstant(row.evaluated_at)}</td>
        <td className="py-2 text-right">
          <button type="button" aria-expanded={open} aria-controls={detailsId} aria-label={`Why is decision ${shortId(row.decision_id)} unusual?`}
            className="rounded-sm border border-slate-300 px-2 py-0.5 text-xs font-medium text-[#1f4f96] hover:bg-blue-50" onClick={() => setOpen((v) => !v)}>
            Why?
          </button>
        </td>
      </tr>
      {open ? (
        <tr id={detailsId} className="border-b border-slate-100 last:border-b-0">
          <td colSpan={7} className="bg-slate-50/60 px-3 py-3"><DecisionExplanation decisionId={row.decision_id} candidateModelId={candidateModelId} /></td>
        </tr>
      ) : null}
    </Fragment>
  );
}

/** The explanation the active model recorded for a decision (its anomaly lineage). */
function DecisionExplanation({ decisionId, candidateModelId }: { decisionId: string; candidateModelId: string }) {
  const { tenant } = useModels();
  const query = useQuery({
    queryKey: ["decision-engine", "decision", tenant, decisionId],
    queryFn: () => decisionEngineApi.getDecision(tenant, decisionId),
    enabled: Boolean(tenant && decisionId),
  });
  if (query.isPending) return <p role="status" className="text-sm text-slate-500">Loading the explanation…</p>;
  if (query.isError) return <Notice tone="error">{errorText(query.error)}</Notice>;
  const models = (query.data.decision.anomaly_lineage?.models ?? []).filter((m) => m.score != null && m.model_id !== candidateModelId);
  const chosen = models.find((m) => parseAnomalyExplanation(m.explanation)) ?? models[0];
  const explanation = chosen ? parseAnomalyExplanation(chosen.explanation) : null;
  if (!chosen || !explanation) return <p className="text-sm text-slate-500">This decision recorded no explanation for the active model (it was decided before explanations were recorded).</p>;
  return <AnomalyExplanationView explanation={explanation} title={`Why the active model scored ${formatNumber(chosen.score ?? 0, 1)} (${chosen.alias})`} />;
}
