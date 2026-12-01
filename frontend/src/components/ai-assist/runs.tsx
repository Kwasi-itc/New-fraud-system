"use client";
import {
  type AssistAttempt,
  type AssistRun,
  type Observation,
} from "@/lib/adaptation-api";
import { Clock3 } from "lucide-react";
import Link from "next/link";
import {
  Badge,
  Card,
  Coverage,
  date,
  Empty,
  enc,
  ErrorState,
  Fields,
  Json,
  label,
  Loading,
  Notice,
  ObservationRows,
  root,
  useRead,
  useRunEvents,
} from "./shared";

export function RunDetail({ id }: { id: string }) {
  const initial = useRead<AssistRun>(`runs/${enc(id)}`);
  const active = initial.data?.status === "running";
  const query = useRead<AssistRun>(`runs/${enc(id)}`, undefined, true, active);
  const events = useRunEvents(id, active);
  const attempts = useRead<AssistAttempt[]>(
    `runs/${enc(id)}/attempts`,
    undefined,
    true,
    active,
  );
  const proposals = useRead<
    { proposal_id: string; title: string; status: string; duplicate: boolean }[]
  >(`runs/${enc(id)}/proposals`, undefined, !active);
  const observations = useRead<{ observations: Observation[] }>(
    "observations",
    new URLSearchParams({ run_id: id, limit: "100" }),
    !active,
  );
  if (query.isPending) return <Loading />;
  if (query.error)
    return (
      <ErrorState error={query.error} retry={() => void query.refetch()} />
    );
  const r = query.data;
  return (
    <div className="space-y-[22px]">
      <Card
        title="Review run"
        subtitle={`${date(r.window_start)} – ${date(r.window_end)}`}
      >
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="flex items-center gap-2"><Badge value={r.trigger_source ?? "source_not_recorded"} /><Badge value={r.status} /></div>
          <span className="break-all font-mono text-xs text-slate-500">
            {id}
          </span>
        </div>
        {r.stage ? (
          <p className="mt-4 text-sm">
            {label(r.stage)} · Last update {date(r.stage_updated_at)}
          </p>
        ) : (
          <p className="mt-4 text-sm text-slate-500">
            Detailed stage progress is unavailable for this older run.
          </p>
        )}
        {active ? (
          <Notice>
            The review is running. This page checks for progress every 15
            seconds while visible. Completion time is not yet known.
          </Notice>
        ) : null}
        {r.failure_code ||
        ["failed", "validation_failed"].includes(r.status) ? (
          <Notice>
            The review did not complete: {label(r.failure_code ?? r.status)}.
            Detailed diagnostics are available to the operator.
          </Notice>
        ) : null}
        <p className="mt-4 text-sm leading-7">{r.summary}</p>
        <div className="mt-4">
          <Fields
            value={{
              collection_start: r.window?.collection_from,
              processing_start: r.window_start,
              processing_end: r.window_end,
              trigger_source: r.trigger_source ?? "Source not recorded",
              requested_by: r.requested_by ?? "Not recorded",
              request_id: r.request_id ?? "Not applicable",
              ...r.sample_counts,
            }}
          />
        </div>
      </Card>
      <Card title="Coverage and limitations">
        <Coverage run={r} />
        {!r.coverage ? (
          <Empty>Coverage metadata was not captured.</Empty>
        ) : null}
      </Card>
      {!active ? (
        <>
          <Card title="Observations">
            {observations.error ? (
              <ErrorState
                error={observations.error}
                retry={() => void observations.refetch()}
              />
            ) : (
              <ObservationRows items={observations.data?.observations ?? []} />
            )}
          </Card>
          <Card title="Proposal occurrences">
            {proposals.data?.length ? (
              proposals.data.map((p, i) => (
                <Link
                  key={i}
                  href={`${root}/proposals/${p.proposal_id}`}
                  className="flex flex-wrap justify-between gap-3 border-b border-slate-100 py-3 text-sm font-semibold text-[#1f4f96]"
                >
                  <span>{p.title}</span>
                  <Badge value={p.duplicate ? "already_proposed" : p.status} />
                </Link>
              ))
            ) : (
              <Empty>No proposal occurrences were recorded.</Empty>
            )}
          </Card>
        </>
      ) : null}
      {r.events_compacted ? (
        <Notice>
          The progress timeline reached its event limit. Additional stage
          details remain in restricted diagnostics.
        </Notice>
      ) : null}
      {r.schema_version != null && r.schema_version < 3 ? (
        <Notice>
          This is a legacy result. Structured assessments or transaction
          snapshots may not have been recorded.
        </Notice>
      ) : null}
      <Card title="Progress timeline">
        {events.error ? (
          <ErrorState
            error={events.error}
            retry={() => void events.refetch()}
          />
        ) : events.data?.length ? (
          <ol className="space-y-3">
            {events.data.map((e) => (
              <li key={e.sequence} className="flex gap-3 text-sm">
                <Clock3 className="mt-1 size-4 shrink-0 text-slate-400" />
                <div>
                  <p className="font-semibold">{label(e.event)}</p>
                  <p className="text-xs text-slate-500">{date(e.created_at)}</p>
                  {Object.keys(e.metadata).length ? (
                    <Json value={e.metadata} title="Stage details" />
                  ) : null}
                </div>
              </li>
            ))}
          </ol>
        ) : (
          <Empty>No persisted stage events are available.</Empty>
        )}
      </Card>
      <Card title="Validation attempts and usage">
        {attempts.data?.length ? (
          attempts.data.map((a) => (
            <div key={a.attempt} className="mb-4">
              <h3 className="font-semibold">Attempt {a.attempt}</h3>
              <Json
                value={a.validation}
                title="Validation and reported token usage"
              />
            </div>
          ))
        ) : (
          <Empty>No model attempts recorded.</Empty>
        )}
      </Card>
      {r.statistics ? (
        <Card
          title="Stored source summaries"
          subtitle="Counts reflect source events or evaluations, not necessarily unique settled transactions"
        >
          <Json value={r.statistics} />
        </Card>
      ) : null}
    </div>
  );
}
