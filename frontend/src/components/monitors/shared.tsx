"use client";

import { createContext, useContext, type ReactNode } from "react";
import { useQuery } from "@tanstack/react-query";
import { monitorApi, monitorKeys } from "@/lib/monitor-api";
import { cn } from "@/lib/utils";

// Generic workspace primitives are shared with the models workspace.
export { DefinitionList, errorText, inputClass, LoadMore, Loading, Notice, primaryButton, secondaryButton, dangerButton, Section, textareaClass } from "@/components/models/shared";

export type MonitorsContextValue = { tenant: string; capabilities: string[] };
export const MonitorsContext = createContext<MonitorsContextValue>({ tenant: "", capabilities: [] });

export function useMonitors() {
  const context = useContext(MonitorsContext);
  return { tenant: context.tenant, canWrite: context.capabilities.includes("monitors:write") };
}

export const monitorsRoot = "/monitors";
export const monitorHref = (id: string) => `${monitorsRoot}/${encodeURIComponent(id)}`;
export const signalsHref = `${monitorsRoot}/signals`;
export const signalHref = (id: string) => `${signalsHref}/${encodeURIComponent(id)}`;
export const newMonitorHref = `${monitorsRoot}/new`;

/** Monitor sources (rollup definitions and decision-count coverage); at most 500 rollups, one request. */
export function useMonitorSources() {
  const { tenant } = useMonitors();
  return useQuery({ queryKey: monitorKeys.sources(tenant), queryFn: () => monitorApi.sources(tenant), enabled: Boolean(tenant), staleTime: 60_000 });
}

const tones: Record<string, string> = {
  enabled: "border-emerald-200 bg-emerald-50 text-emerald-800",
  open: "border-red-200 bg-red-50 text-red-700",
  resolved: "border-slate-300 bg-slate-100 text-slate-700",
  disabled: "border-slate-300 bg-slate-100 text-slate-700",
  archived: "border-slate-300 bg-slate-100 text-slate-500",
  critical: "border-red-300 bg-red-50 text-red-800",
  high: "border-orange-200 bg-orange-50 text-orange-800",
  medium: "border-amber-200 bg-amber-50 text-amber-800",
  low: "border-slate-200 bg-slate-50 text-slate-700",
  evaluated: "border-slate-200 bg-slate-50 text-slate-700",
  suppressed: "border-blue-200 bg-blue-50 text-blue-800",
  skipped_gap: "border-amber-200 bg-amber-50 text-amber-800",
  skipped_retention: "border-amber-200 bg-amber-50 text-amber-800",
  skipped_population_unavailable: "border-amber-200 bg-amber-50 text-amber-800",
  queued: "border-amber-200 bg-amber-50 text-amber-800",
  running: "border-blue-200 bg-blue-50 text-blue-800",
  succeeded: "border-emerald-200 bg-emerald-50 text-emerald-800",
  cancelled: "border-slate-300 bg-slate-100 text-slate-700",
  revised: "border-indigo-200 bg-indigo-50 text-indigo-800",
  pending: "border-amber-200 bg-amber-50 text-amber-800",
  delivered: "border-emerald-200 bg-emerald-50 text-emerald-800",
  failed: "border-red-200 bg-red-50 text-red-700",
};

export function Badge({ value, label }: { value: string; label?: string }) {
  return (
    <span className={cn("inline-flex items-center rounded-md border px-2 py-[2px] text-[11px] font-semibold", tones[value] ?? "border-slate-200 bg-slate-50 text-slate-700")}>
      {label ?? value.replace(/_/g, " ")}
    </span>
  );
}

/** Operational signals are about the monitor itself, not the monitored data. */
export function KindBadge({ kind }: { kind: "detection" | "operational" }) {
  return kind === "operational"
    ? <span className="inline-flex items-center rounded-md border border-dashed border-violet-300 bg-violet-50 px-2 py-[2px] text-[11px] font-semibold text-violet-800">Operational</span>
    : <span className="inline-flex items-center rounded-md border border-red-200 bg-white px-2 py-[2px] text-[11px] font-semibold text-red-700">Detection</span>;
}

export function PageTitle({ children, actions, badges }: { children: ReactNode; actions?: ReactNode; badges?: ReactNode }) {
  return (
    <header className="flex flex-wrap items-end justify-between gap-3">
      <div className="flex min-w-0 flex-wrap items-center gap-2">
        <h1 className="break-words text-[28px] font-semibold tracking-[-0.04em] text-slate-950">{children}</h1>
        {badges}
      </div>
      {actions ? <div className="flex flex-wrap gap-2">{actions}</div> : null}
    </header>
  );
}

export function FieldError({ id, message }: { id: string; message?: string }) {
  if (!message) return null;
  return <p id={id} className="text-xs font-medium text-red-700">{message}</p>;
}
