"use client";

import Link from "next/link";
import { useQuery } from "@tanstack/react-query";
import { anomalyApi, anomalyKeys } from "@/lib/anomaly-api";
import { formatInstant, humanize } from "@/lib/anomaly-presentation";
import { ComparisonView, Disagreements } from "./comparison-view";
import { aliasHref, approvalHref, errorText, Loading, Notice, Section, StatusBadge, useModels } from "./shared";

export function CandidateComparison({ aliasName, modelId }: { aliasName: string; modelId: string }) {
  const { tenant } = useModels();
  const query = useQuery({ queryKey: anomalyKeys.comparison(tenant, modelId), queryFn: () => anomalyApi.getComparison(tenant, modelId), enabled: Boolean(tenant) });
  const candidateQuery = useQuery({ queryKey: anomalyKeys.model(tenant, modelId), queryFn: () => anomalyApi.getModel(tenant, modelId), enabled: Boolean(tenant) });
  const activeId = query.data?.comparison?.active_model_id ?? query.data?.evaluation.compared_model_id ?? null;
  const activeQuery = useQuery({ queryKey: anomalyKeys.model(tenant, activeId ?? ""), queryFn: () => anomalyApi.getModel(tenant, activeId!), enabled: Boolean(tenant && activeId) });
  if (query.isPending) return <Loading>Loading comparison…</Loading>;
  if (query.isError) return <Notice tone="error">{errorText(query.error)}</Notice>;
  const { evaluation, comparison, provisional } = query.data;
  return (
    <div className="space-y-5">
      <header className="space-y-2">
        <h1 className="text-[28px] font-semibold tracking-[-0.04em] text-slate-950">Candidate comparison</h1>
        <div className="flex flex-wrap items-center gap-2 text-[13px] text-slate-600">
          <Link href={aliasHref(aliasName)} className="font-semibold text-[#1f4f96] underline">{aliasName}</Link>
          <span className="font-mono text-xs">{modelId}</span>
          <StatusBadge status={evaluation.status} />
          {provisional ? <span className="rounded-md border border-amber-300 bg-amber-50 px-2 py-[2px] text-[11px] font-bold uppercase text-amber-900">Provisional</span> : null}
          <span>Shadow since {formatInstant(evaluation.shadow_started_at)}</span>
          {evaluation.evaluated_at ? <span>Gate ran {formatInstant(evaluation.evaluated_at)}{evaluation.outcome_reason ? ` (${humanize(evaluation.outcome_reason)})` : ""}</span> : null}
          {evaluation.approval_id ? <Link className="font-semibold text-[#1f4f96] underline" href={approvalHref(evaluation.approval_id)}>Approval request</Link> : null}
        </div>
      </header>
      <Section title="Comparison with the active model">
        {comparison ? <ComparisonView comparison={comparison} provisional={provisional} candidate={candidateQuery.data?.model} active={activeQuery.data?.model} /> : <p className="text-sm text-slate-500">The candidate left shadow before the gate evaluated it, so there is no comparison.</p>}
      </Section>
      <Section title="Largest disagreements">
        <Disagreements modelId={modelId} provisional={provisional} />
      </Section>
    </div>
  );
}
