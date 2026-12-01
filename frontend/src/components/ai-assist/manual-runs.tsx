"use client";
import { adaptationApi, type AssistRun, type AssistRunRequest, type RunReviewCommand } from "@/lib/adaptation-api";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { CheckCircle2, Loader2, Play, TriangleAlert } from "lucide-react";
import Link from "next/link";
import { usePathname, useRouter } from "next/navigation";
import { useContext, useEffect, useRef, useState } from "react";
import { actionClass, AssistContext, Badge, Card, date, Empty, enc, ErrorState, Loading, Notice, root, useRead } from "./shared";
import { Elapsed, RunProgress } from "./run-progress";

function isActive(request?: AssistRunRequest) {
  return request?.status === "queued" || request?.status === "running";
}

function ManualRequestProgress({ request }: { request: AssistRunRequest }) {
  const run = useRead<AssistRun>(`runs/${enc(request.run_id ?? "")}`, undefined, !!request.run_id, 2000, data => data?.status === "running");
  const active = isActive(request);
  return <div className="rounded-lg border border-blue-100 bg-blue-50/60 p-4">
    <div role="status" className="flex flex-wrap items-center gap-2 text-sm font-semibold text-slate-800">
      {active ? <Loader2 aria-hidden="true" className="size-4 animate-spin text-blue-600" /> : request.status === "completed" ? <CheckCircle2 aria-hidden="true" className="size-4 text-emerald-600" /> : <TriangleAlert aria-hidden="true" className="size-4 text-amber-700" />}
      <span>{request.status === "queued" ? "Manual review queued" : request.status === "running" ? "Manual review is running" : request.status === "completed" ? "Manual review completed" : "Manual review failed"}</span>
      <span className="font-normal text-slate-500">· <Elapsed start={request.started_at ?? request.created_at} end={request.finished_at} active={active} /></span>
    </div>
    <p className="mt-2 text-xs text-slate-600">{request.window_start && request.window_end ? <>Selected period: {date(request.window_start)} – {date(request.window_end)} (end exclusive)</> : "Latest eligible completed hour at request time"}</p>
    {request.status === "queued" ? <p className="mt-2 text-sm text-slate-600">Waiting to start. The reviewer is notified now; it starts as soon as worker capacity and the selected data period are ready, without waiting for the hourly schedule.</p> : null}
    {run.data && request.status !== "queued" ? <RunProgress run={run.data} /> : null}
    {run.error ? <ErrorState error={run.error} retry={() => void run.refetch()} /> : null}
    {request.failure_code ? <Notice>The review could not complete: {request.failure_code.replaceAll("_", " ")}. You can request a new review.</Notice> : null}
    {request.run_id ? <Link className={`${actionClass} mt-3`} href={`${root}/runs/${enc(request.run_id)}`}>{active ? "View live progress" : "View review results"}</Link> : <Link className={`${actionClass} mt-3`} href={`${root}/runs`}>View request history</Link>}
    {request.status === "queued" ? <p className="mt-3 text-xs text-slate-500">If it stays queued, the reviewer may be busy or unavailable. This request stays saved; leaving this page does not cancel it.</p> : null}
  </div>;
}

export function ManualRunControl() {
  const { tenant, scope, capabilities } = useContext(AssistContext);
  const canRun = capabilities.includes("adaptation:run");
  const router = useRouter();
  const pathname = usePathname();
  const client = useQueryClient();
  const key = useRef<{ id: string; command: RunReviewCommand } | null>(null);
  const follow = useRef<string | null>(null);
  const [requested, setRequested] = useState<AssistRunRequest | null>(null);
  const [period, setPeriod] = useState("latest");
  const [start, setStart] = useState("");
  const [end, setEnd] = useState("");
  const [currentHour, setCurrentHour] = useState(() => Math.floor(Date.now() / 3600000) * 3600000);
  const utcTimestamp = (value: string) => {
    const timestamp = Date.parse(`${value}Z`);
    return Number.isFinite(timestamp) ? new Date(timestamp).toISOString() : undefined;
  };
  const command: RunReviewCommand = period === "latest" ? {} : {
    window_start: utcTimestamp(start),
    window_end: utcTimestamp(end),
  };
  const startTime = Date.parse(command.window_start ?? "");
  const endTime = Date.parse(command.window_end ?? "");
  const hour = 3600000;
  const invalid = period !== "latest" && (
    !Number.isFinite(startTime) || !Number.isFinite(endTime) ||
    startTime % hour !== 0 || endTime % hour !== 0 || endTime <= startTime ||
    endTime - startTime > 24 * hour || endTime > currentHour
  );
  const requests = useRead<{ run_requests: AssistRunRequest[] }>("run-requests", new URLSearchParams({ limit: "1" }), canRun, true);
  const latest = requests.data?.run_requests[0];
  const target = isActive(latest) && latest?.id !== requested?.id ? latest : requested ?? latest;
  const detail = useRead<AssistRunRequest>(`run-requests/${enc(target?.id ?? "")}`, undefined, canRun && !!target?.id, 2000, isActive);
  const current = detail.data ?? target;
  const active = isActive(current) || (latest?.id !== current?.id && isActive(latest));
  const mutation = useMutation({
    mutationFn: () => {
      key.current ??= { id: crypto.randomUUID(), command };
      return adaptationApi.requestRun(tenant, key.current.id, key.current.command);
    },
    onSuccess: async (accepted) => {
      key.current = null;
      follow.current = accepted.id;
      setRequested(accepted);
      client.setQueryData(["adaptation", scope, tenant, `run-requests/${enc(accepted.id)}`, ""], accepted);
      client.setQueryData(["adaptation", scope, tenant, "run-requests", "limit=1"], { run_requests: [accepted], pagination: { has_more: false } });
      await client.invalidateQueries({ queryKey: ["adaptation", scope, tenant] });
    },
    onError: async () => {
      // Preserve the key after an ambiguous network failure so retries cannot
      // enqueue a second review after the first request already committed.
      await client.invalidateQueries({ queryKey: ["adaptation", scope, tenant, "run-requests"] });
    },
  });
  useEffect(() => {
    if (!current?.run_id || current.id !== follow.current) return;
    follow.current = null;
    const destination = `${root}/runs/${enc(current.run_id)}`;
    if (pathname !== destination) router.push(destination);
  }, [current, pathname, router]);
  const locked = mutation.isPending || active || mutation.isError;
  function selectPeriod(value: string) {
    setCurrentHour(Math.floor(Date.now() / hour) * hour);
    setPeriod(value);
    if (value === "6" || value === "24") {
      const completedEnd = Math.floor((Date.now() - 5 * 60000) / hour) * hour;
      setEnd(new Date(completedEnd).toISOString().slice(0, 16));
      setStart(new Date(completedEnd - Number(value) * hour).toISOString().slice(0, 16));
    }
  }
  if (!canRun) return null;
  return <div className="mt-4 space-y-3">
    {!active ? <fieldset disabled={locked} className="flex flex-wrap items-end gap-3 rounded-lg border border-slate-200 bg-slate-50 p-3">
      <label className="space-y-1 text-xs font-medium text-slate-600">
        <span className="block">Review period</span>
        <select aria-label="Review period" value={period} onChange={event => selectPeriod(event.target.value)} className="rounded-md border border-slate-300 bg-white px-3 py-2 text-sm">
          <option value="latest">Latest eligible completed hour</option>
          <option value="6">Last 6 completed hours</option>
          <option value="24">Last 24 completed hours</option>
          <option value="custom">Custom date/time range</option>
        </select>
      </label>
      {period !== "latest" ? <>
        <label className="space-y-1 text-xs font-medium text-slate-600">
          <span className="block">From (UTC)</span>
          <input aria-label="Review from (UTC)" type="datetime-local" step="3600" value={start} onChange={event => { setStart(event.target.value); setPeriod("custom"); setCurrentHour(Math.floor(Date.now() / hour) * hour); }} className="rounded-md border border-slate-300 bg-white px-3 py-2 text-sm" />
        </label>
        <label className="space-y-1 text-xs font-medium text-slate-600">
          <span className="block">Until (UTC, exclusive)</span>
          <input aria-label="Review until (UTC)" type="datetime-local" step="3600" value={end} onChange={event => { setEnd(event.target.value); setPeriod("custom"); setCurrentHour(Math.floor(Date.now() / hour) * hour); }} className="rounded-md border border-slate-300 bg-white px-3 py-2 text-sm" />
        </label>
      </> : null}
    </fieldset> : null}
    {invalid && !active ? <p role="alert" className="text-sm text-amber-800">Choose whole UTC hours, from 1 to 24 hours total, ending before the current incomplete hour.</p> : null}
    <div className="flex flex-wrap items-center gap-3">
      <button type="button" className={actionClass} disabled={mutation.isPending || requests.isPending || !!requests.error || active || invalid}
        onClick={() => mutation.mutate()}>
        {mutation.isPending || active ? <Loader2 className="size-4 animate-spin" /> : <Play className="size-4" />}{mutation.isPending ? "Starting review…" : current?.status === "running" ? "Review running" : active ? "Review queued" : "Run review"}
      </button>
      <p className="text-xs text-slate-500">Select the transaction period to review. Scheduled reviews continue. Recent hours may wait for the configured ingestion delay.</p>
    </div>
    {current && (!current.run_id || pathname !== `${root}/runs/${enc(current.run_id)}`) ? <ManualRequestProgress key={current.id} request={current} /> : null}
    {detail.error ? <ErrorState error={detail.error} retry={() => void detail.refetch()} /> : null}
    {mutation.error ? <ErrorState error={mutation.error} retry={() => mutation.mutate()} /> : null}
    {requests.error ? <ErrorState error={requests.error} retry={() => void requests.refetch()} /> : null}
  </div>;
}

export function ManualRunRequests() {
  const requests = useRead<{ run_requests: AssistRunRequest[] }>("run-requests", new URLSearchParams({ limit: "10" }), true, 2000, data => data?.run_requests.some(isActive) ?? false);
  return <Card title="Manual review requests" subtitle="Recent requests and their execution status">
    {requests.isPending ? <Loading /> : requests.error ? <ErrorState error={requests.error} retry={() => void requests.refetch()} /> :
      requests.data.run_requests.length ? <div className="divide-y divide-slate-100">
        {requests.data.run_requests.map(request => <div key={request.id} className="space-y-2 py-4 text-sm">
          <div className="flex flex-wrap items-center justify-between gap-3">
            <span className="font-semibold">Manual review · {date(request.created_at)}</span>
            <Badge value={request.status} />
          </div>
          <p className="break-all text-xs text-slate-500">Requested by {request.requested_by}</p>
          <p className="text-xs text-slate-600">{request.window_start && request.window_end ? <>Review period: {date(request.window_start)} – {date(request.window_end)} (end exclusive)</> : "Review period: latest eligible completed hour at request time"}</p>
          {request.run_id ? <Link className={actionClass} href={`${root}/runs/${request.run_id}`}>View review run</Link> : null}
          {request.status === "queued" ? <p className="text-xs text-slate-500">Waiting for the review service and tenant capacity.</p> : null}
          {request.failure_code ? <Notice>Review could not complete: {request.failure_code.replaceAll("_", " ")}. You can request another review.</Notice> : null}
        </div>)}
      </div> : <Empty>No manual reviews have been requested.</Empty>}
  </Card>;
}
