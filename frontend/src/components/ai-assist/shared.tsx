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
import { usePathname, useRouter, useSearchParams } from "next/navigation";
import {
  createContext,
  useContext,
  useEffect,
  useRef,
  useState,
  type ReactNode,
} from "react";

export type Scope = {
  tenant: string;
  scope: string;
  capabilities: string[];
  actorId?: string;
};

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

export const actionClass = "ai-button";

export const runPath = (id: string) => `${root}/runs/${enc(id)}`;
export const observationPath = (runId: string, id: string) =>
  `${runPath(runId)}/observations/${enc(id)}`;
export const proposalPath = (runId: string, id: string) =>
  `${runPath(runId)}/proposals/${enc(id)}`;
export const sourceLabel = (value?: string) =>
  ({ scheduled: "Scheduled", manual: "Manual", cli: "CLI", legacy: "Legacy" })[
    value ?? ""
  ] ?? "Source not recorded";

export function Actor({ id }: { id?: string }) {
  const { actorId } = useContext(AssistContext);
  return (
    <span title={id}>
      {id === actorId && id
        ? "You"
        : id
          ? `User ${id.slice(0, 8)}`
          : "Not recorded"}
    </span>
  );
}

// A native button in the first cell supplies keyboard navigation; the row
// also accepts clicks anywhere without changing table semantics.
export function NavigationRow({
  onOpen,
  children,
}: {
  onOpen: () => void;
  children: ReactNode;
}) {
  return (
    <tr
      className="ai-click-row"
      onClick={(event) => {
        if (
          !(event.target instanceof Element) ||
          event.target.closest("button,a,input,select,textarea")
        )
          return;
        if (window.getSelection()?.toString()) return;
        onOpen();
      }}
    >
      {children}
    </tr>
  );
}

export function RowTitle({
  children,
  onOpen,
  name,
}: {
  children: ReactNode;
  onOpen: () => void;
  name?: string;
}) {
  return (
    <button
      type="button"
      className="ai-row-title"
      aria-label={name}
      onClick={onOpen}
    >
      {children}
    </button>
  );
}

export function Card({
  title,
  subtitle,
  children,
  action,
  flush = false,
}: {
  title: string;
  subtitle?: string;
  children: ReactNode;
  action?: ReactNode;
  flush?: boolean;
}) {
  return (
    <section className="ai-frame">
      <header className="ai-panel-head">
        <div>
          <h2>{title}</h2>
          {subtitle ? (
            <p className="mt-1 text-xs text-slate-500">{subtitle}</p>
          ) : null}
        </div>
        {action}
      </header>
      <div className={flush ? undefined : "ai-panel-body"}>{children}</div>
    </section>
  );
}

export function Badge({ value }: { value: string }) {
  const color = ["approve", "approved", "completed", "high"].includes(value)
    ? "positive"
    : ["failed", "validation_failed", "rejected", "decline"].includes(value)
      ? "negative"
      : [
            "pending",
            "review",
            "running",
            "queued",
            "revision_requested",
            "medium",
          ].includes(value)
        ? "amber"
        : value === "manual"
          ? "blue"
          : "";
  return (
    <span className={`ai-badge ${color}`}>
      {value === "cli"
        ? "CLI"
        : label(value).replace(/^./, (c) => c.toUpperCase())}
    </span>
  );
}

export function Notice({ children }: { children: ReactNode }) {
  return <div className="ai-note amber">{children}</div>;
}

export function Empty({ children }: { children: ReactNode }) {
  return (
    <div className="ai-empty">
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
  poll: boolean | number | ((data: T | undefined) => number | false) = false,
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
          ? typeof poll === "function"
            ? poll(query.state.data)
            : typeof poll === "number"
              ? poll
              : 15000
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
  function dateValue(key: string) {
    const value = Date.parse(search.get(key) ?? "");
    return Number.isFinite(value)
      ? new Date(value - (key === "to" ? 1 : 0)).toISOString().slice(0, 10)
      : "";
  }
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
    selects.push({
      key: "trigger_source",
      options: ["scheduled", "manual", "cli", "legacy"],
    });
  return (
    <div className="ai-filters">
      {["from", "to"].map((k) => (
        <label key={k} className="ai-field">
          {k === "from" ? "From" : "To"}
          <input
            type="date"
            aria-label={`${k} date`}
            className="mt-1 block rounded-lg border border-slate-200 px-3 py-2 text-sm"
            value={dateValue(k)}
            onChange={(e) => {
              const value = e.target.value;
              // API upper bounds are exclusive; the visible To date includes
              // that entire UTC day, including when From and To are equal.
              set(
                k,
                value
                  ? new Date(
                      Date.parse(`${value}T00:00:00Z`) +
                        (k === "to" ? 86400000 : 0),
                    ).toISOString()
                  : "",
              );
            }}
          />
        </label>
      ))}
      {selects.map((s) => (
        <label key={s.key} className="ai-field">
          {s.key === "trigger_source"
            ? "Source"
            : label(s.key).replace(/^./, (c) => c.toUpperCase())}
          <select
            aria-label={
              s.key === "trigger_source" ? "Run source" : label(s.key)
            }
            className="mt-1 block rounded-lg border border-slate-200 bg-white px-3 py-2 text-sm text-slate-800"
            value={search.get(s.key) ?? ""}
            onChange={(e) => set(s.key, e.target.value)}
          >
            <option value="">
              {s.key === "trigger_source"
                ? "All sources"
                : s.key === "status"
                  ? "All statuses"
                  : "All"}
            </option>
            {s.options.map((v) => (
              <option key={v} value={v}>
                {v === "cli"
                  ? "CLI"
                  : label(v).replace(/^./, (c) => c.toUpperCase())}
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

export function Pages({ pagination, count = 0 }: { pagination?: Pagination; count?: number }) {
  const { search, set } = useFilters();
  const previous = useRef<{ filter: string; cursors: string[] }>({filter:"",cursors:[]});
  const filter = new URLSearchParams(search.toString());
  filter.delete("cursor");
  const scope = filter.toString();
  if (!pagination) return null;
  return (
    <div className="ai-pagination">
      <span>{count} {count === 1 ? "result" : "results"} on this page</span><div className="ai-row">
      <button className={actionClass} disabled={!search.has("cursor")} onClick={() => {
        const cursor = previous.current.filter === scope ? previous.current.cursors.pop() : "";
        set("cursor",cursor ?? "");
      }}>Previous</button>
      <button
        disabled={!pagination.has_more || !pagination.next_cursor}
        className={actionClass}
        onClick={() => {
          if (previous.current.filter !== scope) previous.current = {filter:scope,cursors:[]};
          previous.current.cursors.push(search.get("cursor") ?? "");
          set("cursor", pagination.next_cursor ?? "");
        }}
      >
        Next <ArrowRight className="size-4" />
      </button>
      </div>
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

const observationConfidence: ReadonlyMap<string, number> = new Map([
  ["high", 3], ["medium", 2], ["low", 1],
]);

export function ObservationRows({
  items,
  compact = false,
}: {
  items: Observation[];
  compact?: boolean;
}) {
  const router = useRouter();
  const open = (o: Observation) =>
    router.push(observationPath(o.run_id, o.observation_id));
  const observations = [...items].sort(
    (a, b) => (observationConfidence.get(b.confidence) ?? 0) - (observationConfidence.get(a.confidence) ?? 0),
  );
  if (!items.length)
    return <Empty>No observations match this period and filters.</Empty>;
  if (compact)
    return (
      <div className="ai-findings">
        {observations.map((o) => (
          <div
            key={`${o.run_id}:${o.observation_id}`}
            className="ai-click-row"
            onClick={(event) => {
              if (
                !(event.target instanceof Element) ||
                !event.target.closest("button")
              )
                open(o);
            }}
          >
            <div>
              <RowTitle onOpen={() => open(o)}>{o.title}</RowTitle>
              <span className="ai-cell-sub">
                {label(o.category)}
                {o.evidence_count != null
                  ? ` · ${o.evidence_count} evidence records`
                  : ""}
              </span>
            </div>
            <Badge value={o.confidence} />
          </div>
        ))}
      </div>
    );
  return (
    <table className="ai-table" aria-label="Selected run observations">
      <thead>
        <tr>
          <th>Finding</th>
          <th>Confidence</th>
          <th className="ai-num">Evidence</th>
        </tr>
      </thead>
      <tbody>
        {observations.map((o) => (
          <NavigationRow
            key={`${o.run_id}:${o.observation_id}`}
            onOpen={() => open(o)}
          >
            <td>
              <RowTitle onOpen={() => open(o)}>{o.title}</RowTitle>
              <span className="ai-cell-sub"><Badge value={o.category} /></span>
            </td>
            <td data-label="Confidence">
              <Badge value={o.confidence} />
            </td>
            <td className="ai-num" data-label="Evidence">
              {o.evidence_count ?? "—"}
              {o.evidence_count != null ? " records" : ""}
            </td>
          </NavigationRow>
        ))}
      </tbody>
    </table>
  );
}

export function ProposalRows({
  items,
  runId,
}: {
  items: AssistProposal[];
  runId?: string;
}) {
  const router = useRouter();
  return items.length ? (
    <table className="ai-table" aria-label="Selected run proposals">
      <thead>
        <tr>
          <th>Proposed change</th>
          <th>Type</th>
          <th>Status</th>
        </tr>
      </thead>
      <tbody>
        {items.map((p) => {
          const open = () => router.push(proposalPath(runId ?? p.run_id, p.id));
          return (
            <NavigationRow key={p.id} onOpen={open}>
              <td>
                <RowTitle onOpen={open}>
                  {p.title || "Legacy proposal"}
                </RowTitle>
                <span className="ai-cell-sub">
                  {p.object_type} · {date(p.created_at)}
                </span>
              </td>
              <td data-label="Type">{label(p.kind)}</td>
              <td data-label="Status">
                <Badge value={p.status} />
              </td>
            </NavigationRow>
          );
        })}
      </tbody>
    </table>
  ) : (
    <Empty>No proposals match these filters.</Empty>
  );
}

export function Modal({
  title,
  onClose,
  children,
  narrow = false,
}: {
  title: string;
  onClose: () => void;
  children: ReactNode;
  narrow?: boolean;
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
      className={`ai-dialog${narrow ? " ai-manual-dialog" : ""}`}
    >
      <header className="ai-panel-head">
        <h2 className="text-lg font-semibold">{title}</h2>
        <button
          aria-label="Close details"
          className={actionClass}
          onClick={onClose}
        >
          <X className="size-4" />
        </button>
      </header>
      <div className="ai-panel-body space-y-5">{children}</div>
    </dialog>
  );
}
