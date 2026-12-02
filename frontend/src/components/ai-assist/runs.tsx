"use client";
import {
  type AssistAttempt,
  type AssistRun,
  type Observation,
} from "@/lib/adaptation-api";
import { ArrowLeft, ArrowRight, Clock3, Info } from "lucide-react";
import Link from "next/link";
import { useState } from "react";
import { ObservationDetail } from "./observations";
import { ListPage } from "./overview";
import { ProposalDetail } from "./proposals";
import { RunProgress } from "./run-progress";
import {
  Actor,
  Badge,
  Card,
  Coverage,
  date,
  Empty,
  enc,
  ErrorState,
  Json,
  label,
  Loading,
  Notice,
  ObservationRows,
  root,
  runPath,
  sourceLabel,
  TextList,
  useRead,
  useRunEvents,
} from "./shared";

function RunDiagnostics({ run }: { run: AssistRun }) {
  const active = run.status === "running";
  const events = useRunEvents(run.id, active, 2000);
  const attempts = useRead<AssistAttempt[]>(
    `runs/${enc(run.id)}/attempts`,
    undefined,
    true,
    active,
  );
  return (
    <div className="ai-stack">
      <Card title="Progress timeline">
        {events.error ? (
          <ErrorState
            error={events.error}
            retry={() => void events.refetch()}
          />
        ) : events.isPending ? (
          <Loading />
        ) : events.data?.length ? (
          <ol className="space-y-3">
            {events.data.map((e) => (
              <li key={e.sequence} className="flex gap-3 text-sm">
                <Clock3 className="mt-1 size-4 shrink-0 text-slate-400" />
                <div>
                  <p className="font-medium">{label(e.event)}</p>
                  <p className="ai-cell-sub">{date(e.created_at)}</p>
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
        {attempts.error ? (
          <ErrorState
            error={attempts.error}
            retry={() => void attempts.refetch()}
          />
        ) : attempts.isPending ? (
          <Loading />
        ) : attempts.data?.length ? (
          attempts.data.map((a) => (
            <div key={a.attempt} className="mb-4">
              <h3>Attempt {a.attempt}</h3>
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
      {run.statistics ? (
        <Card
          title="Stored source summaries"
          subtitle="Counts reflect source events or evaluations, not necessarily unique settled transactions"
        >
          <Json value={run.statistics} />
        </Card>
      ) : null}
    </div>
  );
}

function RunOverview({ run }: { run: AssistRun }) {
  const completed = run.status === "completed" && run.projection_version > 0;
  const observations = useRead<{ observations: Observation[] }>(
    "observations",
    new URLSearchParams({ run_id: run.id, limit: "3", order: "confidence_desc" }),
    completed,
  );
  const [diagnostics, setDiagnostics] = useState(false);
  const noProposal = completed && run.proposal_count === 0;
  const samples = run.sample_counts?.decisions;
  const limitations = Array.from(
    new Set([...(run.limitations ?? []), ...(run.coverage?.limitations ?? [])]),
  );
  return (
    <div className="ai-stack">
      {run.status === "completed" && run.projection_version === 0 ? <Notice>This saved run awaits projection backfill. Observation and proposal counts are unavailable until that completes.</Notice> : null}
      {!completed ? (
        <>
          {run.failure_code ||
          ["failed", "validation_failed"].includes(run.status) ? (
            <Notice>
              The review did not complete:{" "}
              {label(run.failure_code ?? run.status)}. No proposal from this run
              is ready for review. Detailed diagnostics are available to the
              operator.
            </Notice>
          ) : null}
          <Card
            title={run.status === "running" ? "Run progress" : "Review status"}
          >
            <RunProgress run={run} />
            {run.summary ? (
              <p className="ai-copy ai-summary mt-4">{run.summary}</p>
            ) : null}
          </Card>
        </>
      ) : (
        <div className="ai-grid">
          <div className="ai-stack">
            <Card
              title="Review summary"
              action={
                <span className="ai-badge">
                  {noProposal ? "No new proposal" : "Completed review"}
                </span>
              }
            >
              {noProposal ? <h3>No new proposal is recommended</h3> : null}
              <p className={`ai-copy ai-summary${noProposal ? " mt-2" : ""}`}>
                {run.summary ||
                  (noProposal
                    ? "This review completed without a proposal. Read its recorded observations and limitations before drawing conclusions about coverage."
                    : `This run recorded ${run.observation_count} observations and ${run.proposal_count} proposed changes. Review the findings and supporting evidence before approving a change.`)}
              </p>
              <div className="ai-stats">
                <div className="ai-stat">
                  <strong>{run.observation_count}</strong>
                  <span>Observations</span>
                </div>
                <div className="ai-stat">
                  <strong>{run.proposal_count}</strong>
                  <span>Proposals</span>
                </div>
                <div className="ai-stat">
                  <strong>
                    {samples == null ? "—" : samples.toLocaleString()}
                  </strong>
                  <span>Decision records reviewed</span>
                </div>
              </div>
            </Card>
            <Card
              title="Findings to review"
              flush
              action={
                <Link
                  className="ai-link"
                  href={`${runPath(run.id)}/observations`}
                >
                  All observations <ArrowRight className="size-4" />
                </Link>
              }
            >
              {observations.isPending ? (
                <div className="ai-panel-body">
                  <Loading />
                </div>
              ) : observations.error ? (
                <div className="ai-panel-body">
                  <ErrorState
                    error={observations.error}
                    retry={() => void observations.refetch()}
                  />
                </div>
              ) : (
                <ObservationRows
                  compact
                  items={observations.data?.observations ?? []}
                />
              )}
            </Card>
            <div className="ai-note blue">
              <Info className="size-4 shrink-0" />
              <span>
                {noProposal
                  ? "A review without a proposal does not establish that every rule works correctly or that approved transactions are legitimate."
                  : "Review evidence before approving a change. Approval creates an unpublished draft; publishing is a separate step."}
              </span>
            </div>
          </div>
          <div className="ai-stack">
            <Card title="Run details">
              <dl className="ai-facts">
                <div className="ai-fact">
                  <dt>Source</dt>
                  <dd>{sourceLabel(run.trigger_source)}</dd>
                </div>
                {run.requested_by ? (
                  <div className="ai-fact">
                    <dt>Requested by</dt>
                    <dd>
                      <Actor id={run.requested_by} />
                    </dd>
                  </div>
                ) : null}
                {run.request_id ? (
                  <div className="ai-fact">
                    <dt>Request ID</dt>
                    <dd className="ai-mono" title={run.request_id}>
                      {run.request_id.slice(0, 8)}
                    </dd>
                  </div>
                ) : null}
                <div className="ai-fact">
                  <dt>History available</dt>
                  <dd>
                    {run.coverage
                      ? `${run.coverage.available_history_hours} / ${run.coverage.expected_history_hours} hours`
                      : "Not recorded"}
                  </dd>
                </div>
                <div className="ai-fact">
                  <dt>Collection start</dt>
                  <dd>{date(run.window?.collection_from)}</dd>
                </div>
              </dl>
            </Card>
            <Card title="Progress">
              <RunProgress run={run} compact />
            </Card>
          </div>
        </div>
      )}
      {run.coverage?.transaction_samples ? (
        <Card title="Transaction details reviewed" subtitle="Saved samples, not every transaction in the selected period">
          {run.coverage.transaction_samples.length ? run.coverage.transaction_samples.map((s) => (
            <div key={s.object_type} className="space-y-2 border-b border-slate-100 py-3 text-sm last:border-0">
              <h3 className="font-semibold">{label(s.object_type)}</h3>
              <p>{s.decision_samples_with_fields} of {s.decision_samples} decision samples include transaction fields.</p>
              <p>{s.ingestion_samples_with_fields} of {s.ingestion_samples} received transaction samples include fields.</p>
              <p>Fields available: {s.fields_available.join(", ") || "None"}.</p>
              {!s.fields_available.length ? <Notice>No transaction field values were available for these samples. Check the fields enabled in the review settings.</Notice> : null}
            </div>
          )) : <Empty>No transaction samples were collected for this review.</Empty>}
          <p className="mt-3 text-xs leading-6 text-slate-500">A transaction can appear in more than one sample. Received records may contain partial updates.</p>
        </Card>
      ) : null}
      <Card title="Coverage and limitations">
        <Coverage run={run} />
        {!run.coverage ? (
          <Empty>Coverage metadata was not captured.</Empty>
        ) : null}
        {run.limitations?.length ? (
          <div className="mt-3">
            <TextList items={run.limitations} />
          </div>
        ) : null}
        {noProposal && limitations.length ? (
          <p className="ai-cell-sub mt-3">
            Reported evidence gaps and skipped checks still need attention.
          </p>
        ) : null}
      </Card>
      {run.events_compacted ? (
        <Notice>
          The progress timeline reached its event limit. Additional stage
          details remain in restricted diagnostics.
        </Notice>
      ) : null}
      {run.schema_version != null && run.schema_version < 3 ? (
        <Notice>
          This is a legacy result. Structured assessments or transaction
          snapshots may not have been recorded.
        </Notice>
      ) : null}
      <details
        className="ai-frame ai-details"
        onToggle={(event) => setDiagnostics(event.currentTarget.open)}
      >
        <summary>Progress timeline and technical details</summary>
        {diagnostics ? (
          <div className="ai-panel-body">
            <RunDiagnostics run={run} />
          </div>
        ) : null}
      </details>
    </div>
  );
}

export function RunDetail({
  id,
  section = "overview",
  detailId,
}: {
  id: string;
  section?: string;
  detailId?: string;
}) {
  const query = useRead<AssistRun>(
    `runs/${enc(id)}`,
    undefined,
    true,
    2000,
    (run) => run?.status === "running",
  );
  if (query.isPending) return <Loading />;
  if (query.error)
    return (
      <ErrorState error={query.error} retry={() => void query.refetch()} />
    );
  const run = query.data;
  const selected =
    section === "observations"
      ? "observations"
      : section === "proposals"
        ? "proposals"
        : "overview";
  const available = run.status === "completed" && run.projection_version > 0;
  return (
    <>
      <Link href={root} className="ai-back">
        <ArrowLeft className="size-4" />
        Back to run history
      </Link>
      <header className="ai-header">
        <div>
          <h1>{date(run.window_start).replace(" UTC", "")} review</h1>
          <p>
            Activity window {date(run.window_start)} – {date(run.window_end)}
            <span className="mx-2">·</span>
            <span className="ai-mono">Run {id.slice(0, 8)}</span>
          </p>
        </div>
        <div className="ai-header-right">
          <div className="ai-row">
            <Badge value={run.trigger_source ?? "source_not_recorded"} />
            <Badge value={run.status} />
          </div>
          <small>Updated {date(run.updated_at)}</small>
        </div>
      </header>
      <nav className="ai-section-tabs" aria-label="Selected run sections">
        {(
          [
            ["overview", "Overview", null],
            ["observations", "Observations", run.observation_count],
            ["proposals", "Proposals", run.proposal_count],
          ] as const
        ).map(([value, title, count]) => (
          <Link
            key={value}
            href={`${runPath(id)}${value === "overview" ? "" : `/${value}`}`}
            aria-current={selected === value ? "page" : undefined}
            aria-disabled={
              value !== "overview" && !available ? true : undefined
            }
            onClick={(event) => {
              if (value !== "overview" && !available) event.preventDefault();
            }}
          >
            {title}
            {count != null ? (
              <span className="ai-tab-count">{run.projection_version > 0 ? count : "—"}</span>
            ) : null}
          </Link>
        ))}
      </nav>
      {selected === "overview" ? (
        <RunOverview key={id} run={run} />
      ) : !available ? (
        <Notice>
          {run.status === "completed" && run.projection_version === 0
            ? "Findings for this saved run await projection backfill."
            : "Results are incomplete. Findings and proposals will be available after this run completes."}
        </Notice>
      ) : selected === "observations" ? (
        detailId ? (
          <ObservationDetail
            key={`${id}:${detailId}`}
            runId={id}
            id={detailId}
          />
        ) : (
          <ListPage kind="observations" runId={id} />
        )
      ) : detailId ? (
        <ProposalDetail key={detailId} id={detailId} contextRunId={id} />
      ) : run.proposal_count === 0 ? (
        <Card title="Proposals">
          <h3>No new proposal is recommended</h3>
          <p className="ai-copy ai-summary mt-2">
            {run.summary ||
              "No proposal was recorded. Review the run summary and observations for the reason and any remaining limitations."}
          </p>
        </Card>
      ) : (
        <ListPage kind="proposals" runId={id} />
      )}
    </>
  );
}
