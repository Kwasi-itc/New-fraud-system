"use client";
import { createUuid } from "@/lib/create-uuid";
import { DecisionEngineApiError, type JSONValue } from "@/lib/decision-engine-api";
import {
  rulePackApi,
  type RulePackParameter,
  type RulePackPreview,
  type RulePackProblem,
  type RulePackSelection,
  type RulePackThresholds,
} from "@/lib/rule-pack-api";
import { keepPreviousData, useMutation, useQuery } from "@tanstack/react-query";
import { Info, Package } from "lucide-react";
import Link from "next/link";
import { useRouter } from "next/navigation";
import { useMemo, useRef, useState, type ReactNode } from "react";
import { AssistContext, Badge, Card, date, Empty, ErrorState, Loading, Text, TextList } from "@/components/ai-assist/shared";
import { RULE_PACK_NOTICE } from "@/components/ai-assist/setup";
import styles from "@/components/ai-assist/ai-assist.module.css";

export type RulePackScope = { tenant: string; scope: string; capabilities: string[]; actorId: string };

/** Breadcrumb, notice and AI Assist styling shared by the rule-pack pages. */
export function RulePackFrame({ value, current, children }: { value: RulePackScope; current: string; children: ReactNode }) {
  return (
    <AssistContext.Provider value={value}>
      <div className={styles.workspace}>
        <nav aria-label="Breadcrumb" className="ai-breadcrumb">
          <Link href="/detection">Detection</Link>
          <span>/</span>
          {current === "Starter rule packs" ? <span>{current}</span> : <Link href="/detection/rule-packs">Starter rule packs</Link>}
          {current === "Starter rule packs" ? null : (<><span>/</span><span>{current}</span></>)}
        </nav>
        {children}
      </div>
    </AssistContext.Provider>
  );
}

function problems(error: unknown): RulePackProblem[] {
  if (!(error instanceof DecisionEngineApiError)) return [];
  const details = (error.body?.error as { details?: unknown } | undefined)?.details;
  if (!Array.isArray(details)) return [];
  return details.map((d) =>
    typeof d === "string" ? { path: "", message: d } : { path: String((d as RulePackProblem).path ?? ""), message: String((d as RulePackProblem).message ?? "") },
  );
}

function RequestFailure({ error }: { error: unknown }) {
  const list = problems(error);
  return (
    <div role="alert" className="mt-3 rounded-lg border border-red-200 bg-red-50 p-3 text-sm text-red-800">
      <p><Text>{error instanceof Error ? error.message : "The request failed."}</Text></p>
      {list.length ? (
        <ul className="mt-2 list-disc pl-5" aria-label="Problems">
          {list.map((p, i) => <li key={i}>{p.path ? <code>{p.path}</code> : null}{p.path ? ": " : ""}<Text>{p.message}</Text></li>)}
        </ul>
      ) : null}
    </div>
  );
}

/** Converts the text of a parameter input into the JSON value the API expects. */
function paramValue(spec: RulePackParameter, raw: string): JSONValue {
  if (spec.type === "number" || spec.type === "integer") {
    const n = Number(raw);
    return raw.trim() !== "" && Number.isFinite(n) ? n : raw;
  }
  return raw;
}

function ParamInput({
  spec,
  value,
  onChange,
  prefix,
}: {
  spec: RulePackParameter;
  value: JSONValue | undefined;
  onChange: (value: JSONValue) => void;
  prefix: string;
}) {
  const shown = value === undefined || value === null ? String(spec.default ?? "") : String(value);
  return (
    <label className="ai-field text-sm">
      {spec.label}
      <input
        aria-label={`${prefix} ${spec.label}`}
        className="mt-1 block w-full rounded-lg border border-slate-200 px-3 py-1.5 font-normal"
        value={shown}
        inputMode={spec.type === "number" || spec.type === "integer" ? "decimal" : undefined}
        onChange={(e) => onChange(paramValue(spec, e.target.value))}
      />
      {spec.description ? <span className="ai-cell-sub block font-normal"><Text>{spec.description}</Text></span> : null}
    </label>
  );
}

type Draft = {
  objectType?: string;
  roles?: Record<string, string>;
  deselected: string[];
  scores: Record<string, number>;
  ruleParams: Record<string, Record<string, JSONValue>>;
  packParams: Record<string, JSONValue>;
  thresholds?: RulePackThresholds;
};

const emptyDraft: Draft = { deselected: [], scores: {}, ruleParams: {}, packParams: {} };

function selection(draft: Draft, ruleIds: string[]): RulePackSelection {
  const out: RulePackSelection = {};
  if (draft.objectType) out.object_type = draft.objectType;
  if (draft.roles) out.roles = draft.roles;
  if (Object.keys(draft.packParams).length) out.parameters = draft.packParams;
  if (draft.thresholds) out.thresholds = draft.thresholds;
  if (ruleIds.length)
    out.rules = ruleIds
      .filter((id) => !draft.deselected.includes(id))
      .map((id) => ({
        id,
        ...(draft.scores[id] !== undefined ? { score: draft.scores[id] } : {}),
        ...(draft.ruleParams[id] && Object.keys(draft.ruleParams[id]).length ? { parameters: draft.ruleParams[id] } : {}),
      }));
  return out;
}

export function RulePackWorkspace({ value }: { value: RulePackScope }) {
  const { tenant, scope, capabilities } = value;
  const [packId, setPackId] = useState<string | null>(null);
  const catalogue = useQuery({
    queryKey: ["rule-packs", scope, tenant, "catalogue"],
    queryFn: () => rulePackApi.list(tenant),
  });
  const imports = useQuery({
    queryKey: ["rule-packs", scope, tenant, "imports"],
    queryFn: () => rulePackApi.imports(tenant),
    enabled: capabilities.includes("adaptation:read"),
  });
  return (
    <RulePackFrame value={value} current="Starter rule packs">
      <header className="ai-header">
        <div>
          <h1>Starter rule packs</h1>
          <p>
            Import a ready-made set of rules instead of writing a first scenario by hand: map the pack&apos;s fields to
            yours, choose rules and parameters, check them against your data model, then review and apply each item.
          </p>
        </div>
      </header>
      <div className="ai-note" role="note">
        <Info className="size-4 shrink-0" />
        <span>{RULE_PACK_NOTICE} No AI model is called and no tenant data leaves the platform.</span>
      </div>
      <div className="ai-stack mt-4">
        <Card title="1. Choose a pack">
          {catalogue.isPending ? <Loading /> : catalogue.error ? (
            <ErrorState error={catalogue.error} retry={() => void catalogue.refetch()} />
          ) : (
            <ul className="grid gap-3 md:grid-cols-3" aria-label="Rule packs">
              {catalogue.data.items.map((p) => (
                <li key={p.id}>
                  <button
                    type="button"
                    aria-pressed={packId === p.id}
                    onClick={() => setPackId(p.id)}
                    className={`h-full w-full rounded-xl border p-4 text-left ${packId === p.id ? "border-[#1f4f96] bg-blue-50" : "border-slate-200 bg-white hover:bg-slate-50"}`}
                  >
                    <span className="flex items-center gap-2 font-semibold"><Package className="size-4" /><Text>{p.title}</Text></span>
                    <span className="mt-2 block text-sm text-slate-600"><Text>{p.summary}</Text></span>
                    <span className="mt-2 block text-xs text-slate-500">
                      {p.rule_count} rules · {p.definition_count} statistical definitions · {p.list_count} lists · version {p.version}
                    </span>
                  </button>
                </li>
              ))}
            </ul>
          )}
        </Card>
        {packId ? <PackImport key={packId} value={value} packId={packId} /> : null}
        {capabilities.includes("adaptation:read") ? (
          <Card title="Previous imports">
            {imports.isPending ? <Loading /> : imports.error ? (
              <ErrorState error={imports.error} retry={() => void imports.refetch()} />
            ) : imports.data.items.length ? (
              <ul className="text-sm" aria-label="Previous imports">
                {imports.data.items.map((i) => (
                  <li key={i.proposal_id} className="flex flex-wrap items-center gap-2 py-1">
                    <Badge value={i.status} />
                    <Link className="ai-link" href={i.review_path}><Text>{i.title}</Text></Link>
                    <span className="ai-cell-sub">
                      {i.object_type} · {i.counts.rules} rules · {date(i.created_at)} · {i.generator}
                    </span>
                  </li>
                ))}
              </ul>
            ) : <Empty>No pack has been imported yet.</Empty>}
          </Card>
        ) : null}
      </div>
    </RulePackFrame>
  );
}

function PackImport({ value, packId }: { value: RulePackScope; packId: string }) {
  const { tenant, scope, capabilities } = value;
  const router = useRouter();
  const detail = useQuery({
    queryKey: ["rule-packs", scope, tenant, "pack", packId],
    queryFn: () => rulePackApi.get(tenant, packId),
  });
  const [draft, setDraft] = useState<Draft>(emptyDraft);
  const ruleIds = useMemo(() => detail.data?.rules.map((r) => r.id) ?? [], [detail.data]);
  const body = selection(draft, ruleIds);
  const preview = useQuery({
    queryKey: ["rule-packs", scope, tenant, "preview", packId, JSON.stringify(body)],
    queryFn: () => rulePackApi.preview(tenant, packId, body),
    enabled: !!detail.data,
    placeholderData: keepPreviousData,
    retry: false,
  });
  const plan = preview.data?.plan;
  // Adopt the server's table and suggested mapping once, so that the person
  // confirms or changes concrete values.
  if (plan && (!draft.objectType || !draft.roles) && !preview.isPlaceholderData) {
    setDraft((d) => ({
      ...d,
      objectType: d.objectType ?? plan.object_type,
      roles: d.roles ?? Object.fromEntries(plan.roles.map((r) => [r.id, r.field])),
    }));
  }
  const command = useRef<{ key: string; body: string } | null>(null);
  const canImport = capabilities.includes("scenarios:write") && capabilities.includes("adaptation:read");
  const importMutation = useMutation({
    mutationFn: () => {
      const payload = JSON.stringify(body);
      if (!command.current || command.current.body !== payload) command.current = { key: createUuid(), body: payload };
      return rulePackApi.importPack(tenant, packId, command.current.key, { ...body, pack_version: detail.data!.version });
    },
    onSuccess: (result) => {
      command.current = null;
      router.push(result.review_path);
    },
    onError: (e) => {
      // A definite rejection frees the key; ambiguous failures retry it.
      if (e instanceof DecisionEngineApiError) command.current = null;
    },
  });
  if (detail.isPending) return <Loading />;
  if (detail.error) return <ErrorState error={detail.error} retry={() => void detail.refetch()} />;
  const pack = detail.data;
  const set = (patch: Partial<Draft>) => setDraft((d) => ({ ...d, ...patch }));
  const checks = new Map((preview.data?.validation.rules ?? []).map((c) => [c.rule_id, c]));
  const thresholds = draft.thresholds ?? plan?.thresholds ?? pack.scenario.thresholds;
  const selectedCount = plan?.rules.filter((r) => r.available && r.selected).length ?? 0;
  return (
    <>
      <Card title={`2. Map fields · ${pack.title}`} subtitle="Suggested from field names and types; confirm or change each one. A field fills one role.">
        <p className="ai-copy"><Text>{pack.description}</Text></p>
        <label className="ai-field mt-3 text-sm">
          Records to score
          <select
            aria-label="Records to score"
            className="mt-1 block rounded-lg border border-slate-200 px-3 py-1.5"
            value={draft.objectType ?? plan?.object_type ?? ""}
            onChange={(e) => set({ objectType: e.target.value, roles: undefined })}
          >
            {pack.tables.map((t) => (
              <option key={t.name} value={t.name}>{t.name} ({t.available_rules} rules available)</option>
            ))}
          </select>
        </label>
        {pack.tables.length === 0 ? <Empty>The data model has no table yet. Create one before importing a pack.</Empty> : null}
        {plan ? (
          <table className="mt-3 w-full text-sm" aria-label="Field mapping">
            <thead>
              <tr className="text-left text-xs text-slate-500"><th className="py-1">Role</th><th>Field</th><th>Used by</th></tr>
            </thead>
            <tbody>
              {plan.roles.map((r) => (
                <tr key={r.id} className="border-t border-slate-100">
                  <td className="py-2 pr-3">
                    <span className="font-medium"><Text>{r.label}</Text></span>
                    <span className="ai-cell-sub block"><Text>{r.description}</Text> ({r.types.join(" or ")})</span>
                  </td>
                  <td className="pr-3">
                    <select
                      aria-label={`Field for ${r.label}`}
                      className="rounded-lg border border-slate-200 px-2 py-1"
                      value={draft.roles?.[r.id] ?? r.field}
                      onChange={(e) => set({ roles: { ...(draft.roles ?? {}), [r.id]: e.target.value } })}
                    >
                      <option value="">Not mapped</option>
                      {r.candidates.map((c) => <option key={c.field} value={c.field}>{c.field} ({c.type})</option>)}
                    </select>
                    {r.suggested && r.suggested === (draft.roles?.[r.id] ?? r.field) ? <span className="ai-cell-sub ml-2">suggested</span> : null}
                  </td>
                  <td className="text-xs text-slate-500">{r.used_by_rules} rule(s)</td>
                </tr>
              ))}
            </tbody>
          </table>
        ) : null}
      </Card>
      {plan ? (
        <Card title="3. Choose rules and parameters" subtitle={`${selectedCount} of ${plan.rules.length} rules selected`}>
          {pack.parameters.length ? (
            <div className="grid gap-3 md:grid-cols-3">
              {pack.parameters.map((q) => (
                <ParamInput key={q.id} prefix="Pack" spec={q} value={draft.packParams[q.id] ?? plan.parameters[q.id]}
                  onChange={(v) => set({ packParams: { ...draft.packParams, [q.id]: v } })} />
              ))}
            </div>
          ) : null}
          <div className="mt-3 grid gap-3 md:grid-cols-3" aria-label="Thresholds">
            {(["review", "block_and_review", "decline"] as const).map((k) => (
              <label key={k} className="ai-field text-sm">
                {k === "review" ? "Review at" : k === "block_and_review" ? "Block and review at" : "Decline at"}
                <input
                  aria-label={`Threshold ${k}`}
                  type="number"
                  className="mt-1 block w-full rounded-lg border border-slate-200 px-3 py-1.5 font-normal"
                  value={thresholds[k]}
                  onChange={(e) => set({ thresholds: { ...thresholds, [k]: Number(e.target.value) } })}
                />
              </label>
            ))}
          </div>
          <ul className="mt-4" aria-label="Pack rules">
            {plan.rules.map((r) => {
              const check = checks.get(r.id);
              return (
                <li key={r.id} className="border-t border-slate-100 py-3" data-testid="pack-rule">
                  <div className="ai-row flex-wrap">
                    <label className="flex items-center gap-2 font-medium">
                      <input
                        type="checkbox"
                        aria-label={`Select ${r.name}`}
                        disabled={!r.available}
                        checked={r.available && !draft.deselected.includes(r.id)}
                        onChange={(e) =>
                          set({ deselected: e.target.checked ? draft.deselected.filter((id) => id !== r.id) : [...draft.deselected, r.id] })
                        }
                      />
                      <Text>{r.name}</Text>
                    </label>
                    {!r.available ? <Badge value="unavailable" /> : check && !check.valid ? <Badge value="invalid" /> : null}
                    {r.available ? (
                      <label className="ml-auto text-xs text-slate-500">
                        Score
                        <input
                          aria-label={`Score for ${r.name}`}
                          type="number"
                          className="ml-2 w-20 rounded border border-slate-200 px-2 py-1"
                          value={draft.scores[r.id] ?? r.score}
                          onChange={(e) => set({ scores: { ...draft.scores, [r.id]: Number(e.target.value) } })}
                        />
                      </label>
                    ) : null}
                  </div>
                  <p className="ai-copy mt-1"><Text>{r.description}</Text></p>
                  {r.available ? null : (
                    <p className="ai-validation mt-1" data-testid="unavailable-reason"><Text>{r.unavailable_reason}</Text></p>
                  )}
                  {r.variant_note ? <p className="ai-cell-sub"><Text>{r.variant_note}</Text></p> : null}
                  {r.lists.length ? <p className="ai-cell-sub">Reads lists (created empty): {r.lists.join(", ")}</p> : null}
                  {r.available && !draft.deselected.includes(r.id) && r.parameter_specs.length ? (
                    <div className="mt-2 grid gap-3 md:grid-cols-3">
                      {r.parameter_specs.map((q) => (
                        <ParamInput key={q.id} prefix={r.name} spec={q} value={draft.ruleParams[r.id]?.[q.id] ?? r.parameters[q.id]}
                          onChange={(v) => set({ ruleParams: { ...draft.ruleParams, [r.id]: { ...(draft.ruleParams[r.id] ?? {}), [q.id]: v } } })} />
                      ))}
                    </div>
                  ) : null}
                  {check?.errors.length ? <TextList items={check.errors} /> : null}
                </li>
              );
            })}
          </ul>
        </Card>
      ) : null}
      <Card title="4. Check and import">
        {preview.isFetching ? <p className="ai-cell-sub" aria-live="polite">Validating…</p> : null}
        {preview.error ? <RequestFailure error={preview.error} /> : null}
        {preview.data && !preview.error ? <ValidationSummary preview={preview.data} /> : null}
        {!canImport ? <p className="ai-cell-sub mt-2">Importing requires the scenarios:write and adaptation:read permissions.</p> : null}
        <button
          type="button"
          className="ai-button primary mt-3"
          disabled={!canImport || !preview.data?.importable || !!preview.error || preview.isFetching || importMutation.isPending}
          onClick={() => importMutation.mutate()}
        >
          {importMutation.isPending ? "Importing…" : "Import for review"}
        </button>
        {importMutation.error ? <RequestFailure error={importMutation.error} /> : null}
        <p className="ai-cell-sub mt-2">
          Importing stores a pending suggestion only. You then accept or reject each item and apply it; nothing is
          published.
        </p>
      </Card>
    </>
  );
}

function ValidationSummary({ preview }: { preview: RulePackPreview }) {
  const plan = preview.plan;
  return (
    <div data-testid="pack-validation">
      <p className={preview.importable ? "text-sm text-emerald-700" : "ai-validation"} role="status">
        {preview.importable
          ? `Validated against data model revision ${preview.validation.model_revision || "(unknown)"}: ${plan.rules.filter((r) => r.available && r.selected).length} rule(s) ready to import.`
          : "This selection cannot be imported yet."}
      </p>
      {preview.blocking.length ? <TextList items={preview.blocking} /> : null}
      {preview.validation.waiting.length ? (
        <>
          <p className="ai-cell-sub mt-2">Waiting for ingestion (does not block the import):</p>
          <TextList items={preview.validation.waiting} />
        </>
      ) : null}
      {plan.definitions.length ? (
        <ul className="mt-2 text-sm" aria-label="Statistical definitions">
          {plan.definitions.map((d) => (
            <li key={d.id}>
              {d.kind === "profile" ? "Profile" : "Seen-value set"} <code>{d.name}</code> ·{" "}
              {d.source === "existing" ? `reuses an existing definition${d.status ? ` (${d.status})` : ""}` : "will be created"}
            </li>
          ))}
        </ul>
      ) : null}
      {plan.lists.length ? (
        <p className="ai-cell-sub mt-2">Empty lists to create: {plan.lists.map((l) => l.name).join(", ")}</p>
      ) : null}
      {preview.limitations.length ? (
        <details className="mt-2 text-sm">
          <summary>Pack limitations</summary>
          <TextList items={preview.limitations} />
        </details>
      ) : null}
    </div>
  );
}
