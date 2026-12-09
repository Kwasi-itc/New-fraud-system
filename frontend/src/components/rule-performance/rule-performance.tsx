"use client";

import { useState, type ReactNode } from "react";
import { keepPreviousData, useQuery } from "@tanstack/react-query";

import { cn } from "@/lib/utils";
import { DecisionEngineApiError } from "@/lib/decision-engine-api";
import {
  DEFAULT_RULE_PERFORMANCE_WINDOW,
  RULE_PERFORMANCE_WINDOWS,
  rulePerformanceApi,
  rulePerformanceKeys,
  type RulePerformanceAnomalyBand,
  type RulePerformanceCaseOutcomes,
  type RulePerformanceDaily,
  type RulePerformanceRule,
  type RulePerformanceWindow,
  type RulePerformanceWindowDays,
} from "@/lib/rule-performance-api";
import {
  bandLabel,
  bandRank,
  decisionOutcomesText,
  formatCount,
  hitRateText,
  precisionText,
  windowCoverageText,
} from "./presentation";

// Rule performance from case outcomes (decision engine RulePerformance*): how
// often each rule fired in a window and how the cases those decisions joined
// were closed. Read-only; the engine enforces scenarios:read and decisions:read.

const th = "px-3 py-2 text-left text-[12px] font-medium text-slate-600 whitespace-nowrap";
const td = "px-3 py-2 text-[13px] text-slate-800 whitespace-nowrap tabular-nums";

function Section({ title, actions, children, className }: { title: string; actions?: ReactNode; children: ReactNode; className?: string }) {
  return (
    <section aria-label={title} className={cn("space-y-3 rounded-xl border border-slate-200 bg-white p-4", className)}>
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h2 className="text-[1rem] font-semibold text-slate-950">{title}</h2>
        {actions}
      </div>
      {children}
    </section>
  );
}

function WindowSelector({ value, onChange }: { value: RulePerformanceWindowDays; onChange: (days: RulePerformanceWindowDays) => void }) {
  return (
    <div role="group" aria-label="Window" className="inline-flex overflow-hidden rounded-lg border border-slate-200">
      {RULE_PERFORMANCE_WINDOWS.map((days) => (
        <button
          key={days}
          type="button"
          aria-pressed={value === days}
          onClick={() => onChange(days)}
          className={cn(
            "px-3 py-1.5 text-[13px] font-medium",
            value === days ? "bg-[#1f4f96] text-white" : "bg-white text-slate-700 hover:bg-slate-50"
          )}
        >
          {days} days
        </button>
      ))}
    </div>
  );
}

function CoverageNote({ window }: { window: RulePerformanceWindow }) {
  const { through, gap } = windowCoverageText(window);
  return (
    <div className="space-y-1 text-[13px] text-slate-600">
      <p>{through}</p>
      {gap ? <p role="note" className="rounded-lg border border-amber-200 bg-amber-50 px-3 py-2 text-amber-800">{gap}</p> : null}
    </div>
  );
}

function CountingNote({ minResolved }: { minResolved: number }) {
  return (
    <details className="text-[13px] text-slate-600">
      <summary className="cursor-pointer text-slate-700">How outcomes are counted</summary>
      <ul className="mt-2 list-disc space-y-1 pl-5">
        <li>Outcomes come from case closures: each case closed as confirmed risk, false positive or valuable alert.</li>
        <li>A case counts once for every rule that fired on at least one of its decisions in the window.</li>
        <li>Precision = confirmed risk / (confirmed risk + false positive). &ldquo;n of m resolved&rdquo; is confirmed-risk cases out of cases closed as either.</li>
        <li>Valuable alerts and cases closed without an outcome are shown but are not part of precision. A rate is shown only from {formatCount(minResolved)} resolved cases.</li>
      </ul>
    </details>
  );
}

function ErrorState({ error, subject, onRetry }: { error: unknown; subject: string; onRetry: () => void }) {
  if (error instanceof DecisionEngineApiError && error.status === 403) {
    return <p className="text-[13px] text-slate-600">Rule performance requires the decisions:read and scenarios:read permissions.</p>;
  }
  if (error instanceof DecisionEngineApiError && error.status === 404) {
    return <p className="text-[13px] text-slate-600">No rule performance is available for this {subject}.</p>;
  }
  return (
    <div role="alert" className="flex flex-wrap items-center gap-3 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-[13px] text-red-700">
      <span>{error instanceof Error ? error.message : "Rule performance could not be loaded."}</span>
      <button type="button" onClick={onRetry} className="rounded-md border border-red-300 bg-white px-2 py-0.5 text-red-700">
        Retry
      </button>
    </div>
  );
}

function CaseCells({ cases, minResolved }: { cases: RulePerformanceCaseOutcomes; minResolved: number }) {
  return (
    <>
      <td className={td}>{formatCount(cases.cases)}</td>
      <td className={td}>{formatCount(cases.open)}</td>
      <td className={td}>{formatCount(cases.confirmed_risk)}</td>
      <td className={td}>{formatCount(cases.false_positive)}</td>
      <td className={td}>{formatCount(cases.valuable_alert)}</td>
      <td className={td}>{formatCount(cases.closed_without_outcome)}</td>
      <td className={td}>{precisionText(cases, minResolved)}</td>
    </>
  );
}

const caseHeaders = ["Cases", "Still open", "Confirmed risk", "False positive", "Valuable alert", "Closed, no outcome", "Precision"];

function ruleVersion(rule: RulePerformanceRule) {
  return rule.iteration_version ? `Version ${rule.iteration_version}` : "Version unknown";
}

function RuleLabel({ rule }: { rule: RulePerformanceRule }) {
  return (
    <div className="flex flex-col">
      <span className="font-medium text-slate-950">{rule.name || rule.rule_id}</span>
      <span className="text-[12px] text-slate-500">
        {ruleVersion(rule)}
        {rule.live ? <span className="ml-1.5 rounded-full border border-green-200 bg-green-50 px-1.5 text-[11px] text-green-700">Live</span> : null}
      </span>
    </div>
  );
}

function RulesTable({ rules, totals, minResolved }: { rules: RulePerformanceRule[]; totals: RulePerformanceCaseOutcomes; minResolved: number }) {
  return (
    <div className="overflow-x-auto">
      <table className="min-w-full divide-y divide-slate-200">
        <caption className="sr-only">Rule performance by rule</caption>
        <thead className="bg-slate-50">
          <tr>
            {["Rule", "Executions", "Hits", "Hit rate", "Hit decisions", ...caseHeaders].map((label) => (
              <th key={label} scope="col" className={th}>{label}</th>
            ))}
          </tr>
        </thead>
        <tbody className="divide-y divide-slate-100">
          {rules.map((rule) => (
            <tr key={rule.rule_id}>
              <th scope="row" className={cn(td, "text-left font-normal")}><RuleLabel rule={rule} /></th>
              <td className={td}>{formatCount(rule.executions)}</td>
              <td className={td}>{formatCount(rule.hits)}</td>
              <td className={td}>{hitRateText(rule.hits, rule.executions)}</td>
              <td className={cn(td, "text-[12px] text-slate-600")}>{decisionOutcomesText(rule.hit_decisions)}</td>
              <CaseCells cases={rule.cases} minResolved={minResolved} />
            </tr>
          ))}
        </tbody>
        <tfoot className="border-t-2 border-slate-200 bg-slate-50">
          <tr>
            <th scope="row" className={cn(td, "text-left font-medium")} colSpan={5}>All cases in the window (each case once)</th>
            <CaseCells cases={totals} minResolved={minResolved} />
          </tr>
        </tfoot>
      </table>
    </div>
  );
}

function AnomalyBandsTable({ bands, minResolved }: { bands: RulePerformanceAnomalyBand[]; minResolved: number }) {
  const sorted = [...bands].sort((a, b) => a.alias.localeCompare(b.alias) || bandRank(a.band) - bandRank(b.band));
  return (
    <div className="space-y-2">
      <h3 className="text-[14px] font-semibold text-slate-900">Anomaly score bands</h3>
      <p className="text-[13px] text-slate-600">Decisions grouped by the anomaly score each model alias gave them, with the outcomes of the cases they joined.</p>
      <div className="overflow-x-auto">
        <table className="min-w-full divide-y divide-slate-200">
          <caption className="sr-only">Rule performance by anomaly score band</caption>
          <thead className="bg-slate-50">
            <tr>
              {["Model alias", "Score band", "Decisions", "Decision outcomes", ...caseHeaders].map((label) => (
                <th key={label} scope="col" className={th}>{label}</th>
              ))}
            </tr>
          </thead>
          <tbody className="divide-y divide-slate-100">
            {sorted.map((band) => (
              <tr key={`${band.alias}:${band.band}`}>
                <td className={td}>{band.alias}</td>
                <th scope="row" className={cn(td, "text-left font-normal")}>{bandLabel(band.band)}</th>
                <td className={td}>{formatCount(band.decisions)}</td>
                <td className={cn(td, "text-[12px] text-slate-600")}>{decisionOutcomesText(band.decision_outcomes)}</td>
                <CaseCells cases={band.cases} minResolved={minResolved} />
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </div>
  );
}

function useWindowDays() {
  return useState<RulePerformanceWindowDays>(DEFAULT_RULE_PERFORMANCE_WINDOW);
}

/** Scenario-wide rule performance: every rule that ran or joined a case in the window. */
export function ScenarioRulePerformance({ tenantId, scenarioId }: { tenantId: string; scenarioId: string }) {
  const [days, setDays] = useWindowDays();
  const query = useQuery({
    queryKey: rulePerformanceKeys.scenario(tenantId, scenarioId, days),
    queryFn: () => rulePerformanceApi.scenario(tenantId, scenarioId, days),
    enabled: Boolean(tenantId && scenarioId),
    placeholderData: keepPreviousData,
    retry: (count, error) => !(error instanceof DecisionEngineApiError && error.status < 500) && count < 1,
  });
  const data = query.data;
  return (
    <Section title="Rule performance" actions={<WindowSelector value={days} onChange={setDays} />}>
      {query.isPending ? (
        <p role="status" className="text-[13px] text-slate-600">Loading rule performance…</p>
      ) : query.isError && !data ? (
        <ErrorState error={query.error} subject="scenario" onRetry={() => void query.refetch()} />
      ) : data ? (
        <div className={cn("space-y-4", query.isPlaceholderData && "opacity-60")} aria-busy={query.isFetching}>
          <CoverageNote window={data.window} />
          {data.totals.cases === 0 ? (
            <p role="note" className="rounded-lg border border-slate-200 bg-slate-50 px-3 py-2 text-[13px] text-slate-700">
              No case outcomes yet: no decision in this window has joined a case. Outcomes appear here once cases are closed.
            </p>
          ) : null}
          {data.rules.length > 0 ? (
            <RulesTable rules={data.rules} totals={data.totals} minResolved={data.counting.min_resolved_for_precision} />
          ) : (
            <p className="text-[13px] text-slate-600">No rule ran in this window.</p>
          )}
          {data.rules_truncated ? (
            <p className="text-[13px] text-slate-600">Showing the first {formatCount(data.rules.length)} rules; live rules come first, then other versions by hits.</p>
          ) : null}
          {data.anomaly_bands.length > 0 ? (
            <AnomalyBandsTable bands={data.anomaly_bands} minResolved={data.counting.min_resolved_for_precision} />
          ) : null}
          <CountingNote minResolved={data.counting.min_resolved_for_precision} />
        </div>
      ) : null}
    </Section>
  );
}

function Stat({ label, value, className }: { label: string; value: string; className?: string }) {
  return (
    <div className={cn("flex flex-col rounded-lg border border-slate-200 px-3 py-2", className)}>
      <dt className="text-[12px] text-slate-500">{label}</dt>
      <dd className="text-[14px] font-medium text-slate-900 tabular-nums">{value}</dd>
    </div>
  );
}

function DailyTable({ daily }: { daily: RulePerformanceDaily[] }) {
  if (daily.length === 0) return <p className="text-[13px] text-slate-600">No executions in this window.</p>;
  const max = Math.max(1, ...daily.map((day) => day.executions));
  return (
    <div className="space-y-2">
      <h3 className="text-[14px] font-semibold text-slate-900">Daily executions and hits (UTC)</h3>
      <div className="max-h-80 overflow-y-auto">
        <table className="min-w-full divide-y divide-slate-200">
          <caption className="sr-only">Daily executions and hits</caption>
          <thead className="sticky top-0 bg-slate-50">
            <tr>
              {["Day", "Executions", "Hits", "Hit rate", "Volume"].map((label) => (
                <th key={label} scope="col" className={th}>{label}</th>
              ))}
            </tr>
          </thead>
          <tbody className="divide-y divide-slate-100">
            {daily.map((day) => (
              <tr key={day.day}>
                <th scope="row" className={cn(td, "text-left font-normal")}>{day.day}</th>
                <td className={td}>{formatCount(day.executions)}</td>
                <td className={td}>{formatCount(day.hits)}</td>
                <td className={td}>{hitRateText(day.hits, day.executions)}</td>
                <td className="w-full min-w-[120px] px-3 py-2" aria-hidden="true">
                  <div className="relative h-2 rounded-full bg-slate-100">
                    <div className="absolute inset-y-0 left-0 rounded-full bg-slate-300" style={{ width: `${(day.executions / max) * 100}%` }} />
                    <div className="absolute inset-y-0 left-0 rounded-full bg-[#1f4f96]" style={{ width: `${(day.hits / max) * 100}%` }} />
                  </div>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </div>
  );
}

/** Performance of one rule version, with its daily executions and hits. */
export function RuleVersionPerformance({ tenantId, scenarioId, ruleId, className }: { tenantId: string; scenarioId: string; ruleId: string; className?: string }) {
  const [days, setDays] = useWindowDays();
  const query = useQuery({
    queryKey: rulePerformanceKeys.rule(tenantId, scenarioId, ruleId, days),
    queryFn: () => rulePerformanceApi.rule(tenantId, scenarioId, ruleId, days),
    enabled: Boolean(tenantId && scenarioId && ruleId),
    placeholderData: keepPreviousData,
    retry: (count, error) => !(error instanceof DecisionEngineApiError && error.status < 500) && count < 1,
  });
  const data = query.data;
  const minResolved = data?.counting.min_resolved_for_precision ?? 0;
  const rule = data?.rule;
  return (
    <Section title="Rule performance" className={className} actions={<WindowSelector value={days} onChange={setDays} />}>
      {query.isPending ? (
        <p role="status" className="text-[13px] text-slate-600">Loading rule performance…</p>
      ) : query.isError && !data ? (
        <ErrorState error={query.error} subject="rule" onRetry={() => void query.refetch()} />
      ) : data && rule ? (
        <div className={cn("space-y-4", query.isPlaceholderData && "opacity-60")} aria-busy={query.isFetching}>
          <CoverageNote window={data.window} />
          <p className="text-[13px] text-slate-600">
            Counts for this rule version only ({ruleVersion(rule).toLowerCase()}{rule.live ? ", live" : ", not live"}).
            {rule.live ? null : " A version that is not live has no new executions."}
          </p>
          <dl className="grid gap-2 sm:grid-cols-3 lg:grid-cols-6">
            <Stat label="Executions" value={formatCount(rule.executions)} />
            <Stat label="Hits" value={formatCount(rule.hits)} />
            <Stat label="Hit rate" value={hitRateText(rule.hits, rule.executions)} />
            <Stat label="Cases" value={formatCount(rule.cases.cases)} />
            <Stat label="Still open" value={formatCount(rule.cases.open)} />
            <Stat label="Confirmed risk" value={formatCount(rule.cases.confirmed_risk)} />
            <Stat label="False positive" value={formatCount(rule.cases.false_positive)} />
            <Stat label="Valuable alert" value={formatCount(rule.cases.valuable_alert)} />
            <Stat label="Closed, no outcome" value={formatCount(rule.cases.closed_without_outcome)} />
            <Stat label="Precision" className="sm:col-span-3" value={precisionText(rule.cases, minResolved)} />
          </dl>
          <p className="text-[13px] text-slate-600">Hit decisions: {decisionOutcomesText(rule.hit_decisions)}</p>
          {rule.cases.cases === 0 ? (
            <p role="note" className="rounded-lg border border-slate-200 bg-slate-50 px-3 py-2 text-[13px] text-slate-700">
              No case outcomes yet: no decision this rule fired on in the window has joined a case.
            </p>
          ) : null}
          <DailyTable daily={data.daily} />
          <CountingNote minResolved={minResolved} />
        </div>
      ) : null}
    </Section>
  );
}
