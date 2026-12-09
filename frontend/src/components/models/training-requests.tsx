"use client";

import { useInfiniteQuery } from "@tanstack/react-query";
import { anomalyApi, type AnomalyTrainingRequest } from "@/lib/anomaly-api";
import { formatInstant, formatNumber, humanize, shadowStateText, shortId } from "@/lib/anomaly-presentation";
import { ApproximateBadge, errorText, LoadMore, Notice, StatusBadge, useModels } from "./shared";

/** Plain-language outcome of a finished or failed training request. */
export function trainingOutcome(request: AnomalyTrainingRequest) {
  switch (request.status) {
    case "pending":
      return "Waiting for the trainer to claim it.";
    case "claimed":
      return `Claimed by ${request.claimed_by ?? "a trainer"}; lease until ${formatInstant(request.lease_expires_at)}.`;
    case "completed":
      return request.result_model_id ? `Produced model ${shortId(request.result_model_id)}.` : "Completed.";
    case "cancelled":
      return "Cancelled.";
    default: {
      const code = request.outcome_code ? humanize(request.outcome_code) : request.status === "skipped" ? "Skipped" : "Failed";
      return `${code}${request.outcome_detail ? `: ${request.outcome_detail}` : ""}`;
    }
  }
}

export function TrainingRequests({ versionId }: { versionId: string }) {
  const { tenant } = useModels();
  const query = useInfiniteQuery({
    queryKey: ["anomaly", tenant, "training-requests", versionId],
    queryFn: ({ pageParam }) => anomalyApi.listVersionTrainingRequests(tenant, versionId, { limit: 20, cursor: pageParam }),
    initialPageParam: null as string | null,
    getNextPageParam: (page) => page.next_cursor,
    enabled: Boolean(tenant && versionId),
  });
  if (query.isPending) return <p role="status" className="text-sm text-slate-500">Loading training requests…</p>;
  if (query.isError) return <Notice tone="error">{errorText(query.error)}</Notice>;
  const requests = query.data.pages.flatMap((page) => page.training_requests);
  if (requests.length === 0) return <p className="text-sm text-slate-500">No training requests yet. The scheduler creates one when enough vectors were logged in the training window.</p>;
  return (
    <div>
      <ul aria-label="Training requests" className="divide-y divide-slate-100 rounded-xl border border-slate-200">
        {requests.map((request) => (
          <li key={request.id} className="space-y-1 px-4 py-3 text-[13px]">
            <div className="flex flex-wrap items-center gap-2">
              <StatusBadge status={request.status} />
              {request.approximate ? <ApproximateBadge subject="request" /> : null}
              {request.first_model ? <span className="rounded-md border border-slate-200 bg-slate-50 px-2 py-[2px] text-[11px] font-semibold text-slate-700">First model</span> : null}
              <span className="text-slate-500">Requested {formatInstant(request.requested_at)} · attempt {request.attempts} of {request.max_attempts}</span>
            </div>
            <p className="text-slate-800">{trainingOutcome(request)}</p>
            <p className="text-xs text-slate-500">
              Window {formatInstant(request.window_start)} – {formatInstant(request.window_end)} ({request.parameters.window_days} days, {formatNumber(request.parameters.min_rows, 0)}–{formatNumber(request.parameters.max_rows, 0)} rows)
              {request.rows_used != null ? ` · ${formatNumber(request.rows_used, 0)} rows used` : ""}
              {request.rows_excluded != null ? ` · ${formatNumber(request.rows_excluded, 0)} excluded` : ""}
            </p>
            {request.approximate ? <p className="text-xs text-orange-800">The window contains backfilled vectors, so the model trained from it is approximate.</p> : null}
            {shadowStateText(request.shadow_state, request.shadow_state_reason) ? (
              <p aria-label="Shadow state" className={request.shadow_state === "not_shadowing" ? "text-xs text-amber-800" : "text-xs text-slate-600"}>{shadowStateText(request.shadow_state, request.shadow_state_reason)}</p>
            ) : null}
          </li>
        ))}
      </ul>
      <LoadMore hasMore={Boolean(query.hasNextPage)} loading={query.isFetchingNextPage} onClick={() => void query.fetchNextPage()} />
    </div>
  );
}
