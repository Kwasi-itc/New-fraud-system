"use client";

import Link from "next/link";
import { useEffect, type ReactNode } from "react";
import { useRouter } from "next/navigation";
import { useQuery } from "@tanstack/react-query";
import { anomalyApi, anomalyKeys } from "@/lib/anomaly-api";
import { formatInstant, shadowStateText } from "@/lib/anomaly-presentation";
import { ModelStatusControl } from "./alias-controls";
import { AliasPage } from "./alias-page";
import { ApprovalReview } from "./approval-review";
import { CandidateComparison } from "./candidate-comparison";
import { FeatureSetPage, NewFeatureSetPage } from "./feature-set-page";
import { ModelsOverview } from "./overview";
import { ApproximateBadge, DefinitionList, errorText, featureSetHref, Loading, ModelsContext, modelsRoot, Notice, Section, StatusBadge, useModels } from "./shared";
import { TrainingSettings } from "./training-settings";

/** Resolves a feature set version (signal subject) to its feature set page. */
function VersionRedirect({ versionId }: { versionId: string }) {
  const { tenant } = useModels();
  const router = useRouter();
  const query = useQuery({ queryKey: ["anomaly", tenant, "version", versionId], queryFn: () => anomalyApi.getFeatureSetVersion(tenant, versionId), enabled: Boolean(tenant) });
  const target = query.data ? featureSetHref(query.data.feature_set_version.feature_set_id) : null;
  useEffect(() => { if (target) router.replace(target); }, [router, target]);
  if (query.isError) return <Notice tone="error">{errorText(query.error)}</Notice>;
  return <Loading>Opening the feature set…</Loading>;
}

function ModelDetail({ modelId }: { modelId: string }) {
  const { tenant, canApprove } = useModels();
  const query = useQuery({ queryKey: anomalyKeys.model(tenant, modelId), queryFn: () => anomalyApi.getModel(tenant, modelId), enabled: Boolean(tenant) });
  if (query.isPending) return <Loading>Loading model…</Loading>;
  if (query.isError) return <Notice tone="error">{errorText(query.error)}</Notice>;
  const model = query.data.model;
  return (
    <div className="space-y-5">
      <header className="flex flex-wrap items-center gap-2"><h1 className="text-[28px] font-semibold tracking-[-0.04em] text-slate-950">Model {model.id.slice(0, 8)}</h1><StatusBadge status={model.status} />{model.approximate ? <ApproximateBadge /> : null}</header>
      {model.approximate ? <Notice tone="warning" label="Approximate model">Trained on a window that contains backfilled feature vectors (replayed from stored request fields, not logged live).</Notice> : null}
      <Section title="Model">
        <DefinitionList rows={[
          ["Model id", <span key="id" className="font-mono text-xs">{model.id}</span>],
          ["Feature set version", <Link key="version" className="text-[#1f4f96] underline" href={`${modelsRoot}/versions/${encodeURIComponent(model.feature_set_version_id)}`}>{model.feature_set_version_id}</Link>],
          ["Family / format", `${model.family} · ${model.format}`],
          ["Size", `${model.num_trees} trees · ${model.num_inputs} inputs · ${model.num_nodes} nodes · ${model.artifact_bytes} bytes`],
          ["Checksum", <span key="checksum" className="break-all font-mono text-xs">{model.checksum}</span>],
          ["Parity", model.parity_result?.passed === false ? `Failed: ${JSON.stringify(model.parity_result)}` : `Passed (${model.parity_vectors} vectors)`],
          ["Submitted", `${formatInstant(model.submitted_at)} by ${model.submitted_by}`],
          ["Status changed", `${formatInstant(model.status_changed_at)} by ${model.status_changed_by}${model.status_reason ? ` (${model.status_reason})` : ""}`],
          ...(model.shadow_state ? [["Shadow", shadowStateText(model.shadow_state, model.shadow_state_reason) ?? ""] as [string, string]] : []),
        ]} />
        <details className="mt-3 text-xs"><summary className="cursor-pointer font-semibold text-[#1f4f96]">Training metadata</summary><pre className="mt-2 max-h-72 overflow-auto whitespace-pre-wrap break-all rounded bg-slate-50 p-2">{JSON.stringify(model.training_metadata, null, 2)}</pre></details>
      </Section>
      <Section title="Status" description="Reject or retire a model that is not an alias's active model.">
        {canApprove ? <ModelStatusControl key={model.id} model={model} /> : <p className="text-sm text-slate-600">Rejecting or retiring a model needs the anomaly-models:approve capability.</p>}
      </Section>
    </div>
  );
}

function route(path: string[]): { crumb: string; body: ReactNode } {
  const [section, id, sub, subId] = path;
  if (!section) return { crumb: "Overview", body: <ModelsOverview /> };
  if (section === "approvals" && id && !sub) return { crumb: "Approval review", body: <ApprovalReview key={id} approvalId={id} /> };
  if (section === "aliases" && id && !sub) return { crumb: "Alias", body: <AliasPage key={id} aliasName={id} /> };
  if (section === "aliases" && id && sub === "candidates" && subId) return { crumb: "Candidate comparison", body: <CandidateComparison key={subId} aliasName={id} modelId={subId} /> };
  if (section === "feature-sets" && id === "new" && !sub) return { crumb: "New feature set", body: <NewFeatureSetPage /> };
  if (section === "feature-sets" && id && !sub) return { crumb: "Feature set", body: <FeatureSetPage key={id} featureSetId={id} /> };
  if (section === "versions" && id && !sub) return { crumb: "Feature set version", body: <VersionRedirect versionId={id} /> };
  if (section === "model" && id && !sub) return { crumb: "Model", body: <ModelDetail key={id} modelId={id} /> };
  if (section === "settings" && !id) return {
    crumb: "Training settings",
    body: (
      <div className="space-y-5">
        <h1 className="text-[28px] font-semibold tracking-[-0.04em] text-slate-950">Training settings</h1>
        <Section title="Tenant training settings" description="Apply to every feature set unless it overrides them.">
          <TrainingSettings />
        </Section>
      </div>
    ),
  };
  return { crumb: "Not found", body: <Notice tone="error">This models page does not exist.</Notice> };
}

export function ModelsWorkspace({ tenant, capabilities, path }: { tenant: string; capabilities: string[]; path: string[] }) {
  // Alias names and ids are [a-z0-9_-] only, so segments need no decoding.
  const decoded = path;
  const { crumb, body } = route(decoded);
  return (
    <ModelsContext.Provider value={{ tenant, capabilities }}>
      <div className="mx-auto w-full max-w-[1280px] space-y-5">
        <nav aria-label="Breadcrumb" className="text-[13px] text-slate-500">
          <Link href={modelsRoot} className="text-[#1f4f96] hover:underline">Models</Link>
          {decoded.length ? <><span className="px-2 text-slate-400">/</span><strong className="font-semibold text-slate-700">{crumb}</strong></> : null}
        </nav>
        {body}
      </div>
    </ModelsContext.Provider>
  );
}
