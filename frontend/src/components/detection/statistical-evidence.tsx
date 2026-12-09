import type { JSONValue } from "@/lib/decision-engine-api";
import { isStatisticalFunctionName, statisticLabel, type StatisticalFunctionName } from "@/lib/statistical-functions";

// Investigator-facing summary of the evidence that the decision engine's
// statistical functions record (internal/runtime/ast_eval/statistics.go).
// Keys summarised here are removed from the generic details list; every
// other key is still rendered generically.

/** Why a statistical function returned null (and so skipped its rule). */
const NULL_REASONS: Record<string, string> = {
  profile_not_found: "The profile does not exist for this tenant.",
  definition_not_ready: "The profile or set was not ready (still capturing, backfilling or disabled).",
  entity_field_not_on_trigger: "The definition's entity field is not on the trigger record.",
  entity_value_missing: "The trigger record had no value for the entity field.",
  unsupported_key_type: "The entity or value field has a type that baselines cannot key on.",
  no_profile_row: "No baseline exists yet for this entity.",
  insufficient_history: "The entity had too little history: fewer samples than the profile's minimum.",
  statistic_unavailable: "The profile has no value for the requested statistic.",
  zero_variance: "The entity's values never vary, so a z-score is undefined.",
  zero_baseline: "The baseline statistic is 0, so the ratio is undefined.",
  below_lowest_exposed_percentile: "The value is below the lowest percentile the profile exposes, so the rank cannot be bounded usefully.",
  percentile_anchors_inconsistent: "The profile's percentiles are not in increasing order, so the rank cannot be interpolated. Ingestion should recompute this profile.",
  no_activity: "The profile records no activity for the entity.",
  set_not_found: "The seen-value set does not exist for this tenant.",
  set_disabled: "The seen-value set is disabled.",
  value_field_not_in_model: "The set's value field is no longer in the data model.",
  trigger_ingestion_time_unknown: "The record's ingestion time was unknown, so the time it used the value could not be placed. (Only reachable from a runtime without a clock.)",
  entity_overflowed: "The entity has more distinct values than the set's cap, so novelty is unknown.",
  incomplete_coverage: "The lookback window cannot be fully answered: it starts before the set began recording, is longer than the set's retention, or starts more than the retention period before the evaluation time, so sightings it needs may already have been pruned.",
  last_seen_throttle_ambiguous: "The last sighting falls too close to the lookback boundary to decide.",
  approximate_marker_undetermined: "The record's seen-value marker was backfilled with an approximate time, and no earlier sighting falls inside every window that time allows, so novelty could not be decided. An approximate marker can never prove a value is new.",
  approximate_marker_unbounded: "The record's seen-value marker was backfilled with an approximate time that has no earliest bound, so no window could be placed and novelty could not be decided.",
};

const SUMMARISED_KEYS = new Set([
  "null_reason", "peer_group_fallback", "entity_profile_reason", "rank_lower", "rank_upper",
  "value", "numerator", "mean", "stddev", "baseline", "stat", "sample_count", "min_samples",
  "sufficient_history", "computed_at", "profile", "set", "lookback", "seen_value",
  "trigger_time", "trigger_time_source", "evaluated_at", "record_marker_matches", "record_marker_sighted_at",
  "result", "seen_only_by_excluded_records", "exclusion_probe", "marker_backfill_state", "record_marker_approximate",
  "record_marker_sighted_not_before", "trigger_ingested_at", "trigger_ingested_at_source",
]);

const NOVELTY_RESULTS: Record<string, string> = {
  novel: "New: not seen with this entity in the lookback window",
  seen: "Seen before in the lookback window",
  unknown: "Could not be determined",
};

const INGESTED_AT_SOURCES: Record<string, string> = {
  stored_record: "the stored record's last update",
  ingestion_event: "the record-ingested event",
};

/**
 * Whether only records excluded from training had used the value. The engine
 * can prove "no" (a non-excluded record used it) but never "yes", so anything
 * other than false reads as undetermined.
 */
export function seenOnlyByExcludedText(value: JSONValue | undefined) {
  if (value === undefined) return null;
  if (value === false) return "No: a record that is not excluded from training used this value in the window";
  return "Could not be determined";
}

/** How the bounded exclusion probe behind seen_only_by_excluded_records ran. */
export function exclusionProbeText(probe: JSONValue | undefined) {
  if (probe === undefined || probe === null) return null;
  if (probe === "failed") return "The check failed (logged); the answer above was not affected.";
  if (probe === "unavailable") return "Per-record sightings are not available for this set, so it could not be checked.";
  if (probe === "empty_window") return "The window before the record's own use is empty, so there was nothing to check.";
  if (typeof probe === "object" && !Array.isArray(probe)) {
    const examined = asNumber(probe.examined);
    const excluded = asNumber(probe.excluded);
    const limit = asNumber(probe.limit);
    if (examined !== null && limit !== null) {
      return `Checked the ${formatNumber(examined)} most recent sighting${examined === 1 ? "" : "s"} in the window (at most ${formatNumber(limit)})${excluded !== null ? `, ${formatNumber(excluded)} by excluded records` : ""}. Older sightings and records whose marker has moved on cannot be checked.`;
    }
  }
  return String(typeof probe === "object" ? JSON.stringify(probe) : probe);
}

/** Where is_novel took the time of the record's own use of the value (Te) from. */
const TRIGGER_TIME_SOURCES: Record<string, string> = {
  record_marker: "the ingestion time of the write that gave the stored record this value (its seen-value marker)",
  stored_record: "the stored record's last update, because it has no matching seen-value marker",
  ingestion_event: "the ingestion event's time, because the record has no matching seen-value marker",
  decision_time: "the decision time, because the stored record has not established this value (not ingested yet, or ingested with another value)",
  record_marker_approximate: "the record's seen-value marker, whose time was backfilled approximately, so it is only the latest the record can have used the value",
};

export function triggerTimeSourceText(source: string) {
  return TRIGGER_TIME_SOURCES[source] ?? source.replace(/_/g, " ");
}

export function nullReasonText(reason: string) {
  return NULL_REASONS[reason] ?? `The function returned no value (${reason.replace(/_/g, " ")}).`;
}

function asNumber(value: JSONValue | undefined) {
  return typeof value === "number" && Number.isFinite(value) ? value : null;
}

function asText(value: JSONValue | undefined) {
  return typeof value === "string" && value ? value : null;
}

function formatNumber(value: number) {
  return new Intl.NumberFormat(undefined, { maximumFractionDigits: 4 }).format(value);
}

function formatInstant(value: string) {
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return value;
  return `${new Intl.DateTimeFormat("en-GB", { dateStyle: "medium", timeStyle: "short", timeZone: "UTC" }).format(date)} UTC`;
}

/** Summary rows for a statistical function's details, or null for other functions. */
export function StatisticalEvidenceSummary({ functionName, details }: { functionName: string | undefined; details: Record<string, JSONValue> }) {
  if (!isStatisticalFunctionName(functionName)) return null;
  const name: StatisticalFunctionName = functionName;
  const nullReason = asText(details.null_reason);
  const fallback = details.peer_group_fallback === true;
  const entityReason = asText(details.entity_profile_reason);
  const rows: Array<[string, string]> = [];
  const source = asText(details.profile) ?? asText(details.set);
  if (source) rows.push([name === "is_novel" ? "Seen-value set" : "Profile", source]);
  const observed = asNumber(details.value) ?? asNumber(details.numerator);
  if (observed !== null) rows.push([name === "ratio_to_baseline" ? "Numerator" : "Observed value", formatNumber(observed)]);
  if (name === "is_novel" && details.seen_value !== undefined) rows.push(["Value checked", String(details.seen_value)]);
  const mean = asNumber(details.mean);
  if (mean !== null) rows.push(["Baseline mean", formatNumber(mean)]);
  const stddev = asNumber(details.stddev);
  if (stddev !== null) rows.push(["Baseline standard deviation", formatNumber(stddev)]);
  const stat = asText(details.stat);
  const baseline = asNumber(details.baseline);
  if (baseline !== null) rows.push([stat ? `Baseline ${statisticLabel(stat).toLowerCase()}` : "Baseline", formatNumber(baseline)]);
  else if (stat) rows.push(["Statistic", statisticLabel(stat)]);
  const lower = asNumber(details.rank_lower);
  const upper = asNumber(details.rank_upper);
  if (lower !== null && upper !== null) rows.push(["True percentile rank", `between ${formatNumber(lower)} and ${formatNumber(upper)}`]);
  const samples = asNumber(details.sample_count);
  const minimum = asNumber(details.min_samples);
  if (samples !== null) rows.push(["Sample size", minimum !== null ? `${formatNumber(samples)} (minimum ${formatNumber(minimum)})` : formatNumber(samples)]);
  else if (minimum !== null) rows.push(["Minimum samples", formatNumber(minimum)]);
  if (typeof details.sufficient_history === "boolean") rows.push(["Sufficient history", details.sufficient_history ? "Yes" : "No"]);
  const computedAt = asText(details.computed_at);
  if (computedAt) rows.push(["Profile computed at", formatInstant(computedAt)]);
  const lookback = asText(details.lookback);
  if (lookback) rows.push(["Lookback", lookback]);
  if (name === "is_novel") {
    const triggerTime = asText(details.trigger_time);
    const source = asText(details.trigger_time_source);
    if (triggerTime) rows.push(["Window measured before", formatInstant(triggerTime)]);
    if (source) rows.push(["Record's own use taken from", triggerTimeSourceText(source)]);
    if (typeof details.record_marker_matches === "boolean") {
      const sighted = asText(details.record_marker_sighted_at);
      rows.push(["Seen-value marker", details.record_marker_matches
        ? `Matches this value${sighted ? ` (sighted ${formatInstant(sighted)})` : ""}`
        : `Names another value or is newer than this version${sighted ? ` (sighted ${formatInstant(sighted)})` : ""}, so it was not used`]);
    }
    if (details.record_marker_approximate === true) {
      const notBefore = asText(details.record_marker_sighted_not_before);
      rows.push(["Marker time", notBefore
        ? `Approximate (backfilled): the record used the value no earlier than ${formatInstant(notBefore)}`
        : "Approximate (backfilled) with no earliest bound"]);
    }
    const backfill = asText(details.marker_backfill_state);
    if (backfill) rows.push(["Set's marker backfill", backfill.replace(/_/g, " ")]);
    const ingestedAt = asText(details.trigger_ingested_at);
    if (ingestedAt) {
      const ingestedSource = asText(details.trigger_ingested_at_source);
      rows.push(["Record ingested at", `${formatInstant(ingestedAt)}${ingestedSource ? ` (from ${INGESTED_AT_SOURCES[ingestedSource] ?? ingestedSource.replace(/_/g, " ")})` : ""}`]);
    }
    const evaluatedAt = asText(details.evaluated_at);
    if (evaluatedAt) rows.push(["Evaluated at", formatInstant(evaluatedAt)]);
    const result = asText(details.result);
    if (result) rows.push(["Answer", NOVELTY_RESULTS[result] ?? result]);
    const excludedOnly = seenOnlyByExcludedText(details.seen_only_by_excluded_records);
    if (excludedOnly) rows.push(["Seen only by records excluded from training", excludedOnly]);
    const probe = exclusionProbeText(details.exclusion_probe);
    if (probe) rows.push(["Exclusion check", probe]);
  }

  return (
    <div className="mb-3 space-y-2">
      {nullReason ? (
        <p role="note" aria-label="Why this rule was skipped" className="rounded-md border border-amber-200 bg-amber-50 px-3 py-2 text-amber-900">
          <span className="font-semibold">No value, so the rule was skipped.</span> {nullReasonText(nullReason)}
        </p>
      ) : null}
      {fallback ? (
        <p role="note" aria-label="Peer-group baseline used" className="rounded-md border border-blue-200 bg-blue-50 px-3 py-2 text-blue-900">
          <span className="font-semibold">Compared with the peer group.</span> The entity&apos;s own baseline was unusable
          {entityReason ? ` (${nullReasonText(entityReason).replace(/\.$/, "").toLowerCase()})` : ""}, so the baseline of its segment was used.
        </p>
      ) : null}
      {rows.length > 0 ? (
        <dl aria-label="Baseline summary" className="grid gap-1.5">
          {rows.map(([label, value]) => (
            <div key={label} className="grid gap-0.5 sm:grid-cols-[minmax(120px,180px)_minmax(0,1fr)] sm:gap-3">
              <dt className="text-slate-500">{label}</dt>
              <dd className="min-w-0 break-words font-medium text-slate-900">{value}</dd>
            </div>
          ))}
        </dl>
      ) : null}
    </div>
  );
}

/** Details left for the generic renderer once the summary has been shown. */
export function remainingDetails(functionName: string | undefined, details: Record<string, JSONValue>) {
  if (!isStatisticalFunctionName(functionName)) return details;
  return Object.fromEntries(Object.entries(details).filter(([key]) => !SUMMARISED_KEYS.has(key)));
}
