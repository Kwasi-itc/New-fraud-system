"use client";

import { useMemo, useState, type FormEvent, type ReactNode } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { dataModelQueryKeys } from "@/lib/data-model-query";
import { dataModelApi, type AssembledDataModel } from "@/lib/data-model-api";
import { formatInstant } from "@/lib/anomaly-presentation";
import {
  IngestionApiError,
  ingestionApi,
  STATISTICAL_DEFINITION_NAME,
  type CreateProfileRequest,
  type CreateSeenValueSetRequest,
  type ProfileDefinitionWithRollup,
  type RollupBackfillProgress,
  type SeenValueSetDefinition,
} from "@/lib/ingestion-api";
import { ingestionQueryKeys, useProfileDefinitions, useSeenValueSetDefinitions } from "@/lib/ingestion-query";
import { useSubmissionKey } from "@/lib/submission-key";
import { dangerButton, errorText, inputClass, LoadMore, Loading, Notice, primaryButton, secondaryButton, StatusBadge } from "@/components/models/shared";

// Statistical definitions (ingestion openapi.yaml, tag "Statistical
// Definitions"): behavioural profiles and seen-value sets that the
// statistical rule functions read. Listing needs records:read; creating and
// disabling need ingest:write. Ingestion validates every field against the
// tenant's published data model; the forms send the revision they were built
// from as expected_model_revision so a model change in between is a 409, not a
// definition built on fields the user did not see. Each create carries an
// Idempotency-Key (one per submission, reused when the same submission is
// retried after an ambiguous failure), so a retry cannot create it twice.

const PROFILE_DEFAULTS = { valueWindowDays: 90, hourlyWindowDays: 30, capQuantile: 0.999, minSamples: 30 };
const SET_DEFAULTS = { cardinalityCap: 1000, retentionDays: 400 };

type Message = { text: string; tone: "success" | "warning" };
type FieldChoice = { name: string; type: string; lookup: boolean };
type FilterKind = "all" | "profile" | "set";

function writeErrorText(error: unknown) {
  if (error instanceof IngestionApiError) {
    if (error.status === 403) return "You need the ingest:write capability for this.";
    if (error.code === "idempotency_key_reused") return "Nothing was created: this submission's retry key was already used for a different request. Submit again to send it as a new submission.";
    if (error.code === "invalid_idempotency_key") return `Nothing was created: the server refused the submission's retry key (${error.message}). Submit again to send it with a new key.`;
    if (error.status === 409 && error.currentModelRevision) return `The data model changed since this form was loaded (now revision ${error.currentModelRevision}). The fields have been reloaded; check them and submit again.`;
    if (error.status === 409) return `Not created: ${error.message}`;
    if (error.status === 502) return `The tenant's published data model could not be read; try again shortly. (${error.message})`;
  }
  return errorText(error);
}

function Field({ label, hint, error, children }: { label: string; hint?: string; error?: string; children: ReactNode }) {
  return (
    <label className="block space-y-1">
      <span className="block text-[13px] font-medium text-slate-800">{label}</span>
      {children}
      {error ? <span className="block text-xs font-medium text-red-700">{error}</span> : hint ? <span className="block text-xs text-slate-500">{hint}</span> : null}
    </label>
  );
}

/**
 * Whether a create failure is a definite answer (the server refused it), so the
 * submission is over; a network error or 5xx may have created it, so the
 * retry reuses the key.
 */
function definiteRefusal(error: unknown) {
  return error instanceof IngestionApiError && error.status < 500;
}

/** Active tables of the published model, with their non-archived fields and the record lookup field. */
function modelTables(model: AssembledDataModel | undefined) {
  if (!model) return [];
  const lookup = model.ingestion_contract?.record_lookup_field;
  return Object.values(model.tables ?? {})
    .filter((table) => !table.archived)
    .map((table) => {
      const fields: FieldChoice[] = Object.values(table.fields ?? {})
        .filter((field) => !field.archived)
        .map((field) => ({ name: field.name, type: field.data_type, lookup: field.name === lookup }));
      if (lookup && !fields.some((field) => field.name === lookup)) fields.unshift({ name: lookup, type: "string", lookup: true });
      return { name: table.name, fields: fields.sort((left, right) => Number(right.lookup) - Number(left.lookup) || left.name.localeCompare(right.name)) };
    })
    .sort((left, right) => left.name.localeCompare(right.name));
}

const fieldLabel = (field: FieldChoice) => `${field.name} (${field.lookup ? "record lookup field" : field.type})`;

function FieldSelect({ label, value, fields, optional, onChange }: { label: string; value: string; fields: FieldChoice[]; optional?: boolean; onChange: (value: string) => void }) {
  return (
    <select aria-label={label} className={inputClass} value={value} onChange={(event) => onChange(event.target.value)}>
      <option value="">{optional ? "None" : "Choose a field"}</option>
      {fields.map((field) => <option key={field.name} value={field.name}>{fieldLabel(field)}</option>)}
    </select>
  );
}

/** An integer within [min, max], or an error text. Empty means the server default. */
function integerError(raw: string, min: number, max?: number) {
  if (raw.trim() === "") return undefined;
  const value = Number(raw);
  if (!Number.isInteger(value) || value < min || (max !== undefined && value > max)) return max === undefined ? `A whole number of at least ${min}.` : `A whole number from ${min} to ${max}.`;
  return undefined;
}

function nameError(name: string) {
  if (!name) return undefined;
  return STATISTICAL_DEFINITION_NAME.test(name) ? undefined : "Lowercase letters, digits and underscores, starting with a letter (at most 63 characters).";
}

function useModel(tenant: string) {
  return useQuery({
    queryKey: dataModelQueryKeys.assembledModel(tenant),
    queryFn: () => dataModelApi.getAssembledDataModel(tenant),
    enabled: Boolean(tenant),
  });
}

function ModelState({ query }: { query: ReturnType<typeof useModel> }) {
  if (query.isPending) return <Loading>Loading the data model…</Loading>;
  if (query.isError) return <Notice tone="error">The data model could not be loaded, so fields cannot be chosen: {errorText(query.error)}</Notice>;
  return null;
}

function ProfileForm({ tenant, onDone, onCancel }: { tenant: string; onDone: (text: string) => void; onCancel: () => void }) {
  const queryClient = useQueryClient();
  const submission = useSubmissionKey();
  const model = useModel(tenant);
  const tables = useMemo(() => modelTables(model.data?.data_model), [model.data]);
  const [form, setForm] = useState({ name: "", table: "", entity: "", time: "", value: "", partition: "", segment: "", valueWindow: "", hourlyWindow: "", capQuantile: "", minSamples: "" });
  const table = tables.find((item) => item.name === form.table);
  const fields = table?.fields ?? [];
  const timeFields = fields.filter((field) => field.type === "timestamp");
  const valueFields = fields.filter((field) => field.lookup || field.type === "int" || field.type === "float");
  const capQuantile = form.capQuantile.trim() === "" ? undefined : Number(form.capQuantile);
  const errors = {
    name: nameError(form.name),
    valueWindow: integerError(form.valueWindow, 1, 90),
    hourlyWindow: integerError(form.hourlyWindow, 1, 90),
    minSamples: integerError(form.minSamples, 1),
    capQuantile: capQuantile !== undefined && !(Number.isFinite(capQuantile) && capQuantile > 0.5 && capQuantile <= 1) ? "More than 0.5 and at most 1." : undefined,
    partition: form.partition && (form.partition === form.entity || form.partition === form.segment) ? "Must differ from the entity and segment fields." : undefined,
    segment: form.segment && form.segment === form.entity ? "Must differ from the entity field." : undefined,
  };
  const valid = Boolean(model.data && form.name && form.table && form.entity && form.time && form.value) && Object.values(errors).every((error) => !error);
  const mutation = useMutation({
    mutationFn: () => {
      const request: CreateProfileRequest = {
        name: form.name, table_name: form.table, entity_field: form.entity, time_field: form.time, value_field: form.value,
        ...(form.partition ? { partition_field: form.partition } : {}),
        ...(form.segment ? { segment_field: form.segment } : {}),
        ...(form.valueWindow.trim() ? { value_window_days: Number(form.valueWindow) } : {}),
        ...(form.hourlyWindow.trim() ? { hourly_window_days: Number(form.hourlyWindow) } : {}),
        ...(capQuantile !== undefined ? { cap_quantile: capQuantile } : {}),
        ...(form.minSamples.trim() ? { min_samples: Number(form.minSamples) } : {}),
        expected_model_revision: model.data!.data_model.revision_id,
      };
      return ingestionApi.createProfile(tenant, request, submission.keyFor(request));
    },
    onSuccess: async ({ value, replayed }) => {
      submission.settle();
      const peer = value.definitions.some((item) => item.profile.scope === "peer_group");
      const name = value.definitions[0]?.profile.name ?? form.name;
      setForm({ ...form, name: "" });
      onDone(replayed
        ? `Profile ${name} was already created by an earlier attempt of this submission; nothing new was created.`
        : `Created profile ${name}${peer ? " with a peer-group fallback" : ""}. It captures new records now and becomes usable in rules once the backfill makes it ready.`);
      await queryClient.invalidateQueries({ queryKey: ingestionQueryKeys.profiles(tenant) });
    },
    onError: async (error) => {
      if (definiteRefusal(error)) submission.settle();
      if (error instanceof IngestionApiError && error.status === 409 && error.currentModelRevision) await model.refetch();
    },
  });
  const submit = (event: FormEvent) => { event.preventDefault(); if (valid && !mutation.isPending) mutation.mutate(); };
  const setTable = (name: string) => setForm({ ...form, table: name, entity: "", time: "", value: "", partition: "", segment: "" });
  const previewName = form.name.trim() || "my_profile";
  const previewValue = form.value || "amount";

  return (
    <form aria-label="Create a profile" className="flex flex-1 flex-col overflow-hidden" onSubmit={submit}>
      <div className="flex-1 overflow-y-auto p-6 space-y-4">
        <ModelState query={model} />
        <div className="grid gap-6 md:grid-cols-2">
          <div className="space-y-3.5">
            <div className="text-[13px] font-semibold text-[#1f4f96]">Core setup</div>
            <Field label="What should we call this profile?" error={errors.name}>
              <input aria-label="Profile name" className={inputClass} maxLength={63} placeholder="e.g. wa_merchant_payout_amount" value={form.name} onChange={(event) => setForm({ ...form, name: event.target.value })} />
            </Field>
            <Field label="Which event table should we watch?">
              <select aria-label="Profile table" className={inputClass} value={form.table} onChange={(event) => setTable(event.target.value)}>
                <option value="">Choose a table</option>
                {tables.map((item) => <option key={item.name} value={item.name}>{item.name}</option>)}
              </select>
            </Field>
            <Field label="Who are we building a baseline for?">
              <FieldSelect label="Profile entity field" value={form.entity} fields={fields} onChange={(entity) => setForm({ ...form, entity })} />
            </Field>
            <Field label="What number or count are we measuring?">
              <FieldSelect label="Profile value field" value={form.value} fields={valueFields} onChange={(value) => setForm({ ...form, value })} />
            </Field>
            <Field label="Which timestamp places each record in time?">
              <FieldSelect label="Profile time field" value={form.time} fields={timeFields} onChange={(time) => setForm({ ...form, time })} />
            </Field>
            <div className="rounded-xl border border-blue-200 bg-blue-50/70 p-3 space-y-1">
              <div className="text-[13px] font-semibold text-[#1f4f96]">Rule preview</div>
              <code className="block font-mono text-[13px] font-semibold text-slate-900">{`z_score($${previewValue}, "${previewName}") >= 4`}</code>
            </div>
          </div>

          <div className="h-fit space-y-3.5 rounded-xl border border-slate-200 bg-slate-50/70 p-4">
            <div className="text-[13px] font-semibold text-slate-700">Optional splits, peer fallback &amp; windows</div>
            <Field label="Separate baselines per sub-type?" error={errors.partition}>
              <FieldSelect label="Profile partition field" optional value={form.partition} fields={fields} onChange={(partition) => setForm({ ...form, partition })} />
            </Field>
            <Field label="Peer group for new entities?" error={errors.segment}>
              <FieldSelect label="Profile segment field" optional value={form.segment} fields={fields} onChange={(segment) => setForm({ ...form, segment })} />
            </Field>
            <div className="grid grid-cols-2 gap-3 pt-1">
              <Field label="Value window (days)" error={errors.valueWindow}>
                <input aria-label="Value window days" inputMode="numeric" className={inputClass} placeholder={String(PROFILE_DEFAULTS.valueWindowDays)} value={form.valueWindow} onChange={(event) => setForm({ ...form, valueWindow: event.target.value })} />
              </Field>
              <Field label="Hourly window (days)" error={errors.hourlyWindow}>
                <input aria-label="Hourly window days" inputMode="numeric" className={inputClass} placeholder={String(PROFILE_DEFAULTS.hourlyWindowDays)} value={form.hourlyWindow} onChange={(event) => setForm({ ...form, hourlyWindow: event.target.value })} />
              </Field>
              <Field label="Minimum samples" error={errors.minSamples}>
                <input aria-label="Minimum samples" inputMode="numeric" className={inputClass} placeholder={String(PROFILE_DEFAULTS.minSamples)} value={form.minSamples} onChange={(event) => setForm({ ...form, minSamples: event.target.value })} />
              </Field>
              <Field label="Outlier cap quantile" error={errors.capQuantile}>
                <input aria-label="Cap quantile" inputMode="decimal" className={inputClass} placeholder={String(PROFILE_DEFAULTS.capQuantile)} value={form.capQuantile} onChange={(event) => setForm({ ...form, capQuantile: event.target.value })} />
              </Field>
            </div>
          </div>
        </div>
        {mutation.isError ? <Notice tone="error">{writeErrorText(mutation.error)}</Notice> : null}
      </div>
      <div className="flex items-center justify-end gap-2 border-t border-slate-200 bg-slate-50 px-6 py-3.5">
        <button type="button" className={secondaryButton} onClick={onCancel}>Cancel</button>
        <button type="submit" className={primaryButton} disabled={!valid || mutation.isPending}>{mutation.isPending ? "Creating…" : "Create profile"}</button>
      </div>
    </form>
  );
}

function SeenValueSetForm({ tenant, onDone, onCancel }: { tenant: string; onDone: (text: string) => void; onCancel: () => void }) {
  const queryClient = useQueryClient();
  const submission = useSubmissionKey();
  const model = useModel(tenant);
  const tables = useMemo(() => modelTables(model.data?.data_model), [model.data]);
  const [form, setForm] = useState({ name: "", table: "", entity: "", value: "", cardinalityCap: "", retentionDays: "" });
  const fields = tables.find((item) => item.name === form.table)?.fields ?? [];
  const errors = {
    name: nameError(form.name),
    value: form.value && form.value === form.entity ? "Must differ from the entity field." : undefined,
    cardinalityCap: integerError(form.cardinalityCap, 1, 100000),
    retentionDays: integerError(form.retentionDays, 1, 1095),
  };
  const valid = Boolean(model.data && form.name && form.table && form.entity && form.value) && Object.values(errors).every((error) => !error);
  const mutation = useMutation({
    mutationFn: () => {
      const request: CreateSeenValueSetRequest = {
        name: form.name, table_name: form.table, entity_field: form.entity, value_field: form.value,
        ...(form.cardinalityCap.trim() ? { cardinality_cap: Number(form.cardinalityCap) } : {}),
        ...(form.retentionDays.trim() ? { retention_days: Number(form.retentionDays) } : {}),
        expected_model_revision: model.data!.data_model.revision_id,
      };
      return ingestionApi.createSeenValueSet(tenant, request, submission.keyFor(request));
    },
    onSuccess: async ({ value: set, replayed }) => {
      submission.settle();
      setForm({ ...form, name: "" });
      onDone(replayed
        ? `Seen-value set ${set.name} was already created by an earlier attempt of this submission; nothing new was created.`
        : `Created seen-value set ${set.name}. Sightings are recorded from ${formatInstant(set.coverage_start_at)}.`);
      await queryClient.invalidateQueries({ queryKey: ingestionQueryKeys.seenValueSets(tenant) });
    },
    onError: async (error) => {
      if (definiteRefusal(error)) submission.settle();
      if (error instanceof IngestionApiError && error.status === 409 && error.currentModelRevision) await model.refetch();
    },
  });
  const submit = (event: FormEvent) => { event.preventDefault(); if (valid && !mutation.isPending) mutation.mutate(); };
  const previewName = form.name.trim() || "my_seen_set";
  const previewValue = form.value || "source_ip";

  return (
    <form aria-label="Create a seen-value set" className="flex flex-1 flex-col overflow-hidden" onSubmit={submit}>
      <div className="flex-1 overflow-y-auto p-6 space-y-4">
        <ModelState query={model} />
        <div className="grid gap-6 md:grid-cols-2">
          <div className="space-y-3.5">
            <div className="text-[13px] font-semibold text-teal-700">Core setup</div>
            <Field label="What should we call this seen-value set?" error={errors.name}>
              <input aria-label="Set name" className={inputClass} maxLength={63} placeholder="e.g. wa_key_ips" value={form.name} onChange={(event) => setForm({ ...form, name: event.target.value })} />
            </Field>
            <Field label="Which event table should we watch?">
              <select aria-label="Set table" className={inputClass} value={form.table} onChange={(event) => setForm({ ...form, table: event.target.value, entity: "", value: "" })}>
                <option value="">Choose a table</option>
                {tables.map((item) => <option key={item.name} value={item.name}>{item.name}</option>)}
              </select>
            </Field>
            <Field label="Whose history are we remembering?">
              <FieldSelect label="Set entity field" value={form.entity} fields={fields} onChange={(entity) => setForm({ ...form, entity })} />
            </Field>
            <Field label="Which value should we check for first-time use?" error={errors.value}>
              <FieldSelect label="Set value field" value={form.value} fields={fields} onChange={(value) => setForm({ ...form, value })} />
            </Field>
            <div className="rounded-xl border border-teal-200 bg-teal-50/70 p-3 space-y-1">
              <div className="text-[13px] font-semibold text-teal-800">Rule preview</div>
              <code className="block font-mono text-[13px] font-semibold text-slate-900">{`is_novel("${previewName}", $${previewValue}, "P30D")`}</code>
            </div>
          </div>

          <div className="h-fit space-y-3.5 rounded-xl border border-slate-200 bg-slate-50/70 p-4">
            <div className="text-[13px] font-semibold text-slate-700">Capacity &amp; retention limits</div>
            <Field label="Max distinct values per entity?" error={errors.cardinalityCap}>
              <input aria-label="Cardinality cap" inputMode="numeric" className={inputClass} placeholder={String(SET_DEFAULTS.cardinalityCap)} value={form.cardinalityCap} onChange={(event) => setForm({ ...form, cardinalityCap: event.target.value })} />
            </Field>
            <Field label="How many days to remember each value?" error={errors.retentionDays}>
              <input aria-label="Retention days" inputMode="numeric" className={inputClass} placeholder={String(SET_DEFAULTS.retentionDays)} value={form.retentionDays} onChange={(event) => setForm({ ...form, retentionDays: event.target.value })} />
            </Field>
          </div>
        </div>
        {mutation.isError ? <Notice tone="error">{writeErrorText(mutation.error)}</Notice> : null}
      </div>
      <div className="flex items-center justify-end gap-2 border-t border-slate-200 bg-slate-50 px-6 py-3.5">
        <button type="button" className={secondaryButton} onClick={onCancel}>Cancel</button>
        <button type="submit" className="inline-flex h-10 items-center justify-center gap-2 rounded-lg bg-teal-700 px-4 text-[14px] font-semibold text-white hover:bg-teal-800 disabled:cursor-not-allowed disabled:opacity-50" disabled={!valid || mutation.isPending}>
          {mutation.isPending ? "Creating…" : "Create seen-value set"}
        </button>
      </div>
    </form>
  );
}

/** Confirmed disable of one definition; the list is reloaded whatever the outcome. */
function DisableControl({ subject, invalidate, disable, onDone }: { subject: string; invalidate: () => Promise<void>; disable: () => Promise<unknown>; onDone: (message: Message) => void }) {
  const [open, setOpen] = useState(false);
  const mutation = useMutation({
    mutationFn: disable,
    onSuccess: async () => {
      setOpen(false);
      onDone({ text: `Disabled ${subject}. Capture stops once ingestion replicas refresh their definitions (a few seconds); stored values stay readable as disabled.`, tone: "success" });
      await invalidate();
    },
    onError: async (error) => {
      if (error instanceof IngestionApiError && error.status === 404) {
        setOpen(false);
        onDone({ text: `Not disabled: ${subject} no longer exists. The list has been reloaded.`, tone: "warning" });
        await invalidate();
      }
    },
  });
  if (!open) {
    return (
      <button type="button" className="rounded-lg border border-red-200 bg-red-50/70 px-3 py-1.5 text-[13px] font-semibold text-red-700 hover:border-red-300 hover:bg-red-100 transition" onClick={() => setOpen(true)}>
        Disable
      </button>
    );
  }
  return (
    <div role="group" aria-label={`Disable ${subject}`} className="mt-3 flex flex-wrap items-center justify-between gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-[13px] text-red-900">
      <span>Rules using <strong>{subject}</strong> stop getting values once disabled. Cannot be re-enabled.</span>
      <div className="flex items-center gap-2">
        {mutation.isError ? <Notice tone="error">{writeErrorText(mutation.error)}</Notice> : null}
        <button type="button" className="rounded-md border border-slate-300 bg-white px-3 py-1.5 text-[13px] font-semibold text-slate-700" disabled={mutation.isPending} onClick={() => setOpen(false)}>Keep</button>
        <button type="button" className={dangerButton} disabled={mutation.isPending} onClick={() => mutation.mutate()}>{mutation.isPending ? "Disabling…" : "Confirm disable"}</button>
      </div>
    </div>
  );
}

/** Profiles grouped by name: the entity definition and its optional peer-group fallback. */
function groupProfiles(definitions: ProfileDefinitionWithRollup[]) {
  const byName = new Map<string, { entity?: ProfileDefinitionWithRollup; peer?: ProfileDefinitionWithRollup }>();
  for (const definition of definitions) {
    const group = byName.get(definition.profile.name) ?? {};
    if (definition.profile.scope === "peer_group") group.peer = definition;
    else group.entity = definition;
    byName.set(definition.profile.name, group);
  }
  return [...byName.entries()].sort(([left], [right]) => left.localeCompare(right));
}

/** Rollup backfill progress (rows_estimate is the planner's estimate, so a running fraction is approximate). */
function BackfillProgress({ backfill, backfilling, label }: { backfill: RollupBackfillProgress; backfilling: boolean; label: string }) {
  const count = (value: number) => value.toLocaleString("en-US");
  const fraction = backfill.rows_estimate && backfill.rows_estimate > 0 ? Math.min(1, backfill.rows_scanned / backfill.rows_estimate) : null;
  const chunks = `${count(backfill.chunks)} chunk${backfill.chunks === 1 ? "" : "s"}`;
  if (backfill.completed_at) {
    return <span>Completed {formatInstant(backfill.completed_at)} · {count(backfill.rows_scanned)} rows scanned in {chunks}</span>;
  }
  return (
    <span className="inline-flex flex-wrap items-center gap-2">
      {backfilling && fraction !== null ? (
        <span className="inline-flex items-center gap-2">
          <progress aria-label={label} max={1} value={fraction} className="h-2 w-28 accent-[#1f4f96]" />
          <span className="font-semibold text-blue-700 tabular-nums">about {Math.floor(fraction * 100)}%</span>
        </span>
      ) : null}
      <span className="tabular-nums text-slate-600">
        {count(backfill.rows_scanned)} rows scanned{backfill.rows_estimate !== null ? ` of about ${count(backfill.rows_estimate)}` : " (no row estimate)"} in {chunks}
        {" "}· started {formatInstant(backfill.started_at)}
        {backfill.updated_at ? ` · last chunk ${formatInstant(backfill.updated_at)}` : " · no chunk committed yet"}
        {backfilling ? "" : " · not running; it resumes from its last committed chunk"}
      </span>
    </span>
  );
}

function CopyRuleButton({ snippet, accent }: { snippet: string; accent: "blue" | "teal" }) {
  const [copied, setCopied] = useState(false);
  const copy = () => {
    if (navigator.clipboard) navigator.clipboard.writeText(snippet).catch(() => {});
    setCopied(true);
    setTimeout(() => setCopied(false), 1800);
  };
  const hover = accent === "blue" ? "hover:border-[#1f4f96] hover:text-[#1f4f96]" : "hover:border-teal-600 hover:text-teal-700";
  return (
    <button type="button" onClick={copy} title="Copy rule snippet" className={`inline-flex items-center gap-1.5 rounded border border-slate-200 bg-white px-2.5 py-1 font-mono text-xs text-slate-700 transition ${hover}`}>
      <span>{copied ? "Copied" : snippet}</span>
    </button>
  );
}

function ProfileItem({ name, entity, peer, canWrite, tenant, onDone }: { name: string; entity?: ProfileDefinitionWithRollup; peer?: ProfileDefinitionWithRollup; canWrite: boolean; tenant: string; onDone: (message: Message) => void }) {
  const queryClient = useQueryClient();
  const [expanded, setExpanded] = useState(false);
  const main = entity ?? peer!;
  const { rollup, profile } = main;
  const status = rollup.status;
  const peerLabel = peer ? (peer.profile.segment_field ?? peer.rollup.group_field) : null;
  const snippet = `z_score($${rollup.value_field}, "${name}") >= 4`;

  return (
    <li aria-label={`Profile ${name}`} className="rounded-xl border border-slate-200 border-l-4 border-l-[#1f4f96] bg-white p-4 shadow-xs transition hover:border-slate-300">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="min-w-0 space-y-2.5">
          <div className="flex flex-wrap items-center gap-2">
            <span className="rounded-md border border-blue-200 bg-blue-50 px-2 py-0.5 text-xs font-semibold text-[#1f4f96]">Profile</span>
            <button
              type="button"
              aria-expanded={expanded}
              onClick={() => setExpanded((value) => !value)}
              className="inline-flex items-center gap-1.5 font-mono text-[15px] font-bold text-slate-950 hover:text-[#1f4f96] hover:underline focus:outline-none"
            >
              <span>{name}</span>
              <svg className={`h-4 w-4 text-slate-400 transition-transform ${expanded ? "rotate-180" : ""}`} viewBox="0 0 20 20" fill="currentColor" aria-hidden="true">
                <path fillRule="evenodd" d="M5.293 7.293a1 1 0 011.414 0L10 10.586l3.293-3.293a1 1 0 111.414 1.414l-4 4a1 1 0 01-1.414 0l-4-4a1 1 0 010-1.414z" clipRule="evenodd" />
              </svg>
            </button>
            <StatusBadge status={status} />
            {peerLabel ? (
              <span className="inline-flex items-center gap-1.5 rounded-md border border-violet-200 bg-violet-50 px-2 py-0.5 text-xs font-medium text-violet-700">
                Peer group: <span className="font-mono">{peerLabel}</span> <StatusBadge status={peer!.rollup.status} />
              </span>
            ) : null}
            {rollup.partition_field ? (
              <span className="rounded-md border border-indigo-200 bg-indigo-50 px-2 py-0.5 text-xs font-medium text-indigo-700">
                Split: <span className="font-mono">{rollup.partition_field}</span>
              </span>
            ) : null}
          </div>

          <div className="flex flex-wrap items-center gap-1.5 text-[13px]">
            <span className="rounded-md border border-slate-200 bg-slate-100 px-2.5 py-0.5 font-mono text-xs text-slate-700">{rollup.table_name}</span>
            <span className="text-slate-400">→</span>
            <span className="rounded-md border border-slate-200 bg-white px-2.5 py-0.5 text-xs text-slate-700">
              <span className="text-slate-400">for</span> <strong className="font-mono text-slate-900">{rollup.group_field}</strong>
            </span>
            <span className="text-slate-400">→</span>
            <span className="rounded-md border border-blue-200 bg-blue-50/70 px-2.5 py-0.5 text-xs text-blue-900">
              <span className="opacity-65">{rollup.value_type === "lookup_count" ? "count" : "measure"}</span>{" "}
              <strong className="font-mono">{rollup.value_type === "lookup_count" ? "records" : rollup.value_field}</strong>
            </span>
          </div>

          {rollup.backfill && status === "backfilling" ? (
            <div className="pt-0.5 text-[13px]">
              <BackfillProgress backfill={rollup.backfill} backfilling label={`Backfill progress of ${name}`} />
            </div>
          ) : null}
        </div>

        <div className="flex items-center gap-2">
          {canWrite && status !== "disabled" ? (
            <DisableControl
              subject={`profile ${name}`}
              disable={() => ingestionApi.disableProfile(tenant, name)}
              invalidate={() => queryClient.invalidateQueries({ queryKey: ingestionQueryKeys.profiles(tenant) })}
              onDone={onDone}
            />
          ) : null}
        </div>
      </div>

      {expanded ? (
        <div className="mt-3.5 space-y-3 rounded-xl border border-slate-200 bg-slate-50/70 p-4">
          <dl className="grid grid-cols-2 gap-x-5 gap-y-3 text-[13px] sm:grid-cols-4">
            <div><dt className="text-xs font-medium text-slate-500">Which event table should we watch?</dt><dd className="mt-0.5 font-mono font-semibold text-slate-900">{rollup.table_name}</dd></div>
            <div><dt className="text-xs font-medium text-slate-500">Who are we building a baseline for?</dt><dd className="mt-0.5 font-mono font-semibold text-slate-900">{rollup.group_field}</dd></div>
            <div><dt className="text-xs font-medium text-slate-500">What number or count are we measuring?</dt><dd className="mt-0.5 font-mono font-semibold text-slate-900">{rollup.value_type === "lookup_count" ? `${rollup.value_field} (counts only)` : `${rollup.value_field} (${rollup.value_type})`}</dd></div>
            <div><dt className="text-xs font-medium text-slate-500">Which timestamp places each record in time?</dt><dd className="mt-0.5 font-mono font-semibold text-slate-900">{rollup.time_field}</dd></div>
            <div><dt className="text-xs font-medium text-slate-500">Separate baselines per sub-type?</dt><dd className="mt-0.5 font-mono font-semibold text-slate-900">{rollup.partition_field ?? "None"}</dd></div>
            <div><dt className="text-xs font-medium text-slate-500">Peer group for new entities?</dt><dd className="mt-0.5 font-mono font-semibold text-slate-900">{peerLabel ?? "None"}</dd></div>
            <div><dt className="text-xs font-medium text-slate-500">Value window (days)</dt><dd className="mt-0.5 tabular-nums font-semibold text-slate-900">{profile.value_window_days}</dd></div>
            <div><dt className="text-xs font-medium text-slate-500">Hourly window (days)</dt><dd className="mt-0.5 tabular-nums font-semibold text-slate-900">{profile.hourly_window_days}</dd></div>
            <div><dt className="text-xs font-medium text-slate-500">Minimum samples</dt><dd className="mt-0.5 tabular-nums font-semibold text-slate-900">{profile.min_samples}</dd></div>
            <div><dt className="text-xs font-medium text-slate-500">Outlier cap quantile</dt><dd className="mt-0.5 tabular-nums font-semibold text-slate-900">{profile.cap_quantile ?? "None"}</dd></div>
            <div><dt className="text-xs font-medium text-slate-500">Last refreshed</dt><dd className="mt-0.5 font-semibold text-slate-900">{profile.last_refreshed_at ? formatInstant(profile.last_refreshed_at) : "Not yet"}</dd></div>
          </dl>
          <div className="flex flex-wrap items-center justify-between gap-2 border-t border-slate-200 pt-2.5 text-[13px]">
            <div className="text-slate-600">
              {rollup.backfill && status !== "backfilling" ? <BackfillProgress backfill={rollup.backfill} backfilling={false} label={`Backfill progress of ${name}`} /> : null}
              {peer && peer !== main && peer.rollup.backfill ? <div className="mt-1"><BackfillProgress backfill={peer.rollup.backfill} backfilling={peer.rollup.status === "backfilling"} label={`Peer-group backfill progress of ${name}`} /></div> : null}
            </div>
            <CopyRuleButton snippet={snippet} accent="blue" />
          </div>
        </div>
      ) : null}
    </li>
  );
}

const BACKFILL_TEXT: Record<NonNullable<SeenValueSetDefinition["marker_backfill"]>["state"], string> = {
  pending: "record markers pending",
  running: "record markers backfilling",
  complete: "record markers complete",
  not_needed: "exact record markers",
  skipped: "record marker backfill skipped",
};

function SeenValueSetItem({ set, canWrite, tenant, onDone }: { set: SeenValueSetDefinition; canWrite: boolean; tenant: string; onDone: (message: Message) => void }) {
  const queryClient = useQueryClient();
  const [expanded, setExpanded] = useState(false);
  const snippet = `is_novel("${set.name}", $${set.value_field}, "P30D")`;

  return (
    <li aria-label={`Seen-value set ${set.name}`} className="rounded-xl border border-slate-200 border-l-4 border-l-teal-500 bg-white p-4 shadow-xs transition hover:border-slate-300">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="min-w-0 space-y-2.5">
          <div className="flex flex-wrap items-center gap-2">
            <span className="rounded-md border border-teal-200 bg-teal-50 px-2 py-0.5 text-xs font-semibold text-teal-700">Seen-value set</span>
            <button
              type="button"
              aria-expanded={expanded}
              onClick={() => setExpanded((value) => !value)}
              className="inline-flex items-center gap-1.5 font-mono text-[15px] font-bold text-slate-950 hover:text-teal-700 hover:underline focus:outline-none"
            >
              <span>{set.name}</span>
              <svg className={`h-4 w-4 text-slate-400 transition-transform ${expanded ? "rotate-180" : ""}`} viewBox="0 0 20 20" fill="currentColor" aria-hidden="true">
                <path fillRule="evenodd" d="M5.293 7.293a1 1 0 011.414 0L10 10.586l3.293-3.293a1 1 0 111.414 1.414l-4 4a1 1 0 01-1.414 0l-4-4a1 1 0 010-1.414z" clipRule="evenodd" />
              </svg>
            </button>
            <StatusBadge status={set.status} />
          </div>

          <div className="flex flex-wrap items-center gap-1.5 text-[13px]">
            <span className="rounded-md border border-slate-200 bg-slate-100 px-2.5 py-0.5 font-mono text-xs text-slate-700">{set.table_name}</span>
            <span className="text-slate-400">→</span>
            <span className="rounded-md border border-slate-200 bg-white px-2.5 py-0.5 text-xs text-slate-700">
              <span className="text-slate-400">for</span> <strong className="font-mono text-slate-900">{set.entity_field}</strong>
            </span>
            <span className="text-slate-400">→</span>
            <span className="rounded-md border border-teal-200 bg-teal-50/70 px-2.5 py-0.5 text-xs text-teal-900">
              <span className="opacity-65">check</span> <strong className="font-mono">{set.value_field}</strong>
            </span>
          </div>
        </div>

        <div className="flex items-center gap-2">
          {canWrite && set.status === "active" ? (
            <DisableControl
              subject={`seen-value set ${set.name}`}
              disable={() => ingestionApi.disableSeenValueSet(tenant, set.id)}
              invalidate={() => queryClient.invalidateQueries({ queryKey: ingestionQueryKeys.seenValueSets(tenant) })}
              onDone={onDone}
            />
          ) : null}
        </div>
      </div>

      {expanded ? (
        <div className="mt-3.5 space-y-3 rounded-xl border border-slate-200 bg-slate-50/70 p-4">
          <dl className="grid grid-cols-2 gap-x-5 gap-y-3 text-[13px] sm:grid-cols-4">
            <div><dt className="text-xs font-medium text-slate-500">Which event table should we watch?</dt><dd className="mt-0.5 font-mono font-semibold text-slate-900">{set.table_name}</dd></div>
            <div><dt className="text-xs font-medium text-slate-500">Whose history are we remembering?</dt><dd className="mt-0.5 font-mono font-semibold text-slate-900">{set.entity_field}</dd></div>
            <div><dt className="text-xs font-medium text-slate-500">Which value should we check for first-time use?</dt><dd className="mt-0.5 font-mono font-semibold text-slate-900">{set.value_field}</dd></div>
            <div><dt className="text-xs font-medium text-slate-500">Max distinct values per entity?</dt><dd className="mt-0.5 tabular-nums font-semibold text-slate-900">{set.cardinality_cap.toLocaleString("en-US")}</dd></div>
            <div><dt className="text-xs font-medium text-slate-500">How many days to remember each value?</dt><dd className="mt-0.5 tabular-nums font-semibold text-slate-900">{set.retention_days}</dd></div>
            <div><dt className="text-xs font-medium text-slate-500">Active since</dt><dd className="mt-0.5 font-semibold text-slate-900">{formatInstant(set.coverage_start_at)}</dd></div>
            <div className="sm:col-span-2">
              <dt className="text-xs font-medium text-slate-500">Record markers</dt>
              <dd className="mt-0.5 font-semibold text-slate-900">
                {set.marker_backfill
                  ? `${BACKFILL_TEXT[set.marker_backfill.state] ?? set.marker_backfill.state} (${set.marker_backfill.records_scanned.toLocaleString("en-US")} scanned, ${set.marker_backfill.markers_created.toLocaleString("en-US")} created)`
                  : "None"}
              </dd>
            </div>
          </dl>
          <div className="flex justify-end border-t border-slate-200 pt-2.5">
            <CopyRuleButton snippet={snippet} accent="teal" />
          </div>
        </div>
      ) : null}
    </li>
  );
}

/** The next page of a definition list; shown while the server reports more, so the list is never silently cut short. */
function MoreDefinitions({ hasMore, loading, error, noun, onLoad }: { hasMore: boolean; loading: boolean; error: unknown; noun: string; onLoad: () => void }) {
  if (!hasMore) return null;
  return (
    <div role="group" aria-label={`More ${noun}`} className="space-y-2">
      <p className="text-xs text-slate-500">More {noun} exist than are listed here; the list is sorted by name.</p>
      {error ? <Notice tone="error">The next page of {noun} could not be loaded: {listErrorText(error)}</Notice> : null}
      <LoadMore hasMore={hasMore} loading={loading} onClick={onLoad} />
    </div>
  );
}

function listErrorText(error: unknown) {
  if (error instanceof IngestionApiError && error.status === 403) return "You need the records:read capability to list these.";
  return errorText(error);
}

export function StatisticalDefinitionsWorkspace({ tenant, capabilities }: { tenant: string; capabilities: string[] }) {
  const canWrite = capabilities.includes("ingest:write");
  const [message, setMessage] = useState<Message | null>(null);
  const [form, setForm] = useState<"profile" | "set" | null>(null);
  const [filter, setFilter] = useState<FilterKind>("all");
  const [search, setSearch] = useState("");
  const profileList = useProfileDefinitions(tenant);
  const setList = useSeenValueSetDefinitions(tenant);
  const profiles = profileList.query;
  const sets = setList.query;
  const grouped = useMemo(() => groupProfiles(profileList.definitions), [profileList.definitions]);
  const sortedSets = useMemo(() => [...setList.definitions].sort((left, right) => Number(left.status === "disabled") - Number(right.status === "disabled") || left.name.localeCompare(right.name)), [setList.definitions]);

  const query = search.trim().toLowerCase();
  const filteredProfiles = useMemo(() => {
    if (!query) return grouped;
    return grouped.filter(([name, group]) => {
      const main = group.entity ?? group.peer!;
      return `${name} ${main.rollup.table_name} ${main.rollup.group_field} ${main.rollup.value_field}`.toLowerCase().includes(query);
    });
  }, [grouped, query]);

  const filteredSets = useMemo(() => {
    if (!query) return sortedSets;
    return sortedSets.filter((set) => `${set.name} ${set.table_name} ${set.entity_field} ${set.value_field}`.toLowerCase().includes(query));
  }, [sortedSets, query]);

  const readyCount = grouped.filter(([, group]) => (group.entity ?? group.peer!).rollup.status === "ready").length;
  const backfillCount = grouped.filter(([, group]) => {
    const s = (group.entity ?? group.peer!).rollup.status;
    return s === "backfilling" || s === "capturing";
  }).length;
  const activeSetCount = sortedSets.filter((set) => set.status === "active").length;

  const created = (text: string) => { setMessage({ text, tone: "success" }); setForm(null); };
  const openForm = (kind: "profile" | "set") => { setMessage(null); setForm(kind); };

  return (
    <div className="mx-auto w-full max-w-[1280px] space-y-5">
      <header className="flex flex-wrap items-center justify-between gap-3">
        <h1 className="text-[28px] font-semibold tracking-[-0.04em] text-slate-950">Statistical definitions</h1>
        {canWrite ? (
          <div className="flex flex-wrap items-center gap-2">
            <button type="button" className="inline-flex h-10 items-center justify-center gap-1.5 rounded-lg border border-teal-300 bg-teal-50 px-4 text-[14px] font-semibold text-teal-800 hover:bg-teal-100 transition" onClick={() => openForm("set")}>
              New seen-value set
            </button>
            <button type="button" className={primaryButton} onClick={() => openForm("profile")}>
              New profile
            </button>
          </div>
        ) : null}
      </header>

      {message ? <Notice tone={message.tone} label="Definition result">{message.text}</Notice> : null}

      {/* Summary Strip */}
      <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
        <div className="rounded-xl border border-slate-200 bg-white p-3.5 shadow-xs">
          <div className="flex items-center justify-between">
            <span className="text-[13px] font-medium text-slate-500">Profiles ready</span>
            <span className="h-2 w-2 rounded-full bg-emerald-500" />
          </div>
          <div className="mt-1 text-2xl font-semibold tabular-nums text-slate-950">{readyCount}</div>
        </div>
        <div className="rounded-xl border border-slate-200 bg-white p-3.5 shadow-xs">
          <div className="flex items-center justify-between">
            <span className="text-[13px] font-medium text-slate-500">Backfilling</span>
            <span className="h-2 w-2 rounded-full bg-blue-500" />
          </div>
          <div className="mt-1 text-2xl font-semibold tabular-nums text-blue-700">{backfillCount}</div>
        </div>
        <div className="rounded-xl border border-slate-200 bg-white p-3.5 shadow-xs">
          <div className="flex items-center justify-between">
            <span className="text-[13px] font-medium text-slate-500">Seen-value sets</span>
            <span className="h-2 w-2 rounded-full bg-teal-500" />
          </div>
          <div className="mt-1 text-2xl font-semibold tabular-nums text-teal-700">{activeSetCount}</div>
        </div>
        <div className="rounded-xl border border-slate-200 bg-white p-3.5 shadow-xs">
          <div className="flex items-center justify-between">
            <span className="text-[13px] font-medium text-slate-500">Excluded fraud</span>
            <span className="h-2 w-2 rounded-full bg-amber-500" />
          </div>
          <div className="mt-1 text-sm font-semibold text-slate-800">Auto-filtered</div>
        </div>
      </div>

      {/* Filter & Search Toolbar */}
      <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-slate-200 bg-white p-2.5 shadow-xs">
        <div className="flex flex-wrap items-center gap-1.5">
          <button type="button" onClick={() => setFilter("all")} className={`rounded-lg px-3 py-1.5 text-[13px] font-semibold transition ${filter === "all" ? "bg-[#1f4f96] text-white shadow-xs" : "text-slate-600 hover:bg-slate-100"}`}>
            All ({grouped.length + sortedSets.length})
          </button>
          <button type="button" onClick={() => setFilter("profile")} className={`rounded-lg px-3 py-1.5 text-[13px] font-semibold transition ${filter === "profile" ? "bg-[#1f4f96] text-white shadow-xs" : "text-slate-600 hover:bg-slate-100"}`}>
            Profiles ({grouped.length})
          </button>
          <button type="button" onClick={() => setFilter("set")} className={`rounded-lg px-3 py-1.5 text-[13px] font-semibold transition ${filter === "set" ? "bg-[#1f4f96] text-white shadow-xs" : "text-slate-600 hover:bg-slate-100"}`}>
            Seen-value sets ({sortedSets.length})
          </button>
        </div>
        <input
          type="search"
          aria-label="Filter statistical definitions"
          placeholder="Filter by name, table, field…"
          value={search}
          onChange={(event) => setSearch(event.target.value)}
          className="h-9 w-full rounded-lg border border-slate-200 bg-slate-50 px-3 text-[13px] text-slate-900 placeholder:text-slate-400 focus:border-[#1f4f96] focus:bg-white focus:outline-none sm:w-64"
        />
      </div>

      {/* Profiles List */}
      {filter === "all" || filter === "profile" ? (
        <section aria-labelledby="profiles" className="space-y-3">
          <h2 id="profiles" className="text-sm font-semibold text-slate-700">Profiles</h2>
          {profiles.isPending ? <Loading>Loading profiles…</Loading> : profiles.isError && !profiles.isFetchNextPageError ? (
            <Notice tone="error">Profiles could not be loaded: {listErrorText(profiles.error)}</Notice>
          ) : filteredProfiles.length === 0 ? <p className="rounded-xl border border-slate-200 bg-white p-6 text-sm text-slate-500">No profiles yet.</p> : (
            <ul aria-label="Profiles" className="space-y-3">
              {filteredProfiles.map(([name, group]) => (
                <ProfileItem key={name} name={name} entity={group.entity} peer={group.peer} canWrite={canWrite} tenant={tenant} onDone={setMessage} />
              ))}
            </ul>
          )}
          <MoreDefinitions hasMore={profileList.hasMore} loading={profiles.isFetchingNextPage} error={profiles.isFetchNextPageError ? profiles.error : null} noun="profiles" onLoad={() => void profiles.fetchNextPage()} />
        </section>
      ) : null}

      {/* Seen-Value Sets List */}
      {filter === "all" || filter === "set" ? (
        <section aria-labelledby="seen-value-sets" className="space-y-3">
          <h2 id="seen-value-sets" className="text-sm font-semibold text-slate-700">Seen-value sets</h2>
          {sets.isPending ? <Loading>Loading seen-value sets…</Loading> : sets.isError && !sets.isFetchNextPageError ? (
            <Notice tone="error">Seen-value sets could not be loaded: {listErrorText(sets.error)}</Notice>
          ) : filteredSets.length === 0 ? <p className="rounded-xl border border-slate-200 bg-white p-6 text-sm text-slate-500">No seen-value sets yet.</p> : (
            <ul aria-label="Seen-value sets" className="space-y-3">
              {filteredSets.map((set) => (
                <SeenValueSetItem key={set.id} set={set} canWrite={canWrite} tenant={tenant} onDone={setMessage} />
              ))}
            </ul>
          )}
          <MoreDefinitions hasMore={setList.hasMore} loading={sets.isFetchingNextPage} error={sets.isFetchNextPageError ? sets.error : null} noun="seen-value sets" onLoad={() => void sets.fetchNextPage()} />
        </section>
      ) : null}

      {/* Slide-over Two-Column Creation Drawer */}
      {form ? (
        <>
          <div className="fixed inset-0 z-40 bg-slate-900/35 backdrop-blur-[1px]" onClick={() => setForm(null)} />
          <aside aria-label={form === "profile" ? "New behavioural profile" : "New seen-value set"} className="fixed inset-y-0 right-0 z-50 flex w-full max-w-4xl flex-col border-l border-slate-200 bg-white shadow-2xl">
            <div className="flex items-center justify-between border-b border-slate-200 px-6 py-4">
              <h2 className="text-base font-semibold text-slate-950">{form === "profile" ? "New behavioural profile" : "New seen-value set"}</h2>
              <button type="button" onClick={() => setForm(null)} className="rounded-lg border border-slate-200 bg-white px-3 py-1.5 text-xs font-medium text-slate-600 hover:bg-slate-50">
                Close
              </button>
            </div>
            {form === "profile" ? (
              <ProfileForm tenant={tenant} onDone={created} onCancel={() => setForm(null)} />
            ) : (
              <SeenValueSetForm tenant={tenant} onDone={created} onCancel={() => setForm(null)} />
            )}
          </aside>
        </>
      ) : null}
    </div>
  );
}
