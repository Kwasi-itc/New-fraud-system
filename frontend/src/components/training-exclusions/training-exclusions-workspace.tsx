"use client";

import Link from "next/link";
import { useRef, useState, type FormEvent, type ReactNode } from "react";
import { useInfiniteQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { createUuid } from "@/lib/create-uuid";
import { DecisionEngineApiError } from "@/lib/decision-engine-api";
import { formatInstant, humanize } from "@/lib/anomaly-presentation";
import {
  ACCOUNT_PERIOD_MAX_DAYS,
  TRAINING_EXCLUSION_NOTE_LIMIT,
  TRAINING_EXCLUSION_SOURCES,
  trainingExclusionApi,
  trainingExclusionKeys,
  type AccountPeriodReason,
  type RecordExclusionReason,
  type TrainingExclusion,
  type TrainingExclusionFilter,
  type TrainingExclusionSource,
} from "@/lib/training-exclusion-api";
import { BackfillSection } from "@/components/training-exclusions/backfill-section";
import { dangerButton, errorText, inputClass, LoadMore, Loading, Notice, primaryButton, secondaryButton, Section, textareaClass } from "@/components/models/shared";

// Training exclusions: records and account periods left out of monitor and
// statistical baselines and of anomaly-model training. System sources
// (decision outcome, investigator review, screening, open case) are listed
// read-only; analysts add record and account-period exclusions and reverse
// their own kinds (manual, account_period).

const SOURCE_TEXT: Record<TrainingExclusionSource, string> = {
  manual: "Analyst (record)",
  account_period: "Analyst (account period)",
  decision_outcome: "Decision outcome",
  investigator_review: "Investigator review",
  screening: "Screening",
  open_case: "Open case",
};
const RECORD_REASONS: Array<{ value: RecordExclusionReason; label: string }> = [
  { value: "confirmed_fraud", label: "Confirmed fraud" },
  { value: "suspected_fraud", label: "Suspected fraud" },
  { value: "test_traffic", label: "Test traffic" },
  { value: "data_quality", label: "Data quality problem" },
  { value: "other", label: "Other" },
];
const PERIOD_REASONS: Array<{ value: AccountPeriodReason; label: string }> = [
  { value: "account_takeover", label: "Account takeover" },
  { value: "confirmed_fraud", label: "Confirmed fraud" },
  { value: "other", label: "Other" },
];
const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
const fromInput = (value: string) => (/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}$/.test(value) ? Date.parse(`${value}:00Z`) : Number.NaN);

/**
 * One operation_id per distinct submission, kept until the engine answers it
 * definitively so a retry after a network or server failure replays the same
 * operation instead of recording a second one.
 */
function useOperationId() {
  const pending = useRef<{ signature: string; id: string } | null>(null);
  return {
    for: (signature: string) => {
      if (pending.current?.signature !== signature) pending.current = { signature, id: createUuid() };
      return pending.current.id;
    },
    settle: (error?: unknown) => {
      if (!error || (error instanceof DecisionEngineApiError && error.status < 500)) pending.current = null;
    },
  };
}

function writeErrorText(error: unknown) {
  if (error instanceof DecisionEngineApiError && error.status === 403) return "You need the training-exclusions:write capability for this.";
  if (error instanceof DecisionEngineApiError && error.status === 409) return `The engine refused the change: ${errorText(error)}`;
  if (error instanceof DecisionEngineApiError && error.status === 503) return `The tenant data model or storage is unavailable; try again shortly. (${errorText(error)})`;
  return errorText(error);
}

function Field({ label, children, hint }: { label: string; children: ReactNode; hint?: string }) {
  return (
    <label className="block space-y-1">
      <span className="text-[13px] font-medium text-slate-700">{label}</span>
      {children}
      {hint ? <span className="block text-xs text-slate-500">{hint}</span> : null}
    </label>
  );
}

function RecordForm({ tenant, onDone }: { tenant: string; onDone: (text: string) => void }) {
  const queryClient = useQueryClient();
  const operation = useOperationId();
  const [form, setForm] = useState({ objectType: "", objectId: "", reason: "" as RecordExclusionReason | "", note: "", caseId: "" });
  const caseError = form.caseId.trim() && !UUID.test(form.caseId.trim()) ? "A case id is a lowercase UUID." : undefined;
  const valid = form.objectType.trim() && form.objectId.trim() && form.reason && form.note.trim() && !caseError;
  const mutation = useMutation({
    mutationFn: () => {
      const body = { object_type: form.objectType.trim(), object_id: form.objectId.trim(), reason_code: form.reason as RecordExclusionReason, note: form.note.trim(), ...(form.caseId.trim() ? { case_id: form.caseId.trim() } : {}) };
      return trainingExclusionApi.excludeRecord(tenant, { operation_id: operation.for(JSON.stringify(body)), ...body });
    },
    onSuccess: async (result) => {
      operation.settle();
      setForm({ objectType: form.objectType, objectId: "", reason: "", note: "", caseId: "" });
      onDone(result.replayed ? `This exclusion was already recorded (${result.training_exclusion.object_type} ${result.training_exclusion.object_id}).` : `Excluded ${result.training_exclusion.object_type} ${result.training_exclusion.object_id} from baselines and training.`);
      await queryClient.invalidateQueries({ queryKey: trainingExclusionKeys.all(tenant) });
    },
    onError: (error) => operation.settle(error),
  });
  const submit = (event: FormEvent) => { event.preventDefault(); if (valid && !mutation.isPending) mutation.mutate(); };
  return (
    <form aria-label="Exclude a record" className="space-y-3" onSubmit={submit}>
      <div className="grid gap-3 md:grid-cols-2">
        <Field label="Object type" hint="An active table of your data model."><input aria-label="Record object type" className={inputClass} maxLength={128} value={form.objectType} onChange={(event) => setForm({ ...form, objectType: event.target.value })} /></Field>
        <Field label="Object id"><input aria-label="Record object id" className={inputClass} maxLength={1024} value={form.objectId} onChange={(event) => setForm({ ...form, objectId: event.target.value })} /></Field>
        <Field label="Reason">
          <select aria-label="Record reason" className={inputClass} value={form.reason} onChange={(event) => setForm({ ...form, reason: event.target.value as RecordExclusionReason })}>
            <option value="">Choose a reason</option>
            {RECORD_REASONS.map((item) => <option key={item.value} value={item.value}>{item.label}</option>)}
          </select>
        </Field>
        <Field label="Case (optional)" hint={caseError ?? "Recorded for audit only."}><input aria-label="Record case id" className={inputClass} value={form.caseId} onChange={(event) => setForm({ ...form, caseId: event.target.value })} /></Field>
      </div>
      <Field label="Note"><textarea aria-label="Record note" rows={2} maxLength={TRAINING_EXCLUSION_NOTE_LIMIT} className={textareaClass} value={form.note} onChange={(event) => setForm({ ...form, note: event.target.value })} /></Field>
      {mutation.isError ? <Notice tone="error">{writeErrorText(mutation.error)}</Notice> : null}
      <button type="submit" className={primaryButton} disabled={!valid || mutation.isPending}>{mutation.isPending ? "Excluding…" : "Exclude record"}</button>
    </form>
  );
}

function AccountPeriodForm({ tenant, onDone }: { tenant: string; onDone: (text: string) => void }) {
  const queryClient = useQueryClient();
  const operation = useOperationId();
  const [form, setForm] = useState({ objectType: "", entityField: "", entityValue: "", timeField: "", start: "", end: "", reason: "" as AccountPeriodReason | "", note: "", caseId: "" });
  const start = fromInput(form.start), end = fromInput(form.end);
  const periodError = !form.start || !form.end ? undefined
    : !Number.isFinite(start) || !Number.isFinite(end) ? "Enter both ends of the period."
    : end <= start ? "The end must be after the start."
    : end - start > ACCOUNT_PERIOD_MAX_DAYS * 86400000 ? `A period may span at most ${ACCOUNT_PERIOD_MAX_DAYS} days.` : undefined;
  const caseError = form.caseId.trim() && !UUID.test(form.caseId.trim()) ? "A case id is a lowercase UUID." : undefined;
  const valid = form.objectType.trim() && form.entityField.trim() && form.entityValue.trim() && form.timeField.trim() && Number.isFinite(start) && Number.isFinite(end) && !periodError && form.reason && form.note.trim() && !caseError;
  const mutation = useMutation({
    mutationFn: () => {
      const body = {
        object_type: form.objectType.trim(), entity_field: form.entityField.trim(), entity_value: form.entityValue.trim(), time_field: form.timeField.trim(),
        period_start: new Date(start).toISOString(), period_end: new Date(end).toISOString(), reason_code: form.reason as AccountPeriodReason, note: form.note.trim(),
        ...(form.caseId.trim() ? { case_id: form.caseId.trim() } : {}),
      };
      return trainingExclusionApi.excludeAccountPeriod(tenant, { operation_id: operation.for(JSON.stringify(body)), ...body });
    },
    onSuccess: async (result) => {
      operation.settle();
      const row = result.training_exclusion;
      setForm({ ...form, entityValue: "", note: "", caseId: "" });
      onDone(result.replayed ? "This account period was already excluded." : `Excluded every ${row.object_type} record with ${row.entity_field} = ${row.entity_value} from ${formatInstant(row.period_start)} to ${formatInstant(row.period_end)}.`);
      await queryClient.invalidateQueries({ queryKey: trainingExclusionKeys.all(tenant) });
    },
    onError: (error) => operation.settle(error),
  });
  const submit = (event: FormEvent) => { event.preventDefault(); if (valid && !mutation.isPending) mutation.mutate(); };
  return (
    <form aria-label="Exclude an account period" className="space-y-3" onSubmit={submit}>
      <p className="text-xs text-slate-500">Every record of the object type whose account field equals the value and whose time field lies in the period (start included, end excluded) is left out. Ingestion and the trainer apply the period; the engine does not list the records.</p>
      <div className="grid gap-3 md:grid-cols-2">
        <Field label="Object type"><input aria-label="Period object type" className={inputClass} maxLength={128} value={form.objectType} onChange={(event) => setForm({ ...form, objectType: event.target.value })} /></Field>
        <Field label="Account field" hint="A field of the object type, for example account_id."><input aria-label="Period account field" className={inputClass} maxLength={128} value={form.entityField} onChange={(event) => setForm({ ...form, entityField: event.target.value })} /></Field>
        <Field label="Account value"><input aria-label="Period account value" className={inputClass} maxLength={512} value={form.entityValue} onChange={(event) => setForm({ ...form, entityValue: event.target.value })} /></Field>
        <Field label="Time field" hint="A timestamp field of the object type."><input aria-label="Period time field" className={inputClass} maxLength={128} value={form.timeField} onChange={(event) => setForm({ ...form, timeField: event.target.value })} /></Field>
        <Field label="From (UTC, included)"><input aria-label="Period start" type="datetime-local" className={inputClass} value={form.start} onChange={(event) => setForm({ ...form, start: event.target.value })} /></Field>
        <Field label="To (UTC, excluded)"><input aria-label="Period end" type="datetime-local" className={inputClass} value={form.end} onChange={(event) => setForm({ ...form, end: event.target.value })} /></Field>
        <Field label="Reason">
          <select aria-label="Period reason" className={inputClass} value={form.reason} onChange={(event) => setForm({ ...form, reason: event.target.value as AccountPeriodReason })}>
            <option value="">Choose a reason</option>
            {PERIOD_REASONS.map((item) => <option key={item.value} value={item.value}>{item.label}</option>)}
          </select>
        </Field>
        <Field label="Case (optional)" hint={caseError ?? "Recorded for audit only."}><input aria-label="Period case id" className={inputClass} value={form.caseId} onChange={(event) => setForm({ ...form, caseId: event.target.value })} /></Field>
      </div>
      {periodError ? <p id="period-error" className="text-xs font-medium text-red-700">{periodError}</p> : null}
      <Field label="Note"><textarea aria-label="Period note" rows={2} maxLength={TRAINING_EXCLUSION_NOTE_LIMIT} className={textareaClass} value={form.note} onChange={(event) => setForm({ ...form, note: event.target.value })} /></Field>
      {mutation.isError ? <Notice tone="error">{writeErrorText(mutation.error)}</Notice> : null}
      <button type="submit" className={primaryButton} disabled={!valid || mutation.isPending}>{mutation.isPending ? "Excluding…" : "Exclude account period"}</button>
    </form>
  );
}

function ReverseControl({ tenant, exclusion, onDone }: { tenant: string; exclusion: TrainingExclusion; onDone: (text: string, tone?: "success" | "warning") => void }) {
  const queryClient = useQueryClient();
  const operation = useOperationId();
  const [open, setOpen] = useState(false);
  const [note, setNote] = useState("");
  const mutation = useMutation({
    mutationFn: () => trainingExclusionApi.reverse(tenant, exclusion.id, { operation_id: operation.for(`${exclusion.id}:${note.trim()}`), note: note.trim() }),
    onSuccess: async () => {
      operation.settle();
      setOpen(false);
      onDone("Reversed. The record(s) re-enter baselines and training as consumers process the change.");
      await queryClient.invalidateQueries({ queryKey: trainingExclusionKeys.all(tenant) });
    },
    onError: async (error) => {
      operation.settle(error);
      if (error instanceof DecisionEngineApiError && error.status === 409) {
        setOpen(false);
        onDone(`Not reversed: ${errorText(error)}. The list has been reloaded.`, "warning");
        await queryClient.invalidateQueries({ queryKey: trainingExclusionKeys.all(tenant) });
      }
    },
  });
  if (!open) return <button type="button" className={`${secondaryButton} h-8 text-[12px]`} onClick={() => setOpen(true)}>Reverse</button>;
  return (
    <div role="dialog" aria-label="Confirm reversal" className="mt-2 w-full space-y-2 rounded-lg border border-red-200 bg-red-50/40 p-3">
      <p className="text-[13px] text-slate-900">Reversal is one-way: to exclude again, record a new exclusion.</p>
      <textarea aria-label="Reversal note" rows={2} maxLength={TRAINING_EXCLUSION_NOTE_LIMIT} className={textareaClass} value={note} onChange={(event) => setNote(event.target.value)} placeholder="Why the exclusion no longer applies" />
      {mutation.isError && !(mutation.error instanceof DecisionEngineApiError && mutation.error.status === 409) ? <Notice tone="error">{writeErrorText(mutation.error)}</Notice> : null}
      <div className="flex gap-2">
        <button type="button" className={secondaryButton} disabled={mutation.isPending} onClick={() => setOpen(false)}>Cancel</button>
        <button type="button" className={dangerButton} disabled={!note.trim() || mutation.isPending} onClick={() => mutation.mutate()}>{mutation.isPending ? "Reversing…" : "Confirm reversal"}</button>
      </div>
    </div>
  );
}

function subjectText(row: TrainingExclusion) {
  if (row.scope === "entity_period") return `${row.object_type}: ${row.entity_field} = ${row.entity_value}, ${row.time_field} from ${formatInstant(row.period_start)} to ${formatInstant(row.period_end)}`;
  return `${row.object_type} ${row.object_id ?? ""}`;
}

function ExclusionList({ tenant, filter, canWrite, onDone }: { tenant: string; filter: TrainingExclusionFilter; canWrite: boolean; onDone: (text: string, tone?: "success" | "warning") => void }) {
  const query = useInfiniteQuery({
    queryKey: [...trainingExclusionKeys.list(tenant, filter), "page"],
    queryFn: ({ pageParam }) => trainingExclusionApi.list(tenant, filter, { limit: 50, cursor: pageParam }),
    initialPageParam: null as string | null,
    getNextPageParam: (page) => page.next_cursor,
    enabled: Boolean(tenant),
  });
  if (query.isPending) return <Loading>Loading exclusions…</Loading>;
  if (query.isError) return <Notice tone="error">{errorText(query.error)}</Notice>;
  const rows = query.data.pages.flatMap((page) => page.training_exclusions);
  if (rows.length === 0) return <p className="text-sm text-slate-500">No exclusion matches.</p>;
  return (
    <div>
      <ul aria-label="Training exclusions" className="divide-y divide-slate-100 rounded-xl border border-slate-200">
        {rows.map((row) => (
          <li key={row.id} aria-label={`Exclusion ${row.id}`} className="space-y-1 px-4 py-3 text-[13px]">
            <div className="flex flex-wrap items-center gap-2">
              <span className={row.active ? "rounded-md bg-red-50 px-2 py-[2px] text-[11px] font-semibold text-red-800" : "rounded-md bg-slate-100 px-2 py-[2px] text-[11px] font-semibold text-slate-600"}>{row.active ? "Excluded" : "Reversed"}</span>
              <span className="rounded-md border border-slate-200 bg-slate-50 px-2 py-[2px] text-[11px] font-semibold text-slate-700">{SOURCE_TEXT[row.source] ?? humanize(row.source)}</span>
              <strong className="break-all font-medium">{subjectText(row)}</strong>
            </div>
            <p className="text-slate-600">
              {humanize(row.reason_code)} · {formatInstant(row.excluded_at)}{row.actor_id ? ` by ${row.actor_id}` : ""}
              {row.decision_id ? <> · decision <Link className="font-mono text-xs text-[#1f4f96] underline" href={`/detection/decisions/${encodeURIComponent(row.decision_id)}`}>{row.decision_id.slice(0, 8)}</Link></> : null}
              {row.case_id ? <> · <Link className="text-[#1f4f96] underline" href={`/cases/${encodeURIComponent(row.case_id)}`}>case</Link></> : null}
              {row.change_seq === null ? " · not yet published to consumers" : ""}
            </p>
            {row.note ? <p className="text-slate-700">{row.note}</p> : null}
            {!row.active && row.reversed_at ? <p className="text-slate-600">Reversed {formatInstant(row.reversed_at)}{row.reversed_by ? ` by ${row.reversed_by}` : ""}{row.reversal_note ? `: ${row.reversal_note}` : ""}</p> : null}
            {row.active && !row.reversible ? <p className="text-xs text-slate-500">{row.source === "open_case" ? "Reversed by the case closing as a false positive, not here." : "Final: system exclusions of this source cannot be reversed."}</p> : null}
            {row.active && row.reversible && canWrite ? <ReverseControl tenant={tenant} exclusion={row} onDone={onDone} /> : null}
          </li>
        ))}
      </ul>
      <LoadMore hasMore={Boolean(query.hasNextPage)} loading={query.isFetchingNextPage} onClick={() => void query.fetchNextPage()} />
    </div>
  );
}

export function TrainingExclusionsWorkspace({ tenant, capabilities }: { tenant: string; capabilities: string[] }) {
  const canWrite = capabilities.includes("training-exclusions:write");
  const [draft, setDraft] = useState({ objectType: "", objectId: "", source: "" as TrainingExclusionSource | "", active: "true" });
  const [filter, setFilter] = useState<TrainingExclusionFilter>({ active: true });
  const [message, setMessage] = useState<{ text: string; tone: "success" | "warning" } | null>(null);
  const [form, setForm] = useState<"record" | "period" | null>(null);
  const objectIdWithoutType = Boolean(draft.objectId.trim() && !draft.objectType.trim());
  const apply = (event: FormEvent) => {
    event.preventDefault();
    if (objectIdWithoutType) return;
    setFilter({
      objectType: draft.objectType.trim() || undefined,
      objectId: draft.objectType.trim() ? draft.objectId.trim() || undefined : undefined,
      source: draft.source || undefined,
      active: draft.active === "" ? undefined : draft.active === "true",
    });
  };
  const done = (text: string) => { setMessage({ text, tone: "success" }); setForm(null); };
  const listResult = (text: string, tone: "success" | "warning" = "success") => setMessage({ text, tone });
  return (
    <div className="mx-auto w-full max-w-[1280px] space-y-5">
      <header>
        <h1 className="text-[28px] font-semibold tracking-[-0.04em] text-slate-950">Training exclusions</h1>
        <p className="mt-1 text-[13px] text-slate-500">Records and account periods left out of profile rollups (and the statistics and monitors built on them) and of anomaly-model training. Decisions, investigator reviews, screenings and open cases add exclusions automatically; analysts add and reverse their own.</p>
      </header>
      {message ? <Notice tone={message.tone} label="Exclusion result">{message.text}</Notice> : null}
      {canWrite ? (
        <Section title="Add an exclusion" actions={
          <div className="flex gap-2">
            <button type="button" className={form === "record" ? primaryButton : secondaryButton} onClick={() => { setMessage(null); setForm(form === "record" ? null : "record"); }}>Exclude a record</button>
            <button type="button" className={form === "period" ? primaryButton : secondaryButton} onClick={() => { setMessage(null); setForm(form === "period" ? null : "period"); }}>Exclude an account period</button>
          </div>
        }>
          {form === "record" ? <RecordForm tenant={tenant} onDone={done} /> : form === "period" ? <AccountPeriodForm tenant={tenant} onDone={done} /> : <p className="text-sm text-slate-500">Exclude one record, or every record of an account over a period (for example the weeks an account was taken over).</p>}
        </Section>
      ) : null}
      <BackfillSection tenant={tenant} canWrite={canWrite} />
      <Section title="Exclusions" description="Newest first.">
        <form aria-label="Filter exclusions" className="mb-4 flex flex-wrap items-end gap-3" onSubmit={apply}>
          <Field label="Object type"><input aria-label="Filter object type" className={`${inputClass} w-44`} value={draft.objectType} onChange={(event) => setDraft({ ...draft, objectType: event.target.value })} /></Field>
          <Field label="Object id"><input aria-label="Filter object id" className={`${inputClass} w-56`} value={draft.objectId} onChange={(event) => setDraft({ ...draft, objectId: event.target.value })} /></Field>
          <Field label="Source">
            <select aria-label="Filter source" className={`${inputClass} w-52`} value={draft.source} onChange={(event) => setDraft({ ...draft, source: event.target.value as TrainingExclusionSource | "" })}>
              <option value="">Any source</option>
              {TRAINING_EXCLUSION_SOURCES.map((source) => <option key={source} value={source}>{SOURCE_TEXT[source]}</option>)}
            </select>
          </Field>
          <Field label="State">
            <select aria-label="Filter state" className={`${inputClass} w-36`} value={draft.active} onChange={(event) => setDraft({ ...draft, active: event.target.value })}>
              <option value="true">In effect</option><option value="false">Reversed</option><option value="">Any</option>
            </select>
          </Field>
          <button type="submit" className={secondaryButton} disabled={objectIdWithoutType}>Apply filters</button>
          {objectIdWithoutType ? <p className="w-full text-xs font-medium text-red-700">Filtering by object id needs the object type too.</p> : null}
        </form>
        <ExclusionList key={JSON.stringify(filter)} tenant={tenant} filter={filter} canWrite={canWrite} onDone={listResult} />
      </Section>
    </div>
  );
}
