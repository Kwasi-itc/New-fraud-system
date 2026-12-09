"use client";

import { useEffect, useRef, useState, useSyncExternalStore } from "react";
import { useQuery, type QueryKey } from "@tanstack/react-query";

/**
 * Sparing auto-refresh for the live dashboard.
 *
 *  - One request per section per interval, never in a hidden tab: the
 *    interval is switched off while `document.visibilityState` is "hidden",
 *    and on return a section refetches once only if its data is older than
 *    its interval (staleTime = interval, refetch on focus).
 *  - No retries. After a failure the next attempt waits twice as long, up to
 *    MAX_BACKOFF_MS, so a failing service sees fewer requests, not more; the
 *    first success restores the normal interval.
 *  - Callers show staleness from `updatedAt` (the last successful read).
 */
export const MAX_BACKOFF_MS = 10 * 60_000;

/** Delay before the next poll after `failures` consecutive failed reads. */
export function nextRefreshDelay(baseMs: number, failures: number) {
  if (failures <= 0) return baseMs;
  return Math.min(baseMs * 2 ** Math.min(failures, 16), Math.max(baseMs, MAX_BACKOFF_MS));
}

function subscribeVisibility(onChange: () => void) {
  document.addEventListener("visibilitychange", onChange);
  return () => document.removeEventListener("visibilitychange", onChange);
}

/** False while the browser reports the tab as hidden. */
export function usePageVisible() {
  return useSyncExternalStore(
    subscribeVisibility,
    () => document.visibilityState !== "hidden",
    () => true
  );
}

/** The current time, ticking every `everyMs` while the tab is visible (for "updated … ago"). */
export function useNow(everyMs: number, visible: boolean) {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (!visible) return;
    const tick = () => setNow(Date.now());
    const id = window.setInterval(tick, everyMs);
    const first = window.setTimeout(tick, 0);
    return () => {
      window.clearInterval(id);
      window.clearTimeout(first);
    };
  }, [everyMs, visible]);
  return now;
}

export type LiveSection<T> = {
  data: T | undefined;
  error: Error | null;
  isPending: boolean;
  isFetching: boolean;
  /** When the shown data was read (ms since epoch); 0 before the first success. */
  updatedAt: number;
  /** Consecutive failed reads since the last success. */
  failures: number;
  /** Delay before the next automatic read, or null while paused. */
  nextDelayMs: number | null;
};

/** One dashboard section's bounded read with the refresh policy above. */
export function useLiveSection<T>({
  queryKey,
  queryFn,
  enabled,
  refreshMs,
  visible,
}: {
  queryKey: QueryKey;
  queryFn: () => Promise<T>;
  enabled: boolean;
  refreshMs: number;
  visible: boolean;
}): LiveSection<T> {
  // Counted inside the query function so the interval callback (which runs
  // outside render) sees the count of the read that just finished.
  const failures = useRef(0);
  const [failureCount, setFailureCount] = useState(0);
  const query = useQuery({
    queryKey,
    queryFn: async () => {
      try {
        const result = await queryFn();
        failures.current = 0;
        setFailureCount(0);
        return result;
      } catch (error) {
        failures.current += 1;
        setFailureCount(failures.current);
        throw error;
      }
    },
    enabled,
    staleTime: refreshMs,
    retry: false,
    refetchOnWindowFocus: true,
    refetchIntervalInBackground: false,
    refetchInterval: () => (visible ? nextRefreshDelay(refreshMs, failures.current) : false),
  });
  return {
    data: query.data,
    error: query.error,
    isPending: enabled && query.isPending,
    isFetching: query.isFetching,
    updatedAt: query.dataUpdatedAt,
    failures: failureCount,
    nextDelayMs: enabled && visible ? nextRefreshDelay(refreshMs, failureCount) : null,
  };
}
