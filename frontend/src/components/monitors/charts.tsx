"use client";

import type { MonitorObservation, MonitorReplayEvent, MonitorReplayWindow } from "@/lib/monitor-api";
import { formatInstant, formatNumber } from "@/lib/monitor-presentation";

// Lightweight SVG charts in the style of the models workspace
// (components/models/comparison-view.tsx): fixed viewBox, recessive axes,
// a legend so identity is never colour alone, <title> tooltips per mark and
// an equivalent table next to every chart.

// Two-slot categorical palette already validated for the models workspace.
const OBSERVED = "#1f4f96";
const REFERENCE = "#d97706";
// Event status marks also differ by shape (triangle up / circle / triangle down).
const EVENT_STYLE = {
  open: { color: "#b42318", label: "Opened" },
  update: { color: "#b45309", label: "Updated" },
  resolve: { color: "#047857", label: "Resolved" },
} as const;
const WINDOW_STYLE: Record<string, { color: string; label: string }> = {
  normal: { color: "#e2e8f0", label: "Evaluated, no breach" },
  breached: { color: "#64748b", label: "Evaluated, breached" },
  suppressed: { color: "#bfdbfe", label: "Suppressed" },
  unavailable: { color: "#fde68a", label: "Not evaluable (retention or coverage)" },
};

const time = (value: string | undefined) => (value ? Date.parse(value) : Number.NaN);

function Legend({ items }: { items: Array<{ label: string; color: string; shape?: "line" | "box" | "up" | "dot" | "down" }> }) {
  return (
    <div className="flex flex-wrap gap-4 text-xs text-slate-700" aria-hidden="true">
      {items.map((item) => (
        <span key={item.label} className="inline-flex items-center gap-1.5">
          <svg width="14" height="10" viewBox="0 0 14 10">
            {item.shape === "line" ? <line x1="0" x2="14" y1="5" y2="5" stroke={item.color} strokeWidth="2" /> : null}
            {item.shape === "up" ? <path d="M7 1 L12 9 L2 9 Z" fill={item.color} /> : null}
            {item.shape === "down" ? <path d="M2 1 L12 1 L7 9 Z" fill={item.color} /> : null}
            {item.shape === "dot" ? <circle cx="7" cy="5" r="4" fill={item.color} /> : null}
            {!item.shape || item.shape === "box" ? <rect x="1" y="1" width="12" height="8" rx="2" fill={item.color} /> : null}
          </svg>
          {item.label}
        </span>
      ))}
    </div>
  );
}

/** Observed value per window against the expected value or threshold, oldest to newest. */
export function ObservationChart({ observations }: { observations: MonitorObservation[] }) {
  const points = observations
    .filter((item) => Number.isFinite(time(item.window_end)))
    .sort((a, b) => time(a.window_end) - time(b.window_end));
  if (points.length === 0) return null;
  const reference = points.map((item) => (typeof item.expected === "number" ? item.expected : typeof item.threshold === "number" ? item.threshold : undefined));
  const referenceLabel = points.some((item) => typeof item.expected === "number") ? "Expected" : "Threshold";
  const values = [...points.map((item) => item.observed ?? 0), ...reference.filter((value): value is number => value !== undefined)];
  const max = Math.max(1e-9, ...values), min = Math.min(0, ...values);
  const width = 640, height = 180, left = 48, right = 8, top = 10, bottom = 24;
  const plotWidth = width - left - right, plotHeight = height - top - bottom;
  const x = (index: number) => left + (points.length === 1 ? plotWidth / 2 : (index / (points.length - 1)) * plotWidth);
  const y = (value: number) => top + plotHeight - ((value - min) / (max - min || 1)) * plotHeight;
  const path = (series: Array<number | undefined>) => series.map((value, index) => (value === undefined ? "" : `${index === 0 || series[index - 1] === undefined ? "M" : "L"}${x(index).toFixed(1)} ${y(value).toFixed(1)}`)).join(" ");
  return (
    <figure className="space-y-2">
      <Legend items={[{ label: "Observed", color: OBSERVED, shape: "line" }, { label: referenceLabel, color: REFERENCE, shape: "line" }, { label: "Breached window", color: EVENT_STYLE.open.color, shape: "up" }]} />
      <svg viewBox={`0 0 ${width} ${height}`} role="img" aria-label={`Observed value per window against the ${referenceLabel.toLowerCase()} for ${points.length} windows. The table lists every value.`} className="h-auto w-full max-w-[720px]">
        <line x1={left} x2={width - right} y1={top + plotHeight} y2={top + plotHeight} stroke="#cbd5e1" />
        <line x1={left} x2={width - right} y1={top} y2={top} stroke="#eef2f7" />
        <text x={left - 6} y={top + 4} textAnchor="end" fontSize="10" fill="#64748b">{formatNumber(max, 2)}</text>
        <text x={left - 6} y={top + plotHeight} textAnchor="end" fontSize="10" fill="#64748b">{formatNumber(min, 2)}</text>
        <path d={path(reference)} fill="none" stroke={REFERENCE} strokeWidth="2" strokeDasharray="4 3" />
        <path d={path(points.map((item) => item.observed ?? 0))} fill="none" stroke={OBSERVED} strokeWidth="2" />
        {points.map((item, index) => {
          const cx = x(index), cy = y(item.observed ?? 0);
          return (
            <g key={`${item.window_end}-${index}`}>
              {item.breached ? <path d={`M${cx} ${cy - 7} L${cx + 5} ${cy + 2} L${cx - 5} ${cy + 2} Z`} fill={EVENT_STYLE.open.color} stroke="#fff" strokeWidth="1.5" /> : <circle cx={cx} cy={cy} r="3" fill={OBSERVED} stroke="#fff" strokeWidth="1.5" />}
              <circle cx={cx} cy={cy} r="9" fill="transparent">
                <title>{`${formatInstant(item.window_end)}: observed ${formatNumber(item.observed)}${reference[index] !== undefined ? `, ${referenceLabel.toLowerCase()} ${formatNumber(reference[index])}` : ""}${item.breached ? " (breached)" : ""}`}</title>
              </circle>
            </g>
          );
        })}
        <text x={left} y={height - 6} fontSize="10" fill="#64748b">{formatInstant(points[0].window_end)}</text>
        <text x={width - right} y={height - 6} textAnchor="end" fontSize="10" fill="#64748b">{formatInstant(points[points.length - 1].window_end)}</text>
      </svg>
    </figure>
  );
}

function windowKind(window: MonitorReplayWindow) {
  if (window.outcome === "suppressed") return "suppressed";
  if (window.outcome === "skipped_retention" || window.outcome === "skipped_gap") return "unavailable";
  return (window.groups_breached ?? 0) > 0 ? "breached" : "normal";
}

/** Replay windows as a band and signal events as marks on one time axis. */
export function ReplayTimeline({ from, to, windows, events }: { from: string; to: string; windows: MonitorReplayWindow[]; events: MonitorReplayEvent[] }) {
  const start = time(from), end = time(to);
  if (!(end > start)) return null;
  const width = 720, left = 70, right = 10, height = 112;
  const plotWidth = width - left - right;
  const x = (ms: number) => left + Math.min(1, Math.max(0, (ms - start) / (end - start))) * plotWidth;
  const bandY = 14, bandH = 22, eventY = 66;
  const truncated = windows.filter((w) => w.groups_truncated).length;
  return (
    <figure className="space-y-2">
      <Legend items={[
        ...Object.values(WINDOW_STYLE).map((style) => ({ label: style.label, color: style.color })),
        { label: EVENT_STYLE.open.label, color: EVENT_STYLE.open.color, shape: "up" as const },
        { label: EVENT_STYLE.update.label, color: EVENT_STYLE.update.color, shape: "dot" as const },
        { label: EVENT_STYLE.resolve.label, color: EVENT_STYLE.resolve.color, shape: "down" as const },
        ...(truncated ? [{ label: "Group cap hit", color: "#c2410c", shape: "box" as const }] : []),
      ]} />
      <svg viewBox={`0 0 ${width} ${height}`} role="img" aria-label={`Replay timeline: ${windows.length} loaded windows and ${events.length} loaded signal events between ${formatInstant(from)} and ${formatInstant(to)}. The tables below list them; load more to extend the timeline.`} className="h-auto w-full">
        <text x={left - 8} y={bandY + 15} textAnchor="end" fontSize="10" fill="#475569">Windows</text>
        <text x={left - 8} y={eventY + 4} textAnchor="end" fontSize="10" fill="#475569">Events</text>
        <line x1={left} x2={width - right} y1={eventY} y2={eventY} stroke="#e2e8f0" />
        {windows.map((window, index) => {
          const ws = time(window.window_start), we = time(window.window_end);
          if (!Number.isFinite(ws) || !Number.isFinite(we)) return null;
          const kind = windowKind(window);
          const x0 = x(ws), x1 = x(we);
          return (
            <g key={`${window.window_end}-${index}`}>
              <rect x={x0} y={bandY} width={Math.max(1, x1 - x0 - (x1 - x0 > 3 ? 1 : 0))} height={bandH} fill={WINDOW_STYLE[kind].color}>
                <title>{`${formatInstant(window.window_start)} – ${formatInstant(window.window_end)}: ${WINDOW_STYLE[kind].label}; ${window.groups_evaluated ?? 0} groups evaluated, ${window.groups_breached ?? 0} breached${window.groups_truncated ? "; group cap hit" : ""}`}</title>
              </rect>
              {window.groups_truncated ? <rect x={x0} y={bandY - 6} width={Math.max(1, x1 - x0)} height={3} fill="#c2410c" /> : null}
            </g>
          );
        })}
        {events.map((event, index) => {
          const at = time(event.window_end);
          if (!Number.isFinite(at) || !event.action) return null;
          const cx = x(at);
          const style = EVENT_STYLE[event.action];
          const label = `${style.label} ${event.group_key ? `for ${event.group_key}` : "(tenant-wide)"} at ${formatInstant(event.window_end)}: observed ${formatNumber(event.observed)}`;
          const mark = event.action === "open" ? <path d={`M${cx} ${eventY - 8} L${cx + 5} ${eventY + 1} L${cx - 5} ${eventY + 1} Z`} fill={style.color} stroke="#fff" strokeWidth="1" />
            : event.action === "resolve" ? <path d={`M${cx - 5} ${eventY - 1} L${cx + 5} ${eventY - 1} L${cx} ${eventY + 8} Z`} fill={style.color} stroke="#fff" strokeWidth="1" />
              : <circle cx={cx} cy={eventY} r="4" fill={style.color} stroke="#fff" strokeWidth="1" />;
          return <g key={index}>{mark}<circle cx={cx} cy={eventY} r="8" fill="transparent"><title>{label}</title></circle></g>;
        })}
        <text x={left} y={height - 8} fontSize="10" fill="#64748b">{formatInstant(from)}</text>
        <text x={width - right} y={height - 8} textAnchor="end" fontSize="10" fill="#64748b">{formatInstant(to)}</text>
      </svg>
    </figure>
  );
}
