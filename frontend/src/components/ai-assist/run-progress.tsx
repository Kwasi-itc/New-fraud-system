"use client";
import type { AssistRun } from "@/lib/adaptation-api";
import { CheckCircle2, Circle, Loader2, TriangleAlert } from "lucide-react";
import { useEffect, useState } from "react";

const steps = [
  "Preparing review",
  "Gathering evidence",
  "Analysing activity",
  "Validating proposals",
  "Saving results",
];

function stageIndex(stage = "") {
  if (
    /persistence|report_export|review\.completed|observation_details/.test(
      stage,
    )
  )
    return 4;
  if (/validation|scoring|correction/.test(stage)) return 3;
  if (/codex|model_attempt|^model\.|setup\.attempt/.test(stage)) return 2;
  if (/evidence|collection|hourly_summary/.test(stage)) return 1;
  return 0;
}

export function Elapsed({
  start,
  end,
  active,
}: {
  start: string;
  end?: string;
  active: boolean;
}) {
  const [clock, setClock] = useState(() => Date.now());
  useEffect(() => {
    if (!active) return;
    const timer = setInterval(() => setClock(Date.now()), 1000);
    return () => clearInterval(timer);
  }, [active]);
  const seconds = Math.max(
    0,
    Math.floor(((end ? Date.parse(end) : clock) - Date.parse(start)) / 1000),
  );
  if (!Number.isFinite(seconds)) return null;
  return (
    <span>
      {Math.floor(seconds / 60)}m {seconds % 60}s
    </span>
  );
}

export function RunProgress({
  run,
  compact = false,
}: {
  run: AssistRun;
  compact?: boolean;
}) {
  if (run.status === "collected")
    return (
      <section
        aria-label="Review progress"
        className="mt-4 rounded-lg border border-slate-200 bg-slate-50 p-4"
      >
        <p className="flex items-center gap-2 text-sm font-semibold text-slate-800">
          <CheckCircle2
            aria-hidden="true"
            className="size-4 text-emerald-600"
          />
          Evidence collection completed
        </p>
        <p className="mt-2 text-sm text-slate-600">
          This run collected evidence without an AI review. No proposal
          recommendation was requested.
        </p>
      </section>
    );
  const running = run.status === "running";
  const completed = run.status === "completed" || run.status === "collected";
  const index = stageIndex(run.stage);
  return (
    <section
      aria-label="Review progress"
      className={compact ? "text-xs" : "rounded-lg bg-slate-50 p-4"}
    >
      <div
        role="status"
        className="flex flex-wrap items-center gap-2 text-sm font-semibold text-slate-800"
      >
        {running ? (
          <Loader2
            aria-hidden="true"
            className="size-4 animate-spin text-blue-600"
          />
        ) : completed ? (
          <CheckCircle2
            aria-hidden="true"
            className="size-4 text-emerald-600"
          />
        ) : (
          <TriangleAlert aria-hidden="true" className="size-4 text-amber-700" />
        )}
        <span>
          {running
            ? steps[index]
            : completed
              ? "Review completed"
              : "Review stopped"}
        </span>
        <span className="font-normal text-slate-500">
          ·{" "}
          <Elapsed
            start={run.created_at}
            end={running ? undefined : run.updated_at}
            active={running}
          />
        </span>
      </div>
      <ol
        aria-label="Review stages"
        className={`mt-4 grid gap-3 text-xs ${compact ? "" : "sm:grid-cols-5"}`}
      >
        {steps.map((step, position) => (
          <li
            key={step}
            aria-current={running && position === index ? "step" : undefined}
            className={`flex items-center gap-2 ${completed || position < index ? "text-emerald-700" : running && position === index ? "font-semibold text-blue-700" : "text-slate-400"}`}
          >
            {completed || position < index ? (
              <CheckCircle2 aria-hidden="true" className="size-4 shrink-0" />
            ) : running && position === index ? (
              <Loader2
                aria-hidden="true"
                className="size-4 shrink-0 animate-spin"
              />
            ) : (
              <Circle aria-hidden="true" className="size-4 shrink-0" />
            )}
            {step}
          </li>
        ))}
      </ol>
      {running ? (
        <p className="mt-3 text-xs text-slate-600">
          Progress updates every 2 seconds while this page is visible. You can
          leave and return to Run history.
        </p>
      ) : completed && !compact && run.projection_version === 0 ? <p className="mt-3 text-xs text-slate-500">Saved findings await projection backfill; counts are not available.</p> : completed && !compact ? (
        <p className="mt-3 text-sm text-slate-700">
          {run.observation_count ?? 0} observations ·{" "}
          {run.proposal_count
            ? `${run.proposal_count} proposals ready for review`
            : "No new proposals recommended"}
        </p>
      ) : null}
    </section>
  );
}
