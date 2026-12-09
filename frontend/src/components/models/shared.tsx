"use client";

import { createContext, useContext, type ReactNode } from "react";
import { DecisionEngineApiError } from "@/lib/decision-engine-api";
import { cn } from "@/lib/utils";

export type ModelsContextValue = { tenant: string; capabilities: string[] };
export const ModelsContext = createContext<ModelsContextValue>({ tenant: "", capabilities: [] });

export function useModels() {
  const context = useContext(ModelsContext);
  const can = (capability: string) => context.capabilities.includes(capability);
  return {
    tenant: context.tenant,
    canWrite: can("anomaly-models:write"),
    canApprove: can("anomaly-models:approve"),
    canReadDecisions: can("decisions:read"),
  };
}

export const modelsRoot = "/models";
export const aliasHref = (name: string) => `${modelsRoot}/aliases/${encodeURIComponent(name)}`;
export const approvalHref = (id: string) => `${modelsRoot}/approvals/${encodeURIComponent(id)}`;
export const featureSetHref = (id: string) => `${modelsRoot}/feature-sets/${encodeURIComponent(id)}`;
export const candidateHref = (alias: string, modelId: string) => `${aliasHref(alias)}/candidates/${encodeURIComponent(modelId)}`;

export function isConflict(error: unknown) {
  return error instanceof DecisionEngineApiError && error.status === 409;
}

export function errorText(error: unknown) {
  return error instanceof Error ? error.message : "The request failed.";
}

export const inputClass = "h-10 w-full min-w-0 rounded-md border border-slate-300 bg-white px-3 text-[14px] text-slate-900 outline-none focus:border-[#1f4f96] disabled:bg-slate-50";
export const textareaClass = "w-full min-w-0 rounded-md border border-slate-300 bg-white px-3 py-2 text-[14px] text-slate-900 outline-none focus:border-[#1f4f96]";
export const primaryButton = "inline-flex h-10 items-center justify-center gap-2 rounded-lg bg-[#1f4f96] px-4 text-[14px] font-semibold text-white hover:bg-[#163f79] disabled:cursor-not-allowed disabled:opacity-50";
export const secondaryButton = "inline-flex h-10 items-center justify-center gap-2 rounded-lg border border-slate-300 bg-white px-4 text-[14px] font-semibold text-slate-800 hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-50";
export const dangerButton = "inline-flex h-10 items-center justify-center gap-2 rounded-lg bg-[#b42318] px-4 text-[14px] font-semibold text-white hover:bg-[#912018] disabled:cursor-not-allowed disabled:opacity-50";

export function Section({ title, description, actions, children, labelledBy }: { title: string; description?: ReactNode; actions?: ReactNode; children: ReactNode; labelledBy?: string }) {
  const id = labelledBy ?? `section-${title.toLowerCase().replace(/[^a-z0-9]+/g, "-")}`;
  return (
    <section aria-labelledby={id} className="overflow-hidden rounded-[14px] border border-slate-200 bg-white">
      <div className="flex flex-wrap items-start justify-between gap-3 border-b border-slate-200 px-5 py-4">
        <div className="min-w-0">
          <h2 id={id} className="text-[17px] font-semibold tracking-tight text-slate-950">{title}</h2>
          {description ? <div className="mt-1 text-xs text-slate-500">{description}</div> : null}
        </div>
        {actions ? <div className="flex flex-wrap gap-2">{actions}</div> : null}
      </div>
      <div className="p-5">{children}</div>
    </section>
  );
}

const statusTones: Record<string, string> = {
  active: "border-emerald-200 bg-emerald-50 text-emerald-800",
  serving: "border-emerald-200 bg-emerald-50 text-emerald-800",
  approved: "border-emerald-200 bg-emerald-50 text-emerald-800",
  completed: "border-emerald-200 bg-emerald-50 text-emerald-800",
  shadow: "border-blue-200 bg-blue-50 text-blue-800",
  shadowing: "border-blue-200 bg-blue-50 text-blue-800",
  collecting: "border-blue-200 bg-blue-50 text-blue-800",
  running: "border-blue-200 bg-blue-50 text-blue-800",
  claimed: "border-blue-200 bg-blue-50 text-blue-800",
  requested: "border-amber-200 bg-amber-50 text-amber-800",
  approval_requested: "border-amber-200 bg-amber-50 text-amber-800",
  pending: "border-amber-200 bg-amber-50 text-amber-800",
  skipped: "border-amber-200 bg-amber-50 text-amber-800",
  rejected: "border-red-200 bg-red-50 text-red-700",
  failed: "border-red-200 bg-red-50 text-red-700",
  disabled: "border-slate-300 bg-slate-100 text-slate-700",
};

export function StatusBadge({ status }: { status: string }) {
  return (
    <span className={cn("inline-flex items-center rounded-md border px-2 py-[2px] text-[11px] font-semibold", statusTones[status] ?? "border-slate-200 bg-slate-50 text-slate-700")}>
      {status.replace(/_/g, " ")}
    </span>
  );
}

/** Prominent marker for models and requests trained on backfilled (replayed) feature vectors. */
export function ApproximateBadge({ subject = "model" }: { subject?: "model" | "request" | "candidate" | "active model" }) {
  return (
    <span
      role="note"
      aria-label="Approximate"
      title="Trained on backfilled vectors: features replayed from stored request fields at each decision's own time, not logged live."
      className="inline-flex items-center rounded-md border border-orange-300 bg-orange-50 px-2 py-[2px] text-[11px] font-bold uppercase tracking-wide text-orange-800"
    >
      Approximate {subject === "request" ? "training window" : subject}
    </span>
  );
}

export function Notice({ tone = "info", children, label }: { tone?: "info" | "warning" | "error" | "success"; children: ReactNode; label?: string }) {
  const tones = {
    info: "border-blue-200 bg-blue-50 text-blue-900",
    warning: "border-amber-200 bg-amber-50 text-amber-900",
    error: "border-red-200 bg-red-50 text-red-800",
    success: "border-emerald-200 bg-emerald-50 text-emerald-900",
  };
  return (
    <div role={tone === "error" ? "alert" : "note"} aria-label={label} className={cn("rounded-xl border px-4 py-3 text-[13px]", tones[tone])}>
      {children}
    </div>
  );
}

export function Loading({ children = "Loading…" }: { children?: ReactNode }) {
  return <p role="status" className="text-sm text-slate-500">{children}</p>;
}

export function DefinitionList({ rows, label }: { rows: Array<[string, ReactNode]>; label?: string }) {
  return (
    <dl aria-label={label} className="grid gap-2 text-[13px]">
      {rows.map(([term, value]) => (
        <div key={term} className="grid gap-0.5 sm:grid-cols-[minmax(140px,200px)_minmax(0,1fr)] sm:gap-3">
          <dt className="text-slate-500">{term}</dt>
          <dd className="min-w-0 break-words font-medium text-slate-900">{value}</dd>
        </div>
      ))}
    </dl>
  );
}

export function LoadMore({ hasMore, loading, onClick }: { hasMore: boolean; loading: boolean; onClick: () => void }) {
  if (!hasMore) return null;
  return (
    <button type="button" className={cn(secondaryButton, "mt-3 h-9 text-[13px]")} disabled={loading} onClick={onClick}>
      {loading ? "Loading…" : "Load more"}
    </button>
  );
}
