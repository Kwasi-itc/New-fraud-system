"use client";

import Link from "next/link";
import { Suspense, type ReactNode } from "react";
import { EditMonitor, MonitorDetail, NewMonitor, ReplayMonitor } from "./monitor-detail";
import { MonitorList } from "./monitor-list";
import { MonitorsContext, monitorsRoot, Notice, useMonitors } from "./shared";
import { SignalDetailPage, SignalsPage } from "./signals";

const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

function WriteOnly({ children }: { children: ReactNode }) {
  const { canWrite } = useMonitors();
  return canWrite ? <>{children}</> : <Notice tone="error">You do not have permission to manage monitors.</Notice>;
}

function route(path: string[]): { crumb: string; body: ReactNode } {
  const [section, id, extra] = path;
  if (!section) return { crumb: "Monitors", body: <MonitorList /> };
  if (section === "new" && !id) return { crumb: "New monitor", body: <WriteOnly><NewMonitor /></WriteOnly> };
  if (section === "signals" && !id) return { crumb: "Signals", body: <SignalsPage /> };
  if (section === "signals" && id && UUID.test(id) && !extra) return { crumb: "Signal", body: <SignalDetailPage key={id} signalId={id} /> };
  if (UUID.test(section) && !id) return { crumb: "Monitor", body: <MonitorDetail key={section} monitorId={section} /> };
  if (UUID.test(section) && id === "edit" && !extra) return { crumb: "Edit monitor", body: <WriteOnly><EditMonitor key={section} monitorId={section} /></WriteOnly> };
  if (UUID.test(section) && id === "replay" && !extra) return { crumb: "Replay", body: <ReplayMonitor key={section} monitorId={section} /> };
  return { crumb: "Not found", body: <Notice tone="error">This monitors page does not exist.</Notice> };
}

export function MonitorsWorkspace({ tenant, capabilities, path }: { tenant: string; capabilities: string[]; path: string[] }) {
  const { crumb, body } = route(path);
  return (
    <MonitorsContext.Provider value={{ tenant, capabilities }}>
      <div className="mx-auto w-full max-w-[1280px] space-y-5">
        <nav aria-label="Breadcrumb" className="text-[13px] text-slate-500">
          <Link href={monitorsRoot} className="text-[#1f4f96] hover:underline">Monitors</Link>
          {path.length ? <><span className="px-2 text-slate-400">/</span><strong className="font-semibold text-slate-700">{crumb}</strong></> : null}
        </nav>
        {/* The backtest keeps its job id in the query string (useSearchParams). */}
        <Suspense fallback={<p role="status" className="text-sm text-slate-500">Loading…</p>}>{body}</Suspense>
      </div>
    </MonitorsContext.Provider>
  );
}
