import { createUuid } from "@/lib/create-uuid";

// The browser owns the stack. Our own state field records workspace membership
// and scroll position; framework-owned state is preserved. There is no second
// URL stack, storage dependency, or use of Next.js private history fields.
const marker = "__fraudNavigation";
// Leave room for router writes under WebKit's 100 history writes / 10s limit.
const scrollSaveIntervalMs = 250;
type Entry = {
  version: 1;
  key: string;
  scope: string;
  origin: string;
  url: string;
  depth: number;
  scroll: { x: number; y: number };
};
let installed = false;
let activeScope: string | null = null;
let activeLease: symbol | null = null;
let committedUrl = "";
let writeState: ((state: unknown) => void) | null = null;
let pendingRestore: Entry | null = null;
let restoreCleanup: (() => void) | null = null;

function isWorkspaceUrl(url: URL) {
  return url.origin === window.location.origin &&
    /^\/(dashboard|ai-assist|detection|cases|screening-search|your-data|my-account|administration|investigator)(\/|$)/.test(url.pathname);
}

function readEntry(scope: string): Entry | null {
  const value = window.history.state?.[marker] as Partial<Entry> | undefined;
  if (value?.version !== 1 || value.scope !== scope || value.origin !== window.location.origin ||
      value.url !== window.location.href || typeof value.key !== "string" ||
      !Number.isSafeInteger(value.depth) || value.depth! < 0 ||
      !Number.isFinite(value.scroll?.x) || !Number.isFinite(value.scroll?.y)) return null;
  return value as Entry;
}

function withEntry(data: unknown, entry: Entry) {
  // Primitive third-party state is left intact and gets a safe fallback.
  if (data !== null && (typeof data !== "object" || Array.isArray(data))) return data;
  return { ...data, [marker]: entry };
}

function stopRestore() {
  restoreCleanup?.();
  restoreCleanup = null;
  pendingRestore = null;
}

function savePosition() {
  if (!activeScope || pendingRestore) return;
  const entry = readEntry(activeScope);
  const scroll = { x: window.scrollX, y: window.scrollY };
  if (!entry || (entry.scroll.x === scroll.x && entry.scroll.y === scroll.y)) return;
  try {
    writeState?.(withEntry(window.history.state, { ...entry, scroll }));
  } catch (error) {
    // Scroll restoration is best-effort; a browser quota must not block navigation.
    if (!(error instanceof DOMException) || error.name !== "SecurityError") throw error;
  }
}

export function navigationCommitted(scope: string) {
  if (activeScope !== scope) return;
  committedUrl = window.location.href;
  const entry = pendingRestore;
  if (!entry || entry.scope !== scope || entry.url !== committedUrl || restoreCleanup) return;
  let frame: number | null = null;
  const stillCurrent = () => activeScope === scope && readEntry(scope)?.key === entry.key;
  const attempt = () => {
    frame = null;
    if (!stillCurrent()) { stopRestore(); return; }
    const height = Math.max(document.documentElement.scrollHeight, document.body.scrollHeight);
    if (height - window.innerHeight >= entry.scroll.y - 1) {
      window.scrollTo(entry.scroll.x, entry.scroll.y);
      stopRestore();
    }
  };
  const schedule = () => { if (frame === null) frame = requestAnimationFrame(attempt); };
  // Query-backed pages can initially show a short loading state. Restore when
  // their content can accommodate the saved position, rather than after a delay.
  const observer = new ResizeObserver(schedule);
  observer.observe(document.documentElement);
  observer.observe(document.body);
  const cancel = () => stopRestore();
  const onKeyDown = (event: KeyboardEvent) => {
    if (["ArrowUp", "ArrowDown", "PageUp", "PageDown", "Home", "End", " "].includes(event.key)) cancel();
  };
  window.addEventListener("wheel", cancel, { passive: true });
  window.addEventListener("touchstart", cancel, { passive: true });
  window.addEventListener("pointerdown", cancel);
  window.addEventListener("keydown", onKeyDown);
  // Bound observer lifetime if data changes or a request fails permanently.
  const deadline = setTimeout(() => {
    if (stillCurrent()) window.scrollTo(entry.scroll.x, entry.scroll.y);
    stopRestore();
  }, 10000);
  restoreCleanup = () => {
    observer.disconnect();
    if (frame !== null) cancelAnimationFrame(frame);
    clearTimeout(deadline);
    window.removeEventListener("wheel", cancel);
    window.removeEventListener("touchstart", cancel);
    window.removeEventListener("pointerdown", cancel);
    window.removeEventListener("keydown", onKeyDown);
  };
  schedule();
}

function beginRestore() {
  stopRestore();
  const entry = activeScope ? readEntry(activeScope) : null;
  if (!entry) return;
  pendingRestore = entry;
  // Same-URL history entries do not trigger pathname/search-param effects.
  if (committedUrl === entry.url) navigationCommitted(entry.scope);
}

function install() {
  if (installed) return;
  installed = true;
  const originalReplace = window.history.replaceState;
  writeState = state => originalReplace.call(window.history, state, "");
  // This document-lifetime adapter becomes a pass-through outside an active
  // authenticated boundary. It composes with Next's public History API support.
  for (const method of ["pushState", "replaceState"] as const) {
    const original = window.history[method];
    window.history[method] = function(data: unknown, unused: string, url?: string | URL | null) {
      if (!activeScope) return original.call(this, data, unused, url);
      savePosition();
      const target = new URL(url ?? window.location.href, window.location.href);
      if (!isWorkspaceUrl(target)) { stopRestore(); return original.call(this, data, unused, url); }
      const previous = readEntry(activeScope);
      if (method === "pushState" || (pendingRestore && pendingRestore.url !== target.href)) stopRestore();
      const entry: Entry = {
        version: 1, scope: activeScope, origin: target.origin, url: target.href,
        key: method === "replaceState" && previous ? previous.key : createUuid(),
        depth: previous ? previous.depth + (method === "pushState" ? 1 : 0) : 0,
        scroll: method === "replaceState" && previous ? previous.scroll : { x: 0, y: 0 },
      };
      return original.call(this, withEntry(data, entry), unused, url);
    };
  }
  let scrollTimer: number | null = null;
  window.addEventListener("scroll", () => {
    if (scrollTimer !== null || !activeScope || pendingRestore) return;
    const entry = readEntry(activeScope);
    if (!entry) return;
    scrollTimer = window.setTimeout(() => {
      scrollTimer = null;
      // Never write a delayed scroll position into a different history entry.
      if (activeScope !== entry.scope) return;
      const current = readEntry(entry.scope);
      if (current?.key === entry.key && current.url === entry.url) savePosition();
    }, scrollSaveIntervalMs);
  }, { passive: true });
  window.addEventListener("pagehide", savePosition);
  window.addEventListener("popstate", beginRestore);
  window.addEventListener("pageshow", event => { if (event.persisted) beginRestore(); });
}

export function activateNavigationHistory(scope: string) {
  install();
  stopRestore();
  const lease = Symbol("workspace navigation");
  activeLease = lease;
  activeScope = scope;
  const current = readEntry(scope);
  const url = new URL(window.location.href);
  if (isWorkspaceUrl(url)) {
    const entry: Entry = current ?? {
      version: 1, key: createUuid(), scope, origin: url.origin,
      url: url.href, depth: 0, scroll: { x: 0, y: 0 },
    };
    writeState?.(withEntry(window.history.state, entry));
    const navigation = performance.getEntriesByType("navigation")[0] as PerformanceNavigationTiming | undefined;
    if (current && ["back_forward", "reload"].includes(navigation?.type ?? "")) pendingRestore = entry;
  }
  return () => {
    if (activeLease === lease) {
      savePosition(); stopRestore(); activeScope = null; activeLease = null; committedUrl = "";
    }
  };
}

export function hasWorkspaceBackEntry(scope: string) {
  return Boolean(scope && typeof window !== "undefined" && window.history.length > 1 && (readEntry(scope)?.depth ?? 0) > 0);
}
