import { formatInstant } from "@/lib/anomaly-presentation";
import type {
  RulePerformanceCaseOutcomes,
  RulePerformanceDecisionOutcomes,
  RulePerformanceWindow,
} from "@/lib/rule-performance-api";

const integer = new Intl.NumberFormat("en-GB", { maximumFractionDigits: 0 });
const percent = new Intl.NumberFormat("en-GB", { style: "percent", maximumFractionDigits: 1 });

export function formatCount(value: number) {
  return integer.format(value);
}

/** Hits over executions; "—" when the rule did not run in the window. */
export function hitRateText(hits: number, executions: number) {
  return executions > 0 ? percent.format(hits / executions) : "—";
}

/**
 * Precision is shown only when the engine computed it (precision_status "ok"),
 * and always with the confirmed-risk count over the resolved count. Below the
 * engine's minimum resolved sample only the counts are shown.
 */
export function precisionText(cases: RulePerformanceCaseOutcomes, minResolved: number) {
  const counts = `${formatCount(cases.confirmed_risk)} of ${formatCount(cases.resolved)} resolved`;
  if (cases.precision_status === "ok" && cases.precision !== null) {
    return `${percent.format(cases.precision)} (${counts})`;
  }
  if (cases.precision_status === "insufficient_sample" || (cases.resolved > 0 && cases.precision === null)) {
    return `${counts} — needs ${formatCount(minResolved)} for a rate`;
  }
  return "No resolved cases";
}

const DECISION_LABELS: [keyof RulePerformanceDecisionOutcomes, string][] = [
  ["approve", "Approve"],
  ["review", "Review"],
  ["block_and_review", "Block and review"],
  ["decline", "Decline"],
];

/** Non-zero decision outcomes, e.g. "Review 50 · Decline 5"; "None" when every count is zero. */
export function decisionOutcomesText(outcomes: RulePerformanceDecisionOutcomes) {
  const parts = DECISION_LABELS.filter(([key]) => outcomes[key] > 0).map(([key, label]) => `${label} ${formatCount(outcomes[key])}`);
  return parts.length ? parts.join(" · ") : "None";
}

/** "90_100" -> "90–100"; "no_score" -> "No score". */
export function bandLabel(band: string) {
  if (band === "no_score") return "No score";
  const match = /^(\d+)_(\d+)$/.exec(band);
  return match ? `${match[1]}–${match[2]}` : band;
}

const BAND_ORDER = ["90_100", "70_89", "50_69", "0_49", "no_score"];
export function bandRank(band: string) {
  const index = BAND_ORDER.indexOf(band);
  return index === -1 ? BAND_ORDER.length : index;
}

export function windowCoverageText(window: RulePerformanceWindow) {
  const through = `Data through ${formatInstant(window.to)}; the hourly rollup runs about an hour behind live decisions.`;
  if (window.complete) return { through, gap: null };
  const gap = window.covered_from
    ? `Rule performance data starts ${formatInstant(window.covered_from)}, after the start of this ${window.days}-day window (${formatInstant(window.from)}). Earlier decisions are not counted.`
    : "Rule performance has not been rolled up for this workspace yet, so no decisions are counted.";
  return { through, gap };
}
