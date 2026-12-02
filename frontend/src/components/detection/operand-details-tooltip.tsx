"use client";

import { type ReactNode, type RefObject, useLayoutEffect, useRef } from "react";
import { createPortal } from "react-dom";

// Portal outside editor cards so overflow containers cannot clip the details.
export function OperandDetailsTooltip({
  id,
  anchor,
  children,
  onMouseEnter,
  onMouseLeave,
}: {
  id: string;
  anchor: RefObject<HTMLDivElement | null>;
  children: ReactNode;
  onMouseEnter: () => void;
  onMouseLeave: () => void;
}) {
  const ref = useRef<HTMLDivElement>(null);

  useLayoutEffect(() => {
    const element = ref.current;
    const trigger = anchor.current;
    if (!element || !trigger) return;
    const bounds = trigger.getBoundingClientRect();
    const margin = 12;
    const gap = 8;
    const below = window.innerHeight - bounds.bottom - margin - gap;
    const above = bounds.top - margin - gap;
    const showBelow = element.offsetHeight <= below || below >= above;
    const available = Math.max(0, showBelow ? below : above);
    element.style.maxHeight = `${available}px`;
    element.style.left = `${Math.max(margin, Math.min(bounds.left, window.innerWidth - element.offsetWidth - margin))}px`;
    element.style.top = `${showBelow ? bounds.bottom + gap : bounds.top - gap - Math.min(element.offsetHeight, available)}px`;
    element.style.visibility = "visible";
  }, [anchor, children]);

  return createPortal(
    <div ref={ref} id={id} role="tooltip" onMouseEnter={onMouseEnter} onMouseLeave={onMouseLeave}
      style={{ visibility: "hidden" }}
      className="fixed z-[120] w-[420px] max-w-[calc(100vw-24px)] overflow-y-auto rounded-xl border border-slate-200 bg-white p-4 text-left shadow-[0_12px_36px_rgba(15,23,42,0.16)]">
      <p className="mb-3 text-[14px] font-semibold text-slate-950">Aggregation details</p>
      {children}
    </div>,
    document.body
  );
}
