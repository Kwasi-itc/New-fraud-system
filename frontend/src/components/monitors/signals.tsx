"use client";

import Link from "next/link";
import { useState, type ReactNode } from "react";
import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { DecisionEngineApiError } from "@/lib/decision-engine-api";
import { MONITOR_MAX_PAGE, monitorApi, monitorKeys, type MonitorDelivery, type MonitorEvidence, type MonitorObservation, type MonitorRedriveResult, type MonitorSignal, type MonitorSignalFilter } from "@/lib/monitor-api";
import { deliveryFailureText, formatInstant, formatNumber, groupText, humanize, OPERATIONAL_SIGNALS, redriveResultText, RESOLUTIONS, signalTitle } from "@/lib/monitor-presentation";
import { cn } from "@/lib/utils";
import { ObservationChart } from "./charts";
import { Badge, DefinitionList, errorText, inputClass, KindBadge, LoadMore, Loading, monitorHref, Notice, PageTitle, secondaryButton, Section, signalHref, useMonitors } from "./shared";

export function OperationalExplanation({ code }: { code: string }) {
  const entry = OPERATIONAL_SIGNALS[code];
  if (!entry) return <p className="text-[13px] text-slate-700">Operational signal {humanize(code)}.</p>;
  return (
    <div role="note" aria-label="What this means" className="space-y-1 rounded-xl border border-dashed border-violet-300 bg-violet-50 px-4 py-3 text-[13px] text-violet-950">
      <p>{entry.text}</p>
      <p><strong>What to do:</strong> {entry.action}</p>
    </div>
  );
}

function comparison(signal: Pick<MonitorSignal, "observed" | "expected" | "threshold" | "statistic">) {
  const parts = [`observed ${formatNumber(signal.observed)}`];
  if (signal.expected !== undefined && signal.expected !== null) parts.push(`expected ${formatNumber(signal.expected)}`);
  if (signal.threshold !== undefined && signal.threshold !== null) parts.push(`threshold ${formatNumber(signal.threshold)}`);
  if (signal.statistic !== undefined && signal.statistic !== null) parts.push(`z ${formatNumber(signal.statistic, 2)}`);
  return parts.join(" · ");
}

function SignalRow({ signal, showMonitor }: { signal: MonitorSignal; showMonitor: boolean }) {
  const operational = signal.kind === "operational";
  return (
    <li className={cn("flex flex-wrap items-start justify-between gap-3 px-4 py-3 text-[13px]", operational && "border-l-4 border-l-violet-300 bg-violet-50/40")}>
      <div className="min-w-0 space-y-0.5">
        <div className="flex flex-wrap items-center gap-2">
          <KindBadge kind={signal.kind} />
          <Link href={signalHref(signal.id)} className="font-semibold text-[#1f4f96] underline">{signalTitle(signal)}</Link>
          <Badge value={signal.state} />
          {!operational ? <Badge value={signal.severity} /> : null}
        </div>
        {showMonitor ? <p className="text-slate-600">Monitor <Link href={monitorHref(signal.monitor_id)} className="text-[#1f4f96] underline">{signal.monitor_name || signal.monitor_id}</Link></p> : null}
        {operational ? <p className="text-slate-700">{OPERATIONAL_SIGNALS[signal.code]?.text ?? humanize(signal.code)}</p> : <p className="text-slate-700">{comparison(signal)} · {signal.windows_breached} breached window{signal.windows_breached === 1 ? "" : "s"}</p>}
        <p className="text-xs text-slate-500">Opened {formatInstant(signal.opened_at)} · updated {formatInstant(signal.updated_at)}{signal.resolved_at ? ` · resolved ${formatInstant(signal.resolved_at)}` : ""}</p>
      </div>
      {signal.case_id ? <Link href={`/cases/${encodeURIComponent(signal.case_id)}`} className="text-[13px] font-semibold text-[#1f4f96] underline">Open case</Link> : null}
    </li>
  );
}

/**
 * Signals of one monitor (most recently opened first), or of the tenant (most
 * recently updated first, optionally narrowed to one monitor with the tenant
 * list's monitor_id filter), with the filters the API supports.
 */
export function SignalList({ monitorId, tenantMonitorId, initialFilter = {} }: { monitorId?: string; tenantMonitorId?: string; initialFilter?: MonitorSignalFilter }) {
  const { tenant } = useMonitors();
  const [filter, setFilter] = useState<MonitorSignalFilter>(initialFilter);
  const query = useInfiniteQuery({
    queryKey: [...(monitorId ? monitorKeys.monitorSignals(tenant, monitorId, filter) : monitorKeys.signals(tenant, { ...filter, monitorId: tenantMonitorId })), "page"],
    queryFn: ({ pageParam }) => monitorId
      ? monitorApi.monitorSignals(tenant, monitorId, { ...filter, limit: 25, cursor: pageParam })
      : monitorApi.signals(tenant, { ...filter, monitorId: tenantMonitorId, limit: 25, cursor: pageParam }),
    initialPageParam: null as string | null,
    getNextPageParam: (page) => page.next_cursor,
    enabled: Boolean(tenant),
  });
  const signals = query.data?.pages.flatMap((page) => page.signals) ?? [];
  return (
    <div className="space-y-3">
      <div className="flex flex-wrap gap-3">
        <label className="block space-y-1"><span className="text-[12px] font-medium text-slate-600">State</span>
          <select aria-label="Signal state" className={cn(inputClass, "h-9 w-40")} value={filter.state ?? ""} onChange={(event) => setFilter({ ...filter, state: (event.target.value || undefined) as MonitorSignalFilter["state"] })}>
            <option value="">Any state</option><option value="open">Open</option><option value="resolved">Resolved</option>
          </select>
        </label>
        <label className="block space-y-1"><span className="text-[12px] font-medium text-slate-600">Kind</span>
          <select aria-label="Signal kind" className={cn(inputClass, "h-9 w-44")} value={filter.kind ?? ""} onChange={(event) => setFilter({ ...filter, kind: (event.target.value || undefined) as MonitorSignalFilter["kind"] })}>
            <option value="">Any kind</option><option value="detection">Detection</option><option value="operational">Operational</option>
          </select>
        </label>
      </div>
      {query.isPending ? <Loading>Loading signals…</Loading> : query.isError ? <Notice tone="error">{errorText(query.error)}</Notice> : signals.length === 0 ? <p className="text-sm text-slate-500">No signals match.</p> : (
        <ul aria-label="Monitor signals" className="divide-y divide-slate-100 overflow-hidden rounded-xl border border-slate-200">
          {signals.map((signal) => <SignalRow key={signal.id} signal={signal} showMonitor={!monitorId} />)}
        </ul>
      )}
      <LoadMore hasMore={Boolean(query.hasNextPage)} loading={query.isFetchingNextPage} onClick={() => void query.fetchNextPage()} />
    </div>
  );
}

/** Tenant-wide signals page, optionally filtered to one monitor. */
export function SignalsPage() {
  const { tenant } = useMonitors();
  const [monitorId, setMonitorId] = useState("");
  const monitors = useQuery({ queryKey: [...monitorKeys.list(tenant, true), "picker"], queryFn: () => monitorApi.list(tenant, { includeArchived: true, limit: MONITOR_MAX_PAGE }), enabled: Boolean(tenant) });
  return (
    <div className="space-y-5">
      <PageTitle>Monitor signals</PageTitle>
      <p className="-mt-3 text-[13px] text-slate-500">Detection signals report what the monitored data did. Operational signals (outlined in violet) report a problem with a monitor itself and say what to do about it.</p>
      <Section title="Signals" description="Most recently updated first.">
        <label className="mb-3 block space-y-1"><span className="text-[12px] font-medium text-slate-600">Monitor</span>
          <select aria-label="Signal monitor" className={cn(inputClass, "h-9 max-w-md")} value={monitorId} onChange={(event) => setMonitorId(event.target.value)}>
            <option value="">All monitors</option>
            {(monitors.data?.monitors ?? []).map((monitor) => <option key={monitor.id} value={monitor.id}>{monitor.name}{monitor.status === "archived" ? " (archived)" : ""}</option>)}
          </select>
        </label>
        {monitors.data?.next_cursor ? <p className="mb-2 text-xs text-slate-500">The monitor list shows the first {MONITOR_MAX_PAGE} monitors by name; open other monitors from the monitor list.</p> : null}
        <SignalList key={monitorId || "tenant"} tenantMonitorId={monitorId || undefined} />
      </Section>
    </div>
  );
}

function redriveErrorText(error: unknown, scope: "signal" | "monitor") {
  if (error instanceof DecisionEngineApiError) {
    if (error.status === 403) return "You do not have permission to retry case deliveries (it needs the monitors:write capability).";
    if (error.status === 404) return scope === "signal" ? "This signal no longer exists, so its deliveries cannot be retried." : "This monitor no longer exists, so its deliveries cannot be retried.";
    if (error.status === 503) return "Monitors are temporarily unavailable. Nothing was re-queued; try again shortly.";
  }
  return errorText(error);
}

/**
 * Re-queues case deliveries that need attention (README "Case delivery
 * recovery") and keeps showing the outcome after the refreshed data no longer
 * offers a retry. Callers render it only for monitors:write holders.
 */
function RedriveAction({ label, scope, available, run, onDone }: {
  label: string; scope: "signal" | "monitor"; available: boolean; run: () => Promise<MonitorRedriveResult>; onDone: () => Promise<unknown>;
}) {
  const action = useMutation({ mutationFn: run, onSuccess: () => onDone() });
  if (!available && action.isIdle) return null;
  return (
    <div className="space-y-2">
      {action.isSuccess ? <Notice tone="success" label="Retry result">{redriveResultText(action.data)} Re-queued deliveries are sent in sequence order shortly.</Notice> : null}
      {action.isError ? <Notice tone="error" label="Retry failed">{redriveErrorText(action.error, scope)}</Notice> : null}
      {available ? <button type="button" className={secondaryButton} disabled={action.isPending} onClick={() => action.mutate()}>{action.isPending ? "Retrying…" : label}</button> : null}
    </div>
  );
}

/**
 * Bulk retry on a monitor page: offered while the monitor has an open
 * case_delivery_failed operational signal (one bounded read of its open
 * operational signals, which the caller requests only when it has some).
 */
export function RetryMonitorDeliveries({ monitorId }: { monitorId: string }) {
  const { tenant } = useMonitors();
  const queryClient = useQueryClient();
  const filter: MonitorSignalFilter = { state: "open", kind: "operational" };
  const open = useQuery({
    queryKey: [...monitorKeys.monitorSignals(tenant, monitorId, filter), "delivery-failed"],
    queryFn: () => monitorApi.monitorSignals(tenant, monitorId, { ...filter, limit: 50 }),
    enabled: Boolean(tenant),
  });
  const failing = (open.data?.signals ?? []).some((signal) => signal.code === "case_delivery_failed");
  return (
    <RedriveAction
      label="Retry failed deliveries"
      scope="monitor"
      available={failing}
      run={() => monitorApi.redriveMonitorDeliveries(tenant, monitorId)}
      onDone={() => queryClient.invalidateQueries({ queryKey: monitorKeys.all(tenant) })}
    />
  );
}

function deliveryDetail(item: MonitorDelivery) {
  if (item.status === "delivered") return `Delivered ${formatInstant(item.delivered_at)}`;
  const failure = deliveryFailureText(item);
  const parts = [failure ?? (item.status === "pending" ? "Waiting to be sent or retried" : "—")];
  if (item.last_error && !item.superseded_at) parts.push(`Last error: ${item.last_error}`);
  if (item.redriven_at) parts.push(`Retried by ${item.redriven_by || "an operator"} ${formatInstant(item.redriven_at)}${item.redrive_count && item.redrive_count > 1 ? ` (${item.redrive_count} retries)` : ""}`);
  return parts.join(" · ");
}

type ObservationValue = "observed" | "expected" | "threshold" | "statistic";
const ORIGINAL: Record<ObservationValue, "original_observed" | "original_expected" | "original_threshold" | "original_statistic"> = {
  observed: "original_observed",
  expected: "original_expected",
  threshold: "original_threshold",
  statistic: "original_statistic",
};

/** Whether a revised window had an observation before the revision (original_breached is absent when it had none). */
const hadOriginal = (item: MonitorObservation) => item.original_breached !== undefined;

/** A value of a window, with the value first evaluated beside it when a revision changed it. */
function ObservationNumber({ item, field, digits }: { item: MonitorObservation; field: ObservationValue; digits?: number }) {
  const current = item[field];
  const original = item[ORIGINAL[field]];
  const changed = Boolean(item.revised_at) && original !== undefined && original !== current;
  return (
    <>
      {formatNumber(current, digits)}
      {changed ? <span className="block text-xs text-slate-500">was {formatNumber(original, digits)}</span> : null}
    </>
  );
}

function breachText(breached: boolean | undefined) {
  return breached ? "Breached" : "Normal";
}

/** "first evaluated …" for a revised window: the original breach and values, or that there was no earlier observation. */
function originalText(item: MonitorObservation) {
  if (!hadOriginal(item)) return "no observation for this group before the revision";
  const values = (["observed", "expected", "threshold"] as const)
    .filter((field) => item[ORIGINAL[field]] !== undefined)
    .map((field) => `${field} ${formatNumber(item[ORIGINAL[field]])}`);
  if (item.original_statistic !== undefined) values.push(`z ${formatNumber(item.original_statistic, 2)}`);
  return `${breachText(item.original_breached).toLowerCase()}${values.length ? `, ${values.join(" · ")}` : ""}`;
}

function currentText(item: MonitorObservation) {
  const values = (["observed", "expected", "threshold"] as const).filter((field) => item[field] !== undefined).map((field) => `${field} ${formatNumber(item[field])}`);
  if (item.statistic !== undefined) values.push(`z ${formatNumber(item.statistic, 2)}`);
  return `${breachText(item.breached).toLowerCase()}${values.length ? `, ${values.join(" · ")}` : ""}`;
}

function RevisedWindows({ observations }: { observations: MonitorObservation[] }) {
  return (
    <Notice tone="info" label="Revised windows">
      <p>Late data changed the breach of {observations.length} window(s) after they were first evaluated. The table shows the revised values, with the values first evaluated beside them.</p>
      <ul aria-label="Revised observations" className="mt-2 space-y-1">
        {observations.map((item, index) => (
          <li key={`${item.window_end}-${item.group_key}-${index}`}>
            <strong className="font-semibold">Window ending {formatInstant(item.window_end)}{item.group_key ? ` (${groupText(item.group_key)})` : ""}</strong>: now {currentText(item)}; first evaluated {originalText(item)}. Revised {formatInstant(item.revised_at)}.
          </li>
        ))}
      </ul>
    </Notice>
  );
}

function ObservationTable({ observations }: { observations: MonitorObservation[] }) {
  return (
    <div className="max-h-96 overflow-auto">
      <table aria-label="Signal observations" className="w-full min-w-[640px] border-collapse text-left text-[13px]">
        <thead className="sticky top-0 border-b border-slate-200 bg-white text-[11px] uppercase tracking-wide text-slate-500">
          <tr><th scope="col" className="py-2 pr-3">Window end</th><th scope="col" className="py-2 pr-3">Group</th><th scope="col" className="py-2 pr-3">Observed</th><th scope="col" className="py-2 pr-3">Expected</th><th scope="col" className="py-2 pr-3">Threshold</th><th scope="col" className="py-2 pr-3">z</th><th scope="col" className="py-2">Result</th></tr>
        </thead>
        <tbody>
          {observations.map((item, index) => (
            <tr key={`${item.window_end}-${item.group_key}-${index}`} className="border-b border-slate-100">
              <td className="py-1.5 pr-3">{formatInstant(item.window_end)}</td>
              <td className="py-1.5 pr-3">{groupText(item.group_key)}</td>
              <td className="py-1.5 pr-3"><ObservationNumber item={item} field="observed" /></td>
              <td className="py-1.5 pr-3"><ObservationNumber item={item} field="expected" /></td>
              <td className="py-1.5 pr-3"><ObservationNumber item={item} field="threshold" /></td>
              <td className="py-1.5 pr-3"><ObservationNumber item={item} field="statistic" digits={2} /></td>
              <td className="py-1.5">
                {item.breached ? <Badge value="open" label="Breached" /> : <Badge value="resolved" label="Normal" />}
                {item.revised_at ? <span className="ml-2"><Badge value="revised" label={`Revised ${formatInstant(item.revised_at)}`} /></span> : null}
                {item.revised_at ? <span className="block text-xs text-slate-500">{hadOriginal(item) ? `was ${breachText(item.original_breached)}` : "not observed before the revision"}</span> : null}
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

export function SignalDetailPage({ signalId }: { signalId: string }) {
  const { tenant, canWrite } = useMonitors();
  const queryClient = useQueryClient();
  const query = useQuery({ queryKey: monitorKeys.signal(tenant, signalId), queryFn: () => monitorApi.signal(tenant, signalId), enabled: Boolean(tenant) });
  if (query.isPending) return <Loading>Loading signal…</Loading>;
  if (query.isError) return <Notice tone="error">{errorText(query.error)}</Notice>;
  const signal = query.data;
  const operational = signal.kind === "operational";
  const evidence = (operational ? {} : signal.detail) as MonitorEvidence;
  const observations = signal.observations ?? [];
  const deliveries = signal.deliveries ?? [];
  const failedDelivery = deliveries.find((item) => item.status === "failed" && !item.superseded_at);
  const redrivable = deliveries.some((item) => item.redrivable);
  const refresh = () => queryClient.invalidateQueries({ queryKey: monitorKeys.all(tenant) });
  const rows: Array<[string, ReactNode]> = [
    ["Monitor", <Link key="monitor" href={monitorHref(signal.monitor_id)} className="text-[#1f4f96] underline">{signal.monitor_name || signal.monitor_id}</Link>],
    ["State", <span key="state" className="inline-flex flex-wrap items-center gap-2"><Badge value={signal.state} />{signal.resolution ? <span className="text-slate-600">{RESOLUTIONS[signal.resolution] ?? humanize(signal.resolution)}</span> : null}</span>],
  ];
  if (!operational) {
    rows.push(["Group", evidence.group_field ? `${evidence.group_field} = ${groupText(signal.group_key)}` : groupText(signal.group_key)]);
    rows.push(["Windows", `${formatInstant(signal.first_window_start)} → ${formatInstant(signal.last_window_end)} · ${signal.windows_breached} breached`]);
    rows.push(["Latest window", `${comparison(signal)}${evidence.metric ? ` (${evidence.metric})` : ""}`]);
    if (signal.peak_observed !== undefined) rows.push(["Peak observed", formatNumber(signal.peak_observed)]);
    if (evidence.baseline_points !== undefined) rows.push(["Baseline", `${evidence.baseline_points} usable of ${evidence.baseline_weeks ?? "—"} weeks`]);
    if (evidence.summary) rows.push(["Summary", evidence.summary]);
  }
  rows.push(["Opened", formatInstant(signal.opened_at)]);
  if (signal.resolved_at) rows.push(["Resolved", formatInstant(signal.resolved_at)]);
  rows.push(["Case", signal.case_id ? <Link key="case" href={`/cases/${encodeURIComponent(signal.case_id)}`} className="text-[#1f4f96] underline">Open case</Link> : operational ? "Operational signals do not open cases" : deliveries.length ? "Not linked yet (see deliveries)" : "No case route, or no delivery yet"]);
  return (
    <div className="space-y-5">
      <PageTitle badges={<><KindBadge kind={signal.kind} /><Badge value={signal.state} />{!operational ? <Badge value={signal.severity} /> : null}</>}>{signalTitle(signal)}</PageTitle>
      {operational ? <OperationalExplanation code={signal.code} /> : null}
      {failedDelivery ? <Notice tone="error" label="Case delivery failed">A case update could not be delivered{failedDelivery.last_error ? `: ${failedDelivery.last_error}` : "."} Check the monitor&apos;s case route, then retry the delivery.</Notice> : null}
      {canWrite && !operational ? <RedriveAction label="Retry delivery" scope="signal" available={redrivable} run={() => monitorApi.redriveSignalDeliveries(tenant, signal.id)} onDone={refresh} /> : null}
      {canWrite && operational && signal.code === "case_delivery_failed" ? <RedriveAction label="Retry failed deliveries" scope="monitor" available={signal.state === "open"} run={() => monitorApi.redriveMonitorDeliveries(tenant, signal.monitor_id)} onDone={refresh} /> : null}
      <Section title="Signal"><DefinitionList rows={rows} /></Section>
      {operational ? (
        <Section title="What happened" description="Recorded by the engine when the signal opened or last changed.">
          {Object.keys(signal.detail ?? {}).length ? <DefinitionList rows={Object.entries(signal.detail).map(([key, value]) => [humanize(key), typeof value === "string" || typeof value === "number" ? String(value) : JSON.stringify(value)])} /> : <p className="text-sm text-slate-500">No further detail was recorded.</p>}
        </Section>
      ) : (
        <Section title="Observations" description="Recorded windows for this signal (latest 200), newest first.">
          {observations.length === 0 ? <p className="text-sm text-slate-500">No observations are retained for this signal.</p> : (
            <div className="space-y-3">
              <ObservationChart observations={observations} />
              {observations.some((item) => item.revised_at) ? <RevisedWindows observations={observations.filter((item) => item.revised_at)} /> : null}
              <details><summary className="cursor-pointer text-xs font-semibold text-[#1f4f96]">Show observations as a table</summary><ObservationTable observations={observations} /></details>
            </div>
          )}
        </Section>
      )}
      {!operational ? (
        <Section title="Case deliveries" description="Events sent to case management in sequence order (up to 100).">
          {deliveries.length === 0 ? <p className="text-sm text-slate-500">No case delivery: the monitor has no case route, or nothing has been sent yet.</p> : (
            <table aria-label="Case deliveries" className="w-full border-collapse text-left text-[13px]">
              <thead className="border-b border-slate-200 text-[11px] uppercase tracking-wide text-slate-500"><tr><th scope="col" className="py-2 pr-3">#</th><th scope="col" className="py-2 pr-3">Event</th><th scope="col" className="py-2 pr-3">Status</th><th scope="col" className="py-2 pr-3">Attempts</th><th scope="col" className="py-2">Detail</th></tr></thead>
              <tbody>
                {deliveries.map((item, index) => (
                  <tr key={item.id ?? index} className="border-b border-slate-100 align-top">
                    <td className="py-1.5 pr-3">{item.sequence}</td>
                    <td className="py-1.5 pr-3">{humanize(item.event ?? "")}</td>
                    <td className="py-1.5 pr-3"><Badge value={item.status ?? "pending"} /></td>
                    <td className="py-1.5 pr-3">{item.attempts ?? 0}</td>
                    <td className="py-1.5 text-slate-600">{deliveryDetail(item)}{item.case_id ? <> · <Link href={`/cases/${encodeURIComponent(item.case_id)}`} className="text-[#1f4f96] underline">case</Link></> : null}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </Section>
      ) : null}
    </div>
  );
}
