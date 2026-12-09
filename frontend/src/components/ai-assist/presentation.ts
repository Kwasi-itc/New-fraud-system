import type { Evidence } from "@/lib/adaptation-api";

export type DisplayReferences = ReadonlyMap<string, string>;
const object = (value: unknown): Record<string, unknown> =>
  value && typeof value === "object" && !Array.isArray(value) ? value as Record<string, unknown> : {};
const text = (value: unknown) => typeof value === "string" ? value.trim() : "";
const words = (value: string) => value.replaceAll("_", " ").replace(/^./, c => c.toUpperCase());

export function evidenceTitle(evidence: Evidence): string {
  const display = evidence.display ?? {};
  const kind = evidence.source_type || text(display.kind) || evidence.record?.source_type as string || "evidence";
  const name = evidence.source?.name || text(display.name);
  if (name) return displayText(name);
  if (kind === "statistic") {
    const subject = [words(text(display.source)), text(display.object_type), words(text(display.outcome)), text(display.field)].filter(Boolean).join(" · ");
    return [subject || "Statistical summary", text(display.period) ? words(text(display.period)) + " period" : "", typeof display.count === "number" ? display.count.toLocaleString("en-GB") + " records" : ""].filter(Boolean).join(" · ");
  }
  if (kind === "decision" || kind === "ingestion") {
    const amount = typeof display.amount === "number" || typeof display.amount === "string"
      ? [display.amount, display.currency].filter(Boolean).join(" ") : "";
    const stamp = text(display.occurred_at);
    const when = stamp && Number.isFinite(Date.parse(stamp))
      ? new Intl.DateTimeFormat("en-GB", {dateStyle:"medium",timeStyle:"short",timeZone:"UTC"}).format(new Date(stamp)) + " UTC" : "";
    return [kind === "decision" ? "Transaction evaluation" : "Ingested transaction", amount, when].filter(Boolean).join(" · ");
  }
  return ({rule:"Saved rule",historical_rule:"Archived rule",scenario:"Saved scenario",historical_iteration:"Captured scenario version",review:"Investigation review",feedback:"Reviewer feedback",proposal:"Saved proposal",scoring_policy:"Scoring policy",monitor_signal:"Monitor signal",rule_outcome:"Rule case outcomes",anomaly_outcome:"Anomaly band case outcomes",scenario_outcome:"Scenario case outcomes"} as Record<string,string>)[kind] ?? "Saved evidence";
}

export function displayReferences(value: unknown): Map<string, string> {
  const references = new Map<string, string>();
  function visit(item: unknown) {
    if (Array.isArray(item)) { item.forEach(visit); return; }
    const row = object(item);
    const entityType = text(row.entity_type);
    if (entityType && text(row.id)) references.set(text(row.id), text(row.display_name) || words(entityType) + " name unavailable");
    if (text(row.evidence_id)) {
      const evidence = row as unknown as Evidence;
      const name = evidenceTitle(evidence);
      references.set(text(row.evidence_id), name);
      const source = object(row.source);
      if (text(source.rule_id)) references.set(text(source.rule_id), name);
      if (text(source.scenario_id) && text(row.source_type) === "scenario") references.set(text(source.scenario_id), name);
      if (text(row.transaction_id)) references.set(text(row.transaction_id), name);
    }
    if (text(row.observation_id) && text(row.title)) references.set(text(row.observation_id), text(row.title));
    if (text(row.id) && text(row.title)) references.set(text(row.id), text(row.title));
    if (text(row.id) && text(row.name)) references.set(text(row.id), text(row.name));
    for (const key of ["requested_by", "actor_id"]) if (text(row[key])) references.set(text(row[key]), text(row[key+"_name"]) || "Reviewer name unavailable");
    Object.values(row).forEach(child => { if (child && typeof child === "object") visit(child); });
  }
  visit(value);
  return references;
}

const technicalReference = /\b(scenario|historical_rule|rule|statistic|decision|ingestion|historical_iteration|review|feedback|proposal|scoring_policy|monitor_signal|rule_outcome|anomaly_outcome|scenario_outcome):[A-Za-z0-9_:-]+(?:[.][A-Za-z0-9_:-]+)*/g;
const technicalNames: Record<string,string> = {scenario:"saved scenario",rule:"saved rule",historical_rule:"archived rule",statistic:"statistical summary",decision:"transaction evaluation",ingestion:"ingested transaction",historical_iteration:"captured scenario version",review:"investigation review",feedback:"reviewer feedback",proposal:"saved proposal",scoring_policy:"scoring policy",monitor_signal:"monitor signal",rule_outcome:"rule case outcomes",anomaly_outcome:"anomaly band case outcomes",scenario_outcome:"scenario case outcomes"};
const escape = (value: string) => value.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");

// Presentation only. Routing, commands, source snapshots and downloads retain
// their original values. Unknown technical references use explicit fallbacks.
export function displayText(value: string, references: DisplayReferences = new Map()): string {
  let result = value.replace(technicalReference, (full: string, kind: string) =>
    references.get(full) ?? references.get(full.slice(kind.length+1)) ?? technicalNames[kind]);
  for (const [id, name] of [...references].sort((a,b) => b[0].length-a[0].length)) {
    if (id.length < 4 || id === name) continue;
    result = result.replace(new RegExp("(?<![\\p{L}\\p{N}_-])"+escape(id)+"(?![\\p{L}\\p{N}_-])","gu"), () => name);
  }
  return result.replace(/\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b/gi, "saved reference")
    .replace(/\b[0-9a-f]{32,64}\b/gi, "saved reference");
}

const identifierField = /(^|_)(id|ids|uuid|hash|fingerprint|key|token|cursor)$|^(model_revision|source_field|editor_path|evidence_ids)$/i;
export function displayFields(value: unknown, references: DisplayReferences = new Map(), depth = 0): unknown {
  if (typeof value === "string") return displayText(value, references);
  if (value === null || typeof value !== "object") return value;
  if (depth >= 5) return "Additional detail available in the technical export";
  if (Array.isArray(value)) {
    const shown = value.slice(0,20).map(item => displayFields(item,references,depth+1));
    return value.length > 20 ? [...shown, `${value.length-20} more records in the technical export`] : shown;
  }
  const seen = new Set<string>();
  return Object.fromEntries(Object.entries(value).filter(([key,v]) => !identifierField.test(key) && v !== undefined && v !== null)
    .map(([key,v]) => {
      const base = displayText(words(key), references);
      let caption = base;
      let duplicate = 1;
      while (seen.has(caption)) caption = base + " (" + (++duplicate) + ")";
      seen.add(caption);
      return [caption, displayFields(v,references,depth+1)];
    }));
}
