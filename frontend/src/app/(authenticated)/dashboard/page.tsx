import { redirect } from "next/navigation";

import { DashboardUnavailableForRole, FraudManagerDashboard } from "@/components/dashboard/fraud-manager-dashboard";
import { platformSession } from "@/lib/server/auth";
import { canViewDashboard, workspaceAreas } from "@/lib/workspace-areas";

export default async function DashboardPage() {
  const identity = await platformSession();
  if (!identity) redirect("/login");
  const capabilities = identity.session.capabilities ?? [];
  // The services enforce every capability again; this only avoids requesting
  // dashboard data the role cannot read.
  if (!canViewDashboard(capabilities)) {
    return <DashboardUnavailableForRole areas={workspaceAreas(capabilities)} />;
  }
  return <FraudManagerDashboard capabilities={capabilities} />;
}
