"use client";

import Link from "next/link";
import { useState } from "react";
import { useInfiniteQuery } from "@tanstack/react-query";
import { monitorApi, monitorKeys } from "@/lib/monitor-api";
import { formatInstant, sourceText, testText } from "@/lib/monitor-presentation";
import { Badge, errorText, LoadMore, Loading, monitorHref, newMonitorHref, Notice, PageTitle, primaryButton, secondaryButton, Section, signalsHref, useMonitors, useMonitorSources } from "./shared";

export function MonitorList() {
  const { tenant, canWrite } = useMonitors();
  const [includeArchived, setIncludeArchived] = useState(false);
  const sources = useMonitorSources();
  const query = useInfiniteQuery({
    queryKey: [...monitorKeys.list(tenant, includeArchived), "page"],
    queryFn: ({ pageParam }) => monitorApi.list(tenant, { includeArchived, limit: 50, cursor: pageParam }),
    initialPageParam: null as string | null,
    getNextPageParam: (page) => page.next_cursor,
    enabled: Boolean(tenant),
  });
  const monitors = query.data?.pages.flatMap((page) => page.monitors) ?? [];
  return (
    <div className="space-y-5">
      <PageTitle actions={<><Link href={signalsHref} className={secondaryButton}>Signals</Link>{canWrite ? <Link href={newMonitorHref} className={primaryButton}>New monitor</Link> : null}</>}>Monitors</PageTitle>
      <p className="-mt-3 text-[13px] text-slate-500">Scheduled checks over aggregated data (ingestion rollups and decision counts). A monitor that fires opens a signal, and with a case route it opens or updates one case per group.</p>
      <Section
        title="Monitors"
        description="Ordered by name."
        actions={<label className="flex items-center gap-2 text-[13px] text-slate-700"><input type="checkbox" checked={includeArchived} onChange={(event) => setIncludeArchived(event.target.checked)} /> Show archived</label>}
      >
        {query.isPending ? <Loading>Loading monitors…</Loading> : query.isError ? <Notice tone="error">{errorText(query.error)}</Notice> : monitors.length === 0 ? (
          <p className="text-sm text-slate-500">{canWrite ? "No monitors yet. Create one, or start from an example." : "No monitors yet."}</p>
        ) : (
          <div className="overflow-x-auto">
            <table aria-label="Monitors" className="w-full min-w-[860px] border-collapse text-left text-[13px]">
              <thead className="border-b border-slate-200 text-[11px] uppercase tracking-wide text-slate-500">
                <tr>
                  <th scope="col" className="py-2 pr-3">Monitor</th>
                  <th scope="col" className="py-2 pr-3">Status</th>
                  <th scope="col" className="py-2 pr-3">Source</th>
                  <th scope="col" className="py-2 pr-3">Test</th>
                  <th scope="col" className="py-2 pr-3">Last evaluation</th>
                  <th scope="col" className="py-2">Open signals</th>
                </tr>
              </thead>
              <tbody>
                {monitors.map((monitor) => {
                  const open = monitor.open_signals ?? 0;
                  const operational = monitor.open_operational_signals ?? 0;
                  return (
                    <tr key={monitor.id} className="border-b border-slate-100 align-top last:border-b-0">
                      <th scope="row" className="py-2 pr-3 font-medium">
                        <Link href={monitorHref(monitor.id)} className="font-semibold text-[#1f4f96] underline">{monitor.name}</Link>
                        <span className="ml-2"><Badge value={monitor.severity} /></span>
                      </th>
                      <td className="py-2 pr-3"><Badge value={monitor.status} /></td>
                      <td className="py-2 pr-3 text-slate-700">{sources.data ? sourceText(monitor.spec, sources.data) : monitor.spec.source.type === "rollup" ? "Rollup" : "Decision counts"}</td>
                      <td className="py-2 pr-3 text-slate-700">{testText(monitor.spec)}</td>
                      <td className="py-2 pr-3 text-slate-700">
                        {monitor.state.last_success_at ? formatInstant(monitor.state.last_success_at) : "Not evaluated yet"}
                        {monitor.state.consecutive_failures > 0 ? <span className="block text-xs text-red-700">{monitor.state.consecutive_failures} failed attempt{monitor.state.consecutive_failures === 1 ? "" : "s"}</span> : null}
                        {monitor.state.waiting_reason ? <span className="block text-xs text-amber-800">Waiting: {monitor.state.waiting_reason.replace(/_/g, " ")}</span> : null}
                      </td>
                      <td className="py-2">
                        {open ? <strong aria-label={`${open} open detection signal${open === 1 ? "" : "s"}`} className="text-red-700">{open}</strong> : <span className="text-slate-500">0</span>}
                        {operational ? <span className="block text-xs text-amber-800">{operational} operational</span> : null}
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
        <LoadMore hasMore={Boolean(query.hasNextPage)} loading={query.isFetchingNextPage} onClick={() => void query.fetchNextPage()} />
      </Section>
    </div>
  );
}
