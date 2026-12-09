"use client";
import {
  adaptationApi,
  type AssistRunRequest,
  type RunReviewCommand,
} from "@/lib/adaptation-api";
import { createUuid } from "@/lib/create-uuid";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import {
  ChevronDown,
  Clock3,
  History,
  Info,
  Loader2,
  Play,
  Bot,
  Sparkles,
} from "lucide-react";
import { useRouter } from "next/navigation";
import { useContext, useRef, useState } from "react";
import {
  Actor,
  AssistContext,
  Badge,
  date,
  Empty,
  enc,
  ErrorState,
  Loading,
  Modal,
  NavigationRow,
  Notice,
  RowTitle,
  runPath,
  useRead,
} from "./shared";
import { SetupRequestDialog } from "./setup";
import {
  MODEL_CALLS_OFF,
  modelCallsOff,
  RequestError,
  useModelCallSettings,
  useRefreshOnModelCallsDisabled,
} from "./model-calls";

const hour = 3600000;
const isActive = (request?: AssistRunRequest) =>
  request?.status === "queued" || request?.status === "running";
function periodLabel(request: AssistRunRequest) {
  if (request.mode === "setup") return "Tenant setup suggestion";
  return request.window_start && request.window_end
    ? `${date(request.window_start)} – ${date(request.window_end)} (end exclusive)`
    : "Latest eligible completed hour";
}
function validate(period: string, start: string, end: string) {
  if (period === "latest") return "";
  const from = Date.parse(`${start}Z`),
    until = Date.parse(`${end}Z`);
  if (!Number.isFinite(from) || !Number.isFinite(until))
    return "Choose both the start and end of the review period.";
  if (from % hour || until % hour)
    return "Choose exact UTC hours, with minutes set to 00.";
  if (until <= from || until - from > 24 * hour)
    return "Choose a review period from 1 to 24 hours.";
  if (until > Math.floor(Date.now() / hour) * hour)
    return "The review cannot include a future or incomplete hour.";
  return "";
}

export function ManualReviews() {
  const { tenant, scope, capabilities } = useContext(AssistContext);
  const canRun = capabilities.includes("adaptation:run");
  const router = useRouter();
  const client = useQueryClient();
  // Kept outside the dialog so closing it never discards an ambiguous command.
  const commandRef = useRef<{ id: string; command: RunReviewCommand } | null>(
    null,
  );
  const [modal, setModal] = useState<"new" | "setup" | string | null>(null);
  const [period, setPeriod] = useState("latest");
  const [start, setStart] = useState("");
  const [end, setEnd] = useState("");
  const [accepted, setAccepted] = useState<AssistRunRequest>();
  const [expanded, setExpanded] = useState(false);
  const requests = useRead<{ run_requests: AssistRunRequest[] }>(
    "run-requests",
    new URLSearchParams({ limit: "10" }),
    true,
    data => data?.run_requests.some(isActive) ? 2000 : 15000,
  );
  const saved = requests.data?.run_requests ?? [];
  const current = saved.find((r) => r.id === accepted?.id) ?? accepted;
  const rows =
    current && !saved.some((r) => r.id === current.id)
      ? [current, ...saved]
      : saved;
  const active = rows.find(isActive);
  const selected = rows.find((r) => r.id === modal);
  const detail = useRead<AssistRunRequest>(
    `run-requests/${enc(selected?.id ?? "")}`,
    undefined,
    !!selected,
    2000,
    isActive,
  );
  const selectedRequest = detail.data ?? selected;
  const invalid = validate(period, start, end);
  // Model calls are opt-in per tenant; the server also refuses with 409.
  const settings = useModelCallSettings();
  const off = modelCallsOff(settings.data);
  const refreshOnDisabled = useRefreshOnModelCallsDisabled();
  const mutation = useMutation({
    mutationFn: () => {
      commandRef.current ??= {
        id: createUuid(),
        command:
          period === "latest"
            ? {}
            : {
                window_start: new Date(`${start}Z`).toISOString(),
                window_end: new Date(`${end}Z`).toISOString(),
              },
      };
      return adaptationApi.requestRun(
        tenant,
        commandRef.current.id,
        commandRef.current.command,
      );
    },
    onSuccess: async (request) => {
      commandRef.current = null;
      setAccepted(request);
      setExpanded(true);
      setModal(null);
      await client.invalidateQueries({
        queryKey: ["adaptation", scope, tenant],
      });
    },
    onError: async (error) => {
      await refreshOnDisabled(error);
      // The server may have committed before the response was lost. Retry the
      // same key and body, and refresh history to discover an accepted request.
      await client.invalidateQueries({
        queryKey: ["adaptation", scope, tenant, "run-requests"],
      });
    },
  });
  function selectPeriod(value: string) {
    setPeriod(value);
    if (value === "6" || value === "24") {
      const until = Math.floor((Date.now() - 5 * 60000) / hour) * hour;
      setEnd(new Date(until).toISOString().slice(0, 16));
      setStart(
        new Date(until - Number(value) * hour).toISOString().slice(0, 16),
      );
    }
  }
  function requestAnother(request: AssistRunRequest) {
    if (active || mutation.isPending) return;
    if (request.mode === "setup") {
      setModal("setup");
      return;
    }
    mutation.reset();
    setPeriod(request.window_start && request.window_end ? "custom" : "latest");
    setStart(request.window_start?.slice(0, 16) ?? "");
    setEnd(request.window_end?.slice(0, 16) ?? "");
    setModal("new");
  }
  function openRequest(request: AssistRunRequest) {
    if (request.run_id) router.push(runPath(request.run_id));
    else setModal(request.id);
  }
  return (
    <>
      <header className="ai-header">
        <div>
          <div className="ai-kicker">
            <Bot className="size-4" />
            AI ASSIST
          </div>
          <h1>Run history</h1>
          <p>
            Explore each review run, its findings, and the changes proposed from
            your activity.
          </p>
        </div>
        <div className="ai-header-right">
          {canRun ? (
            <button
              type="button"
              className="ai-button primary"
              disabled={
                requests.isPending ||
                !!requests.error ||
                !!active ||
                mutation.isPending ||
                off
              }
              aria-describedby={off ? "ai-model-calls-off" : undefined}
              onClick={() => setModal("new")}
            >
              {active || mutation.isPending ? (
                <Loader2 className="size-4 animate-spin" />
              ) : (
                <Play className="size-4" />
              )}
              {active ? `Review ${active.status}` : "Run review"}
            </button>
          ) : null}
          {canRun ? (
            <button
              type="button"
              className="ai-button"
              disabled={
                requests.isPending ||
                !!requests.error ||
                !!active ||
                mutation.isPending ||
                off
              }
              aria-describedby={off ? "ai-model-calls-off" : undefined}
              onClick={() => setModal("setup")}
            >
              <Sparkles className="size-4" />
              Suggest a setup
            </button>
          ) : null}
          <small>All times in UTC</small>
        </div>
      </header>
      {canRun && off ? (
        <div className="ai-note amber mb-[18px]" id="ai-model-calls-off" data-testid="model-calls-off-note">
          <Info className="size-4 shrink-0" />
          <span>
            Run review and Suggest a setup are unavailable. {MODEL_CALLS_OFF} See
            Model calls for this tenant below.
          </span>
        </div>
      ) : null}
      <details
        className="ai-frame ai-requests"
        open={expanded || !!active}
        onToggle={(e) => setExpanded(e.currentTarget.open)}
      >
        <summary>
          <div>
            <span className="ai-row">
              <History className="size-4" />
              <strong className="font-medium">Manual review requests</strong>
              <span className="ai-badge">{rows.length}</span>
            </span>
            <p className="ai-request-subtitle">
              Recent requests and execution status ·{" "}
              {active ? "One active request" : "No active request"}
            </p>
          </div>
          <ChevronDown className="size-4" />
        </summary>
        {active ? (
          <div className="ai-note blue m-4" role="status">
            <Clock3 className="size-4 shrink-0" />
            <span>
              {active.mode === "setup" ? "Setup suggestion" : "Manual review"} {active.status}.{" "}
              {active.run_id
                ? "Select the request below to open its review run."
                : "Waiting for worker and tenant capacity; a run has not started yet."}{" "}
              Scheduled reviews keep their place. Leaving this page does not
              cancel the request.
            </span>
          </div>
        ) : null}
        {current?.status === "failed" ? (
          <div className="m-4">
            <Notice>
              Manual review failed:{" "}
              {current.failure_code?.replaceAll("_", " ") ??
                "Review could not complete"}
              . You can request another review.
            </Notice>
          </div>
        ) : null}
        {requests.isPending ? (
          <div className="ai-panel-body">
            <Loading />
          </div>
        ) : requests.error ? (
          <div className="ai-panel-body">
            <ErrorState
              error={requests.error}
              retry={() => void requests.refetch()}
            />
          </div>
        ) : rows.length ? (
          <table className="ai-table" aria-label="Manual review requests">
            <thead>
              <tr>
                <th>Requested</th>
                <th>Review period</th>
                <th>Requested by</th>
                <th>Status</th>
              </tr>
            </thead>
            <tbody>
              {rows.map((request) => (
                <NavigationRow
                  key={request.id}
                  onOpen={() => openRequest(request)}
                >
                  <td>
                    <RowTitle onOpen={() => openRequest(request)}>
                      {date(request.created_at)}
                    </RowTitle>

                  </td>
                  <td data-label="Review period">{periodLabel(request)}</td>
                  <td data-label="Requested by">
                    <Actor id={request.requested_by} name={request.requested_by_name} />
                  </td>
                  <td data-label="Status">
                    {request.mode === "setup" ? <Badge value="setup" /> : null}
                    <Badge value={request.status} />
                    {!request.run_id ? (
                      <span className="ai-cell-sub">
                        No run {request.status === "queued" ? "yet" : "created"}
                      </span>
                    ) : null}
                  </td>
                </NavigationRow>
              ))}
            </tbody>
          </table>
        ) : (
          <Empty>No manual reviews have been requested.</Empty>
        )}
      </details>
      {requests.error && !expanded ? (
        <ErrorState
          error={requests.error}
          retry={() => void requests.refetch()}
        />
      ) : null}
      {modal === "setup" && canRun ? (
        <SetupRequestDialog
          active={!!active}
          onClose={() => setModal(null)}
          onAccepted={(request) => {
            setAccepted(request);
            setExpanded(true);
            setModal(null);
          }}
        />
      ) : modal === "new" && canRun ? (
        <Modal
          title="Run a manual review"
          narrow
          onClose={() => {
            if (!mutation.isPending) setModal(null);
          }}
        >
          <p className="ai-copy">
            Choose the transaction period to analyse. This queues a background
            review; it does not change scheduled reviews.
          </p>
          <div className="ai-form-stack">
            <fieldset disabled={mutation.isPending || mutation.isError}>
              <label className="ai-field">
                Review period
                <select
                  aria-label="Review period"
                  value={period}
                  onChange={(e) => selectPeriod(e.target.value)}
                >
                  <option value="latest">Latest eligible completed hour</option>
                  <option value="6">Last 6 completed hours</option>
                  <option value="24">Last 24 completed hours</option>
                  <option value="custom">Custom date/time range</option>
                </select>
              </label>
              {period !== "latest" ? (
                <div className="ai-date-grid">
                  <label className="ai-field">
                    From (UTC)
                    <input
                      aria-label="Review from (UTC)"
                      type="datetime-local"
                      step="3600"
                      value={start}
                      onChange={(e) => {
                        setStart(e.target.value);
                        setPeriod("custom");
                      }}
                    />
                  </label>
                  <label className="ai-field">
                    Until (UTC, exclusive)
                    <input
                      aria-label="Review until (UTC)"
                      type="datetime-local"
                      step="3600"
                      value={end}
                      onChange={(e) => {
                        setEnd(e.target.value);
                        setPeriod("custom");
                      }}
                    />
                  </label>
                </div>
              ) : null}
            </fieldset>
            <p className="ai-copy text-xs">
              Use whole UTC hours, from 1 to 24 hours total. The end is
              excluded. Recent completed hours may wait for the configured
              ingestion delay.
            </p>
            {invalid ? (
              <p role="alert" className="ai-validation">
                {invalid}
              </p>
            ) : null}
            <div className="ai-note">
              <Info className="size-4 shrink-0" />
              <span>
                {period === "latest"
                  ? "The worker chooses the latest eligible completed hour as of this request. "
                  : ""}
                Manual requests leave the scheduled review checkpoint unchanged.
              </span>
            </div>
            {mutation.error ? (
              <RequestError
                error={mutation.error}
                retry={() => mutation.mutate()}
              />
            ) : null}
            {active ? (
              <Notice>
                A manual request is already active. Close this dialog to follow
                its status.
              </Notice>
            ) : null}
          </div>
          <div className="ai-dialog-actions">
            <button
              type="button"
              className="ai-button"
              disabled={mutation.isPending}
              onClick={() => setModal(null)}
            >
              Cancel
            </button>
            <button
              type="button"
              className="ai-button primary"
              disabled={
                mutation.isPending || mutation.isError || !!active || !!invalid
              }
              onClick={() => {
                if (!validate(period, start, end)) mutation.mutate();
              }}
            >
              <Play className="size-4" />
              {mutation.isPending ? "Queuing…" : "Queue review"}
            </button>
          </div>
        </Modal>
      ) : selectedRequest ? (
        <Modal
          title="Manual request details"
          narrow
          onClose={() => setModal(null)}
        >
          <Badge value={selectedRequest.status} />
          <dl className="ai-facts">
            <div className="ai-fact">
              <dt>Requested</dt>
              <dd>{date(selectedRequest.created_at)}</dd>
            </div>
            <div className="ai-fact">
              <dt>Requested by</dt>
              <dd>
                <Actor id={selectedRequest.requested_by} name={selectedRequest.requested_by_name} />
              </dd>
            </div>
            <div className="ai-fact">
              <dt>Review period</dt>
              <dd>{periodLabel(selectedRequest)}</dd>
            </div>
          </dl>
          {detail.error ? (
            <ErrorState
              error={detail.error}
              retry={() => void detail.refetch()}
            />
          ) : null}
          <div
            className={`ai-note ${selectedRequest.status === "failed" ? "amber" : "blue"}`}
          >
            <Info className="size-4 shrink-0" />
            <span>
              {selectedRequest.status === "failed"
                ? `The review could not complete: ${selectedRequest.failure_code?.replaceAll("_", " ") ?? "Unknown failure"}. ${selectedRequest.run_id ? "A run was recorded." : "No review run was created."} You can request another review.`
                : selectedRequest.run_id
                  ? "A review run is now available."
                  : "This request is queued. A run will be linked when the review starts; no completion time is promised."}
            </span>
          </div>
          <div className="ai-dialog-actions">
            <button
              type="button"
              className="ai-button"
              onClick={() => setModal(null)}
            >
              Close
            </button>
            {selectedRequest.run_id ? (
              <button
                type="button"
                className="ai-button primary"
                onClick={() => router.push(runPath(selectedRequest.run_id!))}
              >
                Open review
              </button>
            ) : selectedRequest.status === "failed" && canRun ? (
              <button
                type="button"
                className="ai-button primary"
                disabled={!!active || off}
                onClick={() => requestAnother(selectedRequest)}
              >
                Request another review
              </button>
            ) : null}
          </div>
        </Modal>
      ) : null}
    </>
  );
}
