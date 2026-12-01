"use client";
import {
  type AssistProposal,
  type AssistRun,
  type AssistSummary,
  type Observation,
} from "@/lib/adaptation-api";
import { ArrowRight } from "lucide-react";
import Link from "next/link";
import {
  actionClass,
  Badge,
  Card,
  date,
  Empty,
  ErrorState,
  Filters,
  label,
  Loading,
  Notice,
  ObservationRows,
  Pages,
  ProposalRows,
  root,
  useFilters,
  useRead,
  type Pagination,
} from "./shared";

export function Overview() {
  const summary = useRead<AssistSummary>("summary", undefined, true, true);
  const observations = useRead<{ observations: Observation[] }>(
    "observations",
    new URLSearchParams({ limit: "5" }),
  );
  const proposals = useRead<{ proposals: AssistProposal[] }>(
    "proposals",
    new URLSearchParams({ limit: "5", status: "pending" }),
  );
  if (summary.isPending) return <Loading />;
  if (summary.error)
    return (
      <ErrorState error={summary.error} retry={() => void summary.refetch()} />
    );
  const s = summary.data!;
  return (
    <div className="space-y-[22px]">
      {s.unprojected_runs > 0 ? (
        <Notice>
          {s.unprojected_runs} completed runs await projection backfill. Finding
          counts may be incomplete.
        </Notice>
      ) : null}
      <div className="grid gap-4 sm:grid-cols-3">
        {[
          ["Pending proposals", s.pending_proposals],
          ["Findings in selected period", s.observation_count],
          [
            "Latest completed hour",
            s.latest_completed
              ? `${date(s.latest_completed.window_start)} – ${date(s.latest_completed.window_end)}`
              : "No completed review",
          ],
        ].map(([name, value]) => (
          <div
            key={String(name)}
            className="rounded-[14px] border border-slate-200 bg-white p-6"
          >
            <p className="text-xs text-slate-500">{name}</p>
            <p className="mt-3 text-xl font-semibold tracking-tight">{value}</p>
          </div>
        ))}
      </div>
      <p className="text-xs text-slate-500">
        Finding period: {date(s.from)} – {date(s.to)}. Pending proposals
        includes all pending proposals.
      </p>
      {s.latest_run ? (
        <Card
          title="Latest review"
          subtitle={`${date(s.latest_run.window_start)} – ${date(s.latest_run.window_end)}`}
        >
          <div className="flex flex-wrap items-center justify-between gap-3">
            <div className="flex items-center gap-2"><Badge value={s.latest_run.trigger_source ?? "source_not_recorded"} /><Badge value={s.latest_run.status} /></div>
            <Link
              className={actionClass}
              href={`${root}/runs/${s.latest_run.id}`}
            >
              View run <ArrowRight className="size-4" />
            </Link>
          </div>
          {s.latest_run.stage ? (
            <p className="mt-3 text-sm text-slate-500">
              {label(s.latest_run.stage)} · Last update{" "}
              {date(s.latest_run.stage_updated_at)}
            </p>
          ) : null}
        </Card>
      ) : (
        <Notice>
          No review jobs have run yet. Configure the hourly worker before
          results can appear here.
        </Notice>
      )}
      <Card
        title="Recent observations"
        subtitle="Findings and the evidence behind them"
      >
        {observations.error ? (
          <ErrorState
            error={observations.error}
            retry={() => void observations.refetch()}
          />
        ) : (
          <ObservationRows items={observations.data?.observations ?? []} />
        )}
        <Link className={`${actionClass} mt-4`} href={`${root}/observations`}>
          All observations
        </Link>
      </Card>
      <Card title="Awaiting your review">
        {proposals.error ? (
          <ErrorState
            error={proposals.error}
            retry={() => void proposals.refetch()}
          />
        ) : (
          <ProposalRows items={proposals.data?.proposals ?? []} />
        )}
        <Link
          className={`${actionClass} mt-4`}
          href={`${root}/proposals?status=pending`}
        >
          Review proposals
        </Link>
      </Card>
    </div>
  );
}

export function ListPage({
  kind,
}: {
  kind: "runs" | "proposals" | "observations";
}) {
  const { search } = useFilters();
  const params = new URLSearchParams(search.toString());
  const query = useRead<{
    runs?: AssistRun[];
    proposals?: AssistProposal[];
    observations?: Observation[];
    pagination: Pagination;
  }>(kind, params, true, kind === "runs");
  return (
    <Card
      title={kind === "runs" ? "Run history" : label(kind)}
      subtitle="Select an item to inspect its saved details"
    >
      <Filters kind={kind} />
      {query.isPending ? (
        <Loading />
      ) : query.error ? (
        <ErrorState error={query.error} retry={() => void query.refetch()} />
      ) : (
        <>
          {kind === "observations" ? (
            <ObservationRows items={query.data.observations ?? []} />
          ) : kind === "proposals" ? (
            <ProposalRows items={query.data.proposals ?? []} />
          ) : query.data.runs?.length ? (
            <div className="divide-y divide-slate-100">
              {query.data.runs.map((r) => (
                <Link
                  key={r.id}
                  href={`${root}/runs/${r.id}`}
                  className="flex flex-wrap justify-between gap-3 rounded-lg px-2 py-4 hover:bg-slate-50"
                >
                  <div>
                    <p className="font-semibold">
                      {date(r.window_start)} – {date(r.window_end)}
                    </p>
                    <p className="mt-2 text-xs text-slate-500">
                      {r.observation_count} findings · {r.proposal_count}{" "}
                      proposed changes · {date(r.created_at)}
                    </p>
                  </div>
                  <div className="flex items-center gap-2"><Badge value={r.trigger_source ?? "source_not_recorded"} /><Badge value={r.status} /></div>
                </Link>
              ))}
            </div>
          ) : (
            <Empty>No review jobs match these filters.</Empty>
          )}
          <Pages pagination={query.data.pagination} />
        </>
      )}
    </Card>
  );
}
