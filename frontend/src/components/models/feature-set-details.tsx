"use client";

import { useState, type FormEvent } from "react";
import { useInfiniteQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { anomalyApi, anomalyKeys, type AnomalyFeatureSet, type AnomalyFeatureSetEvent, type UpdateFeatureSetCommand } from "@/lib/anomaly-api";
import { formatInstant } from "@/lib/anomaly-presentation";
import { utf8ByteLength } from "@/lib/rule-catalogue";
import { errorText, inputClass, isConflict, LoadMore, Loading, Notice, primaryButton, secondaryButton, textareaClass, useModels } from "./shared";

// Feature set name and description (PATCH feature-sets/{id}, AnomalyUpdateFeatureSetCommand)
// and their append-only history (GET feature-sets/{id}/events). The engine
// checks expected_revision and name uniqueness inside the write transaction;
// both failures are a 409 with code "conflict", so the form offers a reload
// that keeps the user's edits and re-reads the current revision.

const NAME = /^[a-z][a-z0-9_]{0,62}$/;
const TEXT_MAX_BYTES = 2000;

type Draft = { name: string; description: string; reason: string };

/** The PATCH body for the fields that differ from the current set, or null when nothing changes. */
export function featureSetUpdate(set: AnomalyFeatureSet, draft: Draft): UpdateFeatureSetCommand | null {
  if (set.revision === undefined) return null;
  const name = draft.name.trim();
  const description = draft.description.trim();
  const command: UpdateFeatureSetCommand = { expected_revision: set.revision };
  if (name !== set.name) command.name = name;
  if (description !== (set.description ?? "")) command.description = description;
  if (command.name === undefined && command.description === undefined) return null;
  const reason = draft.reason.trim();
  if (reason) command.reason = reason;
  return command;
}

function draftErrors(draft: Draft) {
  const name = draft.name.trim();
  return {
    name: !name ? "A name is required." : NAME.test(name) ? undefined : "Lowercase letters, digits and underscores, starting with a letter (at most 63 characters).",
    description: utf8ByteLength(draft.description.trim()) > TEXT_MAX_BYTES ? `At most ${TEXT_MAX_BYTES} bytes.` : undefined,
    reason: utf8ByteLength(draft.reason.trim()) > TEXT_MAX_BYTES ? `At most ${TEXT_MAX_BYTES} bytes.` : undefined,
  };
}

function EditForm({ set, onDone, onCancel, onReload, reloading }: { set: AnomalyFeatureSet; onDone: (text: string) => void; onCancel: () => void; onReload: () => Promise<unknown>; reloading: boolean }) {
  const { tenant } = useModels();
  const queryClient = useQueryClient();
  const [draft, setDraft] = useState<Draft>({ name: set.name, description: set.description ?? "", reason: "" });
  const errors = draftErrors(draft);
  const command = featureSetUpdate(set, draft);
  const valid = Object.values(errors).every((error) => !error);
  const mutation = useMutation({
    mutationFn: (body: UpdateFeatureSetCommand) => anomalyApi.updateFeatureSet(tenant, set.id, body),
    onSuccess: async (result) => {
      queryClient.setQueryData(anomalyKeys.featureSet(tenant, set.id), result);
      const renamed = result.feature_set.name !== set.name;
      onDone(renamed ? `Renamed to ${result.feature_set.name} (revision ${result.feature_set.revision}). New versions are authored under the new name.` : `Details saved (revision ${result.feature_set.revision}).`);
      // Versions, lists and aliases show the set's name; the history gained an event.
      await queryClient.invalidateQueries({ queryKey: anomalyKeys.all(tenant) });
    },
  });
  const submit = (event: FormEvent) => {
    event.preventDefault();
    if (command && valid && !mutation.isPending) mutation.mutate(command);
  };
  const reload = async () => {
    await onReload();
    mutation.reset();
  };
  return (
    <form aria-label="Edit feature set details" className="space-y-3 rounded-xl border border-blue-200 bg-blue-50/30 p-4" onSubmit={submit}>
      <label className="block space-y-1">
        <span className="text-[13px] font-medium text-slate-700">Name</span>
        <input aria-label="Feature set name" className={inputClass} maxLength={63} value={draft.name} onChange={(event) => setDraft({ ...draft, name: event.target.value })} />
        {errors.name ? <span className="block text-xs font-medium text-red-700">{errors.name}</span> : <span className="block text-xs text-slate-500">Rules and aliases reference the set by id; new versions are authored under this name.</span>}
      </label>
      <label className="block space-y-1">
        <span className="text-[13px] font-medium text-slate-700">Description</span>
        <textarea aria-label="Feature set description" rows={3} className={textareaClass} value={draft.description} onChange={(event) => setDraft({ ...draft, description: event.target.value })} />
        {errors.description ? <span className="block text-xs font-medium text-red-700">{errors.description}</span> : <span className="block text-xs text-slate-500">Leave empty to clear it. Each version keeps the description it was authored with.</span>}
      </label>
      <label className="block space-y-1">
        <span className="text-[13px] font-medium text-slate-700">Reason (optional)</span>
        <input aria-label="Change reason" className={inputClass} value={draft.reason} onChange={(event) => setDraft({ ...draft, reason: event.target.value })} />
        {errors.reason ? <span className="block text-xs font-medium text-red-700">{errors.reason}</span> : <span className="block text-xs text-slate-500">Recorded in the change history.</span>}
      </label>
      {mutation.isError ? (
        isConflict(mutation.error) ? (
          <Notice tone="warning" label="Feature set not saved">
            <p>Not saved: {errorText(mutation.error)}.</p>
            <p className="mt-1">Someone else may have changed this feature set since you opened it (it is now at a newer revision), or the name is already used by another feature set. Reload the current details; your edits are kept so you can check them and save again.</p>
            <button type="button" className={`${secondaryButton} mt-2 h-9`} disabled={reloading} onClick={() => void reload()}>{reloading ? "Reloading…" : "Reload feature set"}</button>
          </Notice>
        ) : (
          <Notice tone="error">{errorText(mutation.error)}</Notice>
        )
      ) : null}
      <div className="flex flex-wrap items-center gap-2">
        <button type="submit" className={primaryButton} disabled={!command || !valid || mutation.isPending}>{mutation.isPending ? "Saving…" : "Save details"}</button>
        <button type="button" className={secondaryButton} disabled={mutation.isPending} onClick={onCancel}>Cancel</button>
        {!command && valid ? <span className="text-xs text-slate-500">No changes to save.</span> : null}
        <span className="text-xs text-slate-500">Editing revision {set.revision}.</span>
      </div>
    </form>
  );
}

/** Header of a feature set page: name, description and metadata revision, with the edit form for writers. */
export function FeatureSetDetails({ set, onMessage, onReload, reloading }: { set: AnomalyFeatureSet; onMessage: (text: string) => void; onReload: () => Promise<unknown>; reloading: boolean }) {
  const { canWrite } = useModels();
  const [editing, setEditing] = useState(false);
  const editable = set.revision !== undefined;
  return (
    <header className="space-y-2">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <h1 className="text-[28px] font-semibold tracking-[-0.04em] text-slate-950">{set.name}</h1>
        {canWrite && editable && !editing ? <button type="button" className={secondaryButton} onClick={() => setEditing(true)}>Edit details</button> : null}
      </div>
      <p className="text-[13px] text-slate-500">
        Features of {set.object_type} records · latest version {set.latest_version} · created {formatInstant(set.created_at)} by {set.created_by}
        {editable ? <> · revision {set.revision}</> : null}
        {set.updated_at ? <> · last edited {formatInstant(set.updated_at)}{set.updated_by ? ` by ${set.updated_by}` : ""}</> : null}
      </p>
      {set.description ? <p className="text-[14px] text-slate-700">{set.description}</p> : null}
      {canWrite && !editable ? <p className="text-xs text-slate-500">The engine did not report this feature set&apos;s revision, so its details cannot be edited here.</p> : null}
      {editing ? (
        <EditForm
          key={set.id}
          set={set}
          onCancel={() => setEditing(false)}
          onReload={onReload}
          reloading={reloading}
          onDone={(text) => { setEditing(false); onMessage(text); }}
        />
      ) : null}
    </header>
  );
}

function describeChange(event: AnomalyFeatureSetEvent) {
  const parts: string[] = [];
  if (event.previous_name !== event.name) parts.push(`Renamed from ${event.previous_name} to ${event.name}.`);
  const before = event.previous_description ?? "";
  const after = event.description ?? "";
  if (before !== after) parts.push(!after ? `Description cleared (was “${before}”).` : !before ? `Description set to “${after}”.` : `Description changed from “${before}” to “${after}”.`);
  return parts.length ? parts.join(" ") : "Details updated.";
}

/** Append-only name/description history of a feature set, newest revision first. */
export function FeatureSetHistory({ featureSetId }: { featureSetId: string }) {
  const { tenant } = useModels();
  const query = useInfiniteQuery({
    queryKey: [...anomalyKeys.featureSet(tenant, featureSetId), "events"],
    queryFn: ({ pageParam }) => anomalyApi.listFeatureSetEvents(tenant, featureSetId, { limit: 20, cursor: pageParam }),
    initialPageParam: null as string | null,
    getNextPageParam: (page) => page.next_cursor,
    enabled: Boolean(tenant),
  });
  if (query.isPending) return <Loading>Loading change history…</Loading>;
  if (query.isError) return <Notice tone="error">The change history could not be loaded: {errorText(query.error)}</Notice>;
  const events = query.data.pages.flatMap((page) => page.events);
  return (
    <div>
      {events.length === 0 ? <p className="text-sm text-slate-500">The name and description have not been changed since the feature set was created.</p> : (
        <ol aria-label="Feature set change history" className="divide-y divide-slate-100 rounded-xl border border-slate-200">
          {events.map((event) => (
            <li key={event.revision} className="space-y-0.5 px-4 py-3 text-[13px]">
              <p className="text-xs text-slate-500">Revision {event.revision} · {formatInstant(event.created_at)} by {event.actor_id}</p>
              <p className="text-slate-800">{describeChange(event)}</p>
              {event.reason ? <p className="text-xs text-slate-600">Reason: {event.reason}</p> : null}
            </li>
          ))}
        </ol>
      )}
      <LoadMore hasMore={Boolean(query.hasNextPage)} loading={query.isFetchingNextPage} onClick={() => void query.fetchNextPage()} />
    </div>
  );
}
