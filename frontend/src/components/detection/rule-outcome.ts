/** Plain-language rule outcome; `skipped` (unknown because data was missing) is kept distinct from `no_hit`. */
export function ruleOutcomeLabel(outcome: string) {
  switch (outcome.toLowerCase()) {
    case "hit":
      return "Hit";
    case "no_hit":
      return "No hit";
    case "skipped":
      return "Skipped: missing data";
    case "snoozed":
      return "Snoozed";
    default:
      return outcome.replace(/_/g, " ");
  }
}
