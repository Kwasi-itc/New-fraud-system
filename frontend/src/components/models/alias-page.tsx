"use client";

import Link from "next/link";
import { useState } from "react";
import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { anomalyApi, anomalyKeys, ANOMALY_MAX_PAGE, type AnomalyAlias, type AnomalyAliasEvent } from "@/lib/anomaly-api";
import { formatInstant, humanize, shortId, shadowStateText } from "@/lib/anomaly-presentation";
import { ActivateControl, AliasApprovals, DeactivateControl } from "./alias-controls";
import { TrainingRequests } from "./training-requests";
import {
  approvalHref,
  ApproximateBadge,
  candidateHref,
  dangerButton,
  DefinitionList,
  errorText,
  featureSetHref,
  inputClass,
  isConflict,
  LoadMore,
  Loading,
  Notice,
  primaryButton,
  secondaryButton,
  Section,
  StatusBadge,
  textareaClass,
  useModels,
} from "./shared";

type Message = { tone: "success" | "warning" | "error"; text: string } | null;

function ModelSummary({ modelId }: { modelId: string }) {
  const { tenant } = useModels();
  const query = useQuery({ queryKey: anomalyKeys.model(tenant, modelId), queryFn: () => anomalyApi.getModel(tenant, modelId), enabled: Boolean(tenant) });
  if (query.isPending) return <span className="text-slate-500">Loading model…</span>;
  if (query.isError) return <span className="text-red-700">{errorText(query.error)}</span>;
  const model = query.data.model;
  return (
    <span className="inline-flex flex-wrap items-center gap-2">
      <span className="font-mono text-xs">{model.id}</span>
      <StatusBadge status={model.status} />
      {model.approximate ? <ApproximateBadge /> : null}
      <span className="text-xs text-slate-500">{model.num_trees} trees · submitted {formatInstant(model.submitted_at)}</span>
      {model.shadow_state ? <span aria-label="Shadow state" className={model.shadow_state === "not_shadowing" ? "text-xs text-amber-800" : "text-xs text-slate-600"}>{shadowStateText(model.shadow_state, model.shadow_state_reason)}</span> : null}
    </span>
  );
}

function RollbackControl({ alias, latest, onDone }: { alias: AnomalyAlias; latest: AnomalyAliasEvent; onDone: (message: Message) => void }) {
  const { tenant } = useModels();
  const [open, setOpen] = useState(false);
  const [note, setNote] = useState("");
  const mutation = useMutation({
    mutationFn: () => anomalyApi.rollbackAlias(tenant, alias.name, { note: note.trim(), expected_revision: alias.revision }),
    onSuccess: (result) => {
      setOpen(false);
      setNote("");
      onDone({ tone: "success", text: `Rolled back. ${alias.name} now points at model ${shortId(result.alias.active_model_id)} (revision ${result.alias.revision}).` });
    },
    onError: (error) => {
      if (isConflict(error)) {
        setOpen(false);
        onDone({ tone: "warning", text: `The rollback was not applied: ${errorText(error)}. The alias may have moved; the latest state has been reloaded.` });
      }
    },
  });
  if (!latest.from_model_id) return null;
  if (!open) {
    return <button type="button" className={secondaryButton} onClick={() => setOpen(true)}>Roll back to previous model</button>;
  }
  return (
    <div role="dialog" aria-label="Confirm rollback" className="space-y-3 rounded-xl border border-red-200 bg-red-50/40 p-4">
      <p className="text-[14px] text-slate-900">
        Roll <strong>{alias.name}</strong> back to model <span className="font-mono text-xs">{latest.from_model_id}</span>, the model the last change (revision {latest.revision}, {latest.action}) replaced. The current model is retired. Every rule using this alias scores with the restored model from the next decision.
      </p>
      <label className="block space-y-1">
        <span className="text-[13px] font-medium text-slate-700">Note</span>
        <textarea aria-label="Rollback note" rows={2} maxLength={2000} className={textareaClass} value={note} onChange={(event) => setNote(event.target.value)} />
      </label>
      {mutation.isError && !isConflict(mutation.error) ? <Notice tone="error">{errorText(mutation.error)}</Notice> : null}
      <div className="flex gap-2">
        <button type="button" className={secondaryButton} onClick={() => setOpen(false)} disabled={mutation.isPending}>Cancel</button>
        <button type="button" className={dangerButton} disabled={!note.trim() || mutation.isPending} onClick={() => mutation.mutate()}>{mutation.isPending ? "Rolling back…" : "Confirm rollback"}</button>
      </div>
    </div>
  );
}

function TrainingSource({ alias, onDone }: { alias: AnomalyAlias; onDone: (message: Message) => void }) {
  const { tenant, canWrite } = useModels();
  const [choice, setChoice] = useState<string>(alias.feature_set_id ?? "");
  const setsQuery = useQuery({ queryKey: [...anomalyKeys.featureSets(tenant), "all"], queryFn: () => anomalyApi.listFeatureSets(tenant, { limit: ANOMALY_MAX_PAGE }), enabled: Boolean(tenant) });
  const sets = (setsQuery.data?.feature_sets ?? []).filter((set) => set.object_type === alias.object_type);
  const current = setsQuery.data?.feature_sets.find((set) => set.id === alias.feature_set_id);
  const mutation = useMutation({
    mutationFn: (featureSetId: string | null) => anomalyApi.setTrainingSource(tenant, alias.name, { feature_set_id: featureSetId, expected_revision: alias.revision }),
    onSuccess: (result) => onDone({ tone: "success", text: result.alias.feature_set_id ? "Training source saved. The scheduler trains candidates from its newest active version." : "Training source cleared. No new candidates are trained; shadows already running continue." }),
    onError: (error) => {
      if (isConflict(error)) onDone({ tone: "warning", text: `The training source was not changed: ${errorText(error)}. The latest state has been reloaded.` });
    },
  });
  return (
    <div className="space-y-3">
      <DefinitionList rows={[["Training source", alias.feature_set_id ? (current ? <Link href={featureSetHref(current.id)} className="text-[#1f4f96] underline">{current.name}</Link> : <span className="font-mono text-xs">{alias.feature_set_id}</span>) : "None — the alias is not trained automatically"]]} />
      {canWrite ? (
        <form
          aria-label="Training source"
          className="flex flex-wrap items-end gap-2"
          onSubmit={(event) => {
            event.preventDefault();
            mutation.mutate(choice || null);
          }}
        >
          <label className="block min-w-[240px] flex-1 space-y-1">
            <span className="text-[13px] font-medium text-slate-700">Feature set ({alias.object_type})</span>
            <select aria-label="Training feature set" className={inputClass} value={choice} onChange={(event) => setChoice(event.target.value)}>
              <option value="">No training source</option>
              {sets.map((set) => <option key={set.id} value={set.id}>{set.name} (v{set.latest_version})</option>)}
            </select>
          </label>
          <button type="submit" className={primaryButton} disabled={mutation.isPending || choice === (alias.feature_set_id ?? "")}>{choice ? "Set training source" : "Clear training source"}</button>
        </form>
      ) : null}
      {mutation.isError && !isConflict(mutation.error) ? <Notice tone="error">{errorText(mutation.error)}</Notice> : null}
    </div>
  );
}

function SourceTrainingRequests({ featureSetId }: { featureSetId: string }) {
  const { tenant } = useModels();
  const versionsQuery = useQuery({ queryKey: [...anomalyKeys.featureSet(tenant, featureSetId), "versions-head"], queryFn: () => anomalyApi.listFeatureSetVersions(tenant, featureSetId, { limit: 20 }), enabled: Boolean(tenant) });
  if (versionsQuery.isPending) return <Loading />;
  if (versionsQuery.isError) return <Notice tone="error">{errorText(versionsQuery.error)}</Notice>;
  const active = versionsQuery.data.feature_set_versions.find((version) => version.status !== "disabled");
  if (!active) return <p className="text-sm text-slate-500">The training source has no collecting or serving version, so nothing is trained.</p>;
  return (
    <div className="space-y-2">
      <p className="text-xs text-slate-500">Requests for version {active.version} ({active.status}), the newest active version the scheduler trains from. <Link href={featureSetHref(featureSetId)} className="text-[#1f4f96] underline">Other versions</Link></p>
      <TrainingRequests versionId={active.id} />
    </div>
  );
}

export function AliasPage({ aliasName }: { aliasName: string }) {
  const { tenant, canApprove } = useModels();
  const queryClient = useQueryClient();
  const [message, setMessage] = useState<Message>(null);
  const aliasQuery = useQuery({ queryKey: anomalyKeys.alias(tenant, aliasName), queryFn: () => anomalyApi.getAlias(tenant, aliasName), enabled: Boolean(tenant) });
  const eventsQuery = useInfiniteQuery({
    queryKey: [...anomalyKeys.alias(tenant, aliasName), "events"],
    queryFn: ({ pageParam }) => anomalyApi.listAliasEvents(tenant, aliasName, { limit: 20, cursor: pageParam }),
    initialPageParam: null as string | null,
    getNextPageParam: (page) => page.next_cursor,
    enabled: Boolean(tenant),
  });
  const candidatesQuery = useInfiniteQuery({
    queryKey: [...anomalyKeys.alias(tenant, aliasName), "candidates"],
    queryFn: ({ pageParam }) => anomalyApi.listAliasCandidates(tenant, aliasName, { limit: 20, cursor: pageParam }),
    initialPageParam: null as string | null,
    getNextPageParam: (page) => page.next_cursor,
    enabled: Boolean(tenant),
  });
  const reload = (next: Message) => {
    setMessage(next);
    void queryClient.invalidateQueries({ queryKey: anomalyKeys.all(tenant) });
  };

  if (aliasQuery.isPending) return <Loading>Loading alias…</Loading>;
  if (aliasQuery.isError) return <Notice tone="error">{errorText(aliasQuery.error)}</Notice>;
  const alias = aliasQuery.data.alias;
  const events = eventsQuery.data?.pages.flatMap((page) => page.events) ?? [];
  const candidates = candidatesQuery.data?.pages.flatMap((page) => page.candidates) ?? [];
  const shadowing = candidates.filter((candidate) => candidate.status === "shadowing" || candidate.status === "approval_requested");

  return (
    <div className="space-y-5">
      <header>
        <h1 className="text-[28px] font-semibold tracking-[-0.04em] text-slate-950">{alias.name}</h1>
        <p className="mt-1 text-[13px] text-slate-500">Scores {alias.object_type} records · revision {alias.revision} · rules call <code>anomaly_score(&quot;{alias.name}&quot;)</code></p>
        {alias.description ? <p className="mt-2 text-[14px] text-slate-700">{alias.description}</p> : null}
      </header>
      {message ? <Notice tone={message.tone} label="Alias change result">{message.text}</Notice> : null}

      <Section title="Active model">
        {alias.active_model_id ? <ModelSummary modelId={alias.active_model_id} /> : <Notice tone="warning">No active model. Rules that use this alias are skipped (anomaly_score answers null with no_active_model) until a candidate is approved or a model is activated.</Notice>}
        {canApprove ? (
          <div key={alias.revision} aria-label="Alias actions" role="group" className="mt-3 flex flex-wrap items-start gap-2">
            <ActivateControl alias={alias} onDone={reload} />
            <DeactivateControl alias={alias} onDone={reload} />
            {events[0] && alias.active_model_id ? <RollbackControl alias={alias} latest={events[0]} onDone={reload} /> : null}
          </div>
        ) : <p className="mt-3 text-xs text-slate-500">Activating, deactivating or rolling back needs the anomaly-models:approve capability.</p>}
      </Section>

      <Section title="Shadow candidates" description="Models scored on every decision without affecting it, compared with the active model by the gate.">
        {candidatesQuery.isPending ? <Loading /> : candidatesQuery.isError ? <Notice tone="error">{errorText(candidatesQuery.error)}</Notice> : candidates.length === 0 ? <p className="text-sm text-slate-500">No model has entered shadow on this alias.</p> : (
          <>
            {shadowing.length === 0 ? <p className="mb-3 text-sm text-slate-500">No candidate is shadowing now.</p> : null}
            <ul aria-label="Candidates" className="divide-y divide-slate-100 rounded-xl border border-slate-200">
              {candidates.map((candidate) => (
                <li key={candidate.model_id} className="flex flex-wrap items-center justify-between gap-3 px-4 py-3 text-[13px]">
                  <span className="flex flex-wrap items-center gap-2">
                    <span className="font-mono text-xs">{shortId(candidate.model_id)}</span>
                    <StatusBadge status={candidate.status} />
                    <span className="text-slate-500">shadow since {formatInstant(candidate.shadow_started_at)}{candidate.sample_size != null ? ` · ${candidate.sample_size} scores compared` : ""}</span>
                    {candidate.outcome_reason ? <span className="text-slate-600">{humanize(candidate.outcome_reason)}</span> : null}
                  </span>
                  <span className="flex gap-3">
                    {candidate.approval_id ? <Link className="font-semibold text-[#1f4f96] underline" href={approvalHref(candidate.approval_id)}>Approval request</Link> : null}
                    <Link className="font-semibold text-[#1f4f96] underline" href={candidateHref(alias.name, candidate.model_id)}>{candidate.status === "shadowing" ? "Provisional comparison" : "Comparison"}</Link>
                  </span>
                </li>
              ))}
            </ul>
            <LoadMore hasMore={Boolean(candidatesQuery.hasNextPage)} loading={candidatesQuery.isFetchingNextPage} onClick={() => void candidatesQuery.fetchNextPage()} />
          </>
        )}
      </Section>

      <Section title="Training">
        <div className="space-y-5">
          <TrainingSource key={`${alias.revision}:${alias.feature_set_id ?? ""}`} alias={alias} onDone={reload} />
          {alias.feature_set_id ? <SourceTrainingRequests featureSetId={alias.feature_set_id} /> : null}
        </div>
      </Section>

      <Section title="Approvals" description="Approval requests for this alias and how they were decided, newest first.">
        <AliasApprovals aliasName={alias.name} />
      </Section>

      <Section title="History" description="Every move of the alias pointer, newest first.">
        {eventsQuery.isPending ? <Loading /> : eventsQuery.isError ? <Notice tone="error">{errorText(eventsQuery.error)}</Notice> : events.length === 0 ? <p className="text-sm text-slate-500">No history.</p> : (
          <>
            <ol aria-label="Alias history" className="divide-y divide-slate-100 rounded-xl border border-slate-200">
              {events.map((event) => (
                <li key={event.id} className="space-y-1 px-4 py-3 text-[13px]">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="font-semibold">Revision {event.revision}</span>
                    <StatusBadge status={event.action} />
                    <span className="text-slate-500">{formatInstant(event.created_at)} · {event.actor_type} {event.actor_id}</span>
                  </div>
                  <p className="text-slate-700">
                    {event.from_model_id ? <>from <span className="font-mono text-xs">{shortId(event.from_model_id)}</span> </> : null}
                    {event.to_model_id ? <>to <span className="font-mono text-xs">{shortId(event.to_model_id)}</span></> : event.action === "deactivate" ? "no active model" : null}
                    {event.approval_id ? <> · <Link className="text-[#1f4f96] underline" href={approvalHref(event.approval_id)}>approval</Link></> : null}
                  </p>
                  {event.reason ? <p className="text-slate-600">{event.reason}</p> : null}
                </li>
              ))}
            </ol>
            <LoadMore hasMore={Boolean(eventsQuery.hasNextPage)} loading={eventsQuery.isFetchingNextPage} onClick={() => void eventsQuery.fetchNextPage()} />
          </>
        )}
      </Section>
    </div>
  );
}
