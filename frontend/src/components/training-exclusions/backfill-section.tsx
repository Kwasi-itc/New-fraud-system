"use client";

import { useRef, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { createUuid } from "@/lib/create-uuid";
import { DecisionEngineApiError } from "@/lib/decision-engine-api";
import { formatInstant } from "@/lib/anomaly-presentation";
import {
  isActiveBackfill,
  trainingExclusionBackfillApi,
  trainingExclusionKeys,
  type TrainingExclusionBackfill,
} from "@/lib/training-exclusion-api";
import { errorText, Loading, Notice, primaryButton, secondaryButton, Section } from "@/components/models/shared";

// Backfill of decision-outcome exclusions for decisions made before those
// exclusions existed (POST/GET .../training-exclusions/backfills). Starting
// needs training-exclusions:write; viewing needs training-exclusions:read.
// The engine runs the backfill as a background job; a queued or running
// backfill is polled for progress.

export const BACKFILL_POLL_MS = 1500;

const STATUS_TEXT: Record<TrainingExclusionBackfill["status"], string> = {
  queued: "Queued",
  running: "Running",
  completed: "Completed",
  failed: "Failed",
};
const OUTCOME_TEXT: Record<string, string> = { block_and_review: "Block and review", decline: "Decline" };

/** The 409 the engine returns while another backfill is queued or running. */
function activeConflict(error: unknown): { backfillId: string; status: string } | null {
  if (!(error instanceof DecisionEngineApiError) || error.status !== 409) return null;
  const body = error.body?.error;
  if (!body || typeof body !== "object" || body.code !== "training_exclusion_backfill_active") return null;
  const details = (body as { details?: unknown }).details as { backfill_id?: unknown; status?: unknown } | undefined;
  return { backfillId: typeof details?.backfill_id === "string" ? details.backfill_id : "", status: typeof details?.status === "string" ? details.status : "" };
}

function startErrorText(error: unknown) {
  if (error instanceof DecisionEngineApiError && error.status === 403) return "You need the training-exclusions:write capability to start a backfill.";
  if (error instanceof DecisionEngineApiError && error.status === 409) return `The engine refused the request: ${errorText(error)}`;
  return errorText(error);
}

function Progress({ backfill }: { backfill: TrainingExclusionBackfill }) {
  return (
    <div className="space-y-1 text-sm text-slate-700">
      <p>
        <span className="font-semibold">{STATUS_TEXT[backfill.status]}</span>
        {" · "}covers decisions created before {formatInstant(backfill.upper_bound)}
        {backfill.requested_by ? ` · started by ${backfill.requested_by}` : ""}
      </p>
      <p>
        {backfill.scanned_count.toLocaleString("en-US")} decisions examined · {backfill.inserted_count.toLocaleString("en-US")} exclusions added
        {" "}({(backfill.scanned_count - backfill.inserted_count).toLocaleString("en-US")} already had one) · {backfill.batches} batch{backfill.batches === 1 ? "" : "es"}
      </p>
      {backfill.cursor_outcome ? (
        <p className="text-slate-600">
          Walking {OUTCOME_TEXT[backfill.cursor_outcome] ?? backfill.cursor_outcome} decisions{backfill.cursor_created_at ? `, reached ${formatInstant(backfill.cursor_created_at)}` : ""}.
        </p>
      ) : null}
      {backfill.status === "failed" ? (
        <p className="text-red-700">Stopped after {backfill.failed_attempts} failed attempt{backfill.failed_attempts === 1 ? "" : "s"}{backfill.last_error ? `: ${backfill.last_error}` : ""}. Start a new backfill to resume; exclusions already added are kept and skipped.</p>
      ) : backfill.failed_attempts > 0 ? (
        <p className="text-amber-800">{backfill.failed_attempts} attempt{backfill.failed_attempts === 1 ? "" : "s"} failed so far{backfill.last_error ? ` (${backfill.last_error})` : ""}; the engine retries.</p>
      ) : null}
      {backfill.completed_at ? <p className="text-slate-600">Finished {formatInstant(backfill.completed_at)}.</p> : null}
    </div>
  );
}

export function BackfillSection({ tenant, canWrite }: { tenant: string; canWrite: boolean }) {
  const queryClient = useQueryClient();
  const [confirming, setConfirming] = useState(false);
  const [followId, setFollowId] = useState<string | null>(null);
  // One operation_id per confirmation, kept across retries of a failed request.
  const operation = useRef<string | null>(null);
  const history = useQuery({
    queryKey: trainingExclusionKeys.backfills(tenant),
    queryFn: () => trainingExclusionBackfillApi.list(tenant),
    refetchInterval: (query) => (query.state.data?.backfills.some(isActiveBackfill) ? BACKFILL_POLL_MS * 2 : false),
  });
  const listedActive = history.data?.backfills.find(isActiveBackfill);
  const activeId = followId ?? listedActive?.id ?? null;
  const active = useQuery({
    queryKey: trainingExclusionKeys.backfill(tenant, activeId ?? ""),
    queryFn: () => trainingExclusionBackfillApi.get(tenant, activeId!),
    enabled: Boolean(activeId),
    refetchInterval: (query) => (query.state.data && !isActiveBackfill(query.state.data.backfill) ? false : BACKFILL_POLL_MS),
  });
  const followed = active.data?.backfill;
  const finished = followed && !isActiveBackfill(followed);
  const [refreshedFor, setRefreshedFor] = useState<string | null>(null);
  if (finished && refreshedFor !== followed.id) {
    // The followed backfill ended: refresh the history and the exclusion list once.
    setRefreshedFor(followed.id);
    void queryClient.invalidateQueries({ queryKey: trainingExclusionKeys.backfills(tenant) });
    void queryClient.invalidateQueries({ queryKey: trainingExclusionKeys.all(tenant), predicate: (query) => query.queryKey[2] === "list" });
  }
  const start = useMutation({
    mutationFn: () => {
      operation.current ??= createUuid();
      return trainingExclusionBackfillApi.start(tenant, operation.current);
    },
    onSuccess: (result) => {
      operation.current = null;
      setConfirming(false);
      setFollowId(result.backfill.id);
      void queryClient.invalidateQueries({ queryKey: trainingExclusionKeys.backfills(tenant) });
    },
    onError: (error) => {
      if (error instanceof DecisionEngineApiError && error.status < 500) operation.current = null;
      const conflict = activeConflict(error);
      if (conflict?.backfillId) { setConfirming(false); setFollowId(conflict.backfillId); }
    },
  });
  const conflict = activeConflict(start.error);
  const busy = Boolean(listedActive) || Boolean(followed && isActiveBackfill(followed));

  return (
    <Section
      title="Backfill decision-outcome exclusions"
      description="Decisions made before decision-outcome exclusions existed have none. A backfill adds them for historical declined and block-and-review decisions."
      actions={canWrite ? <button type="button" className={secondaryButton} disabled={confirming || busy || start.isPending} onClick={() => { start.reset(); setConfirming(true); }}>Start a backfill</button> : undefined}
    >
      <div className="space-y-4">
        {confirming ? (
          <div role="group" aria-label="Confirm backfill" className="space-y-3 rounded-lg border border-amber-200 bg-amber-50 p-4 text-sm text-amber-900">
            <p>The engine will scan every declined and block-and-review decision of this tenant created up to now, in batches, and add a decision-outcome exclusion for each one that has none. Decisions made after you start are covered by the live decision path. It runs in the background, uses one database connection at a time, and is safe to repeat: existing exclusions are skipped.</p>
            <p>The added exclusions change what profile rollups, monitors and future model training treat as normal behaviour.</p>
            <div className="flex gap-2">
              <button type="button" className={primaryButton} disabled={start.isPending} onClick={() => start.mutate()}>{start.isPending ? "Starting…" : "Start backfill"}</button>
              <button type="button" className={secondaryButton} disabled={start.isPending} onClick={() => { operation.current = null; setConfirming(false); }}>Cancel</button>
            </div>
          </div>
        ) : null}
        {start.error && !conflict ? <Notice tone="error" label="Backfill result">{startErrorText(start.error)}</Notice> : null}
        {conflict ? <Notice tone="warning" label="Backfill result">A backfill is already {conflict.status || "active"} for this tenant{conflict.backfillId ? ` (${conflict.backfillId})` : ""}. Its progress is shown below; start another once it has finished.</Notice> : null}
        {start.data ? <Notice tone="success" label="Backfill result">{start.data.replayed ? "This backfill was already started." : "Backfill queued."}</Notice> : null}
        {activeId ? (
          <div aria-label="Backfill progress" role="region" className="rounded-lg border border-slate-200 p-4">
            {followed ? <Progress backfill={followed} /> : active.error ? <p role="alert" className="text-sm text-red-700">Progress could not be read: {errorText(active.error)}</p> : <Loading>Reading progress…</Loading>}
          </div>
        ) : null}
        <div>
          <h3 className="mb-2 text-[13px] font-semibold text-slate-700">Recent backfills</h3>
          {history.isPending ? <Loading /> : history.error ? (
            <p role="alert" className="text-sm text-red-700">Backfills could not be listed: {history.error instanceof DecisionEngineApiError && history.error.status === 403 ? "you need the training-exclusions:read capability." : errorText(history.error)}</p>
          ) : history.data.backfills.length === 0 ? <p className="text-sm text-slate-500">No backfill has run for this tenant.</p> : (
            <ul aria-label="Backfill history" className="divide-y divide-slate-100 rounded-lg border border-slate-200">
              {history.data.backfills.map((item) => (
                <li key={item.id} className="px-4 py-3 text-sm text-slate-700">
                  <span className="font-semibold">{STATUS_TEXT[item.status]}</span> · started {formatInstant(item.created_at)} by {item.requested_by} · {item.inserted_count.toLocaleString("en-US")} added of {item.scanned_count.toLocaleString("en-US")} examined
                  {item.status === "failed" && item.last_error ? <span className="text-red-700"> · {item.last_error}</span> : null}
                </li>
              ))}
            </ul>
          )}
        </div>
      </div>
    </Section>
  );
}
