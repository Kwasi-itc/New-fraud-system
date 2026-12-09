"use client";

import Link from "next/link";
import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { anomalyApi, anomalyKeys, type AnomalyAlias, type AnomalyApproval, type AnomalyRejectReason } from "@/lib/anomaly-api";
import { APPROVAL_REASONS, formatInstant, humanize, REJECT_REASONS } from "@/lib/anomaly-presentation";
import { ComparisonView, Disagreements } from "./comparison-view";
import {
  aliasHref,
  ApproximateBadge,
  featureSetHref,
  dangerButton,
  DefinitionList,
  errorText,
  inputClass,
  isConflict,
  Loading,
  Notice,
  primaryButton,
  Section,
  StatusBadge,
  textareaClass,
  useModels,
} from "./shared";

const NOTE_LIMIT = 2000;

/** Every alias of the tenant (at most 200, one page). */
export function useAliases() {
  const { tenant } = useModels();
  return useQuery({ queryKey: anomalyKeys.aliases(tenant), queryFn: () => anomalyApi.listAliases(tenant), enabled: Boolean(tenant) });
}

function DecisionForm({ approval, alias, onDone }: { approval: AnomalyApproval; alias: AnomalyAlias; onDone: (message: { tone: "success" | "warning"; text: string }) => void }) {
  const { tenant } = useModels();
  const [mode, setMode] = useState<"approve" | "reject">("approve");
  const [note, setNote] = useState("");
  const [reason, setReason] = useState<AnomalyRejectReason | "">("");
  const noteError = !note.trim() ? "Enter a note for the record." : note.length > NOTE_LIMIT ? `The note can be at most ${NOTE_LIMIT} characters.` : null;
  const mutation = useMutation({
    mutationFn: async () => {
      if (mode === "approve") {
        await anomalyApi.approve(tenant, approval.id, { note: note.trim(), expected_revision: alias.revision });
        return "approved";
      }
      await anomalyApi.reject(tenant, approval.id, { reason_code: reason as AnomalyRejectReason, note: note.trim(), expected_revision: alias.revision });
      return "rejected";
    },
    onSuccess: (result) => {
      setNote("");
      onDone({ tone: "success", text: result === "approved" ? `Approved. ${alias.name} now points at the candidate; the previous model was retired and can be restored with a rollback from the alias page.` : "Rejected. The candidate will not be loaded again; the alias is unchanged." });
    },
    onError: (error) => {
      if (isConflict(error)) onDone({ tone: "warning", text: `Someone else acted on this request or the alias moved since you loaded it (${errorText(error)}). The latest state has been reloaded; review it before deciding again.` });
    },
  });
  const disabled = mutation.isPending || Boolean(noteError) || (mode === "reject" && !reason);
  return (
    <form
      aria-label="Decide on this request"
      className="space-y-4"
      onSubmit={(event) => {
        event.preventDefault();
        if (!disabled) mutation.mutate();
      }}
    >
      <fieldset className="flex flex-wrap gap-4 text-[14px]">
        <legend className="sr-only">Decision</legend>
        <label className="inline-flex items-center gap-2"><input type="radio" name="decision" checked={mode === "approve"} onChange={() => setMode("approve")} /> Approve</label>
        <label className="inline-flex items-center gap-2"><input type="radio" name="decision" checked={mode === "reject"} onChange={() => setMode("reject")} /> Reject</label>
      </fieldset>
      {mode === "reject" ? (
        <label className="block space-y-1">
          <span className="text-[13px] font-medium text-slate-700">Reason</span>
          <select aria-label="Reject reason" className={inputClass} value={reason} onChange={(event) => setReason(event.target.value as AnomalyRejectReason)}>
            <option value="">Select a reason</option>
            {REJECT_REASONS.map((item) => <option key={item.value} value={item.value}>{item.label}</option>)}
          </select>
        </label>
      ) : null}
      <label className="block space-y-1">
        <span className="text-[13px] font-medium text-slate-700">Note</span>
        <textarea aria-label="Decision note" rows={3} maxLength={NOTE_LIMIT} className={textareaClass} value={note} onChange={(event) => setNote(event.target.value)} placeholder={mode === "approve" ? "What you checked before approving" : "Why the candidate should not be used"} />
      </label>
      <p className="text-xs text-slate-500">
        Your decision applies only if {alias.name} is still at revision {alias.revision}; if it moved, nothing changes and the page reloads.
        {mode === "approve" ? " Approving moves the alias at once on this engine; other replicas follow within their poll interval." : ""}
      </p>
      {mutation.isError && !isConflict(mutation.error) ? <Notice tone="error">{errorText(mutation.error)}</Notice> : null}
      <button type="submit" disabled={disabled} className={mode === "approve" ? primaryButton : dangerButton}>
        {mutation.isPending ? "Submitting…" : mode === "approve" ? "Approve candidate" : "Reject candidate"}
      </button>
    </form>
  );
}

export function ApprovalReview({ approvalId }: { approvalId: string }) {
  const { tenant, canApprove } = useModels();
  const queryClient = useQueryClient();
  const [message, setMessage] = useState<{ tone: "success" | "warning"; text: string } | null>(null);
  const approvalQuery = useQuery({ queryKey: anomalyKeys.approval(tenant, approvalId), queryFn: () => anomalyApi.getApproval(tenant, approvalId), enabled: Boolean(tenant) });
  const approval = approvalQuery.data?.approval;
  // The approval names its alias; one keyed read gives the revision the decision is conditional on.
  const aliasName = approval?.alias_name ?? "";
  const aliasQuery = useQuery({ queryKey: anomalyKeys.alias(tenant, aliasName), queryFn: () => anomalyApi.getAlias(tenant, aliasName), enabled: Boolean(tenant && aliasName) });
  const activeModelId = approval?.comparison?.active_model_id ?? approval?.previous_model_id;
  const candidateQuery = useQuery({ queryKey: anomalyKeys.model(tenant, approval?.model_id ?? ""), queryFn: () => anomalyApi.getModel(tenant, approval!.model_id), enabled: Boolean(approval?.model_id) });
  const activeQuery = useQuery({ queryKey: anomalyKeys.model(tenant, activeModelId ?? ""), queryFn: () => anomalyApi.getModel(tenant, activeModelId!), enabled: Boolean(activeModelId) });

  if (approvalQuery.isPending || (aliasName && aliasQuery.isPending)) return <Loading>Loading the approval request…</Loading>;
  if (approvalQuery.isError) return <Notice tone="error">{errorText(approvalQuery.error)}</Notice>;
  if (!approval) return null;
  const alias = aliasQuery.data?.alias;
  const reason = APPROVAL_REASONS[approval.reason];
  const candidate = candidateQuery.data?.model;
  const reload = async () => {
    await Promise.all([
      queryClient.invalidateQueries({ queryKey: anomalyKeys.approval(tenant, approvalId) }),
      queryClient.invalidateQueries({ queryKey: anomalyKeys.aliases(tenant) }),
      ...(aliasName ? [queryClient.invalidateQueries({ queryKey: anomalyKeys.alias(tenant, aliasName) })] : []),
      queryClient.invalidateQueries({ queryKey: anomalyKeys.approvals(tenant) }),
      queryClient.invalidateQueries({ queryKey: anomalyKeys.signals(tenant) }),
    ]);
  };

  return (
    <div className="space-y-5">
      <header className="space-y-2">
        <h1 className="text-[28px] font-semibold tracking-[-0.04em] text-slate-950">Review candidate for {approval.alias_name || "alias"}</h1>
        <div className="flex flex-wrap items-center gap-2 text-[13px] text-slate-600">
          <StatusBadge status={approval.status} />
          <span className="rounded-md border border-slate-200 bg-slate-50 px-2 py-[2px] text-[11px] font-semibold">{reason?.label ?? humanize(approval.reason)}</span>
          {candidate?.approximate || approval.comparison?.candidate_approximate ? <ApproximateBadge subject="candidate" /> : null}
          {approval.comparison?.active_approximate ? <ApproximateBadge subject="active model" /> : null}
          <span>Requested {formatInstant(approval.requested_at)} by {approval.requested_by}</span>
          {approval.alias_name ? <Link href={aliasHref(approval.alias_name)} className="font-semibold text-[#1f4f96] underline">Open alias</Link> : null}
        </div>
        {approval.feature_set_name ? (
          <p className="text-[13px] text-slate-600">
            Candidate trained on {approval.feature_set_id ? <Link href={featureSetHref(approval.feature_set_id)} className="font-semibold text-[#1f4f96] underline">{approval.feature_set_name}</Link> : approval.feature_set_name}
            {approval.feature_set_version !== undefined ? ` version ${approval.feature_set_version}` : ""}{approval.object_type ? ` · scores ${approval.object_type}` : ""}
          </p>
        ) : null}
        {reason ? <p className="text-[14px] text-slate-700">{reason.text}</p> : null}
      </header>
      {message ? <Notice tone={message.tone} label="Decision result">{message.text}</Notice> : null}
      {aliasQuery.isError ? <Notice tone="error">The alias could not be loaded, so this request cannot be decided: {errorText(aliasQuery.error)}</Notice> : null}
      {candidate?.approximate || approval.comparison?.candidate_approximate ? (
        <Notice tone="warning" label="Approximate candidate">
          The candidate was trained on a window that contains backfilled feature vectors: features replayed from stored request fields, not logged live. Its scores may differ from a model trained on live vectors.
        </Notice>
      ) : null}

      <Section title="Comparison with the active model" description={approval.comparison ? "The gate record that raised this request." : "No gate record: this request was made manually."}>
        {approval.comparison ? <ComparisonView comparison={approval.comparison} provisional={false} candidate={candidate} active={activeQuery.data?.model} /> : <p className="text-sm text-slate-500">There is no comparison for a manual approval.</p>}
      </Section>

      <Section title="Largest disagreements" description="Decisions where the candidate and active scores differ most (at most 200 stored by the gate, largest first).">
        <Disagreements modelId={approval.model_id} provisional={false} />
      </Section>

      <Section title="Decision">
        {approval.status !== "requested" ? (
          <DefinitionList rows={[
            ["Status", <StatusBadge key="status" status={approval.status} />],
            ["Decided", formatInstant(approval.decided_at)],
            ["By", approval.decided_by ?? "—"],
            ...(approval.decision_reason ? [["Reason", humanize(approval.decision_reason)] as [string, string]] : []),
            ...(approval.decision_note ? [["Note", approval.decision_note] as [string, string]] : []),
          ]} />
        ) : !canApprove ? (
          <Notice tone="info">You can review this request. Approving or rejecting it needs the anomaly-models:approve capability.</Notice>
        ) : alias ? (
          <DecisionForm approval={approval} alias={alias} onDone={(next) => { setMessage(next); void reload(); }} />
        ) : (
          <Notice tone="error">{aliasName ? "The alias of this request was not found, so it cannot be decided here." : "The engine did not name this request's alias, so it cannot be decided here. Decide it from the alias page."}</Notice>
        )}
      </Section>
    </div>
  );
}
