import type { JSONValue, RuleEvaluationNode } from "@/lib/decision-engine-api";
import { detailedNodes, displayValue, expression, humanField } from "./rule-execution-evidence";
import { AnomalyScoreEvidenceSummary, remainingAnomalyDetails } from "./anomaly-evidence";
import { NullOperandSummary, remainingNullDetails } from "./null-evidence";
import { remainingDetails, StatisticalEvidenceSummary } from "./statistical-evidence";

// Details are rendered generically so that evidence added by later functions
// appears without UI changes. Depth and breadth are bounded; the raw trace
// remains available for anything larger.
const MAX_DEPTH = 4;
const MAX_ENTRIES = 40;

function DetailValue({ value, depth }: { value: JSONValue; depth: number }) {
  if (value === null || typeof value !== "object") {
    return <span className="break-all font-medium text-slate-900">{displayValue(value)}</span>;
  }
  if (depth >= MAX_DEPTH) {
    return <span className="break-all font-mono text-[11px] text-slate-700">{JSON.stringify(value)}</span>;
  }
  if (Array.isArray(value)) {
    if (value.length === 0) return <span className="text-slate-500">None</span>;
    return (
      <ul className="list-disc space-y-1 pl-4">
        {value.slice(0, MAX_ENTRIES).map((item, index) => (
          <li key={index}><DetailValue value={item} depth={depth + 1} /></li>
        ))}
        {value.length > MAX_ENTRIES ? <li className="text-slate-500">{value.length - MAX_ENTRIES} more in the raw trace</li> : null}
      </ul>
    );
  }
  return <DetailEntries record={value} depth={depth + 1} />;
}

function DetailEntries({ record, depth }: { record: Record<string, JSONValue>; depth: number }) {
  const entries = Object.entries(record);
  if (entries.length === 0) return <span className="text-slate-500">None</span>;
  return (
    <dl className={depth > 0 ? "mt-1 grid gap-1.5 border-l border-slate-200 pl-3" : "grid gap-2"}>
      {entries.slice(0, MAX_ENTRIES).map(([key, value]) => (
        <div key={key} className="grid gap-0.5 sm:grid-cols-[minmax(120px,180px)_minmax(0,1fr)] sm:gap-3">
          <dt className="break-all text-slate-500">{humanField(key)}</dt>
          <dd className="min-w-0"><DetailValue value={value} depth={depth} /></dd>
        </div>
      ))}
      {entries.length > MAX_ENTRIES ? <p className="text-slate-500">{entries.length - MAX_ENTRIES} more in the raw trace</p> : null}
    </dl>
  );
}

/** Function details recorded anywhere in this evaluation subtree. Renders nothing when there are none. */
export function EvaluationDetails({ node, className }: { node: RuleEvaluationNode | undefined; className?: string }) {
  const nodes = detailedNodes(node);
  if (nodes.length === 0) return null;
  return (
    <div className={className ?? "space-y-3 border-t border-slate-100 px-4 py-4"}>
      {nodes.map(({ node: detailed, details }, index) => {
        const remaining = remainingNullDetails(remainingAnomalyDetails(detailed.function, remainingDetails(detailed.function, details)));
        return (
          <section key={index} aria-label={`Details for ${detailed.function ?? "expression"}`} className="rounded-lg border border-slate-200 bg-slate-50 p-3 text-xs">
            <div className="mb-2 break-words font-semibold text-[#1f4f96]">{expression(detailed)} · details</div>
            <StatisticalEvidenceSummary functionName={detailed.function} details={details} />
            <AnomalyScoreEvidenceSummary functionName={detailed.function} details={details} />
            <NullOperandSummary details={details} />
            {Object.keys(remaining).length > 0 ? <DetailEntries record={remaining} depth={0} /> : null}
          </section>
        );
      })}
    </div>
  );
}
