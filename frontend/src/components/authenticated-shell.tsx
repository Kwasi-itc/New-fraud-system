"use client";

import { Suspense, useEffect, useState, type ComponentType, type ReactNode } from "react";
import Link from "next/link";
import { usePathname, useSearchParams } from "next/navigation";
import {
  BriefcaseBusiness,
  ChevronLeft,
  ChevronRight,
  Database,
  LayoutDashboard,
  List,
  LogOut,
  Route,
  Scale,
  Bot,
  BrainCircuit,
  Radar,
  FilterX,
  Sigma,
  ScanSearch,
  UserCircle2,
} from "lucide-react";

import { FdsLogo } from "@/components/fds-logo";
import { NavCountBadge, useOpenMonitorSignalCount, usePendingApprovalCount, type NavCount } from "@/components/nav-count-badge";
import { Button } from "@/components/ui/button";
import { cn } from "@/lib/utils";
import { useTenantFeatures } from "@/lib/rule-catalogue-query";
import { canOpenCases, canOpenScreening, canViewDashboard } from "@/lib/workspace-areas";

type AuthenticatedShellProps = {
  children: ReactNode;
  capabilities?: string[];
  /** Display name of the signed-in account, so a shared browser shows whose session it is. */
  accountName?: string;
};

const primaryLinks = [
  {
    href: "/dashboard",
    label: "Dashboard",
    icon: LayoutDashboard,
  },
];

// Same order and capability rules as the landing choice in lib/workspace-areas.
const workspaceLinks = [
  {
    href: "/cases",
    label: "Cases",
    icon: BriefcaseBusiness,
    allowed: canOpenCases,
  },
  {
    href: "/screening-search",
    label: "Screening",
    icon: ScanSearch,
    allowed: canOpenScreening,
  },
];

const secondaryLinks: { href: string; label: string; icon: ComponentType<{ className?: string }>; capability?: string }[] = [
  {
    href: "/your-data",
    label: "Your Data Model",
    icon: Database,
    capability: "models:read",
  },
  {
    href: "/my-account",
    label: "My Account",
    icon: UserCircle2,
  },
];

function NavLink({
  href,
  label,
  icon: Icon,
  collapsed,
  count,
}: {
  href: string;
  label: string;
  icon: ComponentType<{ className?: string }>;
  collapsed: boolean;
  /** A count shown as a badge; `description` is read to assistive technology instead of the number. */
  count?: NavCount;
}) {
  const pathname = usePathname();
  const isActive =
    pathname === href || pathname.startsWith(`${href}/`);
  const showCount = count !== undefined && count.value > 0;
  const descriptionId = `nav-count-${href.replace(/[^a-z0-9]+/gi, "-")}`;

  return (
    <>
      <Link
        href={href}
        aria-current={isActive ? "page" : undefined}
        aria-describedby={showCount ? descriptionId : undefined}
        title={collapsed ? (showCount ? `${label} (${count.description})` : label) : undefined}
        className={cn(
          "relative flex items-center gap-3 rounded-[9px] px-3 py-2.5 text-sm font-semibold transition-colors",
          collapsed && "justify-center px-0",
          isActive
            ? "bg-[#eef4ff] text-[#1f4f96]"
            : "text-[#526174] hover:bg-slate-100/90",
        )}
      >
        <Icon className={cn("size-[18px] shrink-0", isActive ? "text-[#1f4f96]" : "text-[#71849e]")} />
        <span className={cn("truncate", collapsed && "hidden")}>{label}</span>
        {showCount ? <NavCountBadge count={count.value} text={count.text} collapsed={collapsed} /> : null}
      </Link>
      {showCount ? <span id={descriptionId} className="sr-only">{count.description}</span> : null}
    </>
  );
}

// Each link is shown only when the role can make the page's first read.
const detectionLinks = [
  {
    href: "/detection",
    label: "Scenarios",
    icon: Route,
    tab: "Scenarios",
    capability: "scenarios:read",
  },
  {
    href: "/detection?tab=Lists",
    label: "Lists",
    icon: List,
    tab: "Lists",
    capability: "lists:read",
  },
  {
    href: "/detection?tab=Decisions",
    label: "Decisions",
    icon: Scale,
    tab: "Decisions",
    capability: "decisions:read",
  },
] as const;

function DetectionNavigation({ collapsed, capabilities }: { collapsed: boolean; capabilities: string[] }) {
  const pathname = usePathname();
  const searchParams = useSearchParams();
  const requestedTab = searchParams.get("tab");
  const activeTab = pathname.startsWith("/detection/decisions/")
    ? "Decisions"
    : pathname.startsWith("/detection/lists/")
      ? "Lists"
      : requestedTab === "Lists" || requestedTab === "Decisions" ? requestedTab : "Scenarios";
  const isDetectionPath = pathname.startsWith("/detection");
  const links = detectionLinks.filter((link) => capabilities.includes(link.capability));
  if (links.length === 0) return null;

  return (
    <div className="space-y-1">
      <div
        className={cn(
          "px-3 pb-2 pt-4 text-[10px] font-bold uppercase tracking-[0.09em] text-slate-400",
          collapsed && "sr-only"
        )}
      >
        Detection
      </div>
      {links.map((link) => {
        const Icon = link.icon;
        const active = isDetectionPath && activeTab === link.tab;

        return (
          <Link
            key={link.href}
            href={link.href}
            aria-current={active ? "page" : undefined}
            title={collapsed ? link.label : undefined}
            className={cn(
              "flex items-center gap-3 rounded-[9px] px-3 py-2.5 text-sm font-semibold transition-colors",
              collapsed && "justify-center px-0",
              active
                ? "bg-[#eef4ff] text-[#1f4f96]"
                : "text-[#526174] hover:bg-slate-100/90"
            )}
          >
            <Icon
              className={cn(
                "size-[18px] shrink-0",
                active ? "text-[#1f4f96]" : "text-[#71849e]"
              )}
            />
            <span className={cn("truncate", collapsed && "hidden")}>{link.label}</span>
          </Link>
        );
      })}
    </div>
  );
}

export function AuthenticatedShell({ children, capabilities = [], accountName }: AuthenticatedShellProps) {
  const [collapsed, setCollapsed] = useState(false);
  const canReadModels = capabilities.includes("anomaly-models:read");
  const canReadMonitors = capabilities.includes("monitors:read");
  // Deployment features can only hide a section the capability model already
  // shows. The read needs scenarios:read; when it is missing, pending or fails,
  // navigation falls back to capabilities and the page reports the server's error.
  const { features, isPending: featuresPending } = useTenantFeatures((canReadModels || canReadMonitors) && capabilities.includes("scenarios:read"));
  const showModels = canReadModels && features?.anomaly_scoring !== false;
  const showMonitors = canReadMonitors && features?.monitors !== false;
  const pendingApprovals = usePendingApprovalCount(canReadModels);
  // Polled only once the features read has settled, so a tenant with monitors
  // switched off never requests the summary.
  const openMonitorSignals = useOpenMonitorSignalCount(showMonitors && !featuresPending);
  const pathname = usePathname();
  useEffect(() => {
    const mobile = window.matchMedia("(max-width: 1023px)");
    const expandOnMobile = () => { if (mobile.matches) setCollapsed(false); };
    mobile.addEventListener("change", expandOnMobile);
    expandOnMobile();
    return () => mobile.removeEventListener("change", expandOnMobile);
  }, []);
  const excludedArea = ["/my-account", "/administration", "/screening-search", "/cases", "/investigator", "/settings"]
    .some((path) => pathname === path || pathname.startsWith(`${path}/`)) ||
    /^\/detection\/[^/]+\/screening(?:\/|$)/.test(pathname);

  return (
    <div className="min-h-screen bg-transparent">
      <div className="flex min-h-screen flex-col lg:flex-row">
        <aside
          className={cn(
            "w-full border-b border-r border-slate-200 bg-white text-slate-900 lg:sticky lg:top-0 lg:h-screen lg:border-b-0",
            collapsed ? "lg:w-[64px]" : "lg:w-[224px]"
          )}
        >
          <div className="flex h-full flex-col p-3 lg:p-4">
            <div
              className={cn(
                "flex shrink-0 items-start",
                collapsed ? "justify-center" : "justify-between gap-3"
              )}
            >
              <Link href="/" className="block min-w-0 flex-1">
                <FdsLogo
                  compact={collapsed}
                  hideText
                  logoSrc="/itc_logo_dark.png"
                  logoAlt="IT Consortium logo"
                  className={cn(collapsed
                    ? "justify-center [&>div]:w-10 [&>div]:overflow-hidden [&_img]:!w-[180px] [&_img]:!max-w-none [&_img]:!object-left"
                    : "justify-start [&>div]:w-full")}
                />
              </Link>
              <Button
                variant="ghost"
                size="icon"
                type="button"
                aria-label="Collapse sidebar"
                onClick={() => setCollapsed(true)}
                className={cn(
                  "mt-1 hidden shrink-0 rounded-xl text-slate-500 hover:bg-slate-100 hover:text-slate-900",
                  !collapsed && "lg:inline-flex"
                )}
              >
                <ChevronLeft className="size-4" />
              </Button>
            </div>

            {/* On a short desktop viewport the links scroll here so the account footer stays in view. */}
            <nav aria-label="Product navigation" className={cn("mt-8 min-h-0 overflow-y-auto", collapsed && "mt-6")}>
              <div className="space-y-1">
                <div className={cn("px-3 pb-2 text-[10px] font-bold uppercase tracking-[0.09em] text-slate-400", collapsed && "sr-only")}>Workspace</div>
                {canViewDashboard(capabilities) ? primaryLinks.map((link) => (
                  <NavLink key={link.href} collapsed={collapsed} {...link} />
                )) : null}
                {workspaceLinks.filter((link) => link.allowed(capabilities)).map((link) => (
                  <NavLink key={link.href} collapsed={collapsed} href={link.href} label={link.label} icon={link.icon} />
                ))}
                <Suspense fallback={null}>
                  <DetectionNavigation collapsed={collapsed} capabilities={capabilities} />
                </Suspense>
                {showModels ? <NavLink href="/models" label="Models" icon={BrainCircuit} collapsed={collapsed} count={pendingApprovals ? { value: pendingApprovals, description: `${pendingApprovals} model approval request${pendingApprovals === 1 ? "" : "s"} waiting` } : undefined} /> : null}
                {showMonitors ? <NavLink href="/monitors" label="Monitors" icon={Radar} collapsed={collapsed} count={openMonitorSignals} /> : null}
                {capabilities.includes("adaptation:read") ? <NavLink href="/ai-assist" label="AI Assist" icon={Bot} collapsed={collapsed} /> : null}
                {capabilities.includes("training-exclusions:read") ? <NavLink href="/training-exclusions" label="Training exclusions" icon={FilterX} collapsed={collapsed} /> : null}
                {capabilities.includes("records:read") ? <NavLink href="/statistical-definitions" label="Statistical definitions" icon={Sigma} collapsed={collapsed} /> : null}
              </div>
            </nav>

            <div className={cn("mt-auto shrink-0 border-t border-slate-200 pt-4", collapsed && "mt-8")}>
              <div className="space-y-1">
                {secondaryLinks.filter((link) => !link.capability || capabilities.includes(link.capability)).map((link) => (
                  <NavLink key={link.href} collapsed={collapsed} href={link.href} label={link.label} icon={link.icon} />
                ))}
                {accountName ? (
                  <p data-testid="signed-in-account" className={cn("truncate px-3 pt-2 text-xs text-slate-500", collapsed && "sr-only")}>
                    Signed in as <span className="font-semibold text-slate-700">{accountName}</span>
                  </p>
                ) : null}
                {/* A plain form POST: sign-out works before hydration and ends the identity-provider session too. */}
                <form action="/api/auth/logout" method="post">
                  <button
                    type="submit"
                    title={collapsed ? (accountName ? `Sign out ${accountName}` : "Sign out") : undefined}
                    aria-label={collapsed ? "Sign out" : undefined}
                    className={cn(
                      "flex w-full items-center gap-3 rounded-[9px] px-3 py-2.5 text-sm font-semibold text-[#526174] transition-colors hover:bg-slate-100/90",
                      collapsed && "justify-center px-0",
                    )}
                  >
                    <LogOut className="size-[18px] shrink-0 text-[#71849e]" />
                    <span className={cn("truncate", collapsed && "hidden")}>Sign out</span>
                  </button>
                </form>
              </div>
              <Button
                variant="ghost"
                size="icon"
                type="button"
                aria-label="Expand sidebar"
                onClick={() => setCollapsed(false)}
                className={cn(
                  "mt-4 hidden rounded-xl text-slate-500 hover:bg-slate-100 hover:text-slate-900",
                  collapsed && "lg:inline-flex"
                )}
              >
                <ChevronRight className="size-4" />
              </Button>
            </div>
          </div>
        </aside>

        <main className={cn("min-w-0 flex-1 p-4 lg:p-6", excludedArea ? "bg-white/90 shadow-[0_18px_48px_rgba(15,23,42,0.05)] backdrop-blur" : "product-workspace bg-[#f7f9fc] lg:px-[38px] lg:pb-[70px] lg:pt-[27px]")}>
          {children}
        </main>
      </div>
    </div>
  );
}
