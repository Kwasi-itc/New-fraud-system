"use client";

import Link from "next/link";
import { useId, useState } from "react";
import { AlertTriangle, ArrowRight, Clock, FolderOpen, Gauge, Radar } from "lucide-react";

import { useWorkspaceTenant } from "@/components/workspace-session";
import { Card, CardContent } from "@/components/ui/card";
import {
  dashboardApi,
  dashboardErrorStatus,
  dashboardKeys,
  dashboardOutcomes,
  dashboardWindows,
  type DashboardDecisionActivity,
  type DashboardOutcome,
  type DashboardWindow,
  type OpenCaseCounts,
} from "@/lib/dashboard-api";
import type { MonitorSignalSummary } from "@/lib/monitor-api";
import { cn } from "@/lib/utils";
import { useLiveSection, useNow, usePageVisible, type LiveSection } from "./live-refresh";

/** Section reads the role may make; each maps to one capability. */
export type LiveDashboardAccess = {
  /** decisions:read — decision activity. */
  decisions: boolean;
  /** monitors:read, and the tenant's monitors feature is not off. */
  monitors: boolean;
  /** cases:read — open case counts (inbox membership applies). */
  cases: boolean;
  /** cases:read and inboxes:read — the case queue can be opened. */
  openCaseQueue: boolean;
};

const outcomeStyle: Record<DashboardOutcome, { label: string; bar: string; text: string; surface: string }> = {
  approve: { label: "Approved", bar: "bg-emerald-500", text: "text-emerald-700", surface: "border-emerald-200 bg-emerald-50" },
  review: { label: "Review", bar: "bg-amber-400", text: "text-amber-700", surface: "border-amber-200 bg-amber-50" },
  block_and_review: { label: "Block and review", bar: "bg-orange-500", text: "text-orange-700", surface: "border-orange-200 bg-orange-50" },
  decline: { label: "Declined", bar: "bg-rose-600", text: "text-rose-700", surface: "border-rose-200 bg-rose-50" },
};

const COUNT_REFRESH_MS = 120_000;
const numberFormat = new Intl.NumberFormat("en-US");
const fmt = (value: number) => numberFormat.format(value);
const timeFormat = new Intl.DateTimeFormat("en-US", { hour: "2-digit", minute: "2-digit" });
const dateTimeFormat = new Intl.DateTimeFormat("en-US", { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });

/** "45 s ago", "3 min ago", "2 h ago". */
export function formatAgo(fromMs: number, nowMs: number) {
  const seconds = Math.max(0, Math.round((nowMs - fromMs) / 1000));
  if (seconds < 60) return `${seconds} s ago`;
  const minutes = Math.floor(seconds / 60);
  if (minutes < 60) return `${minutes} min ago`;
  const hours = Math.floor(minutes / 60);
  if (hours < 48) return `${hours} h ago`;
  return `${Math.floor(hours / 24)} days ago`;
}

function formatDelay(ms: number) {
  return ms < 60_000 ? `${Math.round(ms / 1000)} s` : `${Math.round(ms / 60_000)} min`;
}

function failureText(error: unknown, what: string) {
  const status = dashboardErrorStatus(error);
  if (status === 401) return "Your session has ended. Sign in again to continue.";
  if (status === 403) return `Your role doesn't include ${what}.`;
  if (status === 503) return `${what[0].toUpperCase()}${what.slice(1)} is temporarily unavailable.`;
  return `${what[0].toUpperCase()}${what.slice(1)} could not be loaded.`;
}

/** Freshness line for one section: when its figures were read and what happens next. */
function Freshness({ section, now, visible, label }: { section: LiveSection<unknown>; now: number; visible: boolean; label: string }) {
  const parts: string[] = [];
  if (section.updatedAt > 0) parts.push(`Updated ${formatAgo(section.updatedAt, now)}`);
  if (!visible) parts.push("auto-refresh paused while this tab is hidden");
  else if (section.failures > 0 && section.nextDelayMs !== null) parts.push(`retrying in about ${formatDelay(section.nextDelayMs)}`);
  else if (section.isFetching) parts.push("refreshing…");
  return (
    <p className="text-xs text-slate-500" data-testid={`${label}-freshness`}>
      {parts.join(" · ")}
    </p>
  );
}

/** Shown above a section whose last refresh failed while older figures stay on screen. */
function StaleNotice({ section, what, now }: { section: LiveSection<unknown>; what: string; now: number }) {
  if (!section.error) return null;
  return (
    <div role="status" className="flex items-start gap-2 rounded-xl border border-amber-200 bg-amber-50 px-3 py-2 text-sm text-amber-900">
      <AlertTriangle className="mt-0.5 size-4 shrink-0" aria-hidden />
      <span>
        {failureText(section.error, what)}
        {section.data !== undefined && section.updatedAt > 0
          ? ` Showing figures from ${timeFormat.format(section.updatedAt)} (${formatAgo(section.updatedAt, now)}).`
          : ""}
      </span>
    </div>
  );
}

function SectionCard({ title, description, action, children, labelledBy }: { title: string; description?: string; action?: React.ReactNode; children: React.ReactNode; labelledBy: string }) {
  return (
    <Card className="rounded-2xl border border-slate-200 shadow-none">
      <CardContent className="p-0">
        <section aria-labelledby={labelledBy}>
          <div className="flex flex-col gap-2 border-b border-slate-200 px-5 py-4 sm:flex-row sm:items-start sm:justify-between sm:px-6">
            <div>
              <h2 id={labelledBy} className="text-lg font-semibold text-slate-950">{title}</h2>
              {description ? <p className="mt-1 text-sm text-slate-600">{description}</p> : null}
            </div>
            {action}
          </div>
          <div className="space-y-4 px-5 py-5 sm:px-6">{children}</div>
        </section>
      </CardContent>
    </Card>
  );
}

function Legend() {
  return (
    <ul className="flex flex-wrap gap-x-4 gap-y-1 text-xs text-slate-600" aria-label="Outcome colours">
      {dashboardOutcomes.map((outcome) => (
        <li key={outcome} className="flex items-center gap-1.5">
          <span className={cn("inline-block size-2.5 rounded-sm", outcomeStyle[outcome].bar)} aria-hidden />
          {outcomeStyle[outcome].label}
        </li>
      ))}
    </ul>
  );
}

/** Stacked columns, one per bucket, with the same figures as a table for screen readers and on request. */
function DecisionTimeline({ activity }: { activity: DashboardDecisionActivity }) {
  const max = Math.max(1, ...activity.buckets.map((bucket) => bucket.total));
  const busiest = activity.buckets.reduce((best, bucket) => (bucket.total > best.total ? bucket : best), activity.buckets[0]);
  const summary =
    `Decisions per ${activity.bucket_seconds / 60}-minute bucket from ${timeFormat.format(Date.parse(activity.window_start))} ` +
    `to ${timeFormat.format(Date.parse(activity.window_end))}: ${fmt(activity.totals.total)} in total` +
    (busiest && busiest.total > 0 ? `, busiest bucket ${timeFormat.format(Date.parse(busiest.start))} with ${fmt(busiest.total)}.` : ".");
  return (
    <div className="space-y-3">
      <Legend />
      <div role="img" aria-label={summary} className="flex h-40 items-end gap-px rounded-lg border border-slate-100 bg-slate-50/60 p-2">
        {activity.buckets.map((bucket) => (
          <div
            key={bucket.start}
            className="flex h-full min-w-0 flex-1 flex-col-reverse"
            title={`${timeFormat.format(Date.parse(bucket.start))}: ${fmt(bucket.total)} decisions`}
          >
            {dashboardOutcomes.map((outcome) =>
              bucket[outcome] > 0 ? (
                <div key={outcome} className={cn("w-full first:rounded-b-sm last:rounded-t-sm", outcomeStyle[outcome].bar)} style={{ height: `${(bucket[outcome] / max) * 100}%` }} />
              ) : null
            )}
          </div>
        ))}
      </div>
      <div className="flex justify-between text-[11px] text-slate-500" aria-hidden>
        <span>{timeFormat.format(Date.parse(activity.window_start))}</span>
        <span>{timeFormat.format(Date.parse(activity.window_end))}</span>
      </div>
      <details className="text-sm">
        <summary className="cursor-pointer text-[#1f4f96]">Show decisions per bucket as a table</summary>
        <div className="mt-2 max-h-72 overflow-auto">
          <table className="w-full text-left text-xs">
            <caption className="sr-only">Decisions per bucket by outcome</caption>
            <thead>
              <tr className="text-slate-500">
                <th scope="col" className="py-1 pr-3 font-medium">Bucket start</th>
                {dashboardOutcomes.map((outcome) => (
                  <th key={outcome} scope="col" className="py-1 pr-3 text-right font-medium">{outcomeStyle[outcome].label}</th>
                ))}
                <th scope="col" className="py-1 text-right font-medium">Total</th>
              </tr>
            </thead>
            <tbody>
              {activity.buckets.map((bucket) => (
                <tr key={bucket.start} className="border-t border-slate-100">
                  <th scope="row" className="py-1 pr-3 font-normal">{dateTimeFormat.format(Date.parse(bucket.start))}</th>
                  {dashboardOutcomes.map((outcome) => (
                    <td key={outcome} className="py-1 pr-3 text-right tabular-nums">{fmt(bucket[outcome])}</td>
                  ))}
                  <td className="py-1 text-right tabular-nums">{fmt(bucket.total)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      </details>
    </div>
  );
}

function OutcomeTotals({ activity }: { activity: DashboardDecisionActivity }) {
  const total = activity.totals.total;
  return (
    <ul className="grid gap-3 sm:grid-cols-2 xl:grid-cols-5" aria-label="Outcome totals in this window">
      <li className="rounded-2xl border border-slate-200 bg-white p-4">
        <p className="text-sm font-semibold text-slate-700">All decisions</p>
        <p className="mt-2 text-2xl font-semibold tabular-nums text-slate-950">{fmt(total)}</p>
      </li>
      {dashboardOutcomes.map((outcome) => {
        const count = activity.totals[outcome];
        const pct = total > 0 ? Math.round((count / total) * 100) : 0;
        return (
          <li key={outcome}>
            <Link
              href={`/detection?tab=Decisions&outcome=${outcome}`}
              className={cn("block rounded-2xl border p-4 transition hover:-translate-y-0.5", outcomeStyle[outcome].surface)}
            >
              <span className="flex items-center justify-between gap-2">
                <span className={cn("text-sm font-semibold", outcomeStyle[outcome].text)}>{outcomeStyle[outcome].label}</span>
                <span className={cn("text-sm font-semibold", outcomeStyle[outcome].text)}>{pct}%</span>
              </span>
              <span className="mt-2 block text-2xl font-semibold tabular-nums text-slate-950">{fmt(count)}</span>
            </Link>
          </li>
        );
      })}
    </ul>
  );
}

function TopRules({ activity }: { activity: DashboardDecisionActivity }) {
  if (activity.top_rules.length === 0) {
    return <p className="text-sm text-slate-600">No rule matched in this window.</p>;
  }
  const max = Math.max(1, ...activity.top_rules.map((rule) => rule.hits));
  return (
    <ol className="space-y-2.5" aria-label={`Top ${activity.top_rules_limit} triggered rules`}>
      {activity.top_rules.map((rule, index) => (
        <li key={`${rule.scenario_id}/${rule.rule_key}`} className="grid grid-cols-[1.5rem_1fr_auto] items-center gap-x-3 gap-y-1 text-sm">
          <span className="text-xs text-slate-500" aria-hidden>{index + 1}</span>
          <span className="min-w-0">
            <span className="block truncate font-medium text-slate-900">{rule.rule_name || rule.rule_key}</span>
            <span className="block truncate text-xs text-slate-500">{rule.scenario_name || "Scenario no longer available"}</span>
          </span>
          <span className="tabular-nums font-semibold text-slate-900">
            {fmt(rule.hits)}
            <span className="sr-only"> matches</span>
          </span>
          <span aria-hidden />
          <span className="col-span-2 h-1.5 overflow-hidden rounded-full bg-slate-100" aria-hidden>
            <span className="block h-full rounded-full bg-[#1f4f96]" style={{ width: `${(rule.hits / max) * 100}%` }} />
          </span>
        </li>
      ))}
    </ol>
  );
}

function AnomalyScores({ activity }: { activity: DashboardDecisionActivity }) {
  const { bins, scored_decisions: scored, unscored_decisions: unscored } = activity.anomaly_scores;
  if (scored === 0) {
    return (
      <p className="text-sm text-slate-600">
        No decision in this window carried an anomaly score
        {unscored > 0 ? ` (${fmt(unscored)} decisions without one)` : ""}.
      </p>
    );
  }
  const max = Math.max(1, ...bins.map((bin) => bin.decisions));
  const summary = `Anomaly scores of ${fmt(scored)} scored decisions in ${bins.length} bins of 0 to 100: ` +
    bins.map((bin) => `${bin.from}–${bin.to}: ${fmt(bin.decisions)}`).join(", ") + ".";
  return (
    <div className="space-y-2">
      <div role="img" aria-label={summary} className="flex h-28 items-end gap-1">
        {bins.map((bin) => (
          <div key={bin.from} className="flex h-full flex-1 flex-col justify-end" title={`${bin.from}–${bin.to}: ${fmt(bin.decisions)}`}>
            <div className={cn("w-full rounded-t-sm", bin.from >= 70 ? "bg-rose-500" : bin.from >= 40 ? "bg-amber-400" : "bg-slate-400")} style={{ height: `${(bin.decisions / max) * 100}%` }} />
          </div>
        ))}
      </div>
      <div className="flex gap-1 text-[10px] text-slate-500" aria-hidden>
        {bins.map((bin) => (
          <span key={bin.from} className="flex-1 text-center">{bin.from}</span>
        ))}
      </div>
      <p className="text-xs text-slate-500">
        {fmt(scored)} scored decisions; {fmt(unscored)} without an anomaly score. Each decision counts once, by its highest model score.
      </p>
      <details className="text-sm">
        <summary className="cursor-pointer text-[#1f4f96]">Show anomaly scores as a table</summary>
        <table className="mt-2 w-full text-left text-xs">
          <caption className="sr-only">Decisions per anomaly score bin</caption>
          <thead>
            <tr className="text-slate-500">
              <th scope="col" className="py-1 font-medium">Score</th>
              <th scope="col" className="py-1 text-right font-medium">Decisions</th>
            </tr>
          </thead>
          <tbody>
            {bins.map((bin) => (
              <tr key={bin.from} className="border-t border-slate-100">
                <th scope="row" className="py-1 font-normal">{bin.from}–{bin.to}</th>
                <td className="py-1 text-right tabular-nums">{fmt(bin.decisions)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </details>
    </div>
  );
}

/** Notes on what the figures cover: counting start, rollup delay, no recent decisions. */
function CoverageNotes({ activity, now }: { activity: DashboardDecisionActivity; now: number }) {
  const notes: string[] = [];
  const coverage = Date.parse(activity.coverage_from);
  if (coverage > Date.parse(activity.window_start)) {
    notes.push(`Live counts began ${dateTimeFormat.format(coverage)}; decisions before then are not included in this window.`);
  }
  const asOf = Date.parse(activity.as_of);
  if (activity.drained_through === null) {
    notes.push("Recent decisions are still being counted; the latest figures may be incomplete.");
  } else if (asOf - Date.parse(activity.drained_through) > 2 * 60_000) {
    notes.push(`Counting is behind: decisions after ${timeFormat.format(Date.parse(activity.drained_through))} may not be included yet.`);
  }
  const last = activity.last_decision_at ? Date.parse(activity.last_decision_at) : null;
  return (
    <div className="space-y-2">
      <p className="flex items-center gap-2 text-sm text-slate-700" data-testid="last-decision">
        <Clock className="size-4 text-slate-500" aria-hidden />
        {last === null
          ? "No decision has been recorded yet."
          : `Last decision ${formatAgo(last, now)} (${dateTimeFormat.format(last)}).`}
      </p>
      {notes.map((note) => (
        <p key={note} role="note" className="rounded-xl border border-slate-200 bg-slate-50 px-3 py-2 text-xs text-slate-600">{note}</p>
      ))}
    </div>
  );
}

function CountTile({ title, icon: Icon, children, href, linkLabel }: { title: string; icon: typeof Radar; children: React.ReactNode; href?: string; linkLabel?: string }) {
  return (
    <Card className="h-full rounded-2xl border border-slate-200 shadow-none">
      <CardContent className="flex h-full flex-col gap-3 p-5">
        <div className="flex items-center justify-between gap-3">
          <h2 className="text-sm font-semibold text-slate-700">{title}</h2>
          <span className="flex size-9 items-center justify-center rounded-xl bg-blue-50 text-[#1f4f96]">
            <Icon className="size-4" aria-hidden />
          </span>
        </div>
        <div className="flex-1">{children}</div>
        {href ? (
          <Link href={href} className="inline-flex items-center gap-1 text-sm font-medium text-[#1f4f96] hover:underline">
            {linkLabel}
            <ArrowRight className="size-3.5" aria-hidden />
          </Link>
        ) : null}
      </CardContent>
    </Card>
  );
}

const capped = (value: number, isCapped: boolean, cap: number) => (isCapped && value >= cap ? `${fmt(cap)}+` : fmt(value));

function MonitorSignalsTile({ section, now, visible }: { section: LiveSection<MonitorSignalSummary>; now: number; visible: boolean }) {
  const s = section.data;
  return (
    <CountTile title="Open monitor signals" icon={Radar} href="/monitors" linkLabel="Open monitors">
      {section.isPending ? (
        <p className="text-2xl font-semibold text-slate-400">—</p>
      ) : s ? (
        <>
          <p className="text-2xl font-semibold tabular-nums text-slate-950" data-testid="open-monitor-signals">
            {capped(s.open_detection + s.open_operational, s.capped, s.cap)}
          </p>
          <p className="text-xs text-slate-500">
            {capped(s.open_detection, s.capped, s.cap)} detection · {capped(s.open_operational, s.capped, s.cap)} operational
          </p>
        </>
      ) : null}
      <div className="mt-2 space-y-2">
        <StaleNotice section={section} what="monitor signal counts" now={now} />
        <Freshness section={section} now={now} visible={visible} label="monitor-signals" />
      </div>
    </CountTile>
  );
}

function OpenCasesTile({ section, now, visible, canOpenQueue }: { section: LiveSection<OpenCaseCounts>; now: number; visible: boolean; canOpenQueue: boolean }) {
  const c = section.data;
  return (
    <CountTile title="Open cases" icon={FolderOpen} href={canOpenQueue ? "/cases" : undefined} linkLabel="Open cases">
      {section.isPending ? (
        <p className="text-2xl font-semibold text-slate-400">—</p>
      ) : c ? (
        <>
          <p className="text-2xl font-semibold tabular-nums text-slate-950" data-testid="open-cases">{capped(c.open, c.capped, c.cap)}</p>
          <p className="text-xs text-slate-500">
            {capped(c.unassigned, c.capped, c.cap)} unassigned · in the inboxes you can access
          </p>
        </>
      ) : null}
      <div className="mt-2 space-y-2">
        <StaleNotice section={section} what="open case counts" now={now} />
        <Freshness section={section} now={now} visible={visible} label="open-cases" />
      </div>
    </CountTile>
  );
}

function LatencyTile() {
  return (
    <CountTile title="Decision latency" icon={Gauge}>
      <p className="text-sm font-medium text-slate-900">Not recorded per decision</p>
      <p className="mt-1 text-xs leading-5 text-slate-500" data-testid="latency-not-recorded">
        The decision engine does not store how long each decision took, so latency cannot be shown per workspace.
        Operators can read process-wide evaluation timings from the engine&apos;s runtime metrics.
      </p>
    </CountTile>
  );
}

/** The live operations view: decision activity, open signals and cases, each read only when the role allows it. */
export function LiveOperations({ access }: { access: LiveDashboardAccess }) {
  const tenantId = useWorkspaceTenant();
  const [windowName, setWindowName] = useState<DashboardWindow>("1h");
  const windowSpec = dashboardWindows.find((item) => item.value === windowName) ?? dashboardWindows[1];
  const visible = usePageVisible();
  const now = useNow(15_000, visible);
  const ids = useId();

  const activity = useLiveSection({
    queryKey: dashboardKeys.decisionActivity(tenantId, windowName),
    queryFn: () => dashboardApi.decisionActivity(tenantId, windowName),
    enabled: Boolean(tenantId) && access.decisions,
    refreshMs: windowSpec.refreshMs,
    visible,
  });
  const signals = useLiveSection({
    queryKey: dashboardKeys.monitorSignals(tenantId),
    queryFn: () => dashboardApi.openMonitorSignals(tenantId),
    enabled: Boolean(tenantId) && access.monitors,
    refreshMs: COUNT_REFRESH_MS,
    visible,
  });
  const cases = useLiveSection({
    queryKey: dashboardKeys.openCases(tenantId),
    queryFn: () => dashboardApi.openCases(tenantId),
    enabled: Boolean(tenantId) && access.cases,
    refreshMs: COUNT_REFRESH_MS,
    visible,
  });

  const data = activity.data;
  return (
    <div className="space-y-6" data-testid="live-operations">
      {access.monitors || access.cases || access.decisions ? (
        <div className="grid gap-4 md:grid-cols-3">
          {access.monitors ? <MonitorSignalsTile section={signals} now={now} visible={visible} /> : null}
          {access.cases ? <OpenCasesTile section={cases} now={now} visible={visible} canOpenQueue={access.openCaseQueue} /> : null}
          {access.decisions ? <LatencyTile /> : null}
        </div>
      ) : null}

      {access.decisions ? (
        <SectionCard
          labelledBy={`${ids}-activity`}
          title="Decision activity"
          description={`Decisions by outcome over the last ${windowSpec.label}, in ${windowSpec.bucket}.`}
          action={
            <fieldset className="flex shrink-0 rounded-xl border border-slate-200 bg-slate-50 p-0.5">
              <legend className="sr-only">Time window</legend>
              {dashboardWindows.map((item) => (
                <label
                  key={item.value}
                  className={cn(
                    "cursor-pointer rounded-lg px-3 py-1 text-sm font-medium has-[:focus-visible]:ring-2 has-[:focus-visible]:ring-blue-400",
                    item.value === windowName ? "bg-white text-slate-950 shadow-sm" : "text-slate-600"
                  )}
                >
                  <input
                    type="radio"
                    className="sr-only"
                    name={`${ids}-window`}
                    value={item.value}
                    checked={item.value === windowName}
                    onChange={() => setWindowName(item.value)}
                  />
                  {item.label}
                </label>
              ))}
            </fieldset>
          }
        >
          <Freshness section={activity} now={now} visible={visible} label="decision-activity" />
          <StaleNotice section={activity} what="decision activity" now={now} />
          {activity.isPending ? (
            <div className="h-40 animate-pulse rounded-lg bg-slate-100" aria-label="Loading decision activity" />
          ) : data ? (
            <>
              <CoverageNotes activity={data} now={now} />
              <OutcomeTotals activity={data} />
              <DecisionTimeline activity={data} />
            </>
          ) : null}
        </SectionCard>
      ) : null}

      {access.decisions && data ? (
        <div className="grid gap-6 lg:grid-cols-2">
          <SectionCard
            labelledBy={`${ids}-rules`}
            title="Top triggered rules"
            description={`The ${data.top_rules_limit} rules that matched most often in the last ${windowSpec.label}.`}
          >
            <TopRules activity={data} />
          </SectionCard>
          <SectionCard
            labelledBy={`${ids}-anomaly`}
            title="Anomaly score distribution"
            description={`Decisions in the last ${windowSpec.label} by anomaly score, in bins of 10.`}
          >
            <AnomalyScores activity={data} />
          </SectionCard>
        </div>
      ) : null}
    </div>
  );
}
