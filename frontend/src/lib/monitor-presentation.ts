import type { MonitorDelivery, MonitorFilter, MonitorPopulation, MonitorRedriveResult, MonitorRollupSource, MonitorSignal, MonitorSources, MonitorSpec } from "@/lib/monitor-api";
import { formatInstant, formatNumber, humanize } from "@/lib/anomaly-presentation";

// Plain-language wording for monitors (decision-engine README "Monitors").
// Unknown codes fall back to a readable form so later backend values display.

export { formatInstant, formatNumber, humanize, shortId } from "@/lib/anomaly-presentation";

const AGGREGATE_TEXT: Record<string, string> = {
  count: "the number of rows",
  sum: "the sum of the value field",
  mean: "the mean of the value field",
  distinct_partitions: "the number of distinct partition values",
  distinct_groups: "the number of groups",
};

export const AGGREGATE_LABELS: Record<string, string> = {
  count: "Count of rows",
  sum: "Sum of the value field",
  mean: "Mean of the value field",
  distinct_partitions: "Distinct partition values",
  distinct_groups: "Groups with matching rows (tenant-wide)",
};

const OPERATOR_TEXT: Record<string, string> = { ">": "is above", ">=": "reaches", "<": "is below", "<=": "is at most" };

export function minutesText(minutes: number | undefined) {
  if (!minutes) return "—";
  if (minutes % 1440 === 0) return minutes === 1440 ? "1 day" : `${minutes / 1440} days`;
  if (minutes % 60 === 0) return minutes === 60 ? "1 hour" : `${minutes / 60} hours`;
  return `${minutes} minutes`;
}

export function rollupLabel(source: MonitorRollupSource | undefined) {
  if (!source) return "Unknown rollup definition";
  const name = source.profile_name || source.table_name || source.definition_id;
  const group = source.group_field ? ` per ${source.group_field}` : "";
  const partition = source.partition_field ? `, partitioned by ${source.partition_field}` : "";
  return `${name}${group}${partition}`;
}

export function sourceText(spec: MonitorSpec, sources?: MonitorSources) {
  if (spec.source.type === "decision_counts") return "Decision counts (decisions per 15 minutes, scenario and outcome)";
  const rollup = sources?.rollups.find((item) => item.definition_id === spec.source.rollup_definition_id);
  return `Rollup: ${rollupLabel(rollup)}`;
}

/** The editor's choices for which rollup rows a monitor counts. */
export const POPULATION_OPTIONS: Array<{ value: MonitorPopulation; label: string; text: string }> = [
  { value: "all_activity", label: "Count all activity (recommended for alarms)", text: "Includes records held out of model training, such as those in open cases." },
  { value: "baseline_eligible", label: "Count only baseline-eligible activity", text: "Leaves out records excluded from training, matching what profiles and anomaly models learn from." },
];

/** Which rows a rollup monitor counts; undefined for decision-count monitors, which have no population. */
export function populationText(spec: MonitorSpec): string | undefined {
  if (spec.source.type !== "rollup") return undefined;
  const population = spec.source.population;
  if (population === "all_activity") return "All activity, including records held out of model training";
  if (population === "baseline_eligible") return "Baseline-eligible activity only (records excluded from training are left out)";
  // The engine fills the population on save; a spec without one predates it.
  return population ? humanize(population) : "Not set (baseline-eligible)";
}

/** The note shown when all activity is chosen on a rollup whose all-activity counts start later than its history. */
export function allActivityNote(source: MonitorRollupSource | undefined): string | undefined {
  if (!source?.all_activity_from) return undefined;
  return `All-activity counts are available from ${formatInstant(source.all_activity_from)}; earlier windows are skipped, not counted as zero.`;
}

function filterText(filter: MonitorFilter | undefined, partitionField: string) {
  if (!filter) return "";
  const parts: string[] = [];
  const p = filter.partitions;
  if (p?.in) parts.push(`${partitionField} is ${p.in.map((v) => `"${v}"`).join(" or ")}`);
  if (p?.not_in) parts.push(`${partitionField} is not ${p.not_in.map((v) => `"${v}"`).join(" or ")}`);
  if (p?.unusual)
    parts.push(`${partitionField} is unusual for the group (at most ${formatNumber((p.unusual.max_share ?? 0.05) * 100, 2)}% of its rows over the previous ${p.unusual.lookback_days ?? 30} days; groups with fewer than ${p.unusual.min_baseline_rows ?? 50} baseline rows are not evaluable)`);
  if (filter.scenario_ids?.length) parts.push(`the scenario is one of ${filter.scenario_ids.length} selected`);
  if (filter.outcomes?.length) parts.push(`the outcome is ${filter.outcomes.map(humanize).join(" or ")}`);
  return parts.join(" and ");
}

/** A sentence-by-sentence summary of a spec for people who did not write it. */
export function describeSpec(spec: MonitorSpec, sources?: MonitorSources): string[] {
  const rollup = sources?.rollups.find((item) => item.definition_id === spec.source.rollup_definition_id);
  const partitionField = spec.source.type === "decision_counts" ? "outcome" : rollup?.partition_field || "the partition";
  const groupField = rollup?.group_field || "group";
  const lines: string[] = [];
  const grouping = spec.group_by === "none" || (!spec.group_by && spec.source.type === "decision_counts") ? "across the whole tenant" : spec.group_by === "scenario" ? "for each scenario" : `for each ${groupField}`;
  const minutes = spec.window?.minutes;
  const step = spec.window?.step_minutes;
  lines.push(`Every ${minutesText(step)}, measure ${grouping} over the last ${minutesText(minutes)} (windows end on a ${minutesText(step)} grid in UTC; each window waits ${spec.window?.settle_seconds ?? 300} seconds for late data).`);
  let metric = AGGREGATE_TEXT[spec.metric.aggregate] ?? humanize(spec.metric.aggregate);
  if (spec.metric.aggregate === "distinct_groups") metric = `the number of ${groupField} values with at least ${spec.metric.min_group_count ?? 1} matching row${(spec.metric.min_group_count ?? 1) === 1 ? "" : "s"}`;
  const filter = filterText(spec.metric.filter, partitionField);
  let measured = `${metric}${filter ? ` where ${filter}` : ""}`;
  if (spec.metric.ratio) {
    const denominator = filterText(spec.metric.ratio.denominator, partitionField);
    measured = `${measured}, divided by the same measure over ${denominator ? `rows where ${denominator}` : "all rows"} (not evaluated when that is below ${formatNumber(spec.metric.ratio.min_denominator ?? 0)})`;
  }
  lines.push(`The measure is ${measured}.`);
  if (spec.source.type === "rollup") {
    const population = spec.source.population;
    lines.push(population === "all_activity" ? "Rows held out of model training (for example in open cases) are counted."
      : population === "baseline_eligible" ? "Rows excluded from model training are not counted." : "The counted population is not set; rows excluded from model training are not counted.");
  }
  if (spec.kind === "threshold" && spec.threshold) {
    lines.push(`A window breaches when the measure ${OPERATOR_TEXT[spec.threshold.operator] ?? spec.threshold.operator} ${formatNumber(spec.threshold.value)}.`);
  } else if (spec.change_point) {
    const cp = spec.change_point;
    const direction = cp.direction === "down" ? "falls" : cp.direction === "both" ? "rises or falls" : "rises";
    lines.push(
      `A window breaches when the measure ${direction} at least ${formatNumber(cp.z_threshold ?? 4)} robust standard deviations away from the same hour of the week over the previous ${cp.baseline_weeks ?? 8} weeks (median and MAD; at least ${cp.min_baseline_points ?? 4} usable weeks; breached weeks are left out of the baseline).`
    );
    const guards: string[] = [];
    if (cp.min_observed) guards.push(`the measure is at least ${formatNumber(cp.min_observed)}`);
    if (cp.min_abs_change) guards.push(`it differs from the median by at least ${formatNumber(cp.min_abs_change)}`);
    if (guards.length) lines.push(`It also requires that ${guards.join(" and ")}.`);
  }
  const c = spec.confirmation ?? {};
  const consecutive = c.consecutive_windows ?? (spec.kind === "change_point" ? 2 : 1);
  lines.push(
    `A signal opens after ${consecutive} breaching window${consecutive === 1 ? "" : "s"} in a row and resolves after ${c.resolve_after_windows ?? 3} normal window${(c.resolve_after_windows ?? 3) === 1 ? "" : "s"}${c.update_cooldown_minutes ? `; case updates are sent at most every ${minutesText(c.update_cooldown_minutes)}` : ""}.`
  );
  for (const w of spec.suppression_windows ?? []) lines.push(`Suppressed every ${w.days.map(humanize).join(", ")} from ${w.start} to ${w.end} UTC: windows are recorded but open, update or resolve nothing.`);
  lines.push(`At most ${(spec.max_groups ?? 1000).toLocaleString("en-GB")} groups are evaluated per window.`);
  lines.push(spec.case ? `Detection signals open or update one case per group in the chosen inbox${spec.case.title_template ? `, titled "${spec.case.title_template}"` : ""}.` : "Signals are recorded but no case is opened.");
  return lines;
}

export function testText(spec: MonitorSpec) {
  if (spec.kind === "change_point") return `Change point (z ≥ ${formatNumber(spec.change_point?.z_threshold ?? 4)}, ${spec.change_point?.direction ?? "up"})`;
  return spec.threshold ? `Threshold ${spec.threshold.operator} ${formatNumber(spec.threshold.value)}` : "Threshold";
}

export const EVALUATION_OUTCOMES: Record<string, { label: string; text: string }> = {
  evaluated: { label: "Evaluated", text: "The window was measured and tested." },
  suppressed: { label: "Suppressed", text: "Inside a suppression window: measured and recorded, but no signal opened, updated or resolved." },
  skipped_gap: { label: "Skipped (gap)", text: "After downtime, windows older than the catch-up limit were not evaluated; one row spans the gap. Replay the period to see what the monitor would have found." },
  skipped_retention: { label: "Skipped (retention)", text: "The source no longer holds data for this window (past its bucket retention), so it could not be evaluated." },
  skipped_population_unavailable: { label: "Skipped (all-activity data not available yet)", text: "The rollup has no all-activity counts for this window yet (they start later), so the window was skipped rather than counted as zero." },
};

/** Why a window was re-evaluated after it was first recorded (README "Late data"). */
export const REVISION_REASONS: Record<string, string> = {
  late_rollup_data: "Ingestion changed this window's rollup data after it was evaluated (late records).",
  late_decisions: "Decisions for this window were committed after it was evaluated.",
};

export const TRUNCATED_TEXT = "More groups had data than max groups allows; the extra groups were not evaluated in this window.";

export const WAITING_REASONS: Record<string, string> = {
  source_not_ready: "The source is not ready yet (for example the rollup definition is still being built).",
  source_not_settled: "The source still holds data from before the window end that has not been folded into buckets; the window waits so it is evaluated once.",
  source_unavailable: "The source cannot be read (for example the rollup definition no longer exists or is not ready).",
  decision_counts_not_settled: "Decision counts are not complete past the window end yet; the window waits for the aggregation job.",
};

export const RESOLUTIONS: Record<string, string> = {
  returned_to_normal: "Returned to normal for the configured number of windows.",
  monitor_disabled: "The monitor was disabled.",
  monitor_archived: "The monitor was archived.",
  monitor_changed: "The monitor's definition changed, which resolves its open detection signals.",
  condition_cleared: "The operational condition cleared.",
  revised_not_breached: "Late data withdrew the signal's only breached window, so the signal no longer stands. Any linked case got a note and stays open.",
};

/** Replay and dry-run job states (openapi MonitorReplayJob). */
export const REPLAY_STATUS: Record<string, string> = {
  queued: "Queued",
  running: "Running",
  succeeded: "Finished",
  failed: "Failed",
  cancelled: "Cancelled",
};

/** Operational signals: what happened and what the operator should do. */
export const OPERATIONAL_SIGNALS: Record<string, { title: string; text: string; action: string }> = {
  group_cap_exceeded: {
    title: "Group cap exceeded",
    text: "More groups had data than the monitor's max groups, so some groups were not evaluated. The signal stays open while the cap is hit.",
    action: "Raise max groups (at most 10,000) or narrow the filter so fewer groups qualify. Replay a recent period to check the effect.",
  },
  source_unavailable: {
    title: "Source unavailable",
    text: "The monitor could not read its source for longer than the wait alert (for example the rollup definition was removed or is not ready).",
    action: "Check the rollup definition in ingestion. Evaluation resumes by itself once the source is readable.",
  },
  source_not_settled: {
    title: "Source not settled",
    text: "The source kept unapplied data from before the window end for longer than the wait alert, so the monitor is waiting instead of evaluating an incomplete window.",
    action: "Check that ingestion is folding rollup data (or that decision counts are being aggregated). The monitor catches up once the data settles.",
  },
  evaluation_failing: {
    title: "Evaluation failing",
    text: "Evaluation failed at least three times in a row. The monitor backs off from 1 minute up to 1 hour between attempts; other monitors are unaffected.",
    action: "Read the last error on the monitor page and fix the source or the definition. The signal clears after a successful evaluation.",
  },
  case_delivery_failed: {
    title: "Case delivery failed",
    text: "A case update could not be delivered: case management rejected it (for example the routing inbox does not exist or is not active), or a configuration problem keeps it from being sent. Configuration problems are retried automatically for a while; rejected deliveries are not.",
    action: "Fix the cause (for example edit the monitor's case route to an active inbox), then retry the failed deliveries. The signal clears by itself once nothing needs attention.",
  },
  windows_skipped: {
    title: "Windows skipped",
    text: "After downtime, windows older than the catch-up limit were recorded as skipped instead of being evaluated.",
    action: "Replay the skipped period to see whether the monitor would have fired.",
  },
};

export function signalTitle(signal: Pick<MonitorSignal, "kind" | "code" | "group_key">) {
  if (signal.kind === "operational") return OPERATIONAL_SIGNALS[signal.code]?.title ?? humanize(signal.code);
  return signal.group_key ? `Fired for ${signal.group_key}` : "Fired (tenant-wide)";
}

export function groupText(groupKey: string | undefined) {
  return groupKey ? groupKey : "All (tenant-wide)";
}

/** A delivery's failure in plain words, or undefined when it has none to explain. */
export function deliveryFailureText(item: MonitorDelivery): string | undefined {
  if (item.superseded_at) return `Superseded ${formatInstant(item.superseded_at)}: a later update reached the case, so this one is no longer needed.`;
  if (item.status === "delivered" || !item.failure_class) return undefined;
  const retrying = item.status === "pending";
  if (item.failure_class === "transient") return retrying ? `Temporary failure – retrying${item.next_attempt_at ? ` (next attempt ${formatInstant(item.next_attempt_at)})` : ""}` : "Temporary failure – automatic retries gave up; retry the delivery";
  // The API does not report when configuration retries end (a deployment setting), so the text names what it knows.
  if (item.failure_class === "configuration") return retrying ? `Configuration problem – retrying automatically${item.next_attempt_at ? `; next attempt ${formatInstant(item.next_attempt_at)}` : ""}${item.failing_since ? ` (failing since ${formatInstant(item.failing_since)})` : ""}` : "Configuration problem – automatic retries stopped; fix the configuration, then retry";
  if (item.failure_class === "rejected") return "Rejected by case manager – needs a fix, then retry";
  return humanize(item.failure_class);
}

/** "Re-queued N deliveries", with what was skipped and whether more remain. */
export function redriveResultText(result: MonitorRedriveResult): string {
  const parts = [`Re-queued ${result.requeued} deliver${result.requeued === 1 ? "y" : "ies"}.`];
  if (result.skipped.superseded) parts.push(`${result.skipped.superseded} skipped: a later update already reached the case.`);
  if (result.skipped.in_flight) parts.push(`${result.skipped.in_flight} skipped: a later update is being sent now; retry shortly.`);
  if (result.truncated) parts.push(`More than ${result.limit} need attention; retry again for the rest.`);
  return parts.join(" ");
}
