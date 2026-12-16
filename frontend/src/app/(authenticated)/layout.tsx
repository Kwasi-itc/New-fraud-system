import type { ReactNode } from "react";

import { AuthenticatedShell } from "@/components/authenticated-shell";
import { currentWorkspace } from "@/lib/server/workspace";
import { redirect } from "next/navigation";
import { WorkspaceNavigation } from "@/components/history-back";
import { WorkspaceSession } from "@/components/workspace-session";

export default async function AuthenticatedLayout({
  children,
}: {
  children: ReactNode;
}) {
  const identity = await currentWorkspace();
  if (!identity) redirect("/tenants");
  const session = identity.session;
  return <WorkspaceSession key={`${session.id}:${session.tenant_id}:${session.version}`} tenant={session.tenant_id}><WorkspaceNavigation scope={`${session.id}:${session.tenant_id}:${session.version}`}><AuthenticatedShell capabilities={session.capabilities} tenantName={session.name}>{children}</AuthenticatedShell></WorkspaceNavigation></WorkspaceSession>;
}
