"use client";

import Link from "next/link";
import { useRef, useState } from "react";
import { usePathname, useRouter, useSearchParams } from "next/navigation";
import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { createUuid } from "@/lib/create-uuid";
import { DecisionEngineApiError } from "@/lib/decision-engine-api";
import {
  isReplayActive,
  monitorApi,
  monitorErrorCode,
  monitorFieldErrors,
  monitorKeys,
  type MonitorReplayJob,
  type MonitorSpec,
} from "@/lib/monitor-api";
import { EVALUATION_OUTCOMES, formatInstant, formatNumber, groupText, humanize, REPLAY_STATUS, TRUNCATED_TEXT } from "@/lib/monitor-presentation";
import { MONITOR_LIMITS, replayLimitError, replayWindowCount } from "@/lib/monitor-spec";
import { cn } from "@/lib/utils";
import { ReplayTimeline } from "./charts";
import { Badge, errorText, FieldError, inputClass, LoadMore, Loading, Notice, primaryButton, secondaryButton, useMonitors } from "./shared";

// The backtest tool. Dry-run evaluates an unsaved spec; replay evaluates a
// saved monitor (or a proposed change to it). Both are asynchronous jobs
// (openapi "dry-run" / "replay", README "Replay and dry-run jobs"): the
// submission returns a queued job, the job is polled until it finishes and its
// windows and events are paged. The job id is kept in the URL (?replay=) so a
// reload resumes the same job. Jobs store and deliver nothing.

const toInput = (ms: number) => new Date(ms).toISOString().slice(0, 16);
const fromInput = (value: string) => (/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}$/.test(value) ? Date.parse(`${value}:00Z`) : Number.NaN);
const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
/** The README asks clients to poll every 1–2 s while a job is queued or running. */
const POLL_MS = 1500;
const EVENT_PAGE = 100;
const WINDOW_PAGE = 200;

function defaultPeriod(stepMinutes: number) {
  const step = Math.max(15, stepMinutes) * 60000;
  const to = Math.floor(Date.now() / step) * step;
  return { from: toInput(to - 24 * 3600000), to: toInput(to) };
}

export type BacktestTarget =
  | { mode: "dry-run"; spec: MonitorSpec | null }
  | { mode: "replay"; monitorId: string; spec?: MonitorSpec | null; savedSpec: MonitorSpec };

/** The job id of the URL (?replay=), when it is a well-formed id. */
function useReplayParam() {
  const params = useSearchParams();
  const value = params.get("replay") ?? "";
  return UUID.test(value) ? value : "";
}

function useReplayNavigation() {
  const router = useRouter();
  const pathname = usePathname();
  return {
    href: (jobId: string) => `${pathname}?replay=${encodeURIComponent(jobId)}`,
    open: (jobId: string) => router.replace(`${pathname}?replay=${encodeURIComponent(jobId)}`, { scroll: false }),
    close: () => router.replace(pathname, { scroll: false }),
  };
}

function submitErrorText(error: unknown): string {
  const code = monitorErrorCode(error);
  if (code === "replay_limit") return `The workspace already has the maximum number of queued or running replays. Wait for one to finish or cancel one, then submit again. (${errorText(error)})`;
  if (code === "idempotency_conflict") return "This submission's key was already used for a different request. Nothing was queued; submit again to start a new replay.";
  if (error instanceof DecisionEngineApiError && error.status === 403) return "Replaying a proposed or unsaved definition needs the monitors:write capability.";
  return errorText(error);
}

export function Backtest({ target, invalidReason }: { target: BacktestTarget; invalidReason?: string }) {
  const { tenant } = useMonitors();
  const queryClient = useQueryClient();
  const navigation = useReplayNavigation();
  const jobId = useReplayParam();
  const spec = target.mode === "replay" ? target.spec ?? target.savedSpec : target.spec;
  const step = spec?.window?.step_minutes ?? 15;
  const maxGroups = spec?.max_groups ?? 1000;
  const [period, setPeriod] = useState(() => defaultPeriod(step));
  // One Idempotency-Key per distinct submission, kept until it is answered so
  // a retry after an ambiguous failure cannot queue a second job.
  const pendingKey = useRef<{ signature: string; key: string } | null>(null);
  const fromMs = fromInput(period.from), toMs = fromInput(period.to);
  const limitError = spec ? replayLimitError(fromMs, toMs, step, maxGroups) : undefined;
  const submit = useMutation({
    mutationFn: () => {
      const command = { from: new Date(fromMs).toISOString(), to: new Date(toMs).toISOString() };
      const body = target.mode === "dry-run" ? { ...command, spec: target.spec as MonitorSpec } : target.spec ? { ...command, spec: target.spec } : command;
      const signature = JSON.stringify([target.mode, target.mode === "replay" ? target.monitorId : "", body]);
      if (pendingKey.current?.signature !== signature) pendingKey.current = { signature, key: createUuid() };
      const key = pendingKey.current.key;
      return target.mode === "dry-run"
        ? monitorApi.dryRun(tenant, body as typeof command & { spec: MonitorSpec }, key)
        : monitorApi.replay(tenant, target.monitorId, body, key);
    },
    onSuccess: async (job) => {
      pendingKey.current = null;
      queryClient.setQueryData(monitorKeys.replay(tenant, job.id), job);
      await queryClient.invalidateQueries({ queryKey: monitorKeys.replays(tenant) });
      navigation.open(job.id);
    },
    onError: (error) => {
      // A definite answer ends the submission; a network or server failure keeps the key for the retry.
      if (error instanceof DecisionEngineApiError && error.status < 500) pendingKey.current = null;
    },
  });
  const fieldErrors = submit.isError ? monitorFieldErrors(submit.error) : [];
  const periodError = fieldErrors.find((field) => field.path === "from" || field.path === "to")?.message;
  const generalError = submit.isError && !periodError ? submitErrorText(submit.error) : null;
  const disabled = !spec || Boolean(limitError) || Boolean(invalidReason) || submit.isPending;
  return (
    <div className="space-y-4">
      <p className="text-[13px] text-slate-600">
        {target.mode === "dry-run" ? "Dry-run evaluates this unsaved definition" : target.spec ? "Replay evaluates the proposed definition" : "Replay evaluates the saved monitor"} over every window ending in the period, with the same measurement, test, confirmation, cool-down, resolution and suppression as the engine. It runs in the background: you can leave this page and come back. Nothing is stored as a signal and no case is opened.
        {" "}<strong>Replay reads current rollup data</strong>, which may differ from what the live evaluation saw (late data is folded in afterwards). Windows ending within the settle delay of now are left out.
      </p>
      <form
        aria-label="Backtest period"
        className="flex flex-wrap items-end gap-3"
        onSubmit={(event) => { event.preventDefault(); if (!disabled) submit.mutate(); }}
      >
        <label className="block space-y-1"><span className="text-[12px] font-medium text-slate-600">From (UTC)</span><input aria-label="Backtest from" type="datetime-local" className={cn(inputClass, "w-56")} value={period.from} onChange={(event) => setPeriod({ ...period, from: event.target.value })} /></label>
        <label className="block space-y-1"><span className="text-[12px] font-medium text-slate-600">To (UTC)</span><input aria-label="Backtest to" type="datetime-local" className={cn(inputClass, "w-56")} value={period.to} onChange={(event) => setPeriod({ ...period, to: event.target.value })} /></label>
        <button type="submit" className={primaryButton} disabled={disabled}>{submit.isPending ? "Submitting…" : target.mode === "dry-run" ? "Run dry-run" : "Run replay"}</button>
      </form>
      <p className="text-xs text-slate-500">
        {spec && Number.isFinite(fromMs) && Number.isFinite(toMs) && toMs > fromMs ? `${replayWindowCount(fromMs, toMs, step).toLocaleString("en-GB")} windows of ${step} minutes. ` : ""}
        Limits: at most {MONITOR_LIMITS.replayWindows.toLocaleString("en-GB")} windows, windows × max groups at most {MONITOR_LIMITS.replaySeriesWindows.toLocaleString("en-GB")}, and the first {MONITOR_LIMITS.replayEvents.toLocaleString("en-GB")} events are kept. Finished jobs are kept for 24 hours.
      </p>
      <FieldError id="backtest-error" message={invalidReason ?? limitError ?? periodError} />
      {generalError ? <Notice tone="error" label="Backtest not queued">{generalError}</Notice> : null}
      {jobId ? <ReplayJobView key={jobId} jobId={jobId} onClose={navigation.close} /> : null}
    </div>
  );
}

function ProgressBar({ job }: { job: MonitorReplayJob }) {
  const total = Math.max(job.progress.windows_total, 0);
  const done = Math.min(job.progress.windows_done, total);
  const percent = total ? Math.round((done / total) * 100) : 0;
  return (
    <div className="space-y-1">
      <div role="progressbar" aria-label="Replay progress" aria-valuemin={0} aria-valuemax={total} aria-valuenow={done} aria-valuetext={`${done} of ${total} windows`} className="h-2 w-full overflow-hidden rounded-full bg-slate-100">
        <div className="h-full rounded-full bg-[#1f4f96] transition-[width]" style={{ width: `${percent}%` }} />
      </div>
      <p className="text-xs text-slate-600">{done.toLocaleString("en-GB")} of {total.toLocaleString("en-GB")} windows evaluated · {job.progress.events_total.toLocaleString("en-GB")} signal events so far</p>
    </div>
  );
}

/** One replay or dry-run job: status and progress while it runs, paged results when it has finished. */
export function ReplayJobView({ jobId, onClose }: { jobId: string; onClose?: () => void }) {
  const { tenant } = useMonitors();
  const queryClient = useQueryClient();
  const query = useQuery({
    queryKey: monitorKeys.replay(tenant, jobId),
    queryFn: () => monitorApi.replayJob(tenant, jobId),
    enabled: Boolean(tenant),
    refetchInterval: (current) => (current.state.data && isReplayActive(current.state.data) ? POLL_MS : false),
    retry: false,
  });
  const cancel = useMutation({
    mutationFn: () => monitorApi.cancelReplay(tenant, jobId),
    onSuccess: async (job) => {
      queryClient.setQueryData(monitorKeys.replay(tenant, jobId), job);
      await queryClient.invalidateQueries({ queryKey: monitorKeys.replays(tenant) });
    },
  });
  if (query.isPending) return <Loading>Loading the replay…</Loading>;
  if (query.isError) {
    const gone = query.error instanceof DecisionEngineApiError && query.error.status === 404;
    return (
      <Notice tone={gone ? "warning" : "error"} label="Replay unavailable">
        {gone ? "This replay no longer exists: jobs and their results are deleted 24 hours after they finish. Run it again." : errorText(query.error)}
        {onClose ? <> <button type="button" className="font-semibold underline" onClick={onClose}>Dismiss</button></> : null}
      </Notice>
    );
  }
  const job = query.data;
  const active = isReplayActive(job);
  return (
    <section aria-label="Backtest job" className="space-y-4 rounded-xl border border-slate-200 p-4">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="space-y-1">
          <h3 className="flex flex-wrap items-center gap-2 text-[15px] font-semibold text-slate-950">
            {job.kind === "dry_run" ? "Dry-run" : job.proposed_spec ? "Replay of a proposed change" : `Replay of version ${job.monitor_version ?? "—"}`}
            <Badge value={job.status} label={REPLAY_STATUS[job.status] ?? humanize(job.status)} />
          </h3>
          <p className="text-xs text-slate-600">
            {formatInstant(job.from)} to {formatInstant(job.to)} · requested {formatInstant(job.created_at)} by {job.requested_by}
            {job.finished_at ? ` · finished ${formatInstant(job.finished_at)} · kept until ${formatInstant(job.expires_at)}` : ""}
          </p>
        </div>
        <div className="flex flex-wrap gap-2">
          {active && !job.cancel_requested ? <button type="button" className={secondaryButton} disabled={cancel.isPending} onClick={() => cancel.mutate()}>{cancel.isPending ? "Cancelling…" : "Cancel replay"}</button> : null}
          {!active && onClose ? <button type="button" className={secondaryButton} onClick={onClose}>Close</button> : null}
        </div>
      </div>
      {active ? <ProgressBar job={job} /> : null}
      {active && job.status === "queued" ? <p role="status" className="text-xs text-slate-600">Waiting for a worker. Replays of a workspace run a few at a time.</p> : null}
      {job.cancel_requested && active ? <Notice tone="info" label="Cancellation requested">Cancellation requested. The job stops at its next checkpoint (at most 24 windows later).</Notice> : null}
      {cancel.isError ? <Notice tone="error">{errorText(cancel.error)}</Notice> : null}
      {job.status === "failed" ? (
        <Notice tone="error" label="Replay failed">
          The replay failed after {job.attempts} attempt{job.attempts === 1 ? "" : "s"}{job.error?.code ? ` (${job.error.code})` : ""}{job.error?.message ? `: ${job.error.message}` : "."} Results up to its last checkpoint are shown below.
        </Notice>
      ) : null}
      {job.status === "cancelled" ? <Notice tone="warning" label="Replay cancelled">The replay was cancelled. Results up to its last checkpoint ({job.progress.windows_done.toLocaleString("en-GB")} of {job.progress.windows_total.toLocaleString("en-GB")} windows) are shown below.</Notice> : null}
      {!active ? <ReplayResult key={job.status} job={job} /> : null}
    </section>
  );
}

function ReplayResult({ job }: { job: MonitorReplayJob }) {
  const { tenant } = useMonitors();
  const windowsQuery = useInfiniteQuery({
    queryKey: [...monitorKeys.replay(tenant, job.id), "windows", job.status],
    queryFn: ({ pageParam }) => monitorApi.replayWindows(tenant, job.id, { limit: WINDOW_PAGE, cursor: pageParam }),
    initialPageParam: null as string | null,
    getNextPageParam: (page) => page.next_cursor,
    enabled: Boolean(tenant),
  });
  const eventsQuery = useInfiniteQuery({
    queryKey: [...monitorKeys.replay(tenant, job.id), "events", job.status],
    queryFn: ({ pageParam }) => monitorApi.replayEvents(tenant, job.id, { limit: EVENT_PAGE, cursor: pageParam }),
    initialPageParam: null as string | null,
    getNextPageParam: (page) => page.next_cursor,
    enabled: Boolean(tenant),
  });
  const windows = windowsQuery.data?.pages.flatMap((page) => page.windows ?? []) ?? [];
  const events = eventsQuery.data?.pages.flatMap((page) => page.events ?? []) ?? [];
  const result = job.result;
  const truncatedWindows = windows.filter((w) => w.groups_truncated).length;
  const byOutcome = windows.reduce<Record<string, number>>((acc, w) => { const key = w.outcome ?? "evaluated"; acc[key] = (acc[key] ?? 0) + 1; return acc; }, {});
  const breached = windows.filter((w) => (w.groups_breached ?? 0) > 0).length;
  const moreWindows = Boolean(windowsQuery.hasNextPage);
  // Window-derived counts cover the pages loaded so far; say so while more pages exist.
  const loadedPrefix = moreWindows ? `Of the first ${windows.length.toLocaleString("en-GB")} loaded windows: ` : "";
  return (
    <section aria-label="Backtest result" className="space-y-4">
      <dl className="grid gap-3 text-[13px] sm:grid-cols-4">
        <div><dt className="text-slate-500">Windows</dt><dd className="font-semibold">{job.progress.windows_done.toLocaleString("en-GB")} of {job.progress.windows_total.toLocaleString("en-GB")} ({moreWindows ? `${breached} of the first ${windows.length.toLocaleString("en-GB")} loaded` : breached} with a breach)</dd></div>
        <div><dt className="text-slate-500">Signals opened</dt><dd className="font-semibold">{result ? result.signals_opened : "—"}</dd></div>
        <div><dt className="text-slate-500">Updated / resolved</dt><dd className="font-semibold">{result ? `${result.signals_updated} / ${result.signals_resolved}` : "—"}</dd></div>
        <div><dt className="text-slate-500">Open at the end</dt><dd className="font-semibold">{result ? (result.open_at_end.length ? result.open_at_end.map(groupText).join(", ") : "None") : "—"}</dd></div>
      </dl>
      {!result ? <p className="text-xs text-slate-600">Signal totals are reported only for a replay that finished; {job.progress.events_total.toLocaleString("en-GB")} events were stored before it stopped.</p> : null}
      {windows.length ? <p className="text-xs text-slate-600">{loadedPrefix}{Object.entries(byOutcome).map(([outcome, count]) => `${EVALUATION_OUTCOMES[outcome]?.label ?? humanize(outcome)}: ${count}`).join(" · ")}</p> : null}
      {result?.events_truncated ? <Notice tone="warning" label="Events truncated">More than {MONITOR_LIMITS.replayEvents.toLocaleString("en-GB")} events: only the first {MONITOR_LIMITS.replayEvents.toLocaleString("en-GB")} are kept; the counts above include every event. Shorten the period to see the rest.</Notice> : null}
      {truncatedWindows ? <Notice tone="warning" label="Group cap reached">{loadedPrefix}{truncatedWindows} window{truncatedWindows === 1 ? "" : "s"} hit max groups. {TRUNCATED_TEXT}</Notice> : null}
      {byOutcome.suppressed ? <Notice tone="info">{byOutcome.suppressed} window{byOutcome.suppressed === 1 ? " was" : "s were"} suppressed: {EVALUATION_OUTCOMES.suppressed.text}</Notice> : null}
      {byOutcome.skipped_retention || byOutcome.skipped_gap ? <Notice tone="warning">{(byOutcome.skipped_retention ?? 0) + (byOutcome.skipped_gap ?? 0)} window(s) could not be evaluated because the source no longer (or does not yet) hold their data.</Notice> : null}
      {result?.notes.length ? <ul aria-label="Replay notes" className="list-disc space-y-1 pl-5 text-xs text-slate-600">{result.notes.map((note) => <li key={note}>{note}</li>)}</ul> : null}
      {windowsQuery.isError ? <Notice tone="error">Windows could not be loaded: {errorText(windowsQuery.error)}</Notice> : null}
      {eventsQuery.isError ? <Notice tone="error">Events could not be loaded: {errorText(eventsQuery.error)}</Notice> : null}
      {windows.length ? <ReplayTimeline from={job.from} to={job.to} windows={windows} events={events} /> : null}
      {eventsQuery.isPending ? <Loading>Loading events…</Loading> : events.length === 0 ? <p className="text-sm text-slate-500">No signal would have opened, updated or resolved in this period.</p> : (
        <div>
          <div className="max-h-[420px] overflow-auto">
            <table aria-label="Backtest events" className="w-full min-w-[760px] border-collapse text-left text-[13px]">
              <thead className="sticky top-0 border-b border-slate-200 bg-white text-[11px] uppercase tracking-wide text-slate-500">
                <tr><th scope="col" className="py-2 pr-3">#</th><th scope="col" className="py-2 pr-3">Window end</th><th scope="col" className="py-2 pr-3">Group</th><th scope="col" className="py-2 pr-3">Event</th><th scope="col" className="py-2 pr-3">Observed</th><th scope="col" className="py-2 pr-3">Expected / threshold</th><th scope="col" className="py-2 pr-3">Case</th><th scope="col" className="py-2">Summary</th></tr>
              </thead>
              <tbody>
                {events.map((event, index) => (
                  <tr key={event.seq ?? index} className="border-b border-slate-100 align-top">
                    <td className="py-1.5 pr-3 text-slate-500">{event.seq ?? index + 1}</td>
                    <td className="py-1.5 pr-3 whitespace-nowrap">{formatInstant(event.window_end)}</td>
                    <td className="py-1.5 pr-3">{groupText(event.group_key)}</td>
                    <td className="py-1.5 pr-3"><Badge value={event.action === "open" ? "open" : event.action === "resolve" ? "resolved" : "pending"} label={event.action === "open" ? "Opened" : event.action === "resolve" ? "Resolved" : "Updated"} /></td>
                    <td className="py-1.5 pr-3">{formatNumber(event.observed)}</td>
                    <td className="py-1.5 pr-3">{event.expected !== null && event.expected !== undefined ? `expected ${formatNumber(event.expected)}` : ""}{event.threshold !== null && event.threshold !== undefined ? `${event.expected !== null && event.expected !== undefined ? " · " : ""}threshold ${formatNumber(event.threshold)}` : ""}{event.statistic !== null && event.statistic !== undefined ? ` · z ${formatNumber(event.statistic, 2)}` : ""}</td>
                    <td className="py-1.5 pr-3">{event.case_delivery ? "Would be sent" : "—"}</td>
                    <td className="py-1.5 text-slate-600">{event.summary}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
          <p className="mt-2 text-xs text-slate-500">{events.length.toLocaleString("en-GB")} of {job.progress.events_total.toLocaleString("en-GB")} stored events loaded.</p>
          <LoadMore hasMore={Boolean(eventsQuery.hasNextPage)} loading={eventsQuery.isFetchingNextPage} onClick={() => void eventsQuery.fetchNextPage()} />
        </div>
      )}
      <details>
        <summary className="cursor-pointer text-xs font-semibold text-[#1f4f96]">Show the windows as a table</summary>
        <div className="mt-2 max-h-80 overflow-auto">
          <table aria-label="Backtest windows" className="w-full border-collapse text-left text-[12px]">
            <thead className="sticky top-0 bg-white text-slate-500"><tr><th scope="col" className="py-1 pr-3">Window</th><th scope="col" className="py-1 pr-3">Outcome</th><th scope="col" className="py-1 pr-3">Groups evaluated</th><th scope="col" className="py-1 pr-3">Breached</th><th scope="col" className="py-1">Group cap</th></tr></thead>
            <tbody>
              {windows.map((w, index) => (
                <tr key={`${w.window_end}-${index}`} className="border-t border-slate-100">
                  <td className="py-1 pr-3 whitespace-nowrap">{formatInstant(w.window_start)} – {formatInstant(w.window_end)}</td>
                  <td className="py-1 pr-3">{EVALUATION_OUTCOMES[w.outcome ?? "evaluated"]?.label ?? humanize(w.outcome ?? "")}</td>
                  <td className="py-1 pr-3">{w.groups_evaluated ?? 0}</td>
                  <td className="py-1 pr-3">{w.groups_breached ?? 0}</td>
                  <td className="py-1">{w.groups_truncated ? "Hit" : "—"}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
        <LoadMore hasMore={moreWindows} loading={windowsQuery.isFetchingNextPage} onClick={() => void windowsQuery.fetchNextPage()} />
      </details>
    </section>
  );
}

/** Recent replay jobs of one monitor, newest first (kept 24 hours after they finish). */
export function RecentReplays({ monitorId }: { monitorId: string }) {
  const { tenant } = useMonitors();
  const navigation = useReplayNavigation();
  const current = useReplayParam();
  const query = useInfiniteQuery({
    queryKey: [...monitorKeys.replays(tenant, monitorId), "page"],
    queryFn: ({ pageParam }) => monitorApi.replays(tenant, { monitorId, limit: 10, cursor: pageParam }),
    initialPageParam: null as string | null,
    getNextPageParam: (page) => page.next_cursor,
    enabled: Boolean(tenant),
    refetchInterval: (state) => (state.state.data?.pages.some((page) => page.replays.some(isReplayActive)) ? 5000 : false),
  });
  if (query.isPending) return <Loading>Loading recent replays…</Loading>;
  if (query.isError) return <Notice tone="error">{errorText(query.error)}</Notice>;
  const jobs = query.data.pages.flatMap((page) => page.replays ?? []);
  if (jobs.length === 0) return <p className="text-sm text-slate-500">No replay of this monitor in the last 24 hours.</p>;
  return (
    <div>
      <ul aria-label="Recent replays" className="divide-y divide-slate-100 overflow-hidden rounded-xl border border-slate-200">
        {jobs.map((job) => (
          <li key={job.id} className={cn("flex flex-wrap items-center justify-between gap-3 px-4 py-2.5 text-[13px]", job.id === current && "bg-blue-50/50")}>
            <span className="flex flex-wrap items-center gap-2">
              <Badge value={job.status} label={REPLAY_STATUS[job.status] ?? humanize(job.status)} />
              <span>{formatInstant(job.from)} to {formatInstant(job.to)}</span>
              {job.proposed_spec ? <span className="rounded-md border border-slate-200 bg-slate-50 px-2 py-[2px] text-[11px] font-semibold text-slate-700">Proposed change</span> : <span className="text-xs text-slate-500">version {job.monitor_version ?? "—"}</span>}
              <span className="text-xs text-slate-500">by {job.requested_by} · {formatInstant(job.created_at)}</span>
            </span>
            {job.id === current ? <span className="text-xs font-semibold text-slate-600">Shown above</span> : <Link href={navigation.href(job.id)} scroll={false} className="font-semibold text-[#1f4f96] underline">Open</Link>}
          </li>
        ))}
      </ul>
      <LoadMore hasMore={Boolean(query.hasNextPage)} loading={query.isFetchingNextPage} onClick={() => void query.fetchNextPage()} />
    </div>
  );
}
