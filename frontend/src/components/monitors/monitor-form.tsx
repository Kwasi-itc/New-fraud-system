"use client";

import { useMemo, useState, type ReactNode } from "react";
import { useRouter } from "next/navigation";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { requestCase, type Inbox } from "@/lib/case-manager-api";
import { DecisionEngineApiError } from "@/lib/decision-engine-api";
import { isVersionConflict, monitorApi, monitorErrorCode, monitorFieldErrors, monitorKeys, type Monitor, type MonitorAggregate, type MonitorDirection, type MonitorGroupBy, type MonitorKind, type MonitorOperator, type MonitorSeverity, type MonitorSources } from "@/lib/monitor-api";
import { AGGREGATE_LABELS, allActivityNote, describeSpec, formatInstant, humanize, POPULATION_OPTIONS, rollupLabel } from "@/lib/monitor-presentation";
import {
  availableAggregates,
  createCommandFromDraft,
  DECISION_OUTCOMES,
  draftFrom,
  draftFromTemplate,
  emptyDraft,
  formFieldForPath,
  withRollup,
  isPartitionedRollup,
  MONITOR_DEFAULTS,
  MONITOR_TEMPLATES,
  newSuppression,
  serverField,
  specFromDraft,
  STEP_MINUTES,
  TITLE_PLACEHOLDERS,
  validateDraft,
  WEEKDAYS,
  withKind,
  withSource,
  type DraftErrors,
  type FilterDraft,
  type MonitorDraft,
  type PartitionMode,
} from "@/lib/monitor-spec";
import { cn } from "@/lib/utils";
import { Backtest } from "./backtest";
import { errorText, FieldError, inputClass, Loading, monitorHref, Notice, primaryButton, secondaryButton, Section, textareaClass, useMonitors, useMonitorSources } from "./shared";

const fieldId = (field: string) => `monitor-field-${field.replace(/[^a-z0-9]+/gi, "-")}`;

function Field({ label, field, errors, hint, children, className }: { label: string; field: string; errors: DraftErrors; hint?: ReactNode; children: ReactNode; className?: string }) {
  return (
    <div className={cn("space-y-1", className)}>
      <label className="block space-y-1">
        <span className="text-[13px] font-medium text-slate-700">{label}</span>
        {children}
      </label>
      {hint ? <p className="text-xs text-slate-500">{hint}</p> : null}
      <FieldError id={fieldId(field)} message={errors[field]} />
    </div>
  );
}

const control = (field: string, errors: DraftErrors) => ({ "aria-invalid": Boolean(errors[field]) || undefined, "aria-describedby": errors[field] ? fieldId(field) : undefined });

function FilterEditor({ label, value, onChange, sourceType, partitionField, allowUnusual, errors, field }: {
  label: string; value: FilterDraft; onChange: (value: FilterDraft) => void; sourceType: MonitorDraft["sourceType"]; partitionField?: string; allowUnusual: boolean; errors: DraftErrors; field: string;
}) {
  if (sourceType === "decision_counts") {
    return (
      <fieldset className="space-y-3 rounded-xl border border-slate-200 p-4">
        <legend className="px-1 text-[13px] font-semibold text-slate-700">{label}</legend>
        <Field label="Scenario ids (optional)" field={field} errors={errors} hint="One per line; at most 50. Leave empty for every scenario.">
          <textarea aria-label={`${label} scenario ids`} rows={2} className={textareaClass} value={value.scenarioIds} onChange={(event) => onChange({ ...value, scenarioIds: event.target.value })} {...control(field, errors)} />
        </Field>
        <div className="flex flex-wrap gap-3 text-[13px]" role="group" aria-label={`${label} outcomes`}>
          {DECISION_OUTCOMES.map((outcome) => (
            <label key={outcome} className="flex items-center gap-1.5"><input type="checkbox" checked={value.outcomes.includes(outcome)} onChange={(event) => onChange({ ...value, outcomes: event.target.checked ? [...value.outcomes, outcome] : value.outcomes.filter((o) => o !== outcome) })} />{humanize(outcome)}</label>
          ))}
        </div>
        <p className="text-xs text-slate-500">No outcome selected counts every outcome.</p>
      </fieldset>
    );
  }
  if (!partitionField) return <p className="text-xs text-slate-500">{label}: the rollup has no partition field, so every row counts.</p>;
  return (
    <fieldset className="space-y-3 rounded-xl border border-slate-200 p-4">
      <legend className="px-1 text-[13px] font-semibold text-slate-700">{label}</legend>
      <Field label={`Which ${partitionField} values`} field={field} errors={errors}>
        <select aria-label={`${label} partition mode`} className={inputClass} value={value.partitionMode} onChange={(event) => onChange({ ...value, partitionMode: event.target.value as PartitionMode })} {...control(field, errors)}>
          <option value="all">All values</option>
          <option value="in">Only the listed values</option>
          <option value="not_in">All except the listed values</option>
          {allowUnusual ? <option value="unusual">Values unusual for the group</option> : null}
        </select>
      </Field>
      {value.partitionMode === "in" || value.partitionMode === "not_in" ? (
        <label className="block space-y-1"><span className="text-[13px] font-medium text-slate-700">Values (one per line, at most 200)</span>
          <textarea aria-label={`${label} partition values`} rows={3} className={textareaClass} value={value.partitionValues} onChange={(event) => onChange({ ...value, partitionValues: event.target.value })} />
        </label>
      ) : null}
      {value.partitionMode === "unusual" ? (
        <div className="grid gap-3 md:grid-cols-3">
          <label className="block space-y-1"><span className="text-[13px] font-medium text-slate-700">Look-back days (7–60)</span><input aria-label="Unusual look-back days" inputMode="numeric" className={inputClass} value={value.lookbackDays} onChange={(event) => onChange({ ...value, lookbackDays: event.target.value })} /></label>
          <label className="block space-y-1"><span className="text-[13px] font-medium text-slate-700">Usual share at most (0–0.5)</span><input aria-label="Unusual maximum share" inputMode="decimal" className={inputClass} value={value.maxShare} onChange={(event) => onChange({ ...value, maxShare: event.target.value })} /></label>
          <label className="block space-y-1"><span className="text-[13px] font-medium text-slate-700">Minimum baseline rows</span><input aria-label="Unusual minimum baseline rows" inputMode="numeric" className={inputClass} value={value.minBaselineRows} onChange={(event) => onChange({ ...value, minBaselineRows: event.target.value })} /></label>
          <p className="text-xs text-slate-500 md:col-span-3">Per group, values whose share of the group&apos;s rows over the previous look-back days is at most the usual share (default {MONITOR_DEFAULTS.unusualLookbackDays} days, {MONITOR_DEFAULTS.unusualMaxShare}, {MONITOR_DEFAULTS.unusualMinBaselineRows} rows). Groups with fewer baseline rows are not evaluable.</p>
        </div>
      ) : null}
    </fieldset>
  );
}

/** Field errors keyed by form field, plus the errors no field shows. */
type ServerError = { fields: DraftErrors; general: string[] };

/** Save-time case-route errors, in the words of the inbox picker. */
const INBOX_ERRORS: Record<string, string> = {
  not_found: "This inbox does not exist in this workspace. Choose another inbox.",
  inactive: "This inbox is not active. Choose an active inbox or ask an administrator to reactivate it.",
  forbidden: "You are not a member of this inbox, so you cannot route cases to it. Choose an inbox you belong to.",
};

function serverErrorOf(error: unknown): ServerError {
  const message = errorText(error);
  const code = monitorErrorCode(error);
  if (code === "name_taken") return { fields: { name: message }, general: [] };
  if (!(error instanceof DecisionEngineApiError) || error.status !== 400) return { fields: {}, general: [message] };
  const structured = monitorFieldErrors(error);
  if (structured.length === 0) {
    const field = serverField(message);
    return field ? { fields: { [field]: message }, general: [] } : { fields: {}, general: [message] };
  }
  const result: ServerError = { fields: {}, general: [] };
  for (const item of structured) {
    const field = formFieldForPath(item.path);
    const text = field === "case.inbox_id" && INBOX_ERRORS[item.code] ? INBOX_ERRORS[item.code] : item.message;
    if (!field) result.general.push(item.path ? `${item.path.replace(/^spec\./, "")}: ${text}` : text);
    else result.fields[field] = result.fields[field] ? `${result.fields[field]} ${text}` : text;
  }
  return result;
}

export function MonitorForm({ monitor, onConflict }: { monitor?: Monitor; onConflict?: () => void }) {
  const { tenant } = useMonitors();
  const router = useRouter();
  const queryClient = useQueryClient();
  const sources = useMonitorSources();
  const inboxes = useQuery({ queryKey: ["cases", tenant, "inboxes"], queryFn: () => requestCase<{ inboxes: Inbox[] }>(tenant, "inboxes"), enabled: Boolean(tenant) });
  const [draft, setDraftState] = useState<MonitorDraft>(() => (monitor ? draftFrom(monitor) : emptyDraft()));
  const [touched, setTouched] = useState(false);
  const [serverError, setServerError] = useState<ServerError | null>(null);
  const [template, setTemplate] = useState("");
  const setDraft = (next: MonitorDraft) => { setDraftState(next); setServerError(null); };
  const errors = useMemo(() => validateDraft(draft, sources.data), [draft, sources.data]);
  const valid = Object.keys(errors).length === 0;
  const shownErrors: DraftErrors = { ...(touched ? errors : {}), ...(serverError?.fields ?? {}) };
  const rollup = sources.data?.rollups.find((item) => item.definition_id === draft.rollupId);
  const save = useMutation({
    mutationFn: () => {
      const command = createCommandFromDraft(draft);
      if (!monitor) return monitorApi.create(tenant, command);
      const { enabled: _enabled, ...rest } = command;
      void _enabled;
      return monitorApi.update(tenant, monitor.id, { ...rest, description: draft.description.trim(), expected_version: monitor.version });
    },
    onSuccess: async (saved) => {
      queryClient.setQueryData(monitorKeys.monitor(tenant, saved.id), saved);
      await queryClient.invalidateQueries({ queryKey: monitorKeys.all(tenant) });
      router.push(monitorHref(saved.id));
    },
    onError: (error) => {
      if (isVersionConflict(error) && onConflict) { onConflict(); return; }
      setServerError(serverErrorOf(error));
    },
  });

  const submit = () => {
    setTouched(true);
    if (valid) save.mutate();
  };

  const groupOptions: Array<{ value: MonitorGroupBy; label: string }> = draft.sourceType === "rollup"
    ? [{ value: "group", label: rollup?.group_field ? `Each ${rollup.group_field} separately` : "Each group separately" }, { value: "none", label: "Tenant-wide (one series)" }]
    : [{ value: "none", label: "Tenant-wide (one series)" }, { value: "scenario", label: "Each scenario separately" }];
  const aggregates = availableAggregates(draft, rollup);
  const rollups = sources.data?.rollups ?? [];
  const decisionCoverage = sources.data?.decision_counts;
  const fieldMessages = Object.values(serverError?.fields ?? {});
  const preview = valid ? describeSpec(specFromDraft(draft), sources.data as MonitorSources | undefined) : null;

  if (sources.isPending) return <Loading>Loading monitor sources…</Loading>;
  if (sources.isError) return <Notice tone="error">Monitor sources could not be loaded: {errorText(sources.error)}</Notice>;

  return (
    <div className="space-y-5">
      <form aria-label={monitor ? "Edit monitor" : "New monitor"} noValidate className="space-y-5" onSubmit={(event) => { event.preventDefault(); submit(); }}>
        {!monitor ? (
          <Section title="Start from an example" description="Shapes of the documented catalogue monitors with neutral names. Pick your own rollup definition and replace the partition values with your data's.">
            <div className="flex flex-wrap items-end gap-3">
              <label className="block min-w-[280px] flex-1 space-y-1"><span className="text-[13px] font-medium text-slate-700">Example</span>
                <select aria-label="Example monitor" className={inputClass} value={template} onChange={(event) => setTemplate(event.target.value)}>
                  <option value="">Choose an example</option>
                  {MONITOR_TEMPLATES.map((item) => <option key={item.id} value={item.id}>{item.label}</option>)}
                </select>
              </label>
              <button type="button" className={secondaryButton} disabled={!template} onClick={() => { const chosen = MONITOR_TEMPLATES.find((item) => item.id === template); if (chosen) setDraft(draftFromTemplate(chosen, draft)); }}>Use example</button>
            </div>
            {template ? <p className="mt-2 text-xs text-slate-600">{MONITOR_TEMPLATES.find((item) => item.id === template)?.summary}</p> : null}
          </Section>
        ) : null}

        <Section title="Monitor">
          <div className="grid gap-3 md:grid-cols-2">
            <Field label="Name" field="name" errors={shownErrors} hint="Lowercase letters, digits and underscores; unique among active monitors.">
              <input aria-label="Monitor name" className={inputClass} value={draft.name} onChange={(event) => setDraft({ ...draft, name: event.target.value })} {...control("name", shownErrors)} />
            </Field>
            <Field label="Severity" field="severity" errors={shownErrors}>
              <select aria-label="Monitor severity" className={inputClass} value={draft.severity} onChange={(event) => setDraft({ ...draft, severity: event.target.value as MonitorSeverity })}>
                {(["low", "medium", "high", "critical"] as MonitorSeverity[]).map((value) => <option key={value} value={value}>{humanize(value)}</option>)}
              </select>
            </Field>
            <Field label="Description" field="description" errors={shownErrors} className="md:col-span-2">
              <textarea aria-label="Monitor description" rows={2} className={textareaClass} value={draft.description} onChange={(event) => setDraft({ ...draft, description: event.target.value })} {...control("description", shownErrors)} />
            </Field>
            {!monitor ? (
              <label className="flex items-center gap-2 text-[13px] text-slate-700 md:col-span-2"><input type="checkbox" checked={draft.enabled} onChange={(event) => setDraft({ ...draft, enabled: event.target.checked })} /> Start enabled (evaluates windows ending after creation; use dry-run for history)</label>
            ) : null}
          </div>
        </Section>

        <Section title="Source and measure" description="Sources and their fields come from the tenant's monitor sources.">
          <div className="space-y-4">
            <fieldset className="flex flex-wrap gap-4 text-[13px]">
              <legend className="sr-only">Source type</legend>
              <label className="flex items-center gap-1.5"><input type="radio" name="source-type" checked={draft.sourceType === "rollup"} onChange={() => setDraft(withSource(draft, "rollup"))} /> Ingestion rollup ({rollups.length})</label>
              <label className="flex items-center gap-1.5"><input type="radio" name="source-type" checked={draft.sourceType === "decision_counts"} onChange={() => setDraft(withSource(draft, "decision_counts"))} /> Decision counts</label>
            </fieldset>
            {draft.sourceType === "rollup" ? (
              <Field label="Rollup definition" field="source" errors={shownErrors} hint={rollup ? `Group field ${rollup.group_field || "—"} · partition field ${rollup.partition_field || "none"} · value ${rollup.value_type === "lookup_count" ? "lookup counts only (sum and mean are not available)" : rollup.value_field ? `${rollup.value_field} (${rollup.value_type})` : "none"} · ${rollup.purpose ?? ""}${rollup.purpose === "profile" ? " (training exclusions apply to its baseline; choose below which activity to count)" : rollup.purpose === "aggregate" ? " (excludes nothing, so both choices below count the same rows)" : ""}` : undefined}>
                <select aria-label="Rollup definition" className={inputClass} value={draft.rollupId} onChange={(event) => setDraft(withRollup(draft, event.target.value, rollups.find((item) => item.definition_id === event.target.value)))} {...control("source", shownErrors)}>
                  <option value="">{rollups.length ? "Choose a rollup definition" : "No rollup definitions exist for this tenant"}</option>
                  {rollups.map((item) => <option key={item.definition_id} value={item.definition_id}>{rollupLabel(item)}{item.definition_status && item.definition_status !== "ready" ? ` (${item.definition_status})` : ""}</option>)}
                </select>
              </Field>
            ) : (
              <p className="text-xs text-slate-600">{decisionCoverage ? `Decision counts cover ${formatInstant(decisionCoverage.coverage_start)} to ${formatInstant(decisionCoverage.complete_through)}.` : "Decision counts are not aggregated yet. Saving the first decision-count monitor starts the aggregation (with a backfill); until then dry-runs find no evaluable window."}</p>
            )}
            {draft.sourceType === "rollup" ? (
              <fieldset className="space-y-2" aria-describedby={shownErrors["source.population"] ? fieldId("source.population") : undefined}>
                <legend className="text-[13px] font-medium text-slate-700">Which activity to count</legend>
                {POPULATION_OPTIONS.map((option) => (
                  <label key={option.value} className="flex items-start gap-2 text-[13px] text-slate-700">
                    <input type="radio" name="population" className="mt-0.5" checked={draft.population === option.value} onChange={() => setDraft({ ...draft, population: option.value })} />
                    <span><span className="font-medium">{option.label}</span><span className="block text-xs text-slate-500">{option.text}</span></span>
                  </label>
                ))}
                {draft.population === "" ? <p className="text-xs text-slate-500">Not set (baseline-eligible): saving without a choice keeps the stored setting.</p> : null}
                {draft.population === "all_activity" && allActivityNote(rollup) ? <p role="note" aria-label="All-activity availability" className="text-xs text-amber-800">{allActivityNote(rollup)}</p> : null}
                <FieldError id={fieldId("source.population")} message={shownErrors["source.population"]} />
              </fieldset>
            ) : null}
            {rollup && rollup.definition_status && rollup.definition_status !== "ready" ? <Notice tone="warning">This rollup definition is {rollup.definition_status}. Monitors evaluate only while it is ready.</Notice> : null}
            <div className="grid gap-3 md:grid-cols-2">
              <Field label="Grouping" field="group_by" errors={shownErrors}>
                <select aria-label="Grouping" className={inputClass} value={draft.groupBy} onChange={(event) => { const groupBy = event.target.value as MonitorGroupBy; setDraft({ ...draft, groupBy, aggregate: draft.aggregate === "distinct_groups" && groupBy !== "none" ? "count" : draft.aggregate }); }}>
                  {groupOptions.map((option) => <option key={option.value} value={option.value}>{option.label}</option>)}
                </select>
              </Field>
              <Field label="Metric" field="metric.aggregate" errors={shownErrors}>
                <select aria-label="Metric" className={inputClass} value={draft.aggregate} onChange={(event) => setDraft({ ...draft, aggregate: event.target.value as MonitorAggregate })} {...control("metric.aggregate", shownErrors)}>
                  {aggregates.includes(draft.aggregate) ? null : <option value={draft.aggregate}>{AGGREGATE_LABELS[draft.aggregate]} (not available for this source)</option>}
                  {aggregates.map((value) => <option key={value} value={value}>{AGGREGATE_LABELS[value]}</option>)}
                </select>
              </Field>
              {draft.aggregate === "distinct_groups" ? (
                <Field label="Minimum matching rows per group" field="metric.min_group_count" errors={shownErrors} hint="A group counts when its filtered rows reach this number (default 1).">
                  <input aria-label="Minimum group count" inputMode="numeric" className={inputClass} value={draft.minGroupCount} onChange={(event) => setDraft({ ...draft, minGroupCount: event.target.value })} {...control("metric.min_group_count", shownErrors)} />
                </Field>
              ) : null}
            </div>
            <FilterEditor label="Filter" value={draft.filter} onChange={(filter) => setDraft({ ...draft, filter })} sourceType={draft.sourceType} partitionField={rollup?.partition_field} allowUnusual errors={shownErrors} field="metric.filter" />
            {draft.kind === "threshold" ? (
              <div className="space-y-3">
                <label className="flex items-center gap-2 text-[13px] text-slate-700"><input type="checkbox" checked={draft.ratio} onChange={(event) => setDraft({ ...draft, ratio: event.target.checked })} /> Divide by a denominator (ratio)</label>
                {draft.ratio ? (
                  <div className="space-y-3 pl-6">
                    <FilterEditor label="Denominator" value={draft.denominator} onChange={(denominator) => setDraft({ ...draft, denominator })} sourceType={draft.sourceType} partitionField={rollup?.partition_field} allowUnusual={false} errors={shownErrors} field="metric.ratio" />
                    {!isPartitionedRollup(rollup) && draft.sourceType === "rollup" ? <FieldError id={fieldId("metric.ratio")} message={shownErrors["metric.ratio"]} /> : null}
                    <Field label="Minimum denominator" field="metric.ratio.min" errors={shownErrors} hint="Windows with a smaller denominator are not evaluated.">
                      <input aria-label="Minimum denominator" inputMode="decimal" className={cn(inputClass, "max-w-xs")} value={draft.minDenominator} onChange={(event) => setDraft({ ...draft, minDenominator: event.target.value })} />
                    </Field>
                  </div>
                ) : null}
              </div>
            ) : null}
          </div>
        </Section>

        <Section title="Window and test">
          <div className="space-y-4">
            <fieldset className="flex flex-wrap gap-4 text-[13px]">
              <legend className="sr-only">Test</legend>
              <label className="flex items-center gap-1.5"><input type="radio" name="kind" checked={draft.kind === "threshold"} onChange={() => setDraft(withKind(draft, "threshold" as MonitorKind))} /> Threshold test</label>
              <label className="flex items-center gap-1.5"><input type="radio" name="kind" checked={draft.kind === "change_point"} onChange={() => setDraft(withKind(draft, "change_point" as MonitorKind))} /> Change-point test (seasonal)</label>
            </fieldset>
            <div className="grid gap-3 md:grid-cols-3">
              <Field label="Window (minutes)" field="window.minutes" errors={shownErrors} hint={draft.kind === "change_point" ? "Change-point windows are one hour." : "A multiple of 15, up to 1440."}>
                <input aria-label="Window minutes" type="number" step={15} min={15} max={1440} className={inputClass} value={draft.windowMinutes} disabled={draft.kind === "change_point"} onChange={(event) => setDraft({ ...draft, windowMinutes: event.target.value })} {...control("window.minutes", shownErrors)} />
              </Field>
              <Field label="Evaluate every" field="window.step_minutes" errors={shownErrors} hint="Windows end on this grid (UTC).">
                <select aria-label="Step minutes" className={inputClass} value={draft.stepMinutes} disabled={draft.kind === "change_point"} onChange={(event) => setDraft({ ...draft, stepMinutes: event.target.value })} {...control("window.step_minutes", shownErrors)}>
                  {STEP_MINUTES.map((value) => <option key={value} value={String(value)}>{value} minutes</option>)}
                </select>
              </Field>
              <Field label="Settle delay (seconds)" field="window.settle_seconds" errors={shownErrors} hint={`Wait for late data: ${MONITOR_DEFAULTS.minSettleSeconds}–${MONITOR_DEFAULTS.maxSettleSeconds} seconds (default ${MONITOR_DEFAULTS.settleSeconds}).`}>
                <input aria-label="Settle seconds" inputMode="numeric" className={inputClass} value={draft.settleSeconds} onChange={(event) => setDraft({ ...draft, settleSeconds: event.target.value })} {...control("window.settle_seconds", shownErrors)} />
              </Field>
            </div>
            {draft.kind === "threshold" ? (
              <div className="grid gap-3 md:grid-cols-[160px_minmax(0,1fr)]">
                <Field label="Fires when the value is" field="threshold.operator" errors={shownErrors}>
                  <select aria-label="Threshold operator" className={inputClass} value={draft.operator} onChange={(event) => setDraft({ ...draft, operator: event.target.value as MonitorOperator })}>
                    <option value=">">&gt; above</option><option value=">=">≥ at least</option><option value="<">&lt; below</option><option value="<=">≤ at most</option>
                  </select>
                </Field>
                <Field label="Threshold" field="threshold.value" errors={shownErrors}>
                  <input aria-label="Threshold value" inputMode="decimal" className={inputClass} value={draft.thresholdValue} onChange={(event) => setDraft({ ...draft, thresholdValue: event.target.value })} {...control("threshold.value", shownErrors)} />
                </Field>
              </div>
            ) : (
              <div className="space-y-2">
                <p className="text-xs text-slate-600">Robust z-score against the same hour of the week: z = (value − median) / max(1.4826 × MAD, floor). Counts use a Poisson floor √max(median, 1); other metrics use the scale floor fraction × |median|. Breached weeks are left out of later baselines.</p>
                <div className="grid gap-3 md:grid-cols-3">
                  <Field label="Baseline weeks (4–12)" field="change_point.baseline_weeks" errors={shownErrors} hint={`Default ${MONITOR_DEFAULTS.baselineWeeks}.`}><input aria-label="Baseline weeks" inputMode="numeric" className={inputClass} value={draft.baselineWeeks} onChange={(event) => setDraft({ ...draft, baselineWeeks: event.target.value })} {...control("change_point.baseline_weeks", shownErrors)} /></Field>
                  <Field label="Minimum baseline points" field="change_point.min_baseline_points" errors={shownErrors} hint={`From 3 to the baseline weeks; default ${MONITOR_DEFAULTS.minBaselinePoints}.`}><input aria-label="Minimum baseline points" inputMode="numeric" className={inputClass} value={draft.minBaselinePoints} onChange={(event) => setDraft({ ...draft, minBaselinePoints: event.target.value })} {...control("change_point.min_baseline_points", shownErrors)} /></Field>
                  <Field label="z threshold (2–20)" field="change_point.z_threshold" errors={shownErrors} hint={`Default ${MONITOR_DEFAULTS.zThreshold}.`}><input aria-label="z threshold" inputMode="decimal" className={inputClass} value={draft.zThreshold} onChange={(event) => setDraft({ ...draft, zThreshold: event.target.value })} {...control("change_point.z_threshold", shownErrors)} /></Field>
                  <Field label="Direction" field="change_point.direction" errors={shownErrors}>
                    <select aria-label="Direction" className={inputClass} value={draft.direction} onChange={(event) => setDraft({ ...draft, direction: event.target.value as MonitorDirection })}><option value="up">Rises (default)</option><option value="down">Falls</option><option value="both">Rises or falls</option></select>
                  </Field>
                  <Field label="Minimum observed" field="change_point.min_observed" errors={shownErrors} hint="Ignore windows below this value (default 0)."><input aria-label="Minimum observed" inputMode="decimal" className={inputClass} value={draft.minObserved} onChange={(event) => setDraft({ ...draft, minObserved: event.target.value })} {...control("change_point.min_observed", shownErrors)} /></Field>
                  <Field label="Minimum absolute change" field="change_point.min_abs_change" errors={shownErrors} hint="Ignore smaller differences from the median (default 0)."><input aria-label="Minimum absolute change" inputMode="decimal" className={inputClass} value={draft.minAbsChange} onChange={(event) => setDraft({ ...draft, minAbsChange: event.target.value })} {...control("change_point.min_abs_change", shownErrors)} /></Field>
                  <Field label="Scale floor fraction (0–1)" field="change_point.scale_floor_fraction" errors={shownErrors} hint={`Non-count metrics only; default ${MONITOR_DEFAULTS.scaleFloorFraction}.`}><input aria-label="Scale floor fraction" inputMode="decimal" className={inputClass} value={draft.scaleFloorFraction} onChange={(event) => setDraft({ ...draft, scaleFloorFraction: event.target.value })} {...control("change_point.scale_floor_fraction", shownErrors)} /></Field>
                </div>
              </div>
            )}
          </div>
        </Section>

        <Section title="Signals" description="When signals open, update and resolve.">
          <div className="space-y-4">
            <div className="grid gap-3 md:grid-cols-3">
              <Field label="Breaching windows to open (1–12)" field="confirmation.consecutive_windows" errors={shownErrors} hint={`Default ${MONITOR_DEFAULTS.thresholdConsecutive} for thresholds, ${MONITOR_DEFAULTS.changePointConsecutive} for change points.`}><input aria-label="Consecutive windows" inputMode="numeric" className={inputClass} value={draft.consecutiveWindows} onChange={(event) => setDraft({ ...draft, consecutiveWindows: event.target.value })} {...control("confirmation.consecutive_windows", shownErrors)} /></Field>
              <Field label="Normal windows to resolve (1–96)" field="confirmation.resolve_after_windows" errors={shownErrors} hint={`Default ${MONITOR_DEFAULTS.resolveAfter}. The case gets a note; it is never closed automatically.`}><input aria-label="Resolve after windows" inputMode="numeric" className={inputClass} value={draft.resolveAfterWindows} onChange={(event) => setDraft({ ...draft, resolveAfterWindows: event.target.value })} {...control("confirmation.resolve_after_windows", shownErrors)} /></Field>
              <Field label="Case update cool-down (minutes)" field="confirmation.update_cooldown_minutes" errors={shownErrors} hint="0–1440, in window time (default 0)."><input aria-label="Update cooldown minutes" inputMode="numeric" className={inputClass} value={draft.cooldownMinutes} onChange={(event) => setDraft({ ...draft, cooldownMinutes: event.target.value })} {...control("confirmation.update_cooldown_minutes", shownErrors)} /></Field>
              <Field label="Max groups per window" field="max_groups" errors={shownErrors} hint={`Default ${MONITOR_DEFAULTS.maxGroups.toLocaleString("en-GB")}, at most ${MONITOR_DEFAULTS.maxGroupsLimit.toLocaleString("en-GB")}. Beyond it a window is truncated and an operational signal opens.`}><input aria-label="Max groups" inputMode="numeric" className={inputClass} value={draft.maxGroups} onChange={(event) => setDraft({ ...draft, maxGroups: event.target.value })} {...control("max_groups", shownErrors)} /></Field>
            </div>
            <fieldset className="space-y-2">
              <legend className="text-[13px] font-semibold text-slate-700">Suppression windows (UTC)</legend>
              <p className="text-xs text-slate-500">Weekly periods, such as a declared change window, when windows are recorded but signals neither open, update nor resolve. An end before the start wraps past midnight. Times are on 15-minute boundaries.</p>
              <FieldError id={fieldId("suppression_windows")} message={shownErrors.suppression_windows} />
              {draft.suppression.map((window, index) => {
                const key = `suppression_windows.${index}`;
                const update = (patch: Partial<typeof window>) => setDraft({ ...draft, suppression: draft.suppression.map((item) => (item.key === window.key ? { ...item, ...patch } : item)) });
                return (
                  <div key={window.key} className="space-y-2 rounded-xl border border-slate-200 p-3" role="group" aria-label={`Suppression window ${index + 1}`}>
                    <div className="flex flex-wrap gap-3 text-[13px]">
                      {WEEKDAYS.map((day) => <label key={day} className="flex items-center gap-1"><input type="checkbox" aria-label={`Suppression window ${index + 1} ${day}`} checked={window.days.includes(day)} onChange={(event) => update({ days: event.target.checked ? [...window.days, day] : window.days.filter((d) => d !== day) })} />{humanize(day)}</label>)}
                    </div>
                    <div className="flex flex-wrap items-end gap-3">
                      <label className="block space-y-1"><span className="text-[12px] text-slate-600">Start</span><input aria-label={`Suppression window ${index + 1} start`} type="time" step={900} className={cn(inputClass, "w-32")} value={window.start} onChange={(event) => update({ start: event.target.value })} /></label>
                      <label className="block space-y-1"><span className="text-[12px] text-slate-600">End</span><input aria-label={`Suppression window ${index + 1} end`} type="time" step={900} className={cn(inputClass, "w-32")} value={window.end} onChange={(event) => update({ end: event.target.value })} /></label>
                      <button type="button" className={cn(secondaryButton, "h-10")} onClick={() => setDraft({ ...draft, suppression: draft.suppression.filter((item) => item.key !== window.key) })}>Remove</button>
                    </div>
                    <FieldError id={fieldId(key)} message={shownErrors[key]} />
                  </div>
                );
              })}
              <button type="button" className={cn(secondaryButton, "h-9 text-[13px]")} disabled={draft.suppression.length >= 20} onClick={() => setDraft({ ...draft, suppression: [...draft.suppression, newSuppression()] })}>Add suppression window</button>
            </fieldset>
          </div>
        </Section>

        <Section title="Case route" description="Optional. Detection signals open or update one case per monitor and group.">
          <div className="space-y-3">
            <label className="flex items-center gap-2 text-[13px] text-slate-700"><input type="checkbox" checked={draft.routeCase} onChange={(event) => setDraft({ ...draft, routeCase: event.target.checked })} /> Open cases for detection signals</label>
            {draft.routeCase ? (
              <div className="grid gap-3 md:grid-cols-2">
                <Field label="Inbox" field="case.inbox_id" errors={shownErrors} hint="Case management checks the inbox when it receives a signal; an inactive inbox shows up as a case delivery failure.">
                  <select aria-label="Case inbox" className={inputClass} value={draft.inboxId} onChange={(event) => setDraft({ ...draft, inboxId: event.target.value })} {...control("case.inbox_id", shownErrors)}>
                    <option value="">{inboxes.isPending ? "Loading inboxes…" : "Choose an inbox"}</option>
                    {draft.inboxId && !inboxes.data?.inboxes.some((inbox) => inbox.id === draft.inboxId) ? <option value={draft.inboxId}>Inbox {draft.inboxId.slice(0, 8)} (not in your inbox list)</option> : null}
                    {(inboxes.data?.inboxes ?? []).filter((inbox) => inbox.status === "active" || inbox.id === draft.inboxId).map((inbox) => <option key={inbox.id} value={inbox.id}>{inbox.name}{inbox.status !== "active" ? " (inactive)" : ""}</option>)}
                  </select>
                </Field>
                <Field label="Case title template" field="case.title_template" errors={shownErrors} hint={`Placeholders ${TITLE_PLACEHOLDERS.map((p) => `{${p}}`).join(", ")}. Empty uses "${MONITOR_DEFAULTS.titleTemplate}".`}>
                  <input aria-label="Case title template" className={inputClass} maxLength={200} placeholder={MONITOR_DEFAULTS.titleTemplate} value={draft.titleTemplate} onChange={(event) => setDraft({ ...draft, titleTemplate: event.target.value })} {...control("case.title_template", shownErrors)} />
                </Field>
                {inboxes.isError ? <div className="md:col-span-2"><Notice tone="warning">Inboxes could not be loaded: {errorText(inboxes.error)}</Notice></div> : null}
              </div>
            ) : null}
          </div>
        </Section>

        {preview ? (
          <Section title="In plain language">
            <ul aria-label="Monitor summary" className="list-disc space-y-1 pl-5 text-[13px] text-slate-700">{preview.map((line) => <li key={line}>{line}</li>)}</ul>
          </Section>
        ) : null}

        {touched && !valid ? <Notice tone="error" label="Form errors">Fix the highlighted fields before saving.</Notice> : null}
        {serverError?.general.length || fieldMessages.length ? (
          <Notice tone="error" label="Save failed">
            {fieldMessages.length ? `The engine rejected the monitor: ${fieldMessages.join(" ")}` : null}
            {serverError?.general.length ? <>{fieldMessages.length ? " " : null}{serverError.general.join(" ")}</> : null}
          </Notice>
        ) : null}
        <div className="flex flex-wrap gap-2">
          <button type="submit" className={primaryButton} disabled={save.isPending}>{save.isPending ? "Saving…" : monitor ? "Save changes" : "Create monitor"}</button>
          <button type="button" className={secondaryButton} onClick={() => router.push(monitor ? monitorHref(monitor.id) : "/monitors")}>Cancel</button>
        </div>
        {monitor ? <p className="text-xs text-slate-500">Saving a changed definition resolves this monitor&apos;s open detection signals (linked cases get a note) and resets breach streaks; evaluation continues from the last evaluated window.</p> : null}
      </form>

      <Section title={monitor ? "Replay this definition" : "Dry-run"} description="Backtest the definition above before saving it.">
        <Backtest
          target={monitor ? { mode: "replay", monitorId: monitor.id, spec: valid ? specFromDraft(draft) : null, savedSpec: monitor.spec } : { mode: "dry-run", spec: valid ? specFromDraft(draft) : null }}
          invalidReason={valid ? undefined : "Complete the definition above to run a backtest."}
        />
      </Section>
    </div>
  );
}
