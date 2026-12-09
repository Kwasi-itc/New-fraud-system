"use client";

import Link from "next/link";
import { useCaseLinks } from "@/lib/case-manager-query";
import type { CaseMonitorSignal, CaseMonitorSummary } from "@/lib/case-manager-api";
import { formatNumber, groupText, humanize, RESOLUTIONS } from "@/lib/monitor-presentation";
import { Panel, Problem, readable, timestamp } from "./shared";
import { StatusPill } from "./structured-data-viewer";

// Monitor cases hold no decisions: they are opened by decision-engine monitor
// signals (case-manager INTAKE_CONTRACT.md "Monitor signals"). The case
// overview carries the bounded monitor summary (latest signal and capped
// counts); the attached signals are paged through links/monitor_signals,
// newest attachment first (case-manager openapi).

const number = (value: unknown) => (typeof value === "number" && Number.isFinite(value) ? value : undefined);
const text = (value: unknown) => (typeof value === "string" ? value : "");

function Comparison({ evidence }: { evidence: Record<string, unknown> }) {
  const observed = number(evidence.observed), expected = number(evidence.expected), threshold = number(evidence.threshold), statistic = number(evidence.statistic);
  const operator = text(evidence.operator);
  const rows: Array<[string, string]> = [["Observed", formatNumber(observed)]];
  if (expected !== undefined) rows.push(["Expected", formatNumber(expected)]);
  if (threshold !== undefined) rows.push(["Threshold", `${operator ? `${operator} ` : ""}${formatNumber(threshold)}`]);
  if (statistic !== undefined) rows.push(["Robust z", formatNumber(statistic, 2)]);
  if (number(evidence.denominator) !== undefined) rows.push(["Ratio", `${formatNumber(number(evidence.numerator))} / ${formatNumber(number(evidence.denominator))}`]);
  return (
    <dl className="grid grid-cols-2 gap-2 sm:grid-cols-4">
      {rows.map(([label, value]) => (
        <div key={label} className="rounded-lg border border-slate-100 bg-slate-50/60 p-2.5">
          <dt className="text-xs font-medium uppercase tracking-wider text-slate-400">{label}</dt>
          <dd className="mt-1 text-sm font-semibold text-slate-900">{value}</dd>
        </div>
      ))}
    </dl>
  );
}

function SignalCard({ signal, canReadMonitors }: { signal: CaseMonitorSignal; canReadMonitors: boolean }) {
  const evidence = signal.evidence && typeof signal.evidence === "object" ? signal.evidence : {};
  const group = signal.group_field ? `${signal.group_field} = ${groupText(signal.group_key)}` : groupText(signal.group_key);
  return (
    <article aria-label={`Monitor signal ${signal.monitor_name}`} className="space-y-3 rounded-xl border border-slate-200 p-4">
      <div className="flex flex-wrap items-start justify-between gap-2">
        <div className="min-w-0 space-y-1">
          <h3 className="text-base font-semibold text-slate-900">{signal.monitor_name}</h3>
          <p className="text-sm text-slate-600">{group}</p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <StatusPill value={signal.state} />
          <span className="rounded-full border border-slate-200 bg-slate-50 px-2.5 py-0.5 text-xs font-semibold capitalize text-slate-700">{readable(signal.severity)}</span>
        </div>
      </div>
      <p className="text-sm text-slate-700">
        Windows {timestamp(signal.first_window_start ?? "")} → {timestamp(signal.last_window_end ?? "")} · {signal.windows_breached} breached · last event {readable(signal.last_event)}
        {signal.resolved_at ? ` · resolved ${timestamp(signal.resolved_at)}` : ""}
      </p>
      {signal.resolution ? <p className="text-sm text-slate-600">{RESOLUTIONS[signal.resolution] ?? humanize(signal.resolution)} The case stays open until an investigator closes it.</p> : null}
      <Comparison evidence={evidence} />
      {signal.summary || text(evidence.summary) ? <p className="text-sm text-slate-700">{signal.summary || text(evidence.summary)}</p> : null}
      <p className="text-xs text-slate-500">A monitor detection is an anomaly in an aggregate for this group and window, not a fraud label.</p>
      {canReadMonitors ? (
        <div className="flex flex-wrap gap-3 text-sm font-semibold">
          <Link className="text-blue-700 hover:underline" href={`/monitors/${encodeURIComponent(signal.monitor_id)}`}>Open monitor</Link>
          <Link className="text-blue-700 hover:underline" href={`/monitors/signals/${encodeURIComponent(signal.signal_id)}`}>Open signal</Link>
        </div>
      ) : null}
    </article>
  );
}

function SummaryLine({ summary }: { summary: CaseMonitorSummary }) {
  const group = summary.group_field ? `${summary.group_field} = ${groupText(summary.group_key)}` : groupText(summary.group_key);
  const total = `${summary.signals}${summary.signals_capped ? "+" : ""}`;
  return (
    <p aria-label="Monitor summary" className="rounded-lg border border-violet-200 bg-violet-50/60 px-3 py-2 text-sm text-violet-950">
      <strong>{summary.monitor_name}</strong> · {group} · latest signal {summary.state} ({readable(summary.last_event)} {timestamp(summary.updated_at)})
      {" · "}{total} attached signal{summary.signals === 1 && !summary.signals_capped ? "" : "s"}, {summary.open_signals} open{summary.signals_capped ? " among the 100 most recently updated" : ""}
    </p>
  );
}

export function CaseMonitorSignalsPanel({ tenant, session, id, summary, canReadMonitors }: { tenant: string; session: string; id: string; summary?: CaseMonitorSummary; canReadMonitors: boolean }) {
  const links = useCaseLinks<CaseMonitorSignal>(tenant, session, id, "monitor_signals");
  const signals = links.data?.pages.flatMap((page) => page.items ?? []) ?? [];
  return (
    <Panel title="Monitor signals">
      {summary ? <SummaryLine summary={summary} /> : null}
      <Problem error={links.error} retry={() => void links.refetch()} />
      {links.isPending ? <p className="text-sm text-slate-500">Loading monitor signals…</p> : null}
      {links.isSuccess && signals.length === 0 ? <p className="text-sm italic text-slate-500">No monitor signal is attached to this case.</p> : null}
      <div className="space-y-3">
        {signals.map((signal) => <SignalCard key={signal.signal_id} signal={signal} canReadMonitors={canReadMonitors} />)}
      </div>
      {links.hasNextPage ? (
        <button type="button" className="mt-3 rounded-lg border border-slate-300 bg-white px-3 py-1.5 text-sm font-semibold text-slate-800 hover:bg-slate-50 disabled:opacity-50" disabled={links.isFetchingNextPage} onClick={() => void links.fetchNextPage()}>
          {links.isFetchingNextPage ? "Loading…" : "Load more signals"}
        </button>
      ) : null}
    </Panel>
  );
}
