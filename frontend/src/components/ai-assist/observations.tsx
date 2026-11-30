"use client";
import { type Evidence, type Observation } from "@/lib/adaptation-api";
import { type JSONValue } from "@/lib/decision-engine-api";
import Link from "next/link";
import { useContext } from "react";
import {
  actionClass,
  asObject,
  AssistContext,
  Badge,
  Card,
  Empty,
  enc,
  ErrorState,
  Fields,
  Json,
  label,
  Loading,
  Modal,
  Notice,
  root,
  TextList,
  useFilters,
  useRead,
} from "./shared";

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
      {query.isPending ? (
        <Loading />
      ) : query.error ? (
        <ErrorState error={query.error} retry={() => void query.refetch()} />
      ) : (
        <>
          <p className="text-sm leading-7 text-slate-700">
            {query.data.explanation}
          </p>
          <Fields
            value={{
              evidence_id: evidenceId,
              transaction_id: r?.transaction_id,
              object_type: r?.object_type,
              model_revision:
                asObject(request).model_revision ?? r?.model_revision,
            }}
          />
          {r?.payload_omitted || r?.request_body_available === false ? (
            <Notice>
              The request payload was omitted or was unavailable in this export.
            </Notice>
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
                    {String(r.request_body_scope)}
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
                        <span className="font-semibold">
                          {String(item.rule_name ?? item.rule_id)}
                        </span>
                        <Badge value={String(item.outcome)} />
                        <span className="text-sm">
                          {String(item.score_modifier ?? 0)} points
                        </span>
                        {item.skip_reason ? (
                          <p className="w-full text-xs leading-6 text-slate-500">
                            {String(item.skip_reason)}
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
          {capabilities.includes("decisions:read") &&
          typeof r?.decision_id === "string" ? (
            <Link
              className={actionClass}
              href={`/detection/decisions/${enc(r.decision_id)}`}
            >
              Open decision
            </Link>
          ) : null}
          <Json value={r} />
        </>
      )}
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
    <div className="space-y-[22px]">
      <div className="flex flex-wrap gap-2">
        <Badge value={o.category} />
        <Badge value={o.confidence} />
        <Link
          className="ml-auto text-sm text-[#1f4f96]"
          href={`${root}/runs/${runId}`}
        >
          Source run →
        </Link>
      </div>
      <Card title={o.title}>
        <p className="text-sm leading-7 text-slate-700">{o.details}</p>
        {o.why_suspicious ? (
          <p className="mt-4 text-sm font-medium leading-7">
            {o.why_suspicious}
          </p>
        ) : null}
        <div className="mt-4 flex flex-wrap gap-3">
          {o.relevant_entities?.map((e, i) => (
            <span
              key={i}
              className="rounded-lg bg-slate-50 px-3 py-2 text-xs [overflow-wrap:anywhere]"
            >
              {label(e.entity_type)}: <strong>{e.id}</strong>
            </span>
          ))}
        </div>
      </Card>
      <Card
        title="AI assessment"
        subtitle="Evidence-based interpretation; confidence is not a fraud probability"
      >
        <p className="whitespace-pre-wrap text-sm leading-7">
          {o.analysis ??
            "Analyst assessment was not recorded for this legacy result."}
        </p>
        <h3 className="mb-2 mt-5 text-sm font-semibold">
          Possible alternative explanations
        </h3>
        <TextList items={o.alternative_explanations} />
      </Card>
      <Card
        title="Evidence"
        subtitle="Inspect saved transaction and evaluation records"
      >
        {evidence.error ? (
          <ErrorState
            error={evidence.error}
            retry={() => void evidence.refetch()}
          />
        ) : evidence.isPending ? (
          <Loading />
        ) : evidence.data.length ? (
          <div className="divide-y">
            {evidence.data.map((e) => (
              <button
                key={e.evidence_id}
                className="block w-full rounded-lg px-2 py-4 text-left hover:bg-slate-50"
                onClick={() => set("evidence", e.evidence_id)}
              >
                <p className="text-sm font-semibold">
                  {e.transaction_id ?? e.evidence_id}
                </p>
                <p className="mt-2 text-sm leading-6 text-slate-600">
                  {e.explanation}
                </p>
                <p className="mt-2 text-xs text-[#1f4f96]">View evidence →</p>
              </button>
            ))}
          </div>
        ) : (
          <Empty>No source snapshots were recorded.</Empty>
        )}
      </Card>
      <Card title="Recommended next step">
        <p className="text-sm leading-7">{o.recommended_action}</p>
        {o.related_proposals?.map((p, i) => (
          <Link
            key={i}
            className={`${actionClass} mr-2 mt-4`}
            href={`${root}/proposals/${p.proposal_id}`}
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
  );
}
