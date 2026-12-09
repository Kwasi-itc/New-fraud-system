"use client";
import { Info, Lightbulb } from "lucide-react";
import Link from "next/link";
import { type ReactNode } from "react";
import { ListPage } from "./overview";
import { ProposalEntry } from "./proposals";
import { RunDetail } from "./runs";
import { ManualReviews } from "./manual-runs";
import { ModelCallSettings, ModelCallsBanner } from "./model-calls";
import { AssistContext, Empty, root } from "./shared";
import styles from "./ai-assist.module.css";

export function AiAssistWorkspace({
  tenant,
  scope,
  capabilities,
  actorId,
  path,
}: {
  tenant: string;
  scope: string;
  capabilities: string[];
  actorId: string;
  path: string[];
}) {
  const section = path[0] ?? "runs";
  let body: ReactNode;
  const history =
    !path.length || section === "overview" || (section === "runs" && !path[1]);
  if (history)
    body = (
      <>
        <ManualReviews />
        <ModelCallSettings />
        <ListPage kind="runs" />
        <div className="ai-note mt-[18px]">
          <Info className="size-4 shrink-0" />
          <span>
            Select a run to review its overview, observations, and proposals.
            Running and failed reviews retain their own progress details.
          </span>
        </div>
      </>
    );
  else if (section === "runs" && path[1])
    body = (
      <RunDetail
        key={path[1]}
        id={path[1]}
        section={path[2] ?? "overview"}
        detailId={path[3]}
      />
    );
  else if (section === "proposals" && path[1])
    body = <ProposalEntry id={path[1]} />;
  else if (section === "observations" || section === "proposals")
    body = (
      <>
        <header className="ai-header">
          <div>
            <h1>{section === "observations" ? "Observations" : "Proposals"}</h1>
            <p>
              Saved findings across available runs. Select an item to open its
              source run.
            </p>
          </div>
        </header>
        <ListPage kind={section} />
      </>
    );
  else body = <Empty>AI Assist page not found.</Empty>;
  return (
    <AssistContext.Provider value={{ tenant, scope, capabilities, actorId }}>
      <div
        className={styles.workspace}
        onClickCapture={(event) => {
          // Safari does not focus mouse-clicked buttons by default. Set the
          // trigger focus before a dialog opens so closing it can restore focus.
          const button = event.target instanceof Element
            ? event.target.closest<HTMLButtonElement>("button")
            : null;
          if (button && !button.disabled) button.focus({ preventScroll: true });
        }}
      >
        <nav aria-label="Breadcrumb" className="ai-breadcrumb">
          <Link href={root}>AI Assist</Link>
          <span>/</span>
          <span>
            {history
              ? "Run history"
              : section === "runs"
                ? "Review run"
                : section === "proposals"
                  ? "Proposals"
                  : "Observations"}
          </span>
        </nav>
        {history ? null : <ModelCallsBanner />}
        {body}
        <footer className="ai-footer">
          <span>AI Assist</span>
          <span className="ai-row">
            <Lightbulb className="size-4" />
            Human review before any rule change
          </span>
        </footer>
      </div>
    </AssistContext.Provider>
  );
}
