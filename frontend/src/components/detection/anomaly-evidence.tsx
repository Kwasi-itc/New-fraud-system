import Link from "next/link";
import type { DecisionAnomalyLineage, JSONValue } from "@/lib/decision-engine-api";
import { isAnomalyScoreName } from "@/lib/anomaly-functions";
import { anomalyNullReasonText, CONTRIBUTION_EXPLANATION, NOT_LOGGED_REASONS } from "@/lib/anomaly-presentation";
import { parseAnomalyExplanation } from "@/lib/anomaly-explanation";
import { AnomalyExplanationView } from "./anomaly-explanation";

// Evidence that anomaly_score records (decision engine
// internal/service/anomaly_runtime.go) and the decision's anomaly lineage.

const SUMMARISED_KEYS = new Set([
  "alias", "alias_revision", "model_id", "model_checksum", "feature_set_version_id", "feature_set_version",
  "feature_set_hash", "score", "raw_score", "mean_path_length", "missing_inputs", "top_features", "null_reason", "null_detail", "explanation",
]);

function asNumber(value: JSONValue | undefined) {
  return typeof value === "number" && Number.isFinite(value) ? value : null;
}

function asText(value: JSONValue | undefined) {
  return typeof value === "string" && value ? value : null;
}

function format(value: number, digits = 4) {
  return new Intl.NumberFormat("en-GB", { maximumFractionDigits: digits }).format(value);
}

type TopFeature = { input: string; value: number | null; share: number | null; imputed: boolean };

function topFeatures(value: JSONValue | undefined): TopFeature[] {
  if (!Array.isArray(value)) return [];
  return value.flatMap((item) => {
    if (!item || typeof item !== "object" || Array.isArray(item)) return [];
    const input = asText(item.input);
    if (!input) return [];
    return [{ input, value: asNumber(item.value), share: asNumber(item.share), imputed: item.imputed === true }];
  });
}

export function ContributionTable({ features, label = "Top contributing inputs" }: { features: TopFeature[]; label?: string }) {
  return (
    <div className="space-y-1">
      <table aria-label={label} className="w-full border-collapse text-left">
        <thead className="text-slate-500"><tr><th scope="col" className="py-1 pr-3 font-medium">Input</th><th scope="col" className="py-1 pr-3 font-medium">Value scored</th><th scope="col" className="py-1 font-medium">Share of isolation</th></tr></thead>
        <tbody>
          {features.map((feature) => (
            <tr key={feature.input} className="border-t border-slate-200">
              <th scope="row" className="break-all py-1 pr-3 font-mono font-normal">{feature.input}</th>
              <td className="py-1 pr-3">{feature.value === null ? "—" : format(feature.value)}{feature.imputed ? " (missing, imputed)" : ""}</td>
              <td className="py-1">{feature.share === null ? "—" : `${format(feature.share * 100, 1)}%`}</td>
            </tr>
          ))}
        </tbody>
      </table>
      <p className="text-slate-500">{CONTRIBUTION_EXPLANATION}</p>
    </div>
  );
}

/** Summary of an anomaly_score node's details, or null for other functions. */
export function AnomalyScoreEvidenceSummary({ functionName, details }: { functionName: string | undefined; details: Record<string, JSONValue> }) {
  if (!isAnomalyScoreName(functionName)) return null;
  const nullReason = asText(details.null_reason);
  const nullDetail = asText(details.null_detail);
  const score = asNumber(details.score);
  const rows: Array<[string, string]> = [];
  const alias = asText(details.alias);
  if (alias) rows.push(["Alias", `${alias}${asNumber(details.alias_revision) !== null ? ` (revision ${details.alias_revision})` : ""}`]);
  const modelId = asText(details.model_id);
  if (modelId) rows.push(["Model", modelId]);
  const checksum = asText(details.model_checksum);
  if (checksum) rows.push(["Model checksum", checksum]);
  const version = asNumber(details.feature_set_version);
  const versionId = asText(details.feature_set_version_id);
  if (version !== null || versionId) rows.push(["Feature set version", [version !== null ? `version ${version}` : null, versionId].filter(Boolean).join(" · ")]);
  const hash = asText(details.feature_set_hash);
  if (hash) rows.push(["Feature set hash", hash]);
  if (score !== null) rows.push(["Score", `${format(score, 2)} of 100`]);
  const raw = asNumber(details.raw_score);
  if (raw !== null) rows.push(["Raw isolation score", format(raw)]);
  const missing = asNumber(details.missing_inputs);
  if (missing !== null) rows.push(["Missing inputs (imputed)", format(missing, 0)]);
  const features = topFeatures(details.top_features);
  const explanation = nullReason ? null : parseAnomalyExplanation(details.explanation);
  const showRanking = features.length > 0 && explanation?.status !== "available" && explanation?.status !== "nothing_stood_out";
  return (
    <div className="mb-3 space-y-2">
      {nullReason ? (
        <p role="note" aria-label="Why there is no anomaly score" className="rounded-md border border-amber-200 bg-amber-50 px-3 py-2 text-amber-900">
          <span className="font-semibold">No score, so the comparison is unknown.</span> {anomalyNullReasonText(nullReason)}{nullDetail ? ` (${nullDetail})` : ""}
        </p>
      ) : null}
      {rows.length ? (
        <dl aria-label="Anomaly score summary" className="grid gap-1.5">
          {rows.map(([label, value]) => (
            <div key={label} className="grid gap-0.5 sm:grid-cols-[minmax(120px,180px)_minmax(0,1fr)] sm:gap-3">
              <dt className="text-slate-500">{label}</dt>
              <dd className="min-w-0 break-all font-medium text-slate-900">{value}</dd>
            </div>
          ))}
        </dl>
      ) : null}
      {explanation ? <AnomalyExplanationView explanation={explanation} /> : null}
      {showRanking ? <ContributionTable features={features} label={explanation ? "Input ranking (no reasons for this model version)" : "Top contributing inputs"} /> : null}
    </div>
  );
}

export function remainingAnomalyDetails(functionName: string | undefined, details: Record<string, JSONValue>) {
  if (!isAnomalyScoreName(functionName)) return details;
  return Object.fromEntries(Object.entries(details).filter(([key]) => !SUMMARISED_KEYS.has(key)));
}

/** Which feature set versions and models a decision used (GET /decisions/{id} anomaly_lineage). */
export function AnomalyLineageSection({ lineage, canReadModels }: { lineage: DecisionAnomalyLineage | undefined; canReadModels: boolean }) {
  const featureSets = lineage?.feature_sets ?? [];
  const models = lineage?.models ?? [];
  if (featureSets.length === 0 && models.length === 0) return null;
  return (
    <section aria-labelledby="anomaly-lineage-heading" className="overflow-hidden rounded-[14px] border border-slate-200 bg-white">
      <div className="border-b border-slate-200 px-[22px] py-[19px]">
        <h2 id="anomaly-lineage-heading" className="text-[17px] font-semibold tracking-tight">Anomaly model lineage</h2>
        <p className="mt-1 text-xs text-slate-500">The feature set versions evaluated and the model each alias scored with for this decision.</p>
      </div>
      <div className="space-y-4 px-[22px] py-4 text-[13px]">
        {models.length ? (
          <div className="overflow-x-auto">
            <table aria-label="Models used" className="w-full min-w-[560px] border-collapse text-left">
              <thead className="border-b border-slate-200 text-[11px] uppercase tracking-wide text-slate-500"><tr><th scope="col" className="py-2 pr-3">Alias</th><th scope="col" className="py-2 pr-3">Score</th><th scope="col" className="py-2 pr-3">Model</th><th scope="col" className="py-2">Feature set version</th></tr></thead>
              <tbody>
                {models.map((model, index) => (
                  <tr key={`${model.alias}-${index}`} className="border-b border-slate-100 align-top last:border-b-0">
                    <th scope="row" className="py-2 pr-3 font-medium">
                      {canReadModels ? <Link className="text-[#1f4f96] underline" href={`/models/aliases/${encodeURIComponent(model.alias)}`}>{model.alias}</Link> : model.alias}
                      {model.alias_revision != null ? <span className="block text-xs font-normal text-slate-500">revision {model.alias_revision}</span> : null}
                    </th>
                    <td className="py-2 pr-3">{model.score != null ? format(model.score, 2) : <span className="text-amber-800">No score — {anomalyNullReasonText(model.null_reason ?? "unknown")}</span>}</td>
                    <td className="break-all py-2 pr-3 font-mono text-xs">{model.model_id ?? "—"}{model.model_checksum ? <span className="block text-slate-500">{model.model_checksum}</span> : null}</td>
                    <td className="break-all py-2 font-mono text-xs">{model.feature_set_version_id ?? "—"}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        ) : null}
        {models.map((model, index) => {
          const explanation = model.score != null ? parseAnomalyExplanation(model.explanation) : null;
          return explanation ? (
            <div key={`explanation-${model.alias}-${index}`} className="rounded-lg border border-slate-200 px-3 py-3">
              <AnomalyExplanationView explanation={explanation} title={`Why is this unusual? (${model.alias})`} />
            </div>
          ) : null;
        })}
        {featureSets.length ? (
          <ul aria-label="Feature set versions evaluated" className="space-y-2">
            {featureSets.map((set) => (
              <li key={set.feature_set_version_id} className="rounded-lg border border-slate-200 px-3 py-2">
                <div className="font-medium">Feature set version {set.version} <span className="font-normal text-slate-500">({set.status}, data model revision {set.model_revision})</span></div>
                <div className="break-all font-mono text-[11px] text-slate-500">{set.content_hash}</div>
                <div className="text-xs text-slate-600">
                  {set.log_decision_id
                    ? <>Vector logged{set.evaluated_at ? ` at ${set.evaluated_at}` : ""} on decision <Link className="font-mono text-[#1f4f96] underline" href={`/detection/decisions/${encodeURIComponent(set.log_decision_id)}`}>{set.log_decision_id.slice(0, 8)}</Link></>
                    : set.not_logged_reason ? `Vector not logged: ${NOT_LOGGED_REASONS[set.not_logged_reason] ?? set.not_logged_reason.replace(/_/g, " ")}.` : "Vector not logged."}
                </div>
              </li>
            ))}
          </ul>
        ) : null}
      </div>
    </section>
  );
}
