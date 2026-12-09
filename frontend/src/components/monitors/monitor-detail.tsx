"use client";

import Link from "next/link";
import { useState, type ReactNode } from "react";
import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { isVersionConflict, monitorApi, monitorKeys, type Monitor, type MonitorEvaluationRevision } from "@/lib/monitor-api";
import { describeSpec, EVALUATION_OUTCOMES, REVISION_REASONS, formatInstant, humanize, populationText, sourceText, testText, TRUNCATED_TEXT, WAITING_REASONS } from "@/lib/monitor-presentation";
import { Backtest, RecentReplays } from "./backtest";
import { MonitorForm } from "./monitor-form";
import { Badge, dangerButton, DefinitionList, errorText, LoadMore, Loading, monitorHref, Notice, PageTitle, secondaryButton, Section, useMonitors, useMonitorSources } from "./shared";
import { RetryMonitorDeliveries, SignalList } from "./signals";

export function useMonitor(monitorId: string) {
  const { tenant } = useMonitors();
  return useQuery({ queryKey: monitorKeys.monitor(tenant, monitorId), queryFn: () => monitorApi.get(tenant, monitorId), enabled: Boolean(tenant) });
}

const CONFLICT_TEXT = "Someone else changed this monitor since you opened it. Nothing was changed; the latest version has been loaded. Review it and try again.";

function StatusActions({ monitor }: { monitor: Monitor }) {
  const { tenant } = useMonitors();
  const queryClient = useQueryClient();
  const [conflict, setConflict] = useState(false);
  const [confirmArchive, setConfirmArchive] = useState(false);
  const action = useMutation({
    mutationFn: (kind: "enable" | "disable" | "archive") => monitorApi[kind](tenant, monitor.id, monitor.version),
    onMutate: () => setConflict(false),
    onSuccess: async (saved) => {
      setConfirmArchive(false);
      queryClient.setQueryData(monitorKeys.monitor(tenant, saved.id), saved);
      await queryClient.invalidateQueries({ queryKey: monitorKeys.all(tenant) });
    },
    onError: async (error) => {
      if (isVersionConflict(error)) {
        setConflict(true);
        setConfirmArchive(false);
        await queryClient.invalidateQueries({ queryKey: monitorKeys.monitor(tenant, monitor.id) });
      }
    },
  });
  if (monitor.status === "archived") return null;
  return (
    <div className="space-y-3">
      {conflict ? <Notice tone="warning" label="Monitor changed">{CONFLICT_TEXT}</Notice> : null}
      {action.isError && !conflict ? <Notice tone="error">{errorText(action.error)}</Notice> : null}
      <div className="flex flex-wrap gap-2">
        <Link href={`${monitorHref(monitor.id)}/edit`} className={secondaryButton}>Edit</Link>
        <Link href={`${monitorHref(monitor.id)}/replay`} className={secondaryButton}>Replay</Link>
        {monitor.status === "enabled"
          ? <button type="button" className={secondaryButton} disabled={action.isPending} onClick={() => action.mutate("disable")}>Disable</button>
          : <button type="button" className={secondaryButton} disabled={action.isPending} onClick={() => action.mutate("enable")}>Enable</button>}
        {confirmArchive ? null : <button type="button" className={secondaryButton} disabled={action.isPending} onClick={() => setConfirmArchive(true)}>Archive</button>}
      </div>
      {monitor.status === "enabled" ? <p className="text-xs text-slate-500">Disabling stops evaluation and resolves open signals. Enabling again starts at the next window; replay the disabled period to see what was missed.</p> : null}
      {confirmArchive ? (
        <div role="group" aria-label="Confirm archive" className="space-y-2 rounded-xl border border-red-200 bg-red-50 p-3 text-[13px] text-red-900">
          <p>Archiving stops evaluation for good, resolves open signals (linked cases get a note) and frees the name. History stays readable.</p>
          <div className="flex gap-2">
            <button type="button" className={dangerButton} disabled={action.isPending} onClick={() => action.mutate("archive")}>Archive monitor</button>
            <button type="button" className={secondaryButton} onClick={() => setConfirmArchive(false)}>Keep it</button>
          </div>
        </div>
      ) : null}
    </div>
  );
}

function RevisionNote({ revision }: { revision: MonitorEvaluationRevision }) {
  return (
    <span aria-label="Evaluation revision" className="mt-1 block rounded-md border border-violet-200 bg-violet-50 px-2 py-1 text-xs text-violet-900">
      <strong className="font-semibold">Revised {formatInstant(revision.revised_at)}</strong>{" "}
      ({revision.revisions} revision{revision.revisions === 1 ? "" : "s"}): {REVISION_REASONS[revision.reason] ?? humanize(revision.reason)}
      {" "}Latest: {revision.groups_evaluated} evaluated · {revision.groups_breached} breached · {revision.groups_changed} changed; {revision.signals_opened} opened · {revision.signals_updated} updated · {revision.signals_resolved} resolved. The counts beside this are those first recorded.
    </span>
  );
}

function Evaluations({ monitorId }: { monitorId: string }) {
  const { tenant } = useMonitors();
  const query = useInfiniteQuery({
    queryKey: [...monitorKeys.evaluations(tenant, monitorId), "page"],
    queryFn: ({ pageParam }) => monitorApi.evaluations(tenant, monitorId, { limit: 50, cursor: pageParam }),
    initialPageParam: null as string | null,
    getNextPageParam: (page) => page.next_cursor,
    enabled: Boolean(tenant),
  });
  if (query.isPending) return <Loading>Loading evaluations…</Loading>;
  if (query.isError) return <Notice tone="error">{errorText(query.error)}</Notice>;
  const rows = query.data.pages.flatMap((page) => page.evaluations);
  if (rows.length === 0) return <p className="text-sm text-slate-500">No window has been evaluated yet.</p>;
  return (
    <div>
      <div className="overflow-x-auto">
        <table aria-label="Evaluations" className="w-full min-w-[760px] border-collapse text-left text-[13px]">
          <thead className="border-b border-slate-200 text-[11px] uppercase tracking-wide text-slate-500">
            <tr><th scope="col" className="py-2 pr-3">Window</th><th scope="col" className="py-2 pr-3">Outcome</th><th scope="col" className="py-2 pr-3">Groups</th><th scope="col" className="py-2 pr-3">Signals</th><th scope="col" className="py-2">Evaluated</th></tr>
          </thead>
          <tbody>
            {rows.map((row) => (
              <tr key={`${row.window_end}-${row.spec_version}`} className="border-b border-slate-100 align-top">
                <td className="py-2 pr-3 whitespace-nowrap">{formatInstant(row.window_start)} – {formatInstant(row.window_end)}</td>
                <td className="py-2 pr-3">
                  <Badge value={row.outcome} label={EVALUATION_OUTCOMES[row.outcome]?.label} />
                  {row.outcome !== "evaluated" ? <span className="mt-0.5 block text-xs text-slate-600">{EVALUATION_OUTCOMES[row.outcome]?.text ?? humanize(row.outcome)}</span> : null}
                  {row.groups_truncated ? <span className="mt-0.5 block text-xs font-medium text-orange-800">Group cap hit: {TRUNCATED_TEXT}</span> : null}
                </td>
                <td className="py-2 pr-3">{row.groups_evaluated} evaluated · {row.groups_breached} breached</td>
                <td className="py-2 pr-3">
                  {row.signals_opened} opened · {row.signals_updated} updated · {row.signals_resolved} resolved
                  {row.revision ? <RevisionNote revision={row.revision} /> : null}
                </td>
                <td className="py-2 text-slate-600">{formatInstant(row.evaluated_at)} · {row.duration_ms} ms · spec v{row.spec_version}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      <LoadMore hasMore={Boolean(query.hasNextPage)} loading={query.isFetchingNextPage} onClick={() => void query.fetchNextPage()} />
    </div>
  );
}

export function MonitorDetail({ monitorId }: { monitorId: string }) {
  const { canWrite } = useMonitors();
  const query = useMonitor(monitorId);
  const sources = useMonitorSources();
  if (query.isPending) return <Loading>Loading monitor…</Loading>;
  if (query.isError) return <Notice tone="error">{errorText(query.error)}</Notice>;
  const monitor = query.data;
  const state = monitor.state;
  const stateRows: Array<[string, ReactNode]> = [
    ["Status", <Badge key="status" value={monitor.status} />],
    ["Last evaluated window ends", state.watermark ? formatInstant(state.watermark) : "—"],
    ["Last successful run", formatInstant(state.last_success_at)],
  ];
  if (monitor.status === "enabled") stateRows.push(["Next due", formatInstant(state.next_due_at)]);
  if (state.waiting_reason) stateRows.push(["Waiting", `${WAITING_REASONS[state.waiting_reason] ?? humanize(state.waiting_reason)}${state.waiting_since ? ` Since ${formatInstant(state.waiting_since)}.` : ""}`]);
  if (state.consecutive_failures > 0) stateRows.push(["Failing", `${state.consecutive_failures} consecutive failed attempt${state.consecutive_failures === 1 ? "" : "s"}${state.last_error ? `: ${state.last_error}` : ""}`]);
  if (monitor.archived_at) stateRows.push(["Archived", formatInstant(monitor.archived_at)]);
  const definitionRows: Array<[string, ReactNode]> = [["Source", sources.data ? sourceText(monitor.spec, sources.data) : monitor.spec.source.type]];
  const population = populationText(monitor.spec);
  if (population) definitionRows.push(["Counts", population]);
  definitionRows.push(["Test", testText(monitor.spec)]);
  return (
    <div className="space-y-5">
      <PageTitle badges={<><Badge value={monitor.status} /><Badge value={monitor.severity} /></>}>{monitor.name}</PageTitle>
      {monitor.description ? <p className="-mt-3 text-[13px] text-slate-600">{monitor.description}</p> : null}
      {canWrite ? <StatusActions monitor={monitor} /> : monitor.status !== "archived" ? <div className="flex gap-2"><Link href={`${monitorHref(monitor.id)}/replay`} className={secondaryButton}>Replay</Link></div> : null}
      <Section title="Definition" description={`Version ${monitor.version} · updated ${formatInstant(monitor.updated_at)} by ${monitor.updated_by}`}>
        <DefinitionList label="Monitor definition" rows={definitionRows} />
        <ul aria-label="Monitor summary" className="mt-3 list-disc space-y-1 pl-5 text-[13px] text-slate-700">{describeSpec(monitor.spec, sources.data).map((line) => <li key={line}>{line}</li>)}</ul>
        <details className="mt-3 text-xs"><summary className="cursor-pointer font-semibold text-[#1f4f96]">Normalized definition (JSON)</summary><pre className="mt-2 max-h-72 overflow-auto whitespace-pre-wrap break-all rounded bg-slate-50 p-2">{JSON.stringify(monitor.spec, null, 2)}</pre></details>
      </Section>
      {canWrite && (monitor.open_operational_signals ?? 0) > 0 ? <RetryMonitorDeliveries monitorId={monitor.id} /> : null}
      <Section title="Evaluation state"><DefinitionList label="Evaluation state" rows={stateRows} /></Section>
      <Section title="Signals" description="Most recently opened first.">
        <SignalList monitorId={monitor.id} />
      </Section>
      <Section title="Evaluations" description="Newest window first; kept for 90 days by default.">
        <Evaluations monitorId={monitor.id} />
      </Section>
    </div>
  );
}

export function EditMonitor({ monitorId }: { monitorId: string }) {
  const { tenant } = useMonitors();
  const queryClient = useQueryClient();
  const query = useMonitor(monitorId);
  const [conflict, setConflict] = useState(false);
  if (query.isPending) return <Loading>Loading monitor…</Loading>;
  if (query.isError) return <Notice tone="error">{errorText(query.error)}</Notice>;
  const monitor = query.data;
  if (monitor.status === "archived") return <Notice tone="warning">Archived monitors cannot be changed.</Notice>;
  return (
    <div className="space-y-5">
      <PageTitle badges={<Badge value={monitor.status} />}>Edit {monitor.name}</PageTitle>
      {conflict ? <Notice tone="warning" label="Monitor changed">{CONFLICT_TEXT} Your edits were discarded; the form now shows version {monitor.version}.</Notice> : null}
      <MonitorForm
        key={monitor.version}
        monitor={monitor}
        onConflict={() => { setConflict(true); void queryClient.invalidateQueries({ queryKey: monitorKeys.monitor(tenant, monitorId) }); }}
      />
    </div>
  );
}

export function ReplayMonitor({ monitorId }: { monitorId: string }) {
  const { canWrite } = useMonitors();
  const query = useMonitor(monitorId);
  if (query.isPending) return <Loading>Loading monitor…</Loading>;
  if (query.isError) return <Notice tone="error">{errorText(query.error)}</Notice>;
  const monitor = query.data;
  return (
    <div className="space-y-5">
      <PageTitle>Replay {monitor.name}</PageTitle>
      <Section title="Replay the saved definition" description={`Version ${monitor.version}. Change-point baselines also leave out windows the stored history recorded as breached.`}>
        <Backtest target={{ mode: "replay", monitorId: monitor.id, savedSpec: monitor.spec }} />
      </Section>
      <Section title="Recent replays" description={canWrite ? "Replays of this monitor in the last 24 hours, including replays of proposed changes." : "Replays of the saved definition in the last 24 hours. Replays of proposed changes need the monitors:write capability."}>
        <RecentReplays monitorId={monitor.id} />
      </Section>
    </div>
  );
}

export function NewMonitor() {
  return (
    <div className="space-y-5">
      <PageTitle>New monitor</PageTitle>
      <MonitorForm />
    </div>
  );
}
