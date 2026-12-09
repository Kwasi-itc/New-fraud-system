import type {
  DecisionOutcome,
  Monitor,
  MonitorAggregate,
  MonitorCreateCommand,
  MonitorDirection,
  MonitorFilter,
  MonitorGroupBy,
  MonitorKind,
  MonitorOperator,
  MonitorPopulation,
  MonitorRollupSource,
  MonitorSeverity,
  MonitorSourceType,
  MonitorSources,
  MonitorSpec,
  MonitorWeekday,
} from "@/lib/monitor-api";

// The monitor authoring form's model. Defaults and limits are the documented
// ones (openapi.yaml MonitorSpec / MonitorFilter; README "Monitors"; the
// engine's Normalize and Validate in internal/domain/monitor/spec.go). The
// engine fills the same defaults on save and validates everything again;
// client checks only catch mistakes early and point at the field.

export const MONITOR_DEFAULTS = {
  severity: "medium" as MonitorSeverity,
  /** New rollup monitors count all activity: an alarm should see records held out of training too. */
  population: "all_activity" as MonitorPopulation,
  thresholdWindowMinutes: 15,
  thresholdStepMinutes: 15,
  changePointWindowMinutes: 60,
  settleSeconds: 300,
  /** The engine rejects shorter delays: windows would be evaluated before late records are ingested. */
  minSettleSeconds: 60,
  maxSettleSeconds: 3600,
  maxGroups: 1000,
  maxGroupsLimit: 10000,
  baselineWeeks: 8,
  minBaselinePoints: 4,
  zThreshold: 4,
  direction: "up" as MonitorDirection,
  minObserved: 0,
  minAbsChange: 0,
  scaleFloorFraction: 0.1,
  thresholdConsecutive: 1,
  changePointConsecutive: 2,
  resolveAfter: 3,
  cooldownMinutes: 0,
  unusualLookbackDays: 30,
  unusualMaxShare: 0.05,
  unusualMinBaselineRows: 50,
  minGroupCount: 1,
  titleTemplate: "Monitor {monitor_name}: {group}",
};

export const MONITOR_LIMITS = {
  replayWindows: 1000,
  replaySeriesWindows: 500000,
  /** Events a job stores; result.events_truncated reports more. */
  replayEvents: 10000,
  suppressionWindows: 20,
  filterValues: 200,
  scenarioFilter: 50,
  titleTemplate: 200,
  description: 2000,
};

/** Step sizes on the 15-minute grid that divide a day (spec.go validateWindow). */
export const STEP_MINUTES = [15, 30, 45, 60, 90, 120, 180, 240, 360, 480, 720, 1440];
export const WEEKDAYS: MonitorWeekday[] = ["mon", "tue", "wed", "thu", "fri", "sat", "sun"];
export const DECISION_OUTCOMES: DecisionOutcome[] = ["approve", "review", "block_and_review", "decline"];
export const TITLE_PLACEHOLDERS = ["monitor_name", "group", "severity", "window_start", "window_end"];
const NAME = /^[a-z][a-z0-9_]{0,62}$/;
const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
const CLOCK = /^([01][0-9]|2[0-3]):([0-5][0-9])$/;

export type PartitionMode = "all" | "in" | "not_in" | "unusual";

export type FilterDraft = {
  partitionMode: PartitionMode;
  partitionValues: string;
  lookbackDays: string;
  maxShare: string;
  minBaselineRows: string;
  scenarioIds: string;
  outcomes: DecisionOutcome[];
};

export type SuppressionDraft = { key: number; days: MonitorWeekday[]; start: string; end: string };

export type MonitorDraft = {
  name: string;
  description: string;
  severity: MonitorSeverity;
  enabled: boolean;
  kind: MonitorKind;
  sourceType: MonitorSourceType;
  rollupId: string;
  /**
   * Rollup rows counted. "" only for a saved monitor whose spec carries no
   * population: the form then sends none and the engine keeps the stored value.
   */
  population: MonitorPopulation | "";
  groupBy: MonitorGroupBy;
  aggregate: MonitorAggregate;
  minGroupCount: string;
  filter: FilterDraft;
  ratio: boolean;
  denominator: FilterDraft;
  minDenominator: string;
  windowMinutes: string;
  stepMinutes: string;
  settleSeconds: string;
  operator: MonitorOperator;
  thresholdValue: string;
  baselineWeeks: string;
  minBaselinePoints: string;
  zThreshold: string;
  direction: MonitorDirection;
  minObserved: string;
  minAbsChange: string;
  scaleFloorFraction: string;
  consecutiveWindows: string;
  resolveAfterWindows: string;
  cooldownMinutes: string;
  suppression: SuppressionDraft[];
  maxGroups: string;
  routeCase: boolean;
  inboxId: string;
  titleTemplate: string;
};

let suppressionKey = 1;
export const newSuppression = (value?: Partial<SuppressionDraft>): SuppressionDraft => ({ key: suppressionKey++, days: [], start: "", end: "", ...value });

export function emptyFilter(): FilterDraft {
  return {
    partitionMode: "all",
    partitionValues: "",
    lookbackDays: String(MONITOR_DEFAULTS.unusualLookbackDays),
    maxShare: String(MONITOR_DEFAULTS.unusualMaxShare),
    minBaselineRows: String(MONITOR_DEFAULTS.unusualMinBaselineRows),
    scenarioIds: "",
    outcomes: [],
  };
}

export function emptyDraft(): MonitorDraft {
  return {
    name: "",
    description: "",
    severity: MONITOR_DEFAULTS.severity,
    enabled: true,
    kind: "threshold",
    sourceType: "rollup",
    rollupId: "",
    population: MONITOR_DEFAULTS.population,
    groupBy: "group",
    aggregate: "count",
    minGroupCount: String(MONITOR_DEFAULTS.minGroupCount),
    filter: emptyFilter(),
    ratio: false,
    denominator: emptyFilter(),
    minDenominator: "0",
    windowMinutes: String(MONITOR_DEFAULTS.thresholdWindowMinutes),
    stepMinutes: String(MONITOR_DEFAULTS.thresholdStepMinutes),
    settleSeconds: String(MONITOR_DEFAULTS.settleSeconds),
    operator: ">=",
    thresholdValue: "",
    baselineWeeks: String(MONITOR_DEFAULTS.baselineWeeks),
    minBaselinePoints: String(MONITOR_DEFAULTS.minBaselinePoints),
    zThreshold: String(MONITOR_DEFAULTS.zThreshold),
    direction: MONITOR_DEFAULTS.direction,
    minObserved: String(MONITOR_DEFAULTS.minObserved),
    minAbsChange: String(MONITOR_DEFAULTS.minAbsChange),
    scaleFloorFraction: String(MONITOR_DEFAULTS.scaleFloorFraction),
    consecutiveWindows: String(MONITOR_DEFAULTS.thresholdConsecutive),
    resolveAfterWindows: String(MONITOR_DEFAULTS.resolveAfter),
    cooldownMinutes: String(MONITOR_DEFAULTS.cooldownMinutes),
    suppression: [],
    maxGroups: String(MONITOR_DEFAULTS.maxGroups),
    routeCase: false,
    inboxId: "",
    titleTemplate: "",
  };
}

/** Switching the test adjusts the fields whose defaults depend on it. */
export function withKind(draft: MonitorDraft, kind: MonitorKind): MonitorDraft {
  if (kind === draft.kind) return draft;
  const next = { ...draft, kind };
  if (kind === "change_point") {
    next.windowMinutes = String(MONITOR_DEFAULTS.changePointWindowMinutes);
    next.stepMinutes = String(MONITOR_DEFAULTS.changePointWindowMinutes);
    if (draft.consecutiveWindows === String(MONITOR_DEFAULTS.thresholdConsecutive)) next.consecutiveWindows = String(MONITOR_DEFAULTS.changePointConsecutive);
    next.ratio = false;
  } else if (draft.consecutiveWindows === String(MONITOR_DEFAULTS.changePointConsecutive)) {
    next.consecutiveWindows = String(MONITOR_DEFAULTS.thresholdConsecutive);
  }
  return next;
}

/** Switching the source keeps the grouping valid for it. */
export function withSource(draft: MonitorDraft, sourceType: MonitorSourceType): MonitorDraft {
  if (sourceType === draft.sourceType) return draft;
  return {
    ...draft,
    sourceType,
    rollupId: sourceType === "rollup" ? draft.rollupId : "",
    groupBy: sourceType === "rollup" ? "group" : "none",
    aggregate: "count",
    filter: emptyFilter(),
    denominator: emptyFilter(),
  };
}

// Choosing a rollup keeps the metric when the new rollup supports it, and keeps
// partition filters only on the first choice (an example's values) when the
// rollup has a partition field: values from another rollup mean nothing here.
export function withRollup(draft: MonitorDraft, rollupId: string, rollup: MonitorRollupSource | undefined): MonitorDraft {
  if (rollupId === draft.rollupId) return draft;
  const keepFilters = draft.rollupId === "" && isPartitionedRollup(rollup);
  return {
    ...draft,
    rollupId,
    aggregate: availableAggregates(draft, rollup).includes(draft.aggregate) ? draft.aggregate : "count",
    filter: keepFilters ? draft.filter : emptyFilter(),
    denominator: keepFilters ? draft.denominator : emptyFilter(),
  };
}

const list = (text: string) => text.split(/[\n,]/).map((item) => item.trim()).filter(Boolean);

function filterDraftFrom(filter: MonitorFilter | undefined): FilterDraft {
  const draft = emptyFilter();
  const p = filter?.partitions;
  if (p?.in) { draft.partitionMode = "in"; draft.partitionValues = p.in.join("\n"); }
  else if (p?.not_in) { draft.partitionMode = "not_in"; draft.partitionValues = p.not_in.join("\n"); }
  else if (p?.unusual) {
    draft.partitionMode = "unusual";
    draft.lookbackDays = String(p.unusual.lookback_days ?? MONITOR_DEFAULTS.unusualLookbackDays);
    draft.maxShare = String(p.unusual.max_share ?? MONITOR_DEFAULTS.unusualMaxShare);
    draft.minBaselineRows = String(p.unusual.min_baseline_rows ?? MONITOR_DEFAULTS.unusualMinBaselineRows);
  }
  draft.scenarioIds = (filter?.scenario_ids ?? []).join("\n");
  draft.outcomes = filter?.outcomes ?? [];
  return draft;
}

/** Fills the form from a saved monitor (or a template's create command). */
export function draftFrom(source: Pick<Monitor, "name" | "description" | "severity" | "spec"> & { enabled?: boolean }): MonitorDraft {
  const spec = source.spec;
  const d = emptyDraft();
  const cp = spec.change_point;
  const kind = spec.kind;
  return {
    ...d,
    name: source.name,
    description: source.description ?? "",
    severity: source.severity ?? d.severity,
    enabled: source.enabled ?? true,
    kind,
    sourceType: spec.source.type,
    rollupId: spec.source.rollup_definition_id ?? "",
    population: spec.source.type === "rollup" ? spec.source.population ?? "" : MONITOR_DEFAULTS.population,
    groupBy: spec.group_by ?? (spec.source.type === "decision_counts" ? "none" : "group"),
    aggregate: spec.metric.aggregate,
    minGroupCount: String(spec.metric.min_group_count ?? MONITOR_DEFAULTS.minGroupCount),
    filter: filterDraftFrom(spec.metric.filter),
    ratio: Boolean(spec.metric.ratio),
    denominator: filterDraftFrom(spec.metric.ratio?.denominator),
    minDenominator: String(spec.metric.ratio?.min_denominator ?? 0),
    windowMinutes: String(spec.window?.minutes ?? (kind === "change_point" ? MONITOR_DEFAULTS.changePointWindowMinutes : MONITOR_DEFAULTS.thresholdWindowMinutes)),
    stepMinutes: String(spec.window?.step_minutes ?? (kind === "change_point" ? MONITOR_DEFAULTS.changePointWindowMinutes : MONITOR_DEFAULTS.thresholdStepMinutes)),
    settleSeconds: String(spec.window?.settle_seconds ?? MONITOR_DEFAULTS.settleSeconds),
    operator: spec.threshold?.operator ?? d.operator,
    thresholdValue: spec.threshold ? String(spec.threshold.value) : "",
    baselineWeeks: String(cp?.baseline_weeks ?? MONITOR_DEFAULTS.baselineWeeks),
    minBaselinePoints: String(cp?.min_baseline_points ?? MONITOR_DEFAULTS.minBaselinePoints),
    zThreshold: String(cp?.z_threshold ?? MONITOR_DEFAULTS.zThreshold),
    direction: cp?.direction ?? MONITOR_DEFAULTS.direction,
    minObserved: String(cp?.min_observed ?? MONITOR_DEFAULTS.minObserved),
    minAbsChange: String(cp?.min_abs_change ?? MONITOR_DEFAULTS.minAbsChange),
    scaleFloorFraction: String(cp?.scale_floor_fraction ?? MONITOR_DEFAULTS.scaleFloorFraction),
    consecutiveWindows: String(spec.confirmation?.consecutive_windows ?? (kind === "change_point" ? MONITOR_DEFAULTS.changePointConsecutive : MONITOR_DEFAULTS.thresholdConsecutive)),
    resolveAfterWindows: String(spec.confirmation?.resolve_after_windows ?? MONITOR_DEFAULTS.resolveAfter),
    cooldownMinutes: String(spec.confirmation?.update_cooldown_minutes ?? MONITOR_DEFAULTS.cooldownMinutes),
    suppression: (spec.suppression_windows ?? []).map((w) => newSuppression({ days: [...w.days], start: w.start, end: w.end })),
    maxGroups: String(spec.max_groups ?? MONITOR_DEFAULTS.maxGroups),
    routeCase: Boolean(spec.case),
    inboxId: spec.case?.inbox_id ?? "",
    titleTemplate: spec.case?.title_template ?? "",
  };
}

const num = (text: string) => (text.trim() === "" ? Number.NaN : Number(text));
const int = (text: string) => {
  const value = num(text);
  return Number.isInteger(value) ? value : Number.NaN;
};

function filterFromDraft(draft: FilterDraft, sourceType: MonitorSourceType, allowUnusual: boolean): MonitorFilter | undefined {
  const filter: MonitorFilter = {};
  if (sourceType === "rollup") {
    if (draft.partitionMode === "in") filter.partitions = { in: list(draft.partitionValues) };
    if (draft.partitionMode === "not_in") filter.partitions = { not_in: list(draft.partitionValues) };
    if (draft.partitionMode === "unusual" && allowUnusual)
      filter.partitions = { unusual: { lookback_days: int(draft.lookbackDays), max_share: num(draft.maxShare), min_baseline_rows: int(draft.minBaselineRows) } };
  } else {
    const ids = list(draft.scenarioIds);
    if (ids.length) filter.scenario_ids = ids;
    if (draft.outcomes.length) filter.outcomes = [...draft.outcomes];
  }
  return Object.keys(filter).length ? filter : undefined;
}

/** The spec the API receives. Only call it on a draft without validation errors. */
export function specFromDraft(draft: MonitorDraft): MonitorSpec {
  const spec: MonitorSpec = {
    kind: draft.kind,
    source: draft.sourceType === "rollup"
      ? { type: "rollup", rollup_definition_id: draft.rollupId, ...(draft.population ? { population: draft.population } : {}) }
      : { type: "decision_counts" },
    group_by: draft.groupBy,
    metric: { aggregate: draft.aggregate },
    window: { minutes: int(draft.windowMinutes), step_minutes: int(draft.stepMinutes), settle_seconds: int(draft.settleSeconds) },
    confirmation: { consecutive_windows: int(draft.consecutiveWindows), resolve_after_windows: int(draft.resolveAfterWindows), update_cooldown_minutes: int(draft.cooldownMinutes) },
    max_groups: int(draft.maxGroups),
  };
  const filter = filterFromDraft(draft.filter, draft.sourceType, true);
  if (filter) spec.metric.filter = filter;
  if (draft.aggregate === "distinct_groups") spec.metric.min_group_count = int(draft.minGroupCount);
  if (draft.ratio && draft.kind === "threshold") spec.metric.ratio = { denominator: filterFromDraft(draft.denominator, draft.sourceType, false) ?? {}, min_denominator: num(draft.minDenominator) };
  if (draft.kind === "threshold") spec.threshold = { operator: draft.operator, value: num(draft.thresholdValue) };
  else
    spec.change_point = {
      baseline_weeks: int(draft.baselineWeeks),
      min_baseline_points: int(draft.minBaselinePoints),
      z_threshold: num(draft.zThreshold),
      direction: draft.direction,
      min_observed: num(draft.minObserved),
      min_abs_change: num(draft.minAbsChange),
      scale_floor_fraction: num(draft.scaleFloorFraction),
    };
  if (draft.suppression.length) spec.suppression_windows = draft.suppression.map((w) => ({ days: WEEKDAYS.filter((d) => w.days.includes(d)), start: w.start, end: w.end }));
  if (draft.routeCase) spec.case = { inbox_id: draft.inboxId, ...(draft.titleTemplate.trim() ? { title_template: draft.titleTemplate.trim() } : {}) };
  return spec;
}

export function createCommandFromDraft(draft: MonitorDraft): MonitorCreateCommand {
  return { name: draft.name.trim(), ...(draft.description.trim() ? { description: draft.description.trim() } : {}), severity: draft.severity, spec: specFromDraft(draft), enabled: draft.enabled };
}

export type DraftErrors = Record<string, string>;

export const isNumericRollup = (source?: MonitorRollupSource) => source?.value_type === "int" || source?.value_type === "float";
export const isPartitionedRollup = (source?: MonitorRollupSource) => Boolean(source?.partition_field);

/** Aggregates the chosen source supports (spec.go validateMetric). */
export function availableAggregates(draft: Pick<MonitorDraft, "sourceType" | "groupBy">, source?: MonitorRollupSource): MonitorAggregate[] {
  if (draft.sourceType === "decision_counts") return ["count"];
  const out: MonitorAggregate[] = ["count"];
  if (isNumericRollup(source)) out.push("sum", "mean");
  if (isPartitionedRollup(source)) out.push("distinct_partitions");
  if (draft.groupBy === "none") out.push("distinct_groups");
  return out;
}

function filterErrors(draft: FilterDraft, sourceType: MonitorSourceType, source: MonitorRollupSource | undefined, field: string, errors: DraftErrors) {
  if (sourceType === "rollup") {
    if (draft.partitionMode === "all") return;
    if (!isPartitionedRollup(source)) { errors[field] = "Partition filters need a rollup with a partition field."; return; }
    if (draft.partitionMode === "unusual") {
      const lookback = int(draft.lookbackDays), share = num(draft.maxShare), rows = int(draft.minBaselineRows);
      if (!(lookback >= 7 && lookback <= 60)) errors[field] = "Look-back must be a whole number of days from 7 to 60.";
      else if (!(share > 0 && share <= 0.5)) errors[field] = "The usual share must be above 0 and at most 0.5.";
      else if (!(rows >= 1)) errors[field] = "Minimum baseline rows must be a whole number of at least 1.";
      return;
    }
    const values = list(draft.partitionValues);
    if (values.length < 1 || values.length > MONITOR_LIMITS.filterValues) errors[field] = `List 1 to ${MONITOR_LIMITS.filterValues} partition values.`;
    else if (values.some((value) => new TextEncoder().encode(value).length > 512)) errors[field] = "Each partition value must be at most 512 bytes.";
    return;
  }
  const ids = list(draft.scenarioIds);
  if (ids.length > MONITOR_LIMITS.scenarioFilter) errors[field] = `List at most ${MONITOR_LIMITS.scenarioFilter} scenario ids.`;
  else if (ids.some((id) => !UUID.test(id) || /^0{8}-0{4}-0{4}-0{4}-0{12}$/.test(id))) errors[field] = "Scenario ids must be lowercase UUIDs.";
}

/** Mirrors the engine's checks (spec.go Validate; service validateMonitorFields). */
export function validateDraft(draft: MonitorDraft, sources: MonitorSources | undefined): DraftErrors {
  const errors: DraftErrors = {};
  if (!NAME.test(draft.name.trim())) errors.name = "Start with a lowercase letter; use lowercase letters, digits and underscores (at most 63).";
  if (new TextEncoder().encode(draft.description.trim()).length > MONITOR_LIMITS.description) errors.description = `At most ${MONITOR_LIMITS.description} bytes.`;
  const source = sources?.rollups.find((item) => item.definition_id === draft.rollupId);
  if (draft.sourceType === "rollup") {
    if (!draft.rollupId) errors.source = "Choose a rollup definition.";
    else if (!source) errors.source = "This rollup definition is no longer listed for the tenant.";
    if (draft.groupBy !== "group" && draft.groupBy !== "none") errors.group_by = "Rollup monitors group by the rollup's group field or not at all.";
  } else if (draft.groupBy !== "none" && draft.groupBy !== "scenario") errors.group_by = "Decision-count monitors group by scenario or not at all.";
  if (!availableAggregates(draft, source).includes(draft.aggregate)) {
    errors["metric.aggregate"] =
      draft.aggregate === "distinct_groups" ? "Distinct groups needs a rollup source and no grouping."
        : draft.aggregate === "distinct_partitions" ? "Distinct partitions needs a partitioned rollup."
          : draft.sourceType === "decision_counts" ? "Decision counts support count only." : "Sum and mean need a rollup with a numeric value field.";
  }
  if (draft.aggregate === "distinct_groups" && !(int(draft.minGroupCount) >= 1)) errors["metric.min_group_count"] = "A whole number of at least 1.";
  filterErrors(draft.filter, draft.sourceType, source, "metric.filter", errors);
  if (draft.ratio) {
    if (draft.kind !== "threshold") errors["metric.ratio"] = "Change-point monitors do not accept a ratio; use a threshold on the ratio.";
    else if (draft.aggregate !== "count" && draft.aggregate !== "sum") errors["metric.ratio"] = "A ratio is only for count and sum.";
    else if (draft.denominator.partitionMode === "unusual") errors["metric.ratio"] = "The denominator cannot use the unusual-partition filter.";
    else {
      filterErrors(draft.denominator, draft.sourceType, source, "metric.ratio", errors);
      if (!(num(draft.minDenominator) >= 0)) errors["metric.ratio"] = errors["metric.ratio"] ?? "Minimum denominator must be zero or more.";
    }
  }
  const minutes = int(draft.windowMinutes), step = int(draft.stepMinutes), settle = int(draft.settleSeconds);
  if (!(minutes >= 15 && minutes <= 1440 && minutes % 15 === 0)) errors["window.minutes"] = "A multiple of 15 from 15 to 1440.";
  if (!STEP_MINUTES.includes(step)) errors["window.step_minutes"] = "A multiple of 15 that divides a day.";
  else if (!errors["window.minutes"] && step > minutes) errors["window.step_minutes"] = "The step must not exceed the window (windows would leave gaps).";
  if (!(settle >= MONITOR_DEFAULTS.minSettleSeconds && settle <= MONITOR_DEFAULTS.maxSettleSeconds)) errors["window.settle_seconds"] = `Whole seconds from ${MONITOR_DEFAULTS.minSettleSeconds} to ${MONITOR_DEFAULTS.maxSettleSeconds}; a shorter delay evaluates windows before late records are ingested.`;
  if (draft.kind === "change_point" && (minutes !== 60 || step !== 60)) errors["window.minutes"] = "Change-point monitors use one-hour windows stepping every hour (same hour of the week baseline).";
  if (draft.kind === "threshold") {
    if (!Number.isFinite(num(draft.thresholdValue))) errors["threshold.value"] = "Enter the threshold as a number.";
  } else {
    const weeks = int(draft.baselineWeeks), points = int(draft.minBaselinePoints), z = num(draft.zThreshold);
    if (!(weeks >= 4 && weeks <= 12)) errors["change_point.baseline_weeks"] = "A whole number of weeks from 4 to 12.";
    if (!(points >= 3 && points <= (Number.isFinite(weeks) ? weeks : 12))) errors["change_point.min_baseline_points"] = "A whole number from 3 to the baseline weeks.";
    if (!(z >= 2 && z <= 20)) errors["change_point.z_threshold"] = "From 2 to 20.";
    if (!(num(draft.minObserved) >= 0)) errors["change_point.min_observed"] = "Zero or more.";
    if (!(num(draft.minAbsChange) >= 0)) errors["change_point.min_abs_change"] = "Zero or more.";
    const floor = num(draft.scaleFloorFraction);
    if (!(floor >= 0 && floor <= 1)) errors["change_point.scale_floor_fraction"] = "From 0 to 1.";
  }
  const consecutive = int(draft.consecutiveWindows), resolve = int(draft.resolveAfterWindows), cooldown = int(draft.cooldownMinutes);
  if (!(consecutive >= 1 && consecutive <= 12)) errors["confirmation.consecutive_windows"] = "A whole number from 1 to 12.";
  if (!(resolve >= 1 && resolve <= 96)) errors["confirmation.resolve_after_windows"] = "A whole number from 1 to 96.";
  if (!(cooldown >= 0 && cooldown <= 1440)) errors["confirmation.update_cooldown_minutes"] = "Whole minutes from 0 to 1440.";
  if (draft.suppression.length > MONITOR_LIMITS.suppressionWindows) errors.suppression_windows = `At most ${MONITOR_LIMITS.suppressionWindows} suppression windows.`;
  draft.suppression.forEach((w, index) => {
    const key = `suppression_windows.${index}`;
    const clock = (value: string) => CLOCK.test(value) && Number(value.slice(3)) % 15 === 0;
    if (w.days.length === 0) errors[key] = "Choose at least one day.";
    else if (!clock(w.start) || !clock(w.end)) errors[key] = "Start and end are HH:MM (UTC) on a 15-minute boundary.";
    else if (w.start === w.end) errors[key] = "Start and end must differ.";
  });
  const maxGroups = int(draft.maxGroups);
  if (!(maxGroups >= 1 && maxGroups <= MONITOR_DEFAULTS.maxGroupsLimit)) errors.max_groups = `A whole number from 1 to ${MONITOR_DEFAULTS.maxGroupsLimit.toLocaleString("en-GB")}.`;
  if (draft.routeCase) {
    if (!UUID.test(draft.inboxId)) errors["case.inbox_id"] = "Choose the inbox that receives monitor cases.";
    const template = draft.titleTemplate.trim();
    const unknown = [...template.matchAll(/\{([a-z_]*)\}/g)].map((m) => m[1]).find((name) => !TITLE_PLACEHOLDERS.includes(name));
    if (new TextEncoder().encode(template).length > MONITOR_LIMITS.titleTemplate) errors["case.title_template"] = `At most ${MONITOR_LIMITS.titleTemplate} bytes.`;
    else if (unknown !== undefined) errors["case.title_template"] = `Unknown placeholder {${unknown}}; use ${TITLE_PLACEHOLDERS.map((p) => `{${p}}`).join(", ")}.`;
    else if (/[\r\n]/.test(template)) errors["case.title_template"] = "One line only.";
  }
  return errors;
}

/**
 * Maps a structured field error path (error.details.fields[].path, e.g.
 * "spec.window.settle_seconds" or "spec.suppression_windows[0].start") to the
 * form field that shows it. Paths the form has no control for return
 * undefined and are shown as a general error.
 */
export function formFieldForPath(path: string): string | undefined {
  const p = path.startsWith("spec.") ? path.slice(5) : path;
  if (!p || p === "spec") return undefined;
  if (p === "source.population") return "source.population";
  if (p === "source" || p.startsWith("source.")) return "source";
  if (p.startsWith("metric.filter")) return "metric.filter";
  if (p === "metric.ratio.min_denominator") return "metric.ratio.min";
  if (p.startsWith("metric.ratio")) return "metric.ratio";
  const suppression = /^suppression_windows(?:\[(\d+)\])?/.exec(p);
  if (suppression) return suppression[1] !== undefined ? `suppression_windows.${suppression[1]}` : "suppression_windows";
  if (p === "window") return "window.minutes";
  if (p === "threshold") return "threshold.value";
  if (p === "case") return "case.inbox_id";
  return FORM_FIELDS.find((field) => p === field || p.startsWith(`${field}.`) || p.startsWith(`${field}[`));
}

/** Form fields that show a server error directly under their control. */
const FORM_FIELDS = [
  "name", "description", "severity", "group_by", "metric.aggregate", "metric.min_group_count",
  "window.minutes", "window.step_minutes", "window.settle_seconds", "threshold.operator", "threshold.value",
  "change_point.baseline_weeks", "change_point.min_baseline_points", "change_point.z_threshold", "change_point.direction",
  "change_point.min_observed", "change_point.min_abs_change", "change_point.scale_floor_fraction",
  "confirmation.consecutive_windows", "confirmation.resolve_after_windows", "confirmation.update_cooldown_minutes",
  "case.inbox_id", "case.title_template", "max_groups",
];

/**
 * Fallback for errors without structured fields: maps an engine validation
 * message to the form field it names. The engine
 * returns {"error": {"code": "invalid_request", "message": "<path> ..."}}
 * with the spec path first (spec.go); messages without a known path stay
 * general.
 */
const SERVER_FIELDS = [
  "source.population", "source.rollup_definition_id", "group_by", "metric.aggregate", "metric.min_group_count", "metric.filter", "metric.ratio",
  "window.minutes", "window.step_minutes", "window.settle_seconds", "threshold.operator", "threshold.value",
  "change_point.baseline_weeks", "change_point.min_baseline_points", "change_point.z_threshold", "change_point.direction",
  "change_point.min_observed", "change_point.scale_floor_fraction", "change_point monitors do not accept a ratio",
  "confirmation.consecutive_windows", "confirmation.resolve_after_windows", "confirmation.update_cooldown_minutes",
  "suppression_windows[", "case.inbox_id", "case.title_template", "max_groups", "name", "description", "severity",
];
export function serverField(message: string): string | undefined {
  const match = SERVER_FIELDS.find((prefix) => message.startsWith(prefix + (prefix.endsWith("[") ? "" : " ")) || message.startsWith(prefix + ".") || message.startsWith(prefix + ":"));
  if (!match) return undefined;
  if (match === "source.rollup_definition_id") return "source";
  if (match === "change_point monitors do not accept a ratio") return "metric.ratio";
  if (match === "suppression_windows[") {
    const index = /^suppression_windows\[(\d+)\]/.exec(message)?.[1];
    return index !== undefined ? `suppression_windows.${index}` : "suppression_windows";
  }
  if (match === "threshold.operator") return "threshold.value";
  return match;
}

/**
 * Windows a replay over (from, to] evaluates: window ends on the step grid
 * since the Unix epoch (README "Windows"). The engine also leaves out windows
 * ending after now − settle; this count is an upper bound for the limits.
 */
export function replayWindowCount(fromMs: number, toMs: number, stepMinutes: number) {
  const step = stepMinutes * 60000;
  if (!(step > 0) || !(toMs > fromMs)) return 0;
  return Math.floor(toMs / step) - Math.floor(fromMs / step);
}

export function replayLimitError(fromMs: number, toMs: number, stepMinutes: number, maxGroups: number): string | undefined {
  if (!Number.isFinite(fromMs) || !Number.isFinite(toMs)) return "Choose the start and end of the period.";
  if (!(toMs > fromMs)) return "The end must be after the start.";
  const windows = replayWindowCount(fromMs, toMs, stepMinutes);
  if (windows === 0) return "No complete window ends in this period.";
  if (windows > MONITOR_LIMITS.replayWindows) return `A replay may cover at most ${MONITOR_LIMITS.replayWindows.toLocaleString("en-GB")} windows (this one covers ${windows.toLocaleString("en-GB")}); shorten the period.`;
  if (windows * maxGroups > MONITOR_LIMITS.replaySeriesWindows)
    return `Windows × max groups must be at most ${MONITOR_LIMITS.replaySeriesWindows.toLocaleString("en-GB")} (is ${(windows * maxGroups).toLocaleString("en-GB")}); shorten the period or lower max groups.`;
  return undefined;
}

/**
 * Starting points shaped like the README's four catalogue monitors
 * (internal/service/testdata/monitors/*.json), with neutral names and
 * placeholder partition values. They carry no source: pick the tenant's
 * rollup definition, and replace the partition values with the tenant's own.
 */
export type MonitorTemplate = { id: string; label: string; summary: string; command: Omit<MonitorCreateCommand, "spec"> & { spec: Omit<MonitorSpec, "source"> } };

export const MONITOR_TEMPLATES: MonitorTemplate[] = [
  {
    id: "unusual_client_share",
    label: "Unusual client share per group",
    summary: "Hourly, per group: share of rows from partition values the group rarely uses (at most 5% of its last 30 days) above 0.2, with at least 20 rows. Needs a rollup partitioned by the client field.",
    command: {
      name: "unusual_client_share",
      description: "More than 20% of a group's rows in one hour come from a client other than its usual ones (usual: more than 5% of the group's rows over the previous 30 days).",
      severity: "medium",
      spec: {
        kind: "threshold",
        group_by: "group",
        metric: { aggregate: "count", filter: { partitions: { unusual: { lookback_days: 30, max_share: 0.05, min_baseline_rows: 50 } } }, ratio: { denominator: {}, min_denominator: 20 } },
        window: { minutes: 60, step_minutes: 60, settle_seconds: 300 },
        threshold: { operator: ">", value: 0.2 },
        confirmation: { consecutive_windows: 1, resolve_after_windows: 1, update_cooldown_minutes: 60 },
        max_groups: 1000,
      },
    },
  },
  {
    id: "failures_across_groups",
    label: "Failures spread across groups",
    summary: "Every 15 minutes, tenant-wide: the number of groups with at least one row in the listed partition values reaches 3.",
    command: {
      name: "failures_across_groups",
      description: "Rows with the listed failure reason appear for at least 3 groups in one 15-minute window.",
      severity: "high",
      spec: {
        kind: "threshold",
        group_by: "none",
        metric: { aggregate: "distinct_groups", filter: { partitions: { in: ["insufficient_funds"] } }, min_group_count: 1 },
        window: { minutes: 15, step_minutes: 15, settle_seconds: 120 },
        threshold: { operator: ">=", value: 3 },
        confirmation: { consecutive_windows: 1, resolve_after_windows: 4, update_cooldown_minutes: 60 },
        max_groups: 1000,
      },
    },
  },
  {
    id: "repeated_failures_per_group",
    label: "Repeated failures per group",
    summary: "One hour sliding every 15 minutes, per group: rows in the listed partition values reach 20.",
    command: {
      name: "repeated_failures_per_group",
      description: "At least 20 rows with the listed failure reason for one group within an hour.",
      severity: "medium",
      spec: {
        kind: "threshold",
        group_by: "group",
        metric: { aggregate: "count", filter: { partitions: { in: ["insufficient_funds"] } } },
        window: { minutes: 60, step_minutes: 15, settle_seconds: 120 },
        threshold: { operator: ">=", value: 20 },
        confirmation: { consecutive_windows: 1, resolve_after_windows: 4, update_cooldown_minutes: 60 },
        max_groups: 1000,
      },
    },
  },
  {
    id: "permission_change_outside_window",
    label: "Permission change outside the change window",
    summary: "Every 15 minutes, per group: any row in the listed event names, suppressed during a weekly declared change window (Saturday 22:00 to 02:00 UTC).",
    command: {
      name: "permission_change_outside_window",
      description: "A permission or role-policy change event outside the declared weekly change window. Replace the event names with the ones your audit records use.",
      severity: "critical",
      spec: {
        kind: "threshold",
        group_by: "group",
        metric: { aggregate: "count", filter: { partitions: { in: ["role_policy_changed", "permission_set_changed"] } } },
        window: { minutes: 15, step_minutes: 15, settle_seconds: 120 },
        threshold: { operator: ">=", value: 1 },
        confirmation: { consecutive_windows: 1, resolve_after_windows: 1, update_cooldown_minutes: 60 },
        suppression_windows: [{ days: ["sat"], start: "22:00", end: "02:00" }],
        max_groups: 1000,
      },
    },
  },
];

export function draftFromTemplate(template: MonitorTemplate, current: MonitorDraft): MonitorDraft {
  const { spec, ...rest } = template.command;
  const draft = draftFrom({ name: rest.name, description: rest.description ?? "", severity: rest.severity ?? "medium", spec: { ...spec, source: { type: "rollup", rollup_definition_id: current.sourceType === "rollup" ? current.rollupId : "" } } as MonitorSpec });
  // Keep the counted population and the case route the author already chose.
  return { ...draft, population: current.population || MONITOR_DEFAULTS.population, routeCase: current.routeCase, inboxId: current.inboxId, titleTemplate: current.titleTemplate };
}
