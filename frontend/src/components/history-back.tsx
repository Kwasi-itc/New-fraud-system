"use client";

import { createContext, useContext, useLayoutEffect, type ReactNode } from "react";
import { useRouter, usePathname, useSearchParams } from "next/navigation";
import { ArrowLeft } from "lucide-react";
import { activateNavigationHistory, hasWorkspaceBackEntry, navigationCommitted } from "@/lib/navigation-history";

const NavigationScope = createContext("");

export function WorkspaceNavigation({ scope, children }: { scope: string; children: ReactNode }) {
  const pathname = usePathname();
  const search = useSearchParams().toString();
  useLayoutEffect(() => activateNavigationHistory(scope), [scope]);
  useLayoutEffect(() => navigationCommitted(scope), [scope, pathname, search]);
  return <NavigationScope.Provider value={scope}>{children}</NavigationScope.Provider>;
}

export function HistoryBack({ fallbackHref, className, children, iconOnly = true }: {
  fallbackHref: string;
  className?: string;
  children?: ReactNode;
  iconOnly?: boolean;
}) {
  const router = useRouter();
  const scope = useContext(NavigationScope);
  return <button type="button" aria-label="Back" className={className} onClick={() => {
    if (hasWorkspaceBackEntry(scope)) router.back();
    // Replacing a direct-entry page avoids a fallback -> back -> same page loop.
    else router.replace(fallbackHref);
  }}>
    {children ?? <ArrowLeft aria-hidden="true" className="size-4" />}
    {!iconOnly ? <span>Back</span> : null}
  </button>;
}
