"use client";

import { useState } from "react";
import { ArrowRight, Building2, Check, Search } from "lucide-react";
import type { Tenant } from "@/lib/server/workspace";
import { cn } from "@/lib/utils";

type Props = {
  tenants: Tenant[];
  selectedId?: string;
  compact?: boolean;
};

// Both views submit a tenant ID to the same workspace form handler. Only the
// directory allows reselecting the current tenant to edit a case profile.
export function TenantChoices({ tenants, selectedId, compact = false }: Props) {
  const [query, setQuery] = useState("");
  const term = query.trim().toLowerCase();
  const matches = tenants.filter(t => t.name.toLowerCase().includes(term) || t.id.toLowerCase().includes(term));

  return (
    <>
      <label className="relative block">
        <Search className="pointer-events-none absolute top-1/2 left-3 size-4 -translate-y-1/2 text-slate-500" />
        <input
          type="search"
          aria-label="Search tenants"
          placeholder="Search by name or ID"
          autoFocus={compact}
          value={query}
          onChange={event => setQuery(event.target.value)}
          onKeyDown={event => {
            // Enter in a search field must not submit the first tenant.
            if (event.key === "Enter") event.preventDefault();
          }}
          className="w-full rounded-lg border border-slate-300 bg-white py-2 pr-3 pl-9 text-sm text-slate-900 outline-blue-600"
        />
      </label>
      <div className={compact ? "min-h-0 overflow-y-auto overscroll-contain" : "grid gap-3"}>
        {!matches.length && (
          <p role="status" className="py-4 text-center text-sm text-slate-600">
            {tenants.length ? "No matching tenants" : "No tenants yet"}
          </p>
        )}
        {matches.map(tenant => {
          const selected = tenant.id === selectedId;
          return (
            <button
              type="submit"
              name="tenant"
              value={tenant.id}
              key={tenant.id}
              aria-current={selected ? "true" : undefined}
              disabled={compact && selected}
              className={cn(
                "group flex w-full items-center gap-3 text-left transition-colors focus-visible:outline-blue-600",
                compact
                  ? "rounded-lg p-2.5 text-sm enabled:hover:bg-slate-100 focus-visible:-outline-offset-2"
                  : "rounded-xl border p-5 shadow-sm hover:border-blue-400 hover:shadow-md",
                selected ? "border-blue-300 bg-blue-50 text-blue-900" : "border-slate-200 bg-white text-slate-900",
              )}
            >
              {!compact && <span className="rounded-lg bg-blue-50 p-3 text-blue-800"><Building2 size={21} /></span>}
              <span className="min-w-0 flex-1">
                <span className="block break-words font-semibold">{tenant.name}</span>
                <span className="mt-1 block break-all font-mono text-xs text-slate-500" title={tenant.id}>
                  {compact ? tenant.id.slice(0, 8) : tenant.id}
                </span>
                {!compact && <span className="mt-2 block text-xs capitalize text-slate-600">
                  {tenant.status}{selected && " · Selected"}
                </span>}
              </span>
              {compact ? selected && <Check aria-hidden className="size-4 shrink-0 text-blue-700" /> :
                <ArrowRight className="shrink-0 text-blue-800 transition-transform group-hover:translate-x-1" size={19} />}
            </button>
          );
        })}
      </div>
    </>
  );
}
