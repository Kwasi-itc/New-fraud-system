"use client";
import { ArrowLeft, Lightbulb, Sparkles } from "lucide-react";
import Link from "next/link";
import { type ReactNode } from "react";
import { ObservationDetail } from "./observations";
import { ListPage, Overview } from "./overview";
import { ProposalDetail } from "./proposals";
import { RunDetail } from "./runs";
import { ManualRunControl, ManualRunRequests } from "./manual-runs";
import { actionClass, AssistContext, Empty, root } from "./shared";

export function AiAssistWorkspace({
  tenant,
  scope,
  capabilities,
  path,
}: {
  tenant: string;
  scope: string;
  capabilities: string[];
  path: string[];
}) {
  const section = path[0] ?? "overview";
  let body: ReactNode;
  let title = "AI Assist";
  if (section === "overview") body = <Overview />;
  else if (section === "observations") {
    title = "Observations";
    body = <ListPage kind="observations" />;
  } else if (section === "proposals") {
    title = path[1] ? "Proposal details" : "Proposals";
    body = path[1] ? (
      <ProposalDetail id={path[1]} />
    ) : (
      <ListPage kind="proposals" />
    );
  } else if (
    section === "runs" &&
    path[1] &&
    path[2] === "observations" &&
    path[3]
  ) {
    title = "Observation details";
    body = (
      <ObservationDetail
        key={`${path[1]}:${path[3]}`}
        runId={path[1]}
        id={path[3]}
      />
    );
  } else if (section === "runs") {
    title = path[1] ? "Run details" : "Run history";
    body = path[1] ? (
      <RunDetail key={path[1]} id={path[1]} />
    ) : (
      <><ManualRunRequests /><ListPage kind="runs" /></>
    );
  } else body = <Empty>AI Assist page not found.</Empty>;
  return (
    <AssistContext.Provider value={{ tenant, scope, capabilities }}>
      <div className="mx-auto w-full max-w-[1280px] space-y-[22px]">
        <nav
          aria-label="Breadcrumb"
          className="flex items-center gap-2 text-[13px] text-slate-500"
        >
          <Link href={root} className="text-[#1f4f96]">
            AI Assist
          </Link>
          {section !== "overview" ? (
            <>
              <span>/</span>
              <span>{title}</span>
            </>
          ) : null}
        </nav>
        <header>
          <div className="flex items-center gap-3">
            <Sparkles className="size-6 text-[#1f4f96]" />
            <h1 className="text-[30px] font-semibold leading-tight tracking-[-0.045em] text-slate-900">
              {title}
            </h1>
          </div>
          <p className="mt-2 text-[13px] text-slate-500">
            Review findings and suggested rule changes from your transaction
            activity.
          </p>
          <ManualRunControl key={`${scope}:${tenant}`} />
        </header>
        <nav aria-label="AI Assist sections" className="flex flex-wrap gap-2">
          {[
            ["", "Overview"],
            ["observations", "Observations"],
            ["proposals", "Proposals"],
            ["runs", "Run history"],
          ].map(([href, name]) => (
            <Link
              key={name}
              href={`${root}${href ? `/${href}` : ""}`}
              aria-current={
                section === (href || "overview") ? "page" : undefined
              }
              className={`${actionClass} ${section === (href || "overview") ? "border-blue-200 bg-[#eef4ff]" : ""}`}
            >
              {name}
            </Link>
          ))}
        </nav>
        {path.length > 1 ? (
          <Link
            href={`${root}/${section}`}
            className="inline-flex items-center gap-2 text-sm font-semibold text-[#1f4f96]"
          >
            <ArrowLeft className="size-4" />
            Back to {section === "runs" ? "run history" : section}
          </Link>
        ) : null}
        {body}
        <p className="flex items-center gap-2 text-xs text-slate-500">
          <Lightbulb className="size-4" />
          Suggestions require human review. Approving creates a draft;
          publishing remains a separate action.
        </p>
      </div>
    </AssistContext.Provider>
  );
}
