"use client";
import {
  adaptationApi,
  type AssistEvent,
  type AssistProposal,
  type AssistRun,
  type Observation,
} from "@/lib/adaptation-api";
import { DecisionEngineApiError } from "@/lib/decision-engine-api";
import { useQuery } from "@tanstack/react-query";
import { ArrowRight, FileSearch, X } from "lucide-react";
import Link from "next/link";
import { usePathname, useRouter, useSearchParams } from "next/navigation";
import {
  createContext,
  useContext,
  useEffect,
  useRef,
  useState,
  type ReactNode,
} from "react";

export type Scope = { tenant: string; scope: string; capabilities: string[] };

export const AssistContext = createContext<Scope>({
  tenant: "",
  scope: "",
  capabilities: [],
});

export const root = "/ai-assist";

export const enc = encodeURIComponent;

export const pretty = (value: unknown) =>
  typeof value === "string"
    ? value
    : (JSON.stringify(value, null, 2) ?? "Unavailable");

export function asObject(value: unknown): Record<string, unknown> {
  return value && typeof value === "object" && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : {};
}

export function parseFormula(value: string): unknown {
  try {
    return JSON.parse(value);
  } catch {
    return value;
  }
}

export const label = (value: string) =>
  value.replaceAll("_", " ").replaceAll(".", " · ");

export function date(value?: string) {
  if (!value) return "Unavailable";
  const d = new Date(value);
  return Number.isNaN(d.valueOf())
    ? value
    : new Intl.DateTimeFormat("en-GB", {
        dateStyle: "medium",
        timeStyle: "short",
        timeZone: "UTC",
      }).format(d) + " UTC";
}

export const actionClass =
  "inline-flex items-center justify-center gap-2 rounded-lg border border-slate-200 bg-white px-3 py-2 text-sm font-semibold text-[#1f4f96] hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-50";

export function Card({
  title,
  subtitle,
  children,
}: {
  title: string;
  subtitle?: string;
  children: ReactNode;
}) {
  return (
    <section className="overflow-hidden rounded-[14px] border border-slate-200 bg-white">
      <header className="border-b border-slate-200 px-[22px] py-[19px]">
        <h2 className="text-[17px] font-semibold tracking-tight text-slate-900">
          {title}
        </h2>
        {subtitle ? (
          <p className="mt-1 text-xs text-slate-500">{subtitle}</p>
        ) : null}
      </header>
      <div className="p-[22px]">{children}</div>
    </section>
  );
}

export function Badge({ value }: { value: string }) {
  const color = ["approve", "approved", "completed", "high"].includes(value)
    ? "border-emerald-200 bg-emerald-50 text-emerald-800"
    : ["failed", "validation_failed", "rejected", "decline"].includes(value)
      ? "border-red-200 bg-red-50 text-red-800"
      : [
            "pending",
            "review",
            "running",
            "revision_requested",
            "medium",
          ].includes(value)
        ? "border-amber-200 bg-amber-50 text-amber-800"
        : "border-slate-200 bg-slate-50 text-slate-600";
  return (
    <span
      className={`inline-flex rounded-md border px-2 py-1 text-[11px] font-semibold ${color}`}
    >
      {label(value)}
    </span>
  );
}

export function Notice({ children }: { children: ReactNode }) {
  return (
    <p className="rounded-xl border border-amber-200 bg-amber-50 px-4 py-3 text-sm leading-6 text-amber-900">
      {children}
    </p>
  );
}

export function Empty({ children }: { children: ReactNode }) {
  return (
    <div className="flex items-start gap-3 py-5 text-sm leading-6 text-slate-500">
      <FileSearch className="mt-1 size-5 shrink-0" />
      {children}
    </div>
  );
}

export function TextList({ items }: { items?: string[] }) {
  return items?.length ? (
    <ul className="list-disc space-y-2 pl-5 text-sm leading-6 text-slate-600">
      {items.map((item, i) => (
        <li key={i}>{item}</li>
      ))}
    </ul>
  ) : (
    <p className="text-sm text-slate-500">None supplied.</p>
  );
}

export function Json({
  value,
  title = "View exported JSON",
}: {
  value: unknown;
  title?: string;
}) {
  return (
    <details className="mt-4 rounded-lg border border-slate-200">
      <summary className="cursor-pointer px-3 py-3 text-xs font-semibold text-[#1f4f96]">
        {title}
      </summary>
      <pre className="max-h-96 overflow-auto whitespace-pre-wrap break-words px-4 pb-4 text-xs leading-6 text-slate-600">
        {pretty(value)}
      </pre>
    </details>
  );
}

export function Fields({ value }: { value: Record<string, unknown> }) {
  const rows = Object.entries(value);
  return rows.length ? (
    <div className="overflow-hidden rounded-lg border border-slate-200">
      <table className="w-full table-fixed text-left text-sm">
        <thead className="bg-slate-50 text-xs text-slate-500">
          <tr>
            <th className="w-[35%] px-3 py-3">Field</th>
            <th className="px-3 py-3">Value</th>
          </tr>
        </thead>
        <tbody>
          {rows.map(([key, v]) => (
            <tr key={key} className="border-t border-slate-100">
              <th
                scope="row"
                className="break-words px-3 py-3 align-top font-mono text-xs font-medium text-slate-500 [overflow-wrap:anywhere]"
              >
                {label(key)}
              </th>
              <td className="whitespace-pre-wrap break-words px-3 py-3 align-top font-semibold [overflow-wrap:anywhere]">
                {pretty(v)}
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  ) : (
    <Empty>No fields were exported.</Empty>
  );
}

export function ErrorState({
  error,
  retry,
}: {
  error: unknown;
  retry: () => void;
}) {
  return (
    <div
      role="alert"
      className="rounded-xl border border-red-200 bg-red-50 p-4 text-sm text-red-800"
    >
      <p>
        {error instanceof Error
          ? error.message
          : "AI Assist could not be loaded."}
      </p>
      <button className={`${actionClass} mt-3`} onClick={retry}>
        Retry
      </button>
    </div>
  );
}

export function useRead<T>(
  resource: string,
  params?: URLSearchParams,
  enabled = true,
  poll: boolean | number = false,
  shouldPoll?: (data: T | undefined) => boolean,
) {
  const { tenant, scope } = useContext(AssistContext);
  return useQuery({
    queryKey: ["adaptation", scope, tenant, resource, params?.toString() ?? ""],
    queryFn: () => adaptationApi.get<T>(tenant, resource, params),
    enabled: Boolean(tenant) && enabled,
    retry: (n, e) =>
      !(
        e instanceof DecisionEngineApiError &&
        [401, 403, 404].includes(e.status)
      ) && n < 1,
    refetchOnWindowFocus: (query) =>
      !(
        query.state.error instanceof DecisionEngineApiError &&
        [401, 403, 404].includes(query.state.error.status)
      ),
    refetchInterval: (query) =>
      query.state.error instanceof DecisionEngineApiError &&
      [401, 403, 404].includes(query.state.error.status)
        ? false
        : poll && (!shouldPoll || shouldPoll(query.state.data))
          ? typeof poll === "number" ? poll : 15000
          : false,
    refetchIntervalInBackground: false,
  });
}

export function useRunEvents(id: string, active: boolean, interval = 15000) {
  const { tenant, scope } = useContext(AssistContext);
  const accumulated = useRef<AssistEvent[]>([]);
  const sequence = useRef(0);
  return useQuery({
    queryKey: ["adaptation", scope, tenant, "progress", id],
    queryFn: async () => {
      let page: AssistEvent[];
      do {
        page = await adaptationApi.get<AssistEvent[]>(
          tenant,
          `runs/${enc(id)}/events`,
          new URLSearchParams({
            after_sequence: String(sequence.current),
            limit: "100",
          }),
        );
        if (page.length) {
          accumulated.current = [...accumulated.current, ...page];
          sequence.current = page[page.length - 1].sequence;
        }
      } while (page.length === 100 && accumulated.current.length < 512);
      return accumulated.current;
    },
    refetchInterval: (query) =>
      query.state.error instanceof DecisionEngineApiError &&
      [401, 403, 404].includes(query.state.error.status)
        ? false
        : active
          ? interval
          : false,
    refetchIntervalInBackground: false,
    refetchOnWindowFocus: (query) =>
      active &&
      !(
        query.state.error instanceof DecisionEngineApiError &&
        [401, 403, 404].includes(query.state.error.status)
      ),
  });
}

export function Loading() {
  return (
    <div role="status" className="animate-pulse space-y-4">
      <div className="h-28 rounded-xl bg-slate-100" />
      <p className="text-sm text-slate-500">Loading AI Assist…</p>
    </div>
  );
}

export function useFilters() {
  const search = useSearchParams();
  const pathname = usePathname();
  const router = useRouter();
  const apply = (values: Record<string, string>) => {
    const p = new URLSearchParams(search.toString());
    for (const [key, value] of Object.entries(values)) {
      if (value) p.set(key, value);
      else p.delete(key);
    }
    p.delete("cursor");
    router.push(`${pathname}${p.size ? `?${p}` : ""}`);
  };
  const set = (key: string, value: string) => {
    const p = new URLSearchParams(search.toString());
    if (value) p.set(key, value);
    else p.delete(key);
    if (key !== "cursor") p.delete("cursor");
    router.push(`${pathname}${p.size ? `?${p}` : ""}`);
  };
  return { search, set, apply };
}

export function Filters({
  kind,
}: {
  kind: "runs" | "proposals" | "observations";
}) {
  const { search, set, apply } = useFilters();
  const [entityType, setEntityType] = useState(search.get("entity_type") ?? "");
  const [entityId, setEntityId] = useState(search.get("entity_id") ?? "");
  const selects =
    kind === "observations"
      ? [
          {
            key: "category",
            options: [
              "suspicious_pattern",
              "coverage_gap",
              "configuration_issue",
              "data_quality",
              "insufficient_evidence",
            ],
          },
          { key: "confidence", options: ["low", "medium", "high"] },
        ]
      : [
          {
            key: "status",
            options:
              kind === "runs"
                ? [
                    "running",
                    "completed",
                    "collected",
                    "failed",
                    "validation_failed",
                  ]
                : ["pending", "approved", "rejected", "revision_requested"],
          },
        ];
  if (kind === "proposals")
    selects.push({ key: "kind", options: ["new_scenario", "revise_scenario"] });
  if (kind === "runs")
    selects.push({ key: "trigger_source", options: ["scheduled", "manual", "cli", "legacy"] });
  return (
    <div className="mb-5 flex flex-wrap items-end gap-3">
      {selects.map((s) => (
        <label key={s.key} className="text-xs text-slate-500">
          {label(s.key)}
          <select
            aria-label={label(s.key)}
            className="mt-1 block rounded-lg border border-slate-200 bg-white px-3 py-2 text-sm text-slate-800"
            value={search.get(s.key) ?? ""}
            onChange={(e) => set(s.key, e.target.value)}
          >
            <option value="">All</option>
            {s.options.map((v) => (
              <option key={v} value={v}>
                {label(v)}
              </option>
            ))}
          </select>
        </label>
      ))}
      {kind !== "runs" ? (
        <label className="text-xs text-slate-500">
          Object type
          <input
            className="mt-1 block rounded-lg border border-slate-200 p-2 text-sm"
            aria-label="Object type"
            defaultValue={search.get("object_type") ?? ""}
            onBlur={(e) => set("object_type", e.target.value.trim())}
          />
        </label>
      ) : null}
      {kind === "proposals" ? (
        <label className="text-xs text-slate-500">
          Scenario ID
          <input
            className="mt-1 block rounded-lg border border-slate-200 p-2 text-sm"
            aria-label="Scenario ID"
            defaultValue={search.get("scenario_id") ?? ""}
            onBlur={(e) => set("scenario_id", e.target.value.trim())}
          />
        </label>
      ) : null}
      {["from", "to"].map((k) => (
        <label key={k} className="text-xs text-slate-500">
          {k} (UTC)
          <input
            type="date"
            aria-label={`${k} date`}
            className="mt-1 block rounded-lg border border-slate-200 px-3 py-2 text-sm"
            value={search.get(k)?.slice(0, 10) ?? ""}
            onChange={(e) =>
              set(k, e.target.value ? `${e.target.value}T00:00:00Z` : "")
            }
          />
        </label>
      ))}
      {kind === "observations" ? (
        <>
          <button
            className={actionClass}
            onClick={() => apply({ period: "all", from: "", to: "" })}
          >
            All available history
          </button>
          <label className="text-xs text-slate-500">
            Entity type
            <input
              className="mt-1 block w-36 rounded-lg border border-slate-200 p-2 text-sm"
              aria-label="Entity type"
              value={entityType}
              onChange={(e) => setEntityType(e.target.value)}
            />
          </label>
          <label className="text-xs text-slate-500">
            Exact entity ID
            <input
              className="mt-1 block rounded-lg border border-slate-200 p-2 text-sm"
              aria-label="Exact entity ID"
              value={entityId}
              onChange={(e) => setEntityId(e.target.value)}
            />
          </label>
          <button
            className={actionClass}
            disabled={Boolean(entityType.trim()) !== Boolean(entityId.trim())}
            onClick={() =>
              apply({
                entity_type: entityType.trim(),
                entity_id: entityId.trim(),
              })
            }
          >
            Apply entity filter
          </button>
        </>
      ) : null}
    </div>
  );
}

export type Pagination = { has_more: boolean; next_cursor?: string };

export function Pages({ pagination }: { pagination?: Pagination }) {
  const { search, set } = useFilters();
  if (!pagination) return null;
  return (
    <div className="mt-5 flex justify-end gap-2">
      {search.has("cursor") ? (
        <button className={actionClass} onClick={() => set("cursor", "")}>
          First page
        </button>
      ) : null}
      <button
        disabled={!pagination.has_more}
        className={actionClass}
        onClick={() => set("cursor", pagination.next_cursor ?? "")}
      >
        Next page <ArrowRight className="size-4" />
      </button>
    </div>
  );
}

export function Coverage({ run }: { run?: AssistRun }) {
  if (!run?.coverage) return null;
  const c = run.coverage;
  return (
    <div className="space-y-3">
      {c.available_history_hours < c.expected_history_hours ? (
        <Notice>
          Historical context is incomplete: {c.available_history_hours} of{" "}
          {c.expected_history_hours} expected hours are available. Missing hours
          are unknown, not zero activity.
        </Notice>
      ) : null}
      <TextList items={c.limitations} />
    </div>
  );
}

export function ObservationRows({ items }: { items: Observation[] }) {
  return items.length ? (
    <div className="divide-y divide-slate-100">
      {items.map((o) => (
        <Link
          key={`${o.run_id}:${o.observation_id}`}
          href={`${root}/runs/${enc(o.run_id)}/observations/${enc(o.observation_id)}`}
          className="block rounded-lg px-2 py-4 hover:bg-slate-50"
        >
          <div className="flex flex-wrap items-start justify-between gap-3">
            <h3 className="text-base font-semibold text-slate-900">
              {o.title}
            </h3>
            <div className="flex gap-2">
              <Badge value={o.category} />
              <Badge value={o.confidence} />
            </div>
          </div>
          <p className="mt-2 max-w-3xl text-sm leading-6 text-slate-600">
            {o.analysis_preview ?? o.analysis}
          </p>
          <div className="mt-3 flex flex-wrap gap-4 text-xs text-slate-500">
            <span>{date(o.created_at)}</span>
            {o.evidence_count != null ? (
              <span>{o.evidence_count} evidence records</span>
            ) : null}
            {o.relevant_entities?.slice(0, 3).map((e, i) => (
              <span key={i} className="break-all">
                {label(e.entity_type)}: {e.id}
              </span>
            ))}
          </div>
        </Link>
      ))}
    </div>
  ) : (
    <Empty>No observations match this period and filters.</Empty>
  );
}

export function ProposalRows({ items }: { items: AssistProposal[] }) {
  return items.length ? (
    <div className="divide-y divide-slate-100">
      {items.map((p) => (
        <Link
          key={p.id}
          href={`${root}/proposals/${enc(p.id)}`}
          className="flex flex-wrap items-center justify-between gap-3 rounded-lg px-2 py-4 hover:bg-slate-50"
        >
          <div>
            <h3 className="font-semibold text-slate-900">
              {p.title || "Legacy proposal"}
            </h3>
            <p className="mt-1 text-xs text-slate-500">
              {label(p.kind)} · {p.object_type} · {date(p.created_at)}
            </p>
          </div>
          <Badge value={p.status} />
        </Link>
      ))}
    </div>
  ) : (
    <Empty>No proposals match these filters.</Empty>
  );
}

export function Modal({
  title,
  onClose,
  children,
}: {
  title: string;
  onClose: () => void;
  children: ReactNode;
}) {
  const ref = useRef<HTMLDialogElement>(null);
  useEffect(() => {
    const previous = document.activeElement;
    ref.current?.showModal();
    return () => {
      if (previous instanceof HTMLElement) previous.focus();
    };
  }, []);
  return (
    <dialog
      ref={ref}
      aria-label={title}
      onCancel={(e) => {
        e.preventDefault();
        onClose();
      }}
      className="m-auto max-h-[90vh] w-[min(900px,94vw)] overflow-auto rounded-2xl border border-slate-200 bg-white p-0 shadow-xl backdrop:bg-slate-900/30"
    >
      <header className="sticky top-0 z-10 flex items-center justify-between gap-4 border-b border-slate-200 bg-white px-6 py-4">
        <h2 className="text-lg font-semibold">{title}</h2>
        <button
          aria-label="Close details"
          className={actionClass}
          onClick={onClose}
        >
          <X className="size-4" />
        </button>
      </header>
      <div className="space-y-5 p-6">{children}</div>
    </dialog>
  );
}
