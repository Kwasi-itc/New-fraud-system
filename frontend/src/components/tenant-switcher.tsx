"use client";

import { useEffect, useRef, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { ArrowRight, Building2, ChevronsUpDown } from "lucide-react";
import { TenantChoices } from "@/components/tenant-choices";
import { useWorkspaceTenant } from "@/components/workspace-session";
import type { Tenant } from "@/lib/server/workspace";
import { cn } from "@/lib/utils";

function TenantPanel() {
  const tenant = useWorkspaceTenant();
  const directory = useQuery({
    queryKey: ["workspace", "tenants"],
    async queryFn({ signal }): Promise<Tenant[]> {
      const response = await fetch("/api/workspace", { cache: "no-store", signal });
      if (!response.ok) throw new Error("Could not load tenants.");
      return (await response.json()).tenants;
    },
    retry: false,
    staleTime: 0,
  });

  return (
    <section id="tenant-panel" aria-label="Tenant workspaces"
      className="absolute top-full left-0 z-30 mt-2 flex max-h-[min(28rem,65dvh)] w-[min(20rem,calc(100vw-2rem))] flex-col gap-3 rounded-xl border border-slate-200 bg-white p-3 shadow-xl">
      {directory.isPending ? <p role="status" className="text-sm text-slate-600">Loading tenants…</p> :
        directory.isError ? (
          <div role="alert" className="text-sm text-slate-700">
            Could not load tenants.{" "}
            <button type="button" className="font-semibold text-blue-800 underline" onClick={() => void directory.refetch()}>
              Try again
            </button>
          </div>
        ) : (
          <form action="/api/workspace" method="post" className="flex min-h-0 flex-col gap-2">
            <TenantChoices compact tenants={directory.data} selectedId={tenant} />
          </form>
        )}
      <div className="border-t border-slate-200 pt-3">
        <a href="/tenants" className="flex items-center justify-between text-sm font-semibold text-[#1f4f96] hover:underline">
          View all tenants <ArrowRight aria-hidden className="size-4" />
        </a>
        <p className="mt-1 text-xs leading-5 text-slate-600">Switching clears your case profile. Set a profile in the tenant directory.</p>
      </div>
    </section>
  );
}

export function TenantSwitcher({ name, collapsed }: { name?: string; collapsed: boolean }) {
  const [open, setOpen] = useState(false);
  const root = useRef<HTMLDivElement>(null);
  const trigger = useRef<HTMLButtonElement>(null);

  useEffect(() => {
    if (!open) return;
    function dismissOutside(event: Event) {
      if (event.target instanceof Node && !root.current?.contains(event.target)) setOpen(false);
    }
    document.addEventListener("pointerdown", dismissOutside);
    document.addEventListener("focusin", dismissOutside);
    return () => {
      document.removeEventListener("pointerdown", dismissOutside);
      document.removeEventListener("focusin", dismissOutside);
    };
  }, [open]);

  return (
    <div ref={root} className="relative mt-5 shrink-0" onKeyDown={event => {
      if (open && event.key === "Escape") {
        event.preventDefault();
        setOpen(false);
        trigger.current?.focus();
      }
    }}>
      <button
        ref={trigger}
        type="button"
        title={name}
        aria-label={`Switch tenant, ${name}`}
        aria-expanded={open}
        aria-controls={open ? "tenant-panel" : undefined}
        onClick={() => setOpen(value => !value)}
        className={cn("flex w-full items-center gap-2 rounded-lg border border-slate-200 bg-slate-50 py-2 text-left text-slate-700 hover:bg-blue-50 focus-visible:outline-blue-600",
          collapsed ? "justify-center" : "px-2.5")}
      >
        <Building2 aria-hidden className="size-[18px] shrink-0 text-[#1f4f96]" />
        {!collapsed && <>
          <span className="min-w-0 flex-1">
            <span className="block truncate text-sm font-semibold text-slate-900">{name}</span>
            <span className="block text-xs text-slate-600">Switch tenant</span>
          </span>
          <ChevronsUpDown aria-hidden className="size-4 shrink-0 text-slate-500" />
        </>}
      </button>
      {open && <TenantPanel />}
    </div>
  );
}
