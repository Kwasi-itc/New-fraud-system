"use client";

import { useState } from "react";
import { useRouter } from "next/navigation";
import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { anomalyApi, anomalyKeys, ANOMALY_MAX_PAGE, type AnomalyBackfill, type AnomalyFeatureSetStatus, type AnomalyFeatureSetVersion } from "@/lib/anomaly-api";
import { formatInstant, formatNumber, humanize, isRevisionSignal, shortId } from "@/lib/anomaly-presentation";
import { summarizeRuleAstNode } from "@/lib/rule-builder";
import { FeatureSetDetails, FeatureSetHistory } from "./feature-set-details";
import { FeatureSetVersionEditor } from "./feature-set-editor";
import { TrainingRequests } from "./training-requests";
import { TrainingSettings } from "./training-settings";
import {
  ApproximateBadge,
  DefinitionList,
  errorText,
  featureSetHref,
  inputClass,
  isConflict,
  LoadMore,
  Loading,
  Notice,
  primaryButton,
  secondaryButton,
  Section,
  StatusBadge,
  useModels,
} from "./shared";

type Message = { tone: "success" | "warning" | "error"; text: string } | null;
const STATUSES: AnomalyFeatureSetStatus[] = ["collecting", "serving", "disabled"];
const STATUS_TEXT: Record<AnomalyFeatureSetStatus, string> = {
  collecting: "Collecting: features are evaluated and logged on every decision of the object type; models cannot score.",
  serving: "Serving: logged, and an alias whose active model was trained on this version scores with it.",
  disabled: "Disabled: neither evaluated nor logged; aliases using it answer null.",
};

function useOpenSignals() {
  const { tenant } = useModels();
  return useQuery({ queryKey: [...anomalyKeys.signals(tenant), "open"], queryFn: () => anomalyApi.listSignals(tenant, { open: true, limit: ANOMALY_MAX_PAGE }), enabled: Boolean(tenant) });
}

function backfillProgress(backfill: AnomalyBackfill) {
  if (backfill.status === "completed") return 1;
  if (!backfill.cursor_created_at) return 0;
  const start = Date.parse(backfill.window_start), end = Date.parse(backfill.window_end), cursor = Date.parse(backfill.cursor_created_at);
  if (!Number.isFinite(start) || !Number.isFinite(end) || !Number.isFinite(cursor) || end <= start) return 0;
  return Math.min(1, Math.max(0, (cursor - start) / (end - start)));
}

function Backfills({ version }: { version: AnomalyFeatureSetVersion }) {
  const { tenant, canWrite } = useModels();
  const queryClient = useQueryClient();
  const key = ["anomaly", tenant, "backfills", version.id];
  const query = useInfiniteQuery({
    queryKey: key,
    queryFn: ({ pageParam }) => anomalyApi.listBackfills(tenant, version.id, { limit: 10, cursor: pageParam }),
    initialPageParam: null as string | null,
    getNextPageParam: (page) => page.next_cursor,
    enabled: Boolean(tenant),
    refetchInterval: (state) => (state.state.data?.pages[0]?.backfills.some((item) => item.status === "pending" || item.status === "running") ? 10000 : false),
  });
  const start = useMutation({
    mutationFn: () => anomalyApi.startBackfill(tenant, version.id),
    onSuccess: () => void queryClient.invalidateQueries({ queryKey: key }),
  });
  const backfills = query.data?.pages.flatMap((page) => page.backfills) ?? [];
  const busy = backfills.some((item) => item.status === "pending" || item.status === "running");
  return (
    <div className="space-y-3">
      <p className="text-[12px] text-slate-600">
        A backfill replays this version&apos;s features over stored decision requests in the training window before the version existed. Rows it writes are marked backfilled, and a model trained on a window that contains them is labelled <strong>approximate</strong>. Only features that use the record&apos;s own fields and the evaluation time can be replayed.
      </p>
      {canWrite && version.status !== "disabled" ? (
        <button type="button" className={secondaryButton} disabled={start.isPending || busy} onClick={() => start.mutate()}>{start.isPending ? "Queuing…" : busy ? "A backfill is running" : "Start approximate backfill"}</button>
      ) : null}
      {start.isError ? (
        <Notice tone={isConflict(start.error) ? "warning" : "error"} label="Backfill refused">
          {isConflict(start.error) ? `Not started: ${errorText(start.error)}` : `This version cannot be backfilled: ${errorText(start.error)}. Features that read state which may have changed since (aggregates, lists, tags, risk signals, profiles, seen-value sets, GeoIP, links) cannot be replayed without look-ahead.`}
        </Notice>
      ) : null}
      {query.isPending ? <Loading /> : query.isError ? <Notice tone="error">{errorText(query.error)}</Notice> : backfills.length === 0 ? <p className="text-sm text-slate-500">No backfills.</p> : (
        <ul aria-label="Backfills" className="divide-y divide-slate-100 rounded-xl border border-slate-200">
          {backfills.map((backfill) => {
            const progress = backfillProgress(backfill);
            const skipped = Object.entries(backfill.rows_skipped ?? {}).filter(([, count]) => count > 0);
            return (
              <li key={backfill.id} className="space-y-1 px-4 py-3 text-[13px]">
                <div className="flex flex-wrap items-center gap-2"><StatusBadge status={backfill.status} /><span className="text-slate-500">Requested {formatInstant(backfill.requested_at)} by {backfill.requested_by}</span></div>
                <p>Window {formatInstant(backfill.window_start)} – {formatInstant(backfill.window_end)}</p>
                <div className="flex items-center gap-3">
                  <progress aria-label="Backfill progress" max={1} value={progress} className="h-2 w-48" />
                  <span className="text-slate-600">{Math.round(progress * 100)}% · {formatNumber(backfill.decisions_scanned, 0)} decisions scanned · {formatNumber(backfill.rows_written, 0)} vectors written</span>
                </div>
                {skipped.length ? <p className="text-xs text-slate-500">Skipped: {skipped.map(([reason, count]) => `${formatNumber(count, 0)} ${humanize(reason).toLowerCase()}`).join(", ")}</p> : null}
                {backfill.error ? <p className="text-xs text-red-700">{backfill.error}</p> : null}
              </li>
            );
          })}
        </ul>
      )}
      <LoadMore hasMore={Boolean(query.hasNextPage)} loading={query.isFetchingNextPage} onClick={() => void query.fetchNextPage()} />
    </div>
  );
}

function VersionModels({ versionId }: { versionId: string }) {
  const { tenant } = useModels();
  const query = useQuery({ queryKey: ["anomaly", tenant, "version-models", versionId], queryFn: () => anomalyApi.listVersionModels(tenant, versionId, { limit: 20 }), enabled: Boolean(tenant) });
  if (query.isPending) return <Loading />;
  if (query.isError) return <Notice tone="error">{errorText(query.error)}</Notice>;
  if (query.data.models.length === 0) return <p className="text-sm text-slate-500">No model has been trained on this version.</p>;
  return (
    <ul aria-label="Models" className="space-y-1 text-[13px]">
      {query.data.models.map((model) => (
        <li key={model.id} className="flex flex-wrap items-center gap-2">
          <span className="font-mono text-xs">{shortId(model.id)}</span><StatusBadge status={model.status} />{model.approximate ? <ApproximateBadge /> : null}
          <span className="text-slate-500">{model.num_trees} trees · submitted {formatInstant(model.submitted_at)}{model.parity_result?.passed === false ? " · parity failed" : ""}</span>
        </li>
      ))}
    </ul>
  );
}

function VersionCard({ version, revisionSignal, onMessage }: { version: AnomalyFeatureSetVersion; revisionSignal: boolean; onMessage: (message: Message) => void }) {
  const { tenant, canWrite } = useModels();
  const queryClient = useQueryClient();
  const [target, setTarget] = useState<AnomalyFeatureSetStatus | "">("");
  const [reason, setReason] = useState("");
  const refresh = () => void queryClient.invalidateQueries({ queryKey: anomalyKeys.all(tenant) });
  const status = useMutation({
    mutationFn: () => anomalyApi.setFeatureSetVersionStatus(tenant, version.id, target as AnomalyFeatureSetStatus, reason.trim() || undefined),
    onSuccess: (result) => { setTarget(""); setReason(""); onMessage({ tone: "success", text: `Version ${version.version} is now ${result.feature_set_version.status}.` }); refresh(); },
    onError: (error) => onMessage({ tone: isConflict(error) ? "warning" : "error", text: isConflict(error) ? `Status not changed: ${errorText(error)}. A disabled version must be bound to the current data model revision first.` : errorText(error) }),
  });
  const bind = useMutation({
    mutationFn: () => anomalyApi.bindFeatureSetVersion(tenant, version.id),
    onSuccess: (result) => { onMessage({ tone: "success", text: `Version ${version.version} re-validated and bound to data model revision ${result.feature_set_version.bindings.at(-1)?.model_revision ?? "current"}.` }); refresh(); },
    onError: (error) => onMessage({ tone: "error", text: `Version ${version.version} could not be bound: ${errorText(error)}. Fix the definition in a new version.` }),
  });
  return (
    <article aria-label={`Version ${version.version}`} className="space-y-4 rounded-xl border border-slate-200 p-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex flex-wrap items-center gap-2"><h3 className="text-[15px] font-semibold">Version {version.version}</h3><StatusBadge status={version.status} /></div>
        <span className="font-mono text-[11px] text-slate-500" title="sha256 over the canonical object type and features">{version.content_hash}</span>
      </div>
      <p className="text-[12px] text-slate-600">{STATUS_TEXT[version.status]}{version.status_reason ? ` Reason: ${version.status_reason}` : ""}</p>
      {revisionSignal ? (
        <Notice tone="warning" label="Data model changed">
          The tenant&apos;s data model changed and this version is not bound to the new revision, so it is not evaluated or logged and its models answer null. Re-binding re-validates every feature against the current model; a field whose meaning changed can still validate, so check the definitions first.
        </Notice>
      ) : null}
      <DefinitionList rows={[
        ["Description", version.description || "—"],
        ["Object type", version.object_type],
        ["Authored against revision", version.model_revision],
        ["Bound revisions", version.bindings.length ? version.bindings.map((binding) => `${binding.model_revision} (${binding.source} ${formatInstant(binding.validated_at)} by ${binding.validated_by})`).join("; ") : "—"],
        ["Model inputs", version.input_names.join(", ")],
        ["Created", `${formatInstant(version.created_at)} by ${version.created_by}`],
        ["Status changed", `${formatInstant(version.status_changed_at)} by ${version.status_changed_by}`],
      ]} />
      <div className="overflow-x-auto">
        <table aria-label={`Features of version ${version.version}`} className="w-full min-w-[640px] border-collapse text-left text-[13px]">
          <thead className="border-b border-slate-200 text-[11px] uppercase tracking-wide text-slate-500"><tr><th scope="col" className="py-2 pr-3">Feature</th><th scope="col" className="py-2 pr-3">Kind</th><th scope="col" className="py-2 pr-3">Expression</th><th scope="col" className="py-2">When missing</th></tr></thead>
          <tbody>
            {version.features.map((feature) => (
              <tr key={feature.name} className="border-b border-slate-100 align-top last:border-b-0">
                <th scope="row" className="py-2 pr-3 font-mono text-xs font-medium">{feature.name}</th>
                <td className="py-2 pr-3">{feature.kind}{feature.categories?.length ? <span className="block text-xs text-slate-500">{feature.categories.join(", ")}</span> : null}</td>
                <td className="py-2 pr-3">
                  <span>{summarizeRuleAstNode(feature.expression) ?? "Expression"}</span>
                  <details className="mt-1 text-xs"><summary className="cursor-pointer text-[#1f4f96]">AST</summary><pre className="mt-1 max-h-48 overflow-auto whitespace-pre-wrap break-all rounded bg-slate-50 p-2">{JSON.stringify(feature.expression, null, 2)}</pre></details>
                </td>
                <td className="py-2 text-xs text-slate-600">{feature.null_policy?.impute !== undefined ? `impute ${feature.null_policy.impute}` : "no impute"}{feature.null_policy?.missing_indicator ? " · missing indicator" : ""}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      {canWrite ? (
        <div className="flex flex-wrap items-end gap-2">
          <label className="block space-y-1"><span className="text-[13px] font-medium text-slate-700">Change status</span>
            <select aria-label={`Version ${version.version} status`} className={`${inputClass} w-48`} value={target} onChange={(event) => setTarget(event.target.value as AnomalyFeatureSetStatus)}>
              <option value="">Select</option>
              {STATUSES.filter((item) => item !== version.status).map((item) => <option key={item} value={item}>{item}</option>)}
            </select>
          </label>
          <label className="block min-w-[200px] flex-1 space-y-1"><span className="text-[13px] font-medium text-slate-700">Reason</span><input aria-label={`Version ${version.version} status reason`} className={inputClass} maxLength={2000} value={reason} onChange={(event) => setReason(event.target.value)} placeholder="Optional" /></label>
          <button type="button" className={primaryButton} disabled={!target || status.isPending} onClick={() => status.mutate()}>Apply status</button>
          <button type="button" className={secondaryButton} disabled={bind.isPending} onClick={() => bind.mutate()}>{bind.isPending ? "Re-validating…" : "Bind to current data model revision"}</button>
        </div>
      ) : null}
      <details className="rounded-lg border border-slate-200"><summary className="cursor-pointer px-3 py-2 text-sm font-medium text-[#1f4f96]">Models trained on this version</summary><div className="border-t border-slate-200 p-3"><VersionModels versionId={version.id} /></div></details>
      <details className="rounded-lg border border-slate-200"><summary className="cursor-pointer px-3 py-2 text-sm font-medium text-[#1f4f96]">Training requests</summary><div className="border-t border-slate-200 p-3"><TrainingRequests versionId={version.id} /></div></details>
      <details className="rounded-lg border border-slate-200"><summary className="cursor-pointer px-3 py-2 text-sm font-medium text-[#1f4f96]">Approximate backfills</summary><div className="border-t border-slate-200 p-3"><Backfills version={version} /></div></details>
    </article>
  );
}

export function FeatureSetPage({ featureSetId }: { featureSetId: string }) {
  const { tenant, canWrite } = useModels();
  const queryClient = useQueryClient();
  const [message, setMessage] = useState<Message>(null);
  const [authoring, setAuthoring] = useState(false);
  const setQuery = useQuery({ queryKey: anomalyKeys.featureSet(tenant, featureSetId), queryFn: () => anomalyApi.getFeatureSet(tenant, featureSetId), enabled: Boolean(tenant) });
  const versionsQuery = useInfiniteQuery({
    queryKey: [...anomalyKeys.featureSet(tenant, featureSetId), "versions"],
    queryFn: ({ pageParam }) => anomalyApi.listFeatureSetVersions(tenant, featureSetId, { limit: 10, cursor: pageParam }),
    initialPageParam: null as string | null,
    getNextPageParam: (page) => page.next_cursor,
    enabled: Boolean(tenant),
  });
  const signalsQuery = useOpenSignals();
  if (setQuery.isPending) return <Loading>Loading feature set…</Loading>;
  if (setQuery.isError) return <Notice tone="error">{errorText(setQuery.error)}</Notice>;
  const set = setQuery.data.feature_set;
  const versions = versionsQuery.data?.pages.flatMap((page) => page.feature_set_versions) ?? [];
  const revisionSignals = new Set((signalsQuery.data?.signals ?? []).filter((signal) => signal.subject_type === "feature_set_version" && isRevisionSignal(signal)).map((signal) => signal.subject_id));
  return (
    <div className="space-y-5">
      <FeatureSetDetails
        set={set}
        reloading={setQuery.isFetching}
        onReload={() => queryClient.invalidateQueries({ queryKey: anomalyKeys.featureSet(tenant, featureSetId) })}
        onMessage={(text) => setMessage({ tone: "success", text })}
      />
      {message ? <Notice tone={message.tone} label="Feature set result">{message.text}</Notice> : null}
      <Section title="Versions" description="Newest first. A version is immutable except for its status." actions={canWrite && !authoring && versions[0] ? <button type="button" className={primaryButton} onClick={() => setAuthoring(true)}>New version</button> : undefined}>
        <div className="space-y-4">
          {authoring && versions[0] ? (
            <div className="rounded-xl border border-blue-200 bg-blue-50/30 p-4">
              <h3 className="mb-3 text-[15px] font-semibold">New version from version {versions[0].version}</h3>
              <FeatureSetVersionEditor
                base={versions[0]}
                onCancel={() => setAuthoring(false)}
                onCreated={(version, created) => {
                  setAuthoring(false);
                  setMessage(created ? { tone: "success", text: `Version ${version.version} created (${version.status}).` } : { tone: "warning", text: `The definition is identical to version ${version.version}, so no new version was created.` });
                  void queryClient.invalidateQueries({ queryKey: anomalyKeys.all(tenant) });
                }}
              />
            </div>
          ) : null}
          {versionsQuery.isPending ? <Loading /> : versionsQuery.isError ? <Notice tone="error">{errorText(versionsQuery.error)}</Notice> : versions.map((version) => <VersionCard key={version.id} version={version} revisionSignal={revisionSignals.has(version.id)} onMessage={setMessage} />)}
          <LoadMore hasMore={Boolean(versionsQuery.hasNextPage)} loading={versionsQuery.isFetchingNextPage} onClick={() => void versionsQuery.fetchNextPage()} />
        </div>
      </Section>
      <Section title="Change history" description="Name and description changes, newest first. Versions are immutable and keep the description they were authored with.">
        <FeatureSetHistory featureSetId={featureSetId} />
      </Section>
      <Section title="Training settings for this feature set" description="Overrides that apply on top of the tenant's training settings.">
        <TrainingSettings featureSetId={featureSetId} />
      </Section>
    </div>
  );
}

export function NewFeatureSetPage() {
  const router = useRouter();
  const { tenant, canWrite } = useModels();
  const queryClient = useQueryClient();
  if (!canWrite) return <Notice tone="info">Creating feature sets needs the anomaly-models:write capability.</Notice>;
  return (
    <div className="space-y-5">
      <h1 className="text-[28px] font-semibold tracking-[-0.04em] text-slate-950">New feature set</h1>
      <Section title="Definition">
        <FeatureSetVersionEditor onCreated={(version) => { void queryClient.invalidateQueries({ queryKey: anomalyKeys.all(tenant) }); router.push(featureSetHref(version.feature_set_id)); }} />
      </Section>
    </div>
  );
}
