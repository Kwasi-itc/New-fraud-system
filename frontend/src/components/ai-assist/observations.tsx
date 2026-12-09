"use client";
import { type Evidence, type Observation } from "@/lib/adaptation-api";
import { type JSONValue } from "@/lib/decision-engine-api";
import Link from "next/link";
import { FileSearch } from "lucide-react";
import { useRouter } from "next/navigation";
import { evidenceTitle } from "./presentation";
import { evidenceHref } from "./evidence-links";
import { useContext } from "react";
import {
  actionClass,
  asObject,
  AssistContext,
  Badge,
  Card,
  DisplayScope,
  Text,
  TechnicalExport,
  Empty,
  enc,
  ErrorState,
  Fields,
  label,
  Loading,
  Modal,
  NavigationRow,
  RowTitle,
  runPath,
  proposalPath,
  Notice,
  TextList,
  useFilters,
  useRead,
} from "./shared";

// Key values of a monitor_signal evidence snapshot (adaptation review
// store.py: the signal's current state and latest window evidence).
function monitorSignalFields(details: Record<string, unknown>) {
  return {
    monitor: details.monitor_name,
    group: details.group_key || "All (tenant-wide)",
    state: details.state,
    severity: details.severity,
    first_window_start: details.first_window_start,
    last_window_end: details.last_window_end,
    windows_breached: details.windows_breached,
    observed: details.observed,
    expected: details.expected,
    threshold: details.threshold,
    statistic: details.statistic,
    summary: details.summary,
  };
}

export function EvidenceInspector({
  runId,
  observationId,
  evidenceId,
  onClose,
}: {
  runId: string;
  observationId: string;
  evidenceId: string;
  onClose: () => void;
}) {
  const query = useRead<Evidence>(
    `runs/${enc(runId)}/observations/${enc(observationId)}/evidence/${enc(evidenceId)}`,
  );
  const { capabilities } = useContext(AssistContext);
  const sourceHref = query.data ? evidenceHref(query.data, capabilities) : null;
  const r = query.data?.record;
  const request = r?.request_body;
  const activity =
    r?.source_type === "decision" || r?.source_type === "ingestion";
  const fields =
    request && typeof request === "object" && !Array.isArray(request)
      ? ((request.fields &&
        typeof request.fields === "object" &&
        !Array.isArray(request.fields)
          ? request.fields
          : request) as Record<string, unknown>)
      : {};
  const evaluation =
    r?.evaluation &&
    typeof r.evaluation === "object" &&
    !Array.isArray(r.evaluation)
      ? r.evaluation
      : null;
  return (
    <Modal title="Evidence details" onClose={onClose}>
      <DisplayScope value={query.data}>
      {query.isPending ? (
        <Loading />
      ) : query.error ? (
        <ErrorState error={query.error} retry={() => void query.refetch()} />
      ) : (
        <>
          <p className="text-sm leading-7 text-slate-700">
            <Text>{query.data.explanation}</Text>
          </p>
          {sourceHref ? (
            <Link className={actionClass} href={sourceHref}>
              Open source object
            </Link>
          ) : null}
          <Fields
            value={{
              source: query.data.display?.name ?? query.data.source?.name,
              recorded_at: query.data.display?.occurred_at,
              object_type: r?.object_type,

            }}
          />
          {r?.payload_omitted || r?.request_body_available === false ? (
            <Notice>
              The request payload was omitted or was unavailable in this export.
            </Notice>
          ) : null}
          {r?.source_type === "monitor_signal" ? (
            <Card
              title="Monitor signal"
              subtitle="A statistical monitor's detection on an aggregate for one group; not a fraud label"
            >
              <Fields value={monitorSignalFields(asObject(r.details))} />
            </Card>
          ) : null}
          {!r ? (
            <Notice>
              No source snapshot was recorded for this legacy evidence.
            </Notice>
          ) : activity ? (
            <>
              <Card
                title="Saved transaction fields"
                subtitle="Allowlisted values captured for this review"
              >
                <Fields value={fields} />
                {r?.request_body_scope ? (
                  <p className="mt-3 text-xs leading-6 text-slate-500">
                    <Text>{String(r.request_body_scope)}</Text>
                  </p>
                ) : null}
              </Card>
            </>
          ) : (
            <Card
              title="Exported source details"
              subtitle="Source values captured for this review"
            >
              <Fields value={asObject(r.details)} />
            </Card>
          )}
          {evaluation ? (
            <Card title="Recorded evaluation">
              <Fields
                value={{
                  outcome: evaluation.outcome,
                  score: evaluation.score,
                  evaluated_at: evaluation.evaluated_at,
                  ...((evaluation.score_thresholds as Record<
                    string,
                    JSONValue
                  >) ?? {}),
                }}
              />
              {Array.isArray(evaluation.rule_executions) ? (
                <div className="mt-4 divide-y">
                  {evaluation.rule_executions.map((rule, i) => {
                    const item = rule as Record<string, JSONValue>;
                    return (
                      <div
                        key={i}
                        className="flex flex-wrap justify-between gap-3 py-3"
                      >
                        {capabilities.includes("scenarios:read") &&
                        typeof evaluation.scenario_id === "string" &&
                        typeof evaluation.scenario_iteration_id === "string" &&
                        typeof item.rule_id === "string" ? (
                          <Link
                            className="ai-link"
                            href={`/detection/${enc(evaluation.scenario_id)}/edit/rules/${enc(item.rule_id)}?iterationId=${enc(evaluation.scenario_iteration_id)}`}
                          >
                            <Text>{typeof item.rule_name === "string" && item.rule_name ? item.rule_name : "Rule name unavailable"}</Text>
                          </Link>
                        ) : (
                          <span className="font-medium">
                            <Text>{typeof item.rule_name === "string" && item.rule_name ? item.rule_name : "Rule name unavailable"}</Text>
                          </span>
                        )}
                        <Badge value={String(item.outcome)} />
                        <span className="text-sm">
                          {String(item.score_modifier ?? 0)} points
                        </span>
                        {item.skip_reason ? (
                          <p className="w-full text-xs leading-6 text-slate-500">
                            <Text>{String(item.skip_reason)}</Text>
                          </p>
                        ) : null}
                      </div>
                    );
                  })}
                </div>
              ) : null}
              <p className="mt-3 text-xs text-slate-500">
                Only exported rule results are shown. Full evaluation operand
                trees are unavailable.
              </p>
            </Card>
          ) : r?.source_type === "ingestion" ? (
            <Notice>
              This is an ingestion snapshot. PATCH data may be partial; no
              linked evaluation is assumed.
            </Notice>
          ) : null}
          {!sourceHref &&
          capabilities.includes("decisions:read") &&
          typeof r?.decision_id === "string" ? (
            <Link
              className={actionClass}
              href={`/detection/decisions/${enc(r.decision_id)}`}
            >
              Open decision
            </Link>
          ) : null}
          <TechnicalExport value={query.data} />
        </>
      )}
      </DisplayScope>
    </Modal>
  );
}

export function ObservationDetail({
  runId,
  id,
}: {
  runId: string;
  id: string;
}) {
  const router = useRouter();
  const { capabilities } = useContext(AssistContext);
  const resource = `runs/${enc(runId)}/observations/${enc(id)}`;
  const query = useRead<Observation>(resource);
  const evidence = useRead<Evidence[]>(`${resource}/evidence`);
  const { search, set } = useFilters();
  const selected = search.get("evidence");
  if (query.isPending) return <Loading />;
  if (query.error)
    return (
      <ErrorState error={query.error} retry={() => void query.refetch()} />
    );
  const o = query.data;
  return (
    <DisplayScope value={[o, evidence.data]}>
    <div className="ai-stack">
      <Link className="ai-link" href={`${runPath(runId)}/observations`}>
        All observations in this run
      </Link>
      <div className="flex flex-wrap gap-2">
        <Badge value={o.category} />
        <Badge value={o.confidence} />
        <Link className="ml-auto ai-link" href={runPath(runId)}>
          Source run
        </Link>
      </div>
      <Card title={o.title}>
        <p className="text-sm leading-7 text-slate-700"><Text>{o.details}</Text></p>
        {o.why_suspicious ? (
          <p className="mt-4 text-sm font-medium leading-7">
            <Text>{o.why_suspicious}</Text>
          </p>
        ) : null}
        <div className="mt-4 flex flex-wrap gap-3">
          {o.relevant_entities?.map((e, i) => (
            <span
              key={i}
              className="rounded-lg bg-slate-50 px-3 py-2 text-xs [overflow-wrap:anywhere]"
            >
              <Text>{label(e.entity_type)}</Text>: <strong><Text>{e.display_name || "Name unavailable"}</Text></strong>
            </span>
          ))}
        </div>
      </Card>
      <Card
        title="AI assessment"
        subtitle="Evidence-based interpretation; confidence is not a fraud probability"
      >
        <p className="whitespace-pre-wrap text-sm leading-7">
          <Text>{o.analysis ?? "Analyst assessment was not recorded for this legacy result."}</Text>
        </p>
        <h3 className="mb-2 mt-5 text-sm font-semibold">
          Possible alternative explanations
        </h3>
        <TextList items={o.alternative_explanations} />
      </Card>
      <Card
        title="Evidence and source objects"
        subtitle="Select a row to open its source page. Saved evidence remains available for inspection."
        flush
      >
        {evidence.error ? (
          <ErrorState
            error={evidence.error}
            retry={() => void evidence.refetch()}
          />
        ) : evidence.isPending ? (
          <Loading />
        ) : evidence.data.length ? (
          <table className="ai-table" aria-label="Observation evidence">
            <thead>
              <tr>
                <th>Evidence</th>
                <th>Source</th>
                <th>
                  <span className="sr-only">Saved snapshot</span>
                </th>
              </tr>
            </thead>
            <tbody>
              {evidence.data.map((e) => {
                const href = evidenceHref(e, capabilities);
                const name = evidenceTitle(e);
                const open = () =>
                  href ? router.push(href) : set("evidence", e.evidence_id);
                return (
                  <NavigationRow key={e.evidence_id} onOpen={open}>
                    <td>
                      <RowTitle onOpen={open}>{name}</RowTitle>
                      <span className="ai-cell-sub"><Text>{e.explanation}</Text></span>
                    </td>
                    <td data-label="Source">
                      <Badge value={e.source_type ?? "saved_evidence"} />
                    </td>
                    <td>
                      <button
                        type="button"
                        className="ai-button"
                        aria-label={`Inspect saved evidence ${name}`}
                        onClick={() => set("evidence", e.evidence_id)}
                      >
                        <FileSearch className="size-4" />
                      </button>
                    </td>
                  </NavigationRow>
                );
              })}
            </tbody>
          </table>
        ) : (
          <Empty>No source snapshots were recorded.</Empty>
        )}
      </Card>
      <Card title="Recommended next step">
        <p className="text-sm leading-7"><Text>{o.recommended_action}</Text></p>
        {!o.related_proposals?.length ? (
          <p className="ai-copy mt-3">
            No proposal is linked to this observation. Review the run summary
            for the explanation and follow-up evidence needs.
          </p>
        ) : null}
        {o.related_proposals?.map((p, i) => (
          <Link
            key={i}
            className={`${actionClass} mr-2 mt-4`}
            href={proposalPath(runId, p.proposal_id)}
          >
            View proposal {p.duplicate ? "(already proposed)" : ""}
          </Link>
        ))}
      </Card>
      <Card title="Limitations">
        <TextList items={o.limitations} />
      </Card>
      {selected ? (
        <EvidenceInspector
          runId={runId}
          observationId={id}
          evidenceId={selected}
          onClose={() => set("evidence", "")}
        />
      ) : null}
    </div>
    </DisplayScope>
  );
}
