"use client";

import { useId } from "react";
import { cn } from "@/lib/utils";
import { weightPercent, type AnomalyExplanation } from "@/lib/anomaly-explanation";

// "Why is this unusual?": the inputs that contributed most to an anomaly
// score, each with a bar (its weight) and the engine's plain sentence. The
// bars are decorative; the weight is also given as text.

export function AnomalyExplanationView({
  explanation,
  title = "Why is this unusual?",
  compact = false,
}: {
  explanation: AnomalyExplanation;
  title?: string;
  compact?: boolean;
}) {
  const headingId = useId();
  if (explanation.status !== "available" || explanation.features.length === 0) {
    return (
      <section aria-labelledby={headingId} className="space-y-1">
        <h3 id={headingId} className="text-[13px] font-semibold text-slate-900">{title}</h3>
        <p role="note" className={cn("rounded-md border px-3 py-2 text-[13px]",
          explanation.status === "unavailable" ? "border-slate-200 bg-slate-50 text-slate-700" : "border-slate-200 bg-white text-slate-700")}>
          {explanation.message}
        </p>
      </section>
    );
  }
  return (
    <section aria-labelledby={headingId} className="space-y-2">
      <h3 id={headingId} className="text-[13px] font-semibold text-slate-900">{title}</h3>
      {compact ? null : <p className="text-[12px] text-slate-500">{explanation.message}</p>}
      <ol aria-label="Inputs that contributed most to the score" className="space-y-2">
        {explanation.features.map((feature) => (
          <li key={feature.feature} className="space-y-1">
            <div className="flex items-center gap-3">
              <span className="w-40 min-w-0 shrink-0 truncate font-mono text-[12px] text-slate-800" title={feature.feature}>{feature.feature}</span>
              <span aria-hidden="true" className="relative h-2 flex-1 overflow-hidden rounded-sm bg-slate-100">
                <span className="absolute inset-y-0 left-0 rounded-sm bg-[#1f4f96]" style={{ width: `${Math.max(2, feature.weight * 100)}%` }} />
              </span>
              <span className="w-16 shrink-0 text-right text-[12px] tabular-nums text-slate-600">
                <span className="sr-only">weight </span>{weightPercent(feature.weight)}
              </span>
            </div>
            <p className="text-[13px] text-slate-700">{feature.statement}</p>
          </li>
        ))}
      </ol>
      {compact ? <p className="text-[12px] text-slate-500">{explanation.message}</p> : null}
    </section>
  );
}
