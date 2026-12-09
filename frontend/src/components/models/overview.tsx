"use client";

import Link from "next/link";
import { useState } from "react";
import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { anomalyApi, anomalyKeys, type AnomalyAlias, type AnomalyApproval, type AnomalySignal } from "@/lib/anomaly-api";
import { APPROVAL_REASONS, formatInstant, humanize, shortId, signalText } from "@/lib/anomaly-presentation";
import { useAliases } from "./approval-review";
import { constantConstraintError } from "@/lib/rule-catalogue";
import { useRuleCatalogue } from "@/lib/rule-catalogue-query";
import {
  aliasHref,
  approvalHref,
  errorText,
  featureSetHref,
  inputClass,
  LoadMore,
  Loading,
  modelsRoot,
  Notice,
  primaryButton,
  secondaryButton,
  Section,
  StatusBadge,
  useModels,
} from "./shared";

function signalLink(signal: AnomalySignal, aliases: AnomalyAlias[], approvals: AnomalyApproval[]) {
  switch (signal.subject_type) {
    case "alias": {
      const alias = aliases.find((item) => item.id === signal.subject_id || item.name === signal.subject_id);
      if (signal.kind === "model_approval_pending" && alias) {
        const open = approvals.find((item) => item.alias_id === alias.id || item.alias_name === alias.name);
        if (open) return { href: approvalHref(open.id), label: `Review ${alias.name}` };
      }
      return alias ? { href: aliasHref(alias.name), label: alias.name } : null;
    }
    case "feature_set_version":
      return { href: `${modelsRoot}/versions/${encodeURIComponent(signal.subject_id)}`, label: `Feature set version ${shortId(signal.subject_id)}` };
    case "model":
      return { href: `${modelsRoot}/model/${encodeURIComponent(signal.subject_id)}`, label: `Model ${shortId(signal.subject_id)}` };
    default:
      return null;
  }
}

function Signals({ aliases, approvals }: { aliases: AnomalyAlias[]; approvals: AnomalyApproval[] }) {
  const { tenant, canWrite } = useModels();
  const queryClient = useQueryClient();
  const query = useInfiniteQuery({
    queryKey: [...anomalyKeys.signals(tenant), "open", "page"],
    queryFn: ({ pageParam }) => anomalyApi.listSignals(tenant, { open: true, limit: 20, cursor: pageParam }),
    initialPageParam: null as string | null,
    getNextPageParam: (page) => page.next_cursor,
    enabled: Boolean(tenant),
  });
  const resolve = useMutation({
    mutationFn: (id: string) => anomalyApi.resolveSignal(tenant, id),
    onSuccess: () => void queryClient.invalidateQueries({ queryKey: anomalyKeys.signals(tenant) }),
  });
  if (query.isPending) return <Loading>Loading signals…</Loading>;
  if (query.isError) return <Notice tone="error">{errorText(query.error)}</Notice>;
  const signals = query.data.pages.flatMap((page) => page.signals);
  if (signals.length === 0) return <p className="text-sm text-slate-500">No open signals.</p>;
  return (
    <div>
      {resolve.isError ? <Notice tone="error">{errorText(resolve.error)}</Notice> : null}
      <ul aria-label="Open signals" className="divide-y divide-slate-100 rounded-xl border border-slate-200">
        {signals.map((signal) => {
          const link = signalLink(signal, aliases, approvals);
          return (
            <li key={signal.id} className="flex flex-wrap items-start justify-between gap-3 px-4 py-3 text-[13px]">
              <div className="min-w-0 space-y-0.5">
                <div className="flex flex-wrap items-center gap-2"><strong>{humanize(signal.kind)}</strong><span className="text-slate-500">{signal.occurrences}× · last {formatInstant(signal.last_seen_at)}</span></div>
                <p className="text-slate-700">{signalText(signal.kind)}</p>
                {typeof signal.detail?.message === "string" ? <p className="text-xs text-slate-500">{signal.detail.message}</p> : null}
                {link ? <Link href={link.href} className="text-[13px] font-semibold text-[#1f4f96] underline">{link.label}</Link> : <span className="text-xs text-slate-500">{humanize(signal.subject_type)} {signal.subject_id}</span>}
              </div>
              {canWrite ? <button type="button" className={`${secondaryButton} h-8 text-[12px]`} disabled={resolve.isPending} onClick={() => resolve.mutate(signal.id)}>Resolve</button> : null}
            </li>
          );
        })}
      </ul>
      <LoadMore hasMore={Boolean(query.hasNextPage)} loading={query.isFetchingNextPage} onClick={() => void query.fetchNextPage()} />
    </div>
  );
}

function Inbox({ approvals, loading, error }: { approvals: AnomalyApproval[]; loading: boolean; error: unknown }) {
  if (loading) return <Loading>Loading approval requests…</Loading>;
  if (error) return <Notice tone="error">{errorText(error)}</Notice>;
  if (approvals.length === 0) return <p className="text-sm text-slate-500">No candidate is waiting for approval.</p>;
  return (
    <ul aria-label="Approval requests" className="divide-y divide-slate-100 rounded-xl border border-slate-200">
      {approvals.map((approval) => {
        return (
          <li key={approval.id} className="flex flex-wrap items-center justify-between gap-3 px-4 py-3 text-[13px]">
            <span className="flex flex-wrap items-center gap-2">
              <strong>{approval.alias_name || shortId(approval.alias_id)}</strong>
              {approval.object_type ? <span className="text-slate-500">{approval.object_type}</span> : null}
              {approval.feature_set_name ? <span className="text-slate-500">· {approval.feature_set_name}{approval.feature_set_version !== undefined ? ` v${approval.feature_set_version}` : ""}</span> : null}
              <span className="rounded-md border border-slate-200 bg-slate-50 px-2 py-[2px] text-[11px] font-semibold">{APPROVAL_REASONS[approval.reason]?.label ?? humanize(approval.reason)}</span>
              <span className="text-slate-500">requested {formatInstant(approval.requested_at)}</span>
            </span>
            <Link href={approvalHref(approval.id)} className="font-semibold text-[#1f4f96] underline">Review</Link>
          </li>
        );
      })}
    </ul>
  );
}

function CreateAlias() {
  const { tenant } = useModels();
  const queryClient = useQueryClient();
  const [open, setOpen] = useState(false);
  const [name, setName] = useState("");
  const [objectType, setObjectType] = useState("");
  const [description, setDescription] = useState("");
  // The alias name rule is the one anomaly_score validates (catalogue anomaly_score.alias).
  const { catalogue } = useRuleCatalogue();
  const nameError = name ? constantConstraintError(catalogue, "anomaly_score", "alias", name, "The alias name") : null;
  const valid = Boolean(name) && !nameError && objectType.trim().length > 0;
  const mutation = useMutation({
    mutationFn: () => anomalyApi.createAlias(tenant, { name, object_type: objectType.trim(), ...(description.trim() ? { description: description.trim() } : {}) }),
    onSuccess: () => { setOpen(false); setName(""); setObjectType(""); setDescription(""); void queryClient.invalidateQueries({ queryKey: anomalyKeys.aliases(tenant) }); },
  });
  if (!open) return <button type="button" className={secondaryButton} onClick={() => setOpen(true)}>New alias</button>;
  return (
    <form aria-label="New alias" className="w-full space-y-3 rounded-xl border border-slate-200 p-4" onSubmit={(event) => { event.preventDefault(); if (valid) mutation.mutate(); }}>
      <div className="grid gap-3 md:grid-cols-2">
        <label className="block space-y-1"><span className="text-[13px] font-medium text-slate-700">Alias name</span><input aria-label="Alias name" className={inputClass} value={name} onChange={(event) => setName(event.target.value)} placeholder="payments_anomaly" />{nameError ? <span role="alert" className="block text-[12px] text-red-700">{nameError}</span> : null}</label>
        <label className="block space-y-1"><span className="text-[13px] font-medium text-slate-700">Object type</span><input aria-label="Alias object type" className={inputClass} value={objectType} onChange={(event) => setObjectType(event.target.value)} placeholder="transactions" /></label>
        <label className="block space-y-1 md:col-span-2"><span className="text-[13px] font-medium text-slate-700">Description</span><input aria-label="Alias description" className={inputClass} maxLength={2000} value={description} onChange={(event) => setDescription(event.target.value)} /></label>
      </div>
      <p className="text-xs text-slate-500">A new alias has no active model: rules that use it are skipped until a candidate is approved.</p>
      {mutation.isError ? <Notice tone="error">{errorText(mutation.error)}</Notice> : null}
      <div className="flex gap-2"><button type="submit" className={primaryButton} disabled={!valid || mutation.isPending}>Create alias</button><button type="button" className={secondaryButton} onClick={() => setOpen(false)}>Cancel</button></div>
    </form>
  );
}

function FeatureSets() {
  const { tenant } = useModels();
  const query = useInfiniteQuery({
    queryKey: [...anomalyKeys.featureSets(tenant), "page"],
    queryFn: ({ pageParam }) => anomalyApi.listFeatureSets(tenant, { limit: 25, cursor: pageParam }),
    initialPageParam: null as string | null,
    getNextPageParam: (page) => page.next_cursor,
    enabled: Boolean(tenant),
  });
  if (query.isPending) return <Loading />;
  if (query.isError) return <Notice tone="error">{errorText(query.error)}</Notice>;
  const sets = query.data.pages.flatMap((page) => page.feature_sets);
  if (sets.length === 0) return <p className="text-sm text-slate-500">No feature sets yet.</p>;
  return (
    <div>
      <ul aria-label="Feature sets" className="divide-y divide-slate-100 rounded-xl border border-slate-200">
        {sets.map((set) => (
          <li key={set.id} className="flex flex-wrap items-center justify-between gap-3 px-4 py-3 text-[13px]">
            <span><Link href={featureSetHref(set.id)} className="font-semibold text-[#1f4f96] underline">{set.name}</Link> <span className="text-slate-500">· {set.object_type} · version {set.latest_version}</span></span>
            {set.description ? <span className="text-slate-600">{set.description}</span> : null}
          </li>
        ))}
      </ul>
      <LoadMore hasMore={Boolean(query.hasNextPage)} loading={query.isFetchingNextPage} onClick={() => void query.fetchNextPage()} />
    </div>
  );
}

export function ModelsOverview() {
  const { tenant, canWrite } = useModels();
  const approvalsQuery = useQuery({ queryKey: anomalyKeys.approvals(tenant), queryFn: () => anomalyApi.listOpenApprovals(tenant), enabled: Boolean(tenant) });
  const aliasesQuery = useAliases();
  const aliases = aliasesQuery.data?.aliases ?? [];
  const approvals = approvalsQuery.data?.approvals ?? [];
  return (
    <div className="space-y-5">
      <header className="flex flex-wrap items-end justify-between gap-3">
        <div>
          <h1 className="text-[30px] font-semibold tracking-[-0.045em] text-slate-950">Anomaly models</h1>
          <p className="mt-1 text-[13px] text-slate-500">Feature sets, the models trained on them, and the aliases rules call with anomaly_score. A model scores live decisions only after a person approves it.</p>
        </div>
        <Link href={`${modelsRoot}/settings`} className={secondaryButton}>Training settings</Link>
      </header>
      <Section title={`Approval requests${approvals.length ? ` (${approvals.length})` : ""}`} labelledBy="section-approvals" description="Candidates the gate asked a person to approve, oldest first.">
        <Inbox approvals={approvals} loading={approvalsQuery.isPending} error={approvalsQuery.error} />
      </Section>
      <Section title="Signals" description="Open operational signals from the engine.">
        <Signals aliases={aliases} approvals={approvals} />
      </Section>
      <Section title="Aliases" actions={canWrite ? <CreateAlias /> : undefined}>
        {aliasesQuery.isPending ? <Loading /> : aliasesQuery.isError ? <Notice tone="error">{errorText(aliasesQuery.error)}</Notice> : aliases.length === 0 ? <p className="text-sm text-slate-500">No aliases yet.</p> : (
          <ul aria-label="Aliases" className="divide-y divide-slate-100 rounded-xl border border-slate-200">
            {aliases.map((alias) => (
              <li key={alias.id} className="flex flex-wrap items-center justify-between gap-3 px-4 py-3 text-[13px]">
                <span><Link href={aliasHref(alias.name)} className="font-semibold text-[#1f4f96] underline">{alias.name}</Link> <span className="text-slate-500">· {alias.object_type} · revision {alias.revision}</span></span>
                {alias.active_model_id ? <StatusBadge status="active" /> : <span className="text-[12px] text-amber-800">No active model</span>}
              </li>
            ))}
          </ul>
        )}
      </Section>
      <Section title="Feature sets" actions={canWrite ? <Link href={`${modelsRoot}/feature-sets/new`} className={secondaryButton}>New feature set</Link> : undefined}>
        <FeatureSets />
      </Section>
    </div>
  );
}
