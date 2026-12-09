"use client";

import { useQuery } from "@tanstack/react-query";
import { anomalyApi, anomalyKeys } from "@/lib/anomaly-api";
import { monitorApi, monitorKeys, type MonitorSignalSummary } from "@/lib/monitor-api";
import { cn } from "@/lib/utils";
import { useWorkspaceTenant } from "@/components/workspace-session";

/**
 * Counts shown next to navigation links. A count is only shown when it comes
 * from one cheap, bounded read: the open model approval requests are one
 * request (at most one per alias, so at most 200 rows); open monitor signals
 * come from the engine's summary endpoint, whose counts are capped.
 */
const COUNT_STALE_MS = 60_000;
const COUNT_POLL_MS = 120_000;

/** Open anomaly-model approval requests, for a session holding anomaly-models:read. */
export function usePendingApprovalCount(enabled: boolean) {
  const tenant = useWorkspaceTenant();
  const query = useQuery({
    // Under the approvals key, so invalidating approvals after a decision refreshes the badge too.
    queryKey: [...anomalyKeys.approvals(tenant), "count"],
    queryFn: async () => {
      const page = await anomalyApi.listOpenApprovals(tenant);
      if (!Array.isArray(page?.approvals)) throw new Error("The approvals response has no approvals list.");
      return page.approvals.length;
    },
    enabled: enabled && Boolean(tenant),
    staleTime: COUNT_STALE_MS,
    refetchInterval: COUNT_POLL_MS,
    refetchIntervalInBackground: false,
    retry: false,
  });
  // No badge while loading or after a failure: the count is a hint, the Models page is authoritative.
  return query.isSuccess ? query.data : undefined;
}

export type NavCount = { value: number; description: string; /** Shown instead of the number, e.g. "999+" for a capped count. */ text?: string };

/**
 * Open monitor signals (detection and operational), for a session holding
 * monitors:read where the monitors feature is on. One bounded read per poll;
 * no retries, so a failing engine is not hammered and the badge just hides.
 */
export function useOpenMonitorSignalCount(enabled: boolean): NavCount | undefined {
  const tenant = useWorkspaceTenant();
  const query = useQuery({
    queryKey: monitorKeys.signalSummary(tenant),
    queryFn: async () => parseSignalSummary(await monitorApi.signalSummary(tenant)),
    enabled: enabled && Boolean(tenant),
    staleTime: COUNT_STALE_MS,
    refetchInterval: COUNT_POLL_MS,
    refetchIntervalInBackground: false,
    retry: false,
  });
  return query.isSuccess ? monitorSignalCount(query.data) : undefined;
}

function parseSignalSummary(body: unknown): MonitorSignalSummary {
  const summary = body as Partial<MonitorSignalSummary> | null;
  const count = (value: unknown) => typeof value === "number" && Number.isInteger(value) && value >= 0;
  if (!summary || !count(summary.open_detection) || !count(summary.open_operational) || typeof summary.capped !== "boolean" || !count(summary.cap)) {
    throw new Error("The monitor signal summary has an unexpected shape.");
  }
  return summary as MonitorSignalSummary;
}

/** The badge for a summary: the exact total, or "cap+" when the engine stopped counting at its cap. */
export function monitorSignalCount(summary: MonitorSignalSummary): NavCount {
  const total = summary.open_detection + summary.open_operational;
  // A count at the cap of a capped summary means "at least cap".
  const phrase = (count: number, noun: string) => {
    const atLeast = summary.capped && count >= summary.cap;
    return `${atLeast ? `${summary.cap}+` : count} open ${noun} signal${count === 1 && !atLeast ? "" : "s"}`;
  };
  return {
    value: total,
    text: summary.capped ? `${summary.cap}+` : String(total),
    description: `${phrase(summary.open_detection, "detection")}, ${phrase(summary.open_operational, "operational")}`,
  };
}

/** Text a count badge shows (the visual is hidden from assistive technology; the link is described instead). */
export const countText = (count: number) => (count > 99 ? "99+" : String(count));

/** The visual count, hidden from assistive technology so the link keeps its accessible name. */
export function NavCountBadge({ count, text, collapsed }: { count: number; text?: string; collapsed: boolean }) {
  if (count <= 0) return null;
  return <span aria-hidden="true" data-testid="nav-count" className={cn("rounded-full bg-[#1f4f96] px-1.5 py-[1px] text-[11px] font-semibold leading-4 text-white", collapsed ? "absolute -right-0.5 -top-0.5 min-w-4 text-center" : "ml-auto")}>{text ?? countText(count)}</span>;
}
