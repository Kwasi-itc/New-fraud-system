"use client";
import {
  type AssistProposal,
  type AssistRun,
  type Observation,
} from "@/lib/adaptation-api";
import { RefreshCw } from "lucide-react";
import { useRouter } from "next/navigation";
import {
  Badge,
  date,
  Empty,
  ErrorState,
  Filters,
  Loading,
  NavigationRow,
  ObservationRows,
  Pages,
  ProposalRows,
  RowTitle,
  runPath,
  useFilters,
  useRead,
  type Pagination,
} from "./shared";

function utcDay(value: string) {
  return new Intl.DateTimeFormat("en-GB", {
    day: "2-digit",
    month: "short",
    year: "numeric",
    timeZone: "UTC",
  }).format(new Date(value));
}
function utcTime(value: string) {
  return new Intl.DateTimeFormat("en-GB", {
    hour: "2-digit",
    minute: "2-digit",
    hour12: false,
    timeZone: "UTC",
  }).format(new Date(value));
}

export function ListPage({
  kind,
  runId,
}: {
  kind: "runs" | "proposals" | "observations";
  runId?: string;
}) {
  const router = useRouter();
  const { search, set } = useFilters();
  const params = new URLSearchParams(search.toString());
  params.delete("evidence");
  params.set("limit", "25");
  if (runId) params.set("run_id", runId);
  if (kind === "observations") params.set("order", "confidence_desc");
  const query = useRead<{
    runs?: AssistRun[];
    proposals?: AssistProposal[];
    observations?: Observation[];
    pagination: Pagination;
  }>(kind, params, true, kind === "runs");
  return (
    <section
      className="ai-frame"
      aria-label={
        kind === "runs" ? "Review run history" : `Selected run ${kind}`
      }
    >
      <div className="ai-toolbar">
        <Filters kind={kind} />
        <button
          type="button"
          className="ai-button"
          disabled={query.isFetching}
          onClick={() => void query.refetch()}
        >
          <RefreshCw className="size-4" />
          Refresh
        </button>
      </div>
      {query.isPending ? (
        <div className="ai-panel-body">
          <Loading />
        </div>
      ) : query.error ? (
        <div className="ai-panel-body">
          <ErrorState error={query.error} retry={() => void query.refetch()} />
          {search.has("cursor") ? <button type="button" className="ai-button mt-3" onClick={() => set("cursor", "")}>Start from first page</button> : null}
        </div>
      ) : (
        <>
          {kind === "observations" ? (
            <ObservationRows items={query.data.observations ?? []} />
          ) : kind === "proposals" ? (
            <ProposalRows items={query.data.proposals ?? []} runId={runId} />
          ) : query.data.runs?.length ? (
            <table className="ai-table" aria-label="AI Assist run history">
              <thead>
                <tr>
                  <th>Run</th>
                  <th>Review window</th>
                  <th>Source</th>
                  <th>Status</th>
                  <th className="ai-num">Observations</th>
                  <th className="ai-num">Proposals</th>
                </tr>
              </thead>
              <tbody>
                {query.data.runs.map((r) => {
                  const open = () => router.push(runPath(r.id));
                  return (
                    <NavigationRow key={r.id} onOpen={open}>
                      <td>
                        <RowTitle
                          onOpen={open}
                          name={`Open review run ${date(r.window_start)}`}
                        >
                          {utcDay(r.window_start)}
                        </RowTitle>
                        <span className="ai-cell-sub">
                          Created {date(r.created_at)}
                        </span>
                        <span className="ai-cell-sub ai-mono">
                          {r.id.slice(0, 8)}
                        </span>
                      </td>
                      <td data-label="Review window">
                        <span className="ai-range">
                          {utcTime(r.window_start)} – {utcTime(r.window_end)}
                        </span>
                        <span className="ai-cell-sub">
                          {utcDay(r.window_start)}
                          {utcDay(r.window_start) !== utcDay(r.window_end)
                            ? ` – ${utcDay(r.window_end)}`
                            : ""}{" "}
                          · UTC
                        </span>
                      </td>
                      <td data-label="Source">
                        <Badge
                          value={r.trigger_source ?? "source_not_recorded"}
                        />
                      </td>
                      <td data-label="Status">
                        <Badge value={r.status} />
                        {r.status === "running" && r.stage ? (
                          <span className="ai-cell-sub">
                            {r.stage.replaceAll(".", " · ")}
                          </span>
                        ) : null}
                      </td>
                      <td data-label="Observations" className="ai-num">
                        {r.status === "running" || r.projection_version === 0 ? "—" : r.observation_count}
                      </td>
                      <td data-label="Proposals" className="ai-num">
                        {r.status === "running" || r.projection_version === 0 ? "—" : r.proposal_count}
                        {r.status === "completed" && r.projection_version > 0 && r.proposal_count === 0 ? (
                          <span className="ai-zero-note">No new proposal</span>
                        ) : null}
                      </td>
                    </NavigationRow>
                  );
                })}
              </tbody>
            </table>
          ) : (
            <Empty>
              No review jobs match these filters. Choose another date range,
              status, or source.
            </Empty>
          )}
          <Pages pagination={query.data.pagination} count={query.data[kind]?.length ?? 0} />
        </>
      )}
    </section>
  );
}
