"use client";

import Link from "next/link";
import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { anomalyApi, anomalyKeys, type AnomalyTrainingSettingsConflict, type AnomalyTrainingSettingsView } from "@/lib/anomaly-api";
import { DecisionEngineApiError, type JSONValue } from "@/lib/decision-engine-api";
import { formatInstant } from "@/lib/anomaly-presentation";
import { errorText, featureSetHref, inputClass, isConflict, Loading, Notice, primaryButton, secondaryButton, useModels } from "./shared";

// Every setting of AnomalyTrainingSettings (openapi.yaml). Ranges are enforced
// by the engine on the effective settings; the form only checks the input type.
type Kind = "integer" | "number" | "boolean" | "numbers";
const SETTINGS: Array<{ path: string; label: string; kind: Kind; help: string }> = [
  { path: "schedule.interval_hours", label: "Minimum hours between training requests", kind: "integer", help: "1–720. A candidate still shadowing also blocks the next request." },
  { path: "training.window_days", label: "Training window (days)", kind: "integer", help: "1–3650, ending at request time." },
  { path: "training.min_rows", label: "Minimum logged vectors", kind: "integer", help: "16–100,000,000 in the window before a request is created." },
  { path: "training.max_rows", label: "Maximum training rows", kind: "integer", help: "At least the minimum; the trainer samples down to it." },
  { path: "training.lease_seconds", label: "Trainer lease (seconds)", kind: "integer", help: "60–86400." },
  { path: "training.max_attempts", label: "Claims before failing", kind: "integer", help: "1–10." },
  { path: "algorithm.n_estimators", label: "Trees", kind: "integer", help: "At most 1000." },
  { path: "algorithm.max_samples", label: "Samples per tree", kind: "integer", help: "2–4096." },
  { path: "algorithm.max_features", label: "Share of features per tree", kind: "number", help: "Above 0, at most 1." },
  { path: "algorithm.bootstrap", label: "Bootstrap sampling", kind: "boolean", help: "Sample rows with replacement." },
  { path: "algorithm.random_seed", label: "Random seed", kind: "integer", help: "Leave inherited for the trainer to choose and record one." },
  { path: "algorithm.calibration_points", label: "Calibration points", kind: "integer", help: "At least 2." },
  { path: "algorithm.parity_vectors", label: "Parity vectors", kind: "integer", help: "At least 1." },
  { path: "shadow.min_samples", label: "Shadow scores needed", kind: "integer", help: "50–1,000,000 usable scores for the gate." },
  { path: "shadow.min_hours", label: "Minimum shadow hours", kind: "integer", help: "0–720." },
  { path: "shadow.max_hours", label: "Maximum shadow hours", kind: "integer", help: "1–2160; the gate decides at the latest after this." },
  { path: "shadow.max_gate_sample", label: "Gate sample size", kind: "integer", help: "At most 100,000 newest shadow scores." },
  { path: "gate.min_rank_correlation", label: "Minimum rank correlation", kind: "number", help: "0–1; below is material." },
  { path: "gate.top_fraction", label: "Top-set fraction", kind: "number", help: "0.001–0.5." },
  { path: "gate.min_top_overlap", label: "Minimum top-set overlap", kind: "number", help: "0–1; below is material." },
  { path: "gate.max_alert_rate_abs_change", label: "Maximum absolute alert-rate change", kind: "number", help: "0–1; above is material." },
  { path: "gate.max_alert_rate_rel_change", label: "Maximum relative alert-rate change", kind: "number", help: "0–100; tested when either model has at least 10 alerts." },
  { path: "gate.fallback_score_cutoffs", label: "Fallback score cut-offs", kind: "numbers", help: "1–10 scores from 0 to 100, comma separated; used when no live rule compares the alias with a constant. Replaces the whole list." },
  { path: "promotion.stale_model_age_hours", label: "Stale model age (hours)", kind: "integer", help: "1–8760; an older active model lets a not-material candidate ask for approval." },
];

type JSONObject = { [key: string]: JSONValue };

function read(document: unknown, path: string): JSONValue | undefined {
  let current: unknown = document;
  for (const part of path.split(".")) {
    if (!current || typeof current !== "object" || Array.isArray(current)) return undefined;
    current = (current as JSONObject)[part];
  }
  return current as JSONValue | undefined;
}

function show(value: JSONValue | undefined) {
  if (value === undefined) return "—";
  if (value === null) return "trainer chooses";
  if (Array.isArray(value)) return value.join(", ");
  return String(value);
}

function toInput(value: JSONValue | undefined) {
  if (value === undefined || value === null) return "";
  return Array.isArray(value) ? value.join(", ") : String(value);
}

function parse(kind: Kind, text: string): { value?: JSONValue; error?: string } {
  const trimmed = text.trim();
  if (kind === "boolean") return trimmed === "true" ? { value: true } : trimmed === "false" ? { value: false } : { error: "Choose true or false." };
  if (kind === "numbers") {
    const parts = trimmed.split(",").map((part) => part.trim()).filter(Boolean);
    const numbers = parts.map(Number);
    if (parts.length === 0 || numbers.some((value) => !Number.isFinite(value))) return { error: "Enter numbers separated by commas." };
    return { value: numbers };
  }
  const number = Number(trimmed);
  if (!Number.isFinite(number)) return { error: "Enter a number." };
  if (kind === "integer" && !Number.isInteger(number)) return { error: "Enter a whole number." };
  return { value: number };
}

/**
 * The overrides document to store: the saved overrides (so keys this form
 * does not know are kept) with every listed setting replaced by the form.
 */
function buildOverrides(saved: Record<string, JSONValue>, inputs: Record<string, string>) {
  const result: JSONObject = JSON.parse(JSON.stringify(saved ?? {}));
  const errors: string[] = [];
  for (const setting of SETTINGS) {
    const [group, key] = setting.path.split(".");
    const text = inputs[setting.path] ?? "";
    const section = (result[group] && typeof result[group] === "object" && !Array.isArray(result[group]) ? result[group] : {}) as JSONObject;
    if (!text.trim()) delete section[key];
    else {
      const parsed = parse(setting.kind, text);
      if (parsed.error) errors.push(`${setting.label}: ${parsed.error}`);
      else section[key] = parsed.value as JSONValue;
    }
    if (Object.keys(section).length) result[group] = section;
    else delete result[group];
  }
  return { overrides: result, errors };
}

/**
 * The scopes a 409 training_settings_conflict names: overrides valid on their
 * own that would put another scope's combined settings out of range. Undefined
 * for any other error (including a plain revision conflict).
 */
function settingsConflicts(error: unknown): { conflicts: AnomalyTrainingSettingsConflict[]; truncated: boolean; message: string } | undefined {
  if (!(error instanceof DecisionEngineApiError) || error.status !== 409) return undefined;
  const body = error.body as { error?: { code?: string; message?: string; conflicts?: AnomalyTrainingSettingsConflict[]; conflicts_truncated?: boolean } } | undefined;
  if (body?.error?.code !== "training_settings_conflict") return undefined;
  return { conflicts: body.error.conflicts ?? [], truncated: Boolean(body.error.conflicts_truncated), message: body.error.message ?? "" };
}

const settingLabel = (key: string) => SETTINGS.find((setting) => setting.path === key)?.label ?? key;

function ConflictList({ conflict }: { conflict: NonNullable<ReturnType<typeof settingsConflicts>> }) {
  return (
    <Notice tone="error" label="Settings conflict">
      <p><strong>Not saved.</strong> These overrides are valid on their own, but combined with the settings below they would put training out of range. Change your overrides, or the other scope&apos;s, and save again.</p>
      <ul aria-label="Conflicting scopes" className="mt-2 list-disc space-y-1 pl-5">
        {conflict.conflicts.map((item, index) => (
          <li key={`${item.scope}:${item.feature_set_id ?? ""}:${index}`}>
            {item.scope === "tenant" ? "The tenant's settings" : <>Feature set {item.feature_set_id ? <Link href={featureSetHref(item.feature_set_id)} className="font-semibold underline">{item.feature_set_name || item.feature_set_id}</Link> : item.feature_set_name}</>}
            {": "}{item.keys.map(settingLabel).join(", ")}{item.message ? ` (${item.message})` : ""}
          </li>
        ))}
      </ul>
      {conflict.truncated ? <p className="mt-1">More scopes conflict than are listed here (the engine lists at most 20).</p> : null}
    </Notice>
  );
}

function initialInputs(view: AnomalyTrainingSettingsView) {
  return Object.fromEntries(SETTINGS.map((setting) => [setting.path, toInput(read(view.overrides, setting.path))]));
}

function SettingsForm({ view, featureSetId }: { view: AnomalyTrainingSettingsView; featureSetId?: string }) {
  const { tenant, canWrite } = useModels();
  const queryClient = useQueryClient();
  const [inputs, setInputs] = useState<Record<string, string>>(() => initialInputs(view));
  const [message, setMessage] = useState<{ tone: "success" | "warning"; text: string } | null>(null);
  const { overrides, errors } = buildOverrides(view.overrides, inputs);
  const mutation = useMutation({
    mutationFn: () => {
      const body = { overrides, expected_revision: view.revision };
      return featureSetId ? anomalyApi.putFeatureSetTrainingSettings(tenant, featureSetId, body) : anomalyApi.putTenantTrainingSettings(tenant, body);
    },
    onSuccess: (result) => {
      queryClient.setQueryData(anomalyKeys.settings(tenant, featureSetId), result);
      void queryClient.invalidateQueries({ queryKey: ["anomaly", tenant, "settings"] });
      setMessage({ tone: "success", text: `Saved (revision ${result.training_settings.revision}).` });
    },
    onError: (error) => {
      // A combination conflict keeps the form as entered; only a moved revision reloads.
      if (settingsConflicts(error)) { setMessage(null); return; }
      if (isConflict(error)) {
        setMessage({ tone: "warning", text: "Someone else changed these settings since you loaded them. The latest settings have been reloaded; re-apply your changes." });
        void queryClient.invalidateQueries({ queryKey: anomalyKeys.settings(tenant, featureSetId) });
      }
    },
  });
  const scope = featureSetId ? "defaults, then the tenant's overrides, then this feature set's overrides" : "defaults, then the tenant's overrides";
  return (
    <form
      aria-label={featureSetId ? "Feature set training settings" : "Tenant training settings"}
      className="space-y-4"
      onSubmit={(event) => {
        event.preventDefault();
        if (errors.length === 0) mutation.mutate();
      }}
    >
      <p className="text-xs text-slate-500">
        Effective values are {scope}. Leave an override empty to inherit. Revision {view.revision}{view.updated_at ? `, last changed ${formatInstant(view.updated_at)} by ${view.updated_by ?? "unknown"}` : ""}.
      </p>
      {view.effective_error ? (
        <Notice tone="error" label="Effective settings invalid">
          <strong>The effective settings are out of range:</strong> {view.effective_error}. The scheduler skips training here and raises training_settings_invalid until this is fixed.
        </Notice>
      ) : null}
      {message ? <Notice tone={message.tone} label="Settings result">{message.text}</Notice> : null}
      <div className="overflow-x-auto">
        <table className="w-full min-w-[720px] border-collapse text-left text-[13px]">
          <thead className="border-b border-slate-200 text-[11px] uppercase tracking-wide text-slate-500">
            <tr><th scope="col" className="py-2 pr-3">Setting</th><th scope="col" className="py-2 pr-3">Default</th><th scope="col" className="py-2 pr-3">Effective</th><th scope="col" className="py-2">Override</th></tr>
          </thead>
          <tbody>
            {SETTINGS.map((setting) => {
              const overridden = Boolean(inputs[setting.path]?.trim());
              return (
                <tr key={setting.path} className="border-b border-slate-100 align-top last:border-b-0">
                  <th scope="row" className="py-2 pr-3 font-medium text-slate-900">
                    {setting.label}
                    <span className="block font-mono text-[11px] font-normal text-slate-500">{setting.path}</span>
                    <span className="block text-[11px] font-normal text-slate-500">{setting.help}</span>
                  </th>
                  <td className="py-2 pr-3 text-slate-600">{show(read(view.defaults, setting.path))}</td>
                  <td className="py-2 pr-3 font-semibold">{show(read(view.effective, setting.path))}{overridden ? <span className="ml-1 text-[11px] font-normal text-[#1f4f96]">overridden</span> : null}</td>
                  <td className="py-2">
                    {setting.kind === "boolean" ? (
                      <select aria-label={setting.label} className={inputClass} disabled={!canWrite} value={inputs[setting.path] ?? ""} onChange={(event) => setInputs({ ...inputs, [setting.path]: event.target.value })}>
                        <option value="">Inherit</option><option value="true">true</option><option value="false">false</option>
                      </select>
                    ) : (
                      <input aria-label={setting.label} className={inputClass} disabled={!canWrite} inputMode="decimal" placeholder="Inherit" value={inputs[setting.path] ?? ""} onChange={(event) => setInputs({ ...inputs, [setting.path]: event.target.value })} />
                    )}
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      </div>
      {errors.length ? <Notice tone="error">{errors.map((error) => <p key={error}>{error}</p>)}</Notice> : null}
      {mutation.isError && settingsConflicts(mutation.error) ? <ConflictList conflict={settingsConflicts(mutation.error)!} /> : null}
      {mutation.isError && !isConflict(mutation.error) ? <Notice tone="error">{errorText(mutation.error)}</Notice> : null}
      {canWrite ? (
        <div className="flex gap-2">
          <button type="submit" className={primaryButton} disabled={mutation.isPending || errors.length > 0}>{mutation.isPending ? "Saving…" : "Save overrides"}</button>
          <button type="button" className={secondaryButton} onClick={() => setInputs(initialInputs(view))}>Discard changes</button>
        </div>
      ) : <p className="text-xs text-slate-500">Changing settings needs the anomaly-models:write capability.</p>}
    </form>
  );
}

export function TrainingSettings({ featureSetId }: { featureSetId?: string }) {
  const { tenant } = useModels();
  const query = useQuery({
    queryKey: anomalyKeys.settings(tenant, featureSetId),
    queryFn: () => (featureSetId ? anomalyApi.getFeatureSetTrainingSettings(tenant, featureSetId) : anomalyApi.getTenantTrainingSettings(tenant)),
    enabled: Boolean(tenant),
  });
  if (query.isPending) return <Loading>Loading training settings…</Loading>;
  if (query.isError) return <Notice tone="error">{errorText(query.error)}</Notice>;
  const view = query.data.training_settings;
  // Keyed by revision so a reload after a conflict or save resets the form.
  return <SettingsForm key={`${view.revision}:${JSON.stringify(view.overrides)}`} view={view} featureSetId={featureSetId} />;
}
