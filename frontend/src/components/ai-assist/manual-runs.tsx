"use client";
import { adaptationApi, type AssistRunRequest, type RunReviewCommand } from "@/lib/adaptation-api";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { Play } from "lucide-react";
import Link from "next/link";
import { useContext, useRef, useState } from "react";
import { actionClass, AssistContext, Badge, Card, date, Empty, ErrorState, Loading, Notice, root, useRead } from "./shared";

export function ManualRunControl() {
  const { tenant, scope, capabilities } = useContext(AssistContext);
  const canRun = capabilities.includes("adaptation:run");
  const client = useQueryClient();
  const key = useRef<{ id: string; command: RunReviewCommand } | null>(null);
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
  const current = requests.data?.run_requests[0];
  const active = current?.status === "queued" || current?.status === "running";
  const mutation = useMutation({
    mutationFn: () => {
      key.current ??= { id: crypto.randomUUID(), command };
      return adaptationApi.requestRun(tenant, key.current.id, key.current.command);
    },
    onSuccess: async () => {
      key.current = null;
      await client.invalidateQueries({ queryKey: ["adaptation", scope, tenant] });
    },
    onError: async () => {
      // Preserve the key after an ambiguous network failure so retries cannot
      // enqueue a second review after the first request already committed.
      await client.invalidateQueries({ queryKey: ["adaptation", scope, tenant, "run-requests"] });
    },
  });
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
    <fieldset disabled={locked} className="flex flex-wrap items-end gap-3 rounded-lg border border-slate-200 bg-slate-50 p-3">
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
    </fieldset>
    {invalid ? <p role="alert" className="text-sm text-amber-800">Choose whole UTC hours, from 1 to 24 hours total, ending before the current incomplete hour.</p> : null}
    <div className="flex flex-wrap items-center gap-3">
      <button type="button" className={actionClass} disabled={mutation.isPending || requests.isPending || !!requests.error || active || invalid}
        onClick={() => mutation.mutate()}>
        <Play className="size-4" />{mutation.isPending ? "Requesting review…" : active ? "Review already requested" : "Run review"}
      </button>
      <p className="text-xs text-slate-500">Select the transaction period to review. Scheduled reviews continue. Recent hours may wait for the configured ingestion delay.</p>
    </div>
    {active ? <p role="status" className="text-sm text-slate-600">
      Manual review {current.status}. {current.run_id ? <Link className="font-semibold text-[#1f4f96]" href={`${root}/runs/${current.run_id}`}>View run</Link> : "Waiting for worker capacity; scheduled reviews keep their place."}
    </p> : null}
    {mutation.error ? <ErrorState error={mutation.error} retry={() => mutation.mutate()} /> : null}
    {requests.error ? <ErrorState error={requests.error} retry={() => void requests.refetch()} /> : null}
  </div>;
}

export function ManualRunRequests() {
  const requests = useRead<{ run_requests: AssistRunRequest[] }>("run-requests", new URLSearchParams({ limit: "10" }), true, true);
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
