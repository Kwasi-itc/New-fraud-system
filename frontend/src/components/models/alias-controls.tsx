"use client";

import Link from "next/link";
import { useState } from "react";
import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { anomalyApi, anomalyKeys, ANOMALY_MAX_PAGE, type AnomalyAlias, type AnomalyModel } from "@/lib/anomaly-api";
import { APPROVAL_REASONS, formatInstant, humanize, shadowStateText, shortId } from "@/lib/anomaly-presentation";
import {
  approvalHref,
  dangerButton,
  errorText,
  inputClass,
  isConflict,
  LoadMore,
  Loading,
  modelsRoot,
  Notice,
  primaryButton,
  secondaryButton,
  StatusBadge,
  textareaClass,
  useModels,
} from "./shared";

// Human approval actions on an alias and a model (openapi "Anomaly Models":
// aliases/{name}/activate and /deactivate, models/{id}/status). All need the
// anomaly-models:approve capability; alias changes are conditional on the
// revision the reviewer saw (expected_revision, 409 when it moved).

export type ActionMessage = { tone: "success" | "warning" | "error"; text: string } | null;
const NOTE_LIMIT = 2000;
const ELIGIBLE: AnomalyModel["status"][] = ["trained", "shadow"];

function NoteField({ label, value, onChange }: { label: string; value: string; onChange: (value: string) => void }) {
  return (
    <label className="block space-y-1">
      <span className="text-[13px] font-medium text-slate-700">Note</span>
      <textarea aria-label={label} rows={2} maxLength={NOTE_LIMIT} className={textareaClass} value={value} onChange={(event) => onChange(event.target.value)} />
    </label>
  );
}

/**
 * Point the alias at a trained or shadowing model of a serving feature set
 * version of the alias's object type. The reviewer picks the feature set
 * (default: the alias's training source), one of its serving versions and a
 * model of that version (paged).
 */
export function ActivateControl({ alias, onDone }: { alias: AnomalyAlias; onDone: (message: ActionMessage) => void }) {
  const { tenant } = useModels();
  const [open, setOpen] = useState(false);
  const [featureSetId, setFeatureSetId] = useState(alias.feature_set_id ?? "");
  const [versionId, setVersionId] = useState("");
  const [modelId, setModelId] = useState("");
  const [note, setNote] = useState("");
  const setsQuery = useQuery({ queryKey: [...anomalyKeys.featureSets(tenant), "all"], queryFn: () => anomalyApi.listFeatureSets(tenant, { limit: ANOMALY_MAX_PAGE }), enabled: Boolean(tenant && open) });
  const versionsQuery = useQuery({
    queryKey: [...anomalyKeys.featureSet(tenant, featureSetId), "versions-head"],
    queryFn: () => anomalyApi.listFeatureSetVersions(tenant, featureSetId, { limit: 20 }),
    enabled: Boolean(tenant && open && featureSetId),
  });
  const servingVersions = (versionsQuery.data?.feature_set_versions ?? []).filter((version) => version.status === "serving" && version.object_type === alias.object_type);
  const chosenVersion = versionId || servingVersions[0]?.id || "";
  const modelsQuery = useInfiniteQuery({
    queryKey: ["anomaly", tenant, "version-models", chosenVersion],
    queryFn: ({ pageParam }) => anomalyApi.listVersionModels(tenant, chosenVersion, { limit: 50, cursor: pageParam }),
    initialPageParam: null as string | null,
    getNextPageParam: (page) => page.next_cursor,
    enabled: Boolean(tenant && open && chosenVersion),
  });
  const models = (modelsQuery.data?.pages.flatMap((page) => page.models) ?? []).filter((model) => ELIGIBLE.includes(model.status) && model.id !== alias.active_model_id);
  const mutation = useMutation({
    mutationFn: () => anomalyApi.activateAlias(tenant, alias.name, { model_id: modelId, note: note.trim(), expected_revision: alias.revision }),
    onSuccess: (result) => {
      setOpen(false);
      setNote("");
      onDone({ tone: "success", text: `Activated. ${alias.name} now points at model ${shortId(result.alias.active_model_id)} (revision ${result.alias.revision})${alias.active_model_id ? "; the previous model was retired" : ""}.` });
    },
    onError: (error) => {
      if (isConflict(error)) {
        setOpen(false);
        onDone({ tone: "warning", text: `The activation was not applied: ${errorText(error)}. The alias or the model may have changed; the latest state has been reloaded.` });
      }
    },
  });
  if (!open) return <button type="button" className={secondaryButton} onClick={() => setOpen(true)}>Activate a model</button>;
  const sets = (setsQuery.data?.feature_sets ?? []).filter((set) => set.object_type === alias.object_type);
  return (
    <div role="dialog" aria-label="Activate a model" className="w-full space-y-3 rounded-xl border border-slate-200 bg-slate-50/60 p-4">
      <p className="text-[14px] text-slate-900">
        Point <strong>{alias.name}</strong> at a trained or shadowing model. {alias.active_model_id ? "The current model is retired. " : ""}Every rule using this alias scores with the chosen model from the next decision. This records a manual approval; an open approval request for another model is superseded.
      </p>
      <div className="grid gap-3 md:grid-cols-2">
        <label className="block space-y-1">
          <span className="text-[13px] font-medium text-slate-700">Feature set ({alias.object_type})</span>
          <select aria-label="Activation feature set" className={inputClass} value={featureSetId} onChange={(event) => { setFeatureSetId(event.target.value); setVersionId(""); setModelId(""); }}>
            <option value="">{setsQuery.isPending ? "Loading feature sets…" : "Choose a feature set"}</option>
            {sets.map((set) => <option key={set.id} value={set.id}>{set.name}</option>)}
          </select>
        </label>
        <label className="block space-y-1">
          <span className="text-[13px] font-medium text-slate-700">Serving version</span>
          <select aria-label="Activation version" className={inputClass} value={chosenVersion} disabled={!servingVersions.length} onChange={(event) => { setVersionId(event.target.value); setModelId(""); }}>
            {servingVersions.length ? servingVersions.map((version) => <option key={version.id} value={version.id}>Version {version.version}</option>) : <option value="">{featureSetId && !versionsQuery.isPending ? "No serving version" : "—"}</option>}
          </select>
        </label>
      </div>
      {setsQuery.isError ? <Notice tone="error">{errorText(setsQuery.error)}</Notice> : null}
      {versionsQuery.isError ? <Notice tone="error">{errorText(versionsQuery.error)}</Notice> : null}
      {featureSetId && !versionsQuery.isPending && !servingVersions.length ? <p className="text-xs text-slate-600">Only models of a serving version can be activated; the newest 20 versions of this feature set include none.</p> : null}
      {chosenVersion ? (
        modelsQuery.isPending ? <Loading>Loading models…</Loading> : modelsQuery.isError ? <Notice tone="error">{errorText(modelsQuery.error)}</Notice> : (
          <fieldset className="space-y-1">
            <legend className="text-[13px] font-medium text-slate-700">Model</legend>
            {models.length === 0 ? <p className="text-sm text-slate-500">No trained or shadowing model of this version{modelsQuery.hasNextPage ? " in the models loaded so far" : ""}.</p> : (
              <ul aria-label="Eligible models" className="divide-y divide-slate-100 rounded-lg border border-slate-200 bg-white">
                {models.map((model) => (
                  <li key={model.id} className="px-3 py-2 text-[13px]">
                    <label className="flex flex-wrap items-center gap-2">
                      <input type="radio" name="activate-model" value={model.id} checked={modelId === model.id} onChange={() => setModelId(model.id)} aria-label={`Model ${model.id}`} />
                      <span className="font-mono text-xs">{model.id}</span>
                      <StatusBadge status={model.status} />
                      <span className="text-xs text-slate-500">submitted {formatInstant(model.submitted_at)}</span>
                      {shadowStateText(model.shadow_state, model.shadow_state_reason) ? <span className="w-full text-xs text-slate-600">{shadowStateText(model.shadow_state, model.shadow_state_reason)}</span> : null}
                    </label>
                  </li>
                ))}
              </ul>
            )}
            <LoadMore hasMore={Boolean(modelsQuery.hasNextPage)} loading={modelsQuery.isFetchingNextPage} onClick={() => void modelsQuery.fetchNextPage()} />
          </fieldset>
        )
      ) : null}
      <NoteField label="Activation note" value={note} onChange={setNote} />
      <p className="text-xs text-slate-500">Applies only if {alias.name} is still at revision {alias.revision}.</p>
      {mutation.isError && !isConflict(mutation.error) ? <Notice tone="error">{errorText(mutation.error)}</Notice> : null}
      <div className="flex gap-2">
        <button type="button" className={secondaryButton} onClick={() => setOpen(false)} disabled={mutation.isPending}>Cancel</button>
        <button type="button" className={primaryButton} disabled={!modelId || !note.trim() || mutation.isPending} onClick={() => mutation.mutate()}>{mutation.isPending ? "Activating…" : "Confirm activation"}</button>
      </div>
    </div>
  );
}

/** Clear the alias's active model: anomaly_score answers null (no_active_model) until another model is activated. */
export function DeactivateControl({ alias, onDone }: { alias: AnomalyAlias; onDone: (message: ActionMessage) => void }) {
  const { tenant } = useModels();
  const [open, setOpen] = useState(false);
  const [note, setNote] = useState("");
  const mutation = useMutation({
    mutationFn: () => anomalyApi.deactivateAlias(tenant, alias.name, { note: note.trim(), expected_revision: alias.revision }),
    onSuccess: (result) => {
      setOpen(false);
      setNote("");
      onDone({ tone: "success", text: `Deactivated. ${alias.name} has no active model (revision ${result.alias.revision}); rules that use it are skipped until a model is activated.` });
    },
    onError: (error) => {
      if (isConflict(error)) {
        setOpen(false);
        onDone({ tone: "warning", text: `The alias was not deactivated: ${errorText(error)}. The latest state has been reloaded.` });
      }
    },
  });
  if (!alias.active_model_id) return null;
  if (!open) return <button type="button" className={secondaryButton} onClick={() => setOpen(true)}>Deactivate</button>;
  return (
    <div role="dialog" aria-label="Confirm deactivation" className="w-full space-y-3 rounded-xl border border-red-200 bg-red-50/40 p-4">
      <p className="text-[14px] text-slate-900">
        Remove model <span className="font-mono text-xs">{alias.active_model_id}</span> from <strong>{alias.name}</strong>. The model is retired, and every rule using this alias is skipped (anomaly_score answers null with no_active_model) until a model is activated. A rollback can restore it.
      </p>
      <NoteField label="Deactivation note" value={note} onChange={setNote} />
      {mutation.isError && !isConflict(mutation.error) ? <Notice tone="error">{errorText(mutation.error)}</Notice> : null}
      <div className="flex gap-2">
        <button type="button" className={secondaryButton} onClick={() => setOpen(false)} disabled={mutation.isPending}>Cancel</button>
        <button type="button" className={dangerButton} disabled={!note.trim() || mutation.isPending} onClick={() => mutation.mutate()}>{mutation.isPending ? "Deactivating…" : "Confirm deactivation"}</button>
      </div>
    </div>
  );
}

/** Approval history of an alias, newest request first (paged; without the comparison record). */
export function AliasApprovals({ aliasName }: { aliasName: string }) {
  const { tenant } = useModels();
  const query = useInfiniteQuery({
    queryKey: [...anomalyKeys.alias(tenant, aliasName), "approvals"],
    queryFn: ({ pageParam }) => anomalyApi.listAliasApprovals(tenant, aliasName, { limit: 20, cursor: pageParam }),
    initialPageParam: null as string | null,
    getNextPageParam: (page) => page.next_cursor,
    enabled: Boolean(tenant),
  });
  if (query.isPending) return <Loading>Loading approvals…</Loading>;
  if (query.isError) return <Notice tone="error">{errorText(query.error)}</Notice>;
  const approvals = query.data.pages.flatMap((page) => page.approvals);
  if (approvals.length === 0) return <p className="text-sm text-slate-500">No approval has been requested or recorded for this alias.</p>;
  return (
    <div>
      <ol aria-label="Approval history" className="divide-y divide-slate-100 rounded-xl border border-slate-200">
        {approvals.map((approval) => (
          <li key={approval.id} className="space-y-1 px-4 py-3 text-[13px]">
            <div className="flex flex-wrap items-center gap-2">
              <StatusBadge status={approval.status} />
              <span className="rounded-md border border-slate-200 bg-slate-50 px-2 py-[2px] text-[11px] font-semibold">{APPROVAL_REASONS[approval.reason]?.label ?? humanize(approval.reason)}</span>
              <span>model <Link className="font-mono text-xs text-[#1f4f96] underline" href={`${modelsRoot}/model/${encodeURIComponent(approval.model_id)}`}>{shortId(approval.model_id)}</Link></span>
              <span className="text-slate-500">requested {formatInstant(approval.requested_at)} by {approval.requested_by}</span>
              <Link className="font-semibold text-[#1f4f96] underline" href={approvalHref(approval.id)}>{approval.status === "requested" ? "Review" : "Details"}</Link>
            </div>
            {approval.decided_at ? (
              <p className="text-slate-600">
                {humanize(approval.status)} {formatInstant(approval.decided_at)}{approval.decided_by ? ` by ${approval.decided_by}` : ""}
                {approval.decision_reason && approval.decision_reason !== "superseded" ? ` · ${humanize(approval.decision_reason)}` : ""}
                {approval.decision_note ? `: ${approval.decision_note}` : ""}
              </p>
            ) : null}
          </li>
        ))}
      </ol>
      <LoadMore hasMore={Boolean(query.hasNextPage)} loading={query.isFetchingNextPage} onClick={() => void query.fetchNextPage()} />
    </div>
  );
}

const STATUS_TARGETS: Record<string, Array<"rejected" | "retired">> = { trained: ["rejected", "retired"], shadow: ["rejected", "retired"], rejected: ["retired"] };
const STATUS_TEXT = {
  rejected: "Rejecting marks the model as unfit: it stops shadowing, any open approval request for it is superseded, and it cannot be activated later.",
  retired: "Retiring takes the model out of use: it stops shadowing and any open approval request for it is superseded. A retired model cannot be activated again; only an alias rollback can restore the model an alias's last change replaced.",
};

/** Reject or retire a model that is not active (the active model changes only through the alias). */
export function ModelStatusControl({ model }: { model: AnomalyModel }) {
  const { tenant } = useModels();
  const queryClient = useQueryClient();
  const [target, setTarget] = useState<"rejected" | "retired" | null>(null);
  const [note, setNote] = useState("");
  const [message, setMessage] = useState<ActionMessage>(null);
  const mutation = useMutation({
    mutationFn: (status: "rejected" | "retired") => anomalyApi.setModelStatus(tenant, model.id, { status, note: note.trim() }),
    onSuccess: async (result) => {
      setTarget(null);
      setNote("");
      setMessage({ tone: "success", text: `The model is now ${result.model.status}.` });
      queryClient.setQueryData(anomalyKeys.model(tenant, model.id), result);
      await queryClient.invalidateQueries({ queryKey: anomalyKeys.all(tenant) });
    },
    onError: async (error) => {
      if (isConflict(error)) {
        setTarget(null);
        setMessage({ tone: "warning", text: `The status was not changed: ${errorText(error)}. The latest state has been reloaded.` });
        await queryClient.invalidateQueries({ queryKey: anomalyKeys.model(tenant, model.id) });
      }
    },
  });
  const targets = STATUS_TARGETS[model.status] ?? [];
  return (
    <div className="space-y-3">
      {message ? <Notice tone={message.tone} label="Model status result">{message.text}</Notice> : null}
      {model.status === "active" ? <p className="text-sm text-slate-600">This is an alias&apos;s active model. Change it from the alias page (activate another model, roll back or deactivate).</p> : null}
      {targets.length === 0 && model.status !== "active" ? <p className="text-sm text-slate-600">A {model.status} model cannot change status.</p> : null}
      {targets.length && !target ? (
        <div className="flex flex-wrap gap-2">
          {targets.map((status) => <button key={status} type="button" className={status === "rejected" ? dangerButton : secondaryButton} onClick={() => { setMessage(null); setTarget(status); }}>{status === "rejected" ? "Reject model" : "Retire model"}</button>)}
        </div>
      ) : null}
      {target ? (
        <div role="dialog" aria-label={target === "rejected" ? "Confirm rejection" : "Confirm retirement"} className="space-y-3 rounded-xl border border-red-200 bg-red-50/40 p-4">
          <p className="text-[14px] text-slate-900">{STATUS_TEXT[target]}</p>
          <NoteField label="Model status note" value={note} onChange={setNote} />
          {mutation.isError && !isConflict(mutation.error) ? <Notice tone="error">{errorText(mutation.error)}</Notice> : null}
          <div className="flex gap-2">
            <button type="button" className={secondaryButton} onClick={() => setTarget(null)} disabled={mutation.isPending}>Cancel</button>
            <button type="button" className={dangerButton} disabled={!note.trim() || mutation.isPending} onClick={() => mutation.mutate(target)}>{mutation.isPending ? "Saving…" : target === "rejected" ? "Confirm rejection" : "Confirm retirement"}</button>
          </div>
        </div>
      ) : null}
    </div>
  );
}
