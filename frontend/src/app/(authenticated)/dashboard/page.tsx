import { redirect } from "next/navigation";
import { FraudManagerDashboard } from "@/components/dashboard/fraud-manager-dashboard";
import { currentWorkspace } from "@/lib/server/workspace";

export default async function DashboardPage() {
  const workspace = await currentWorkspace();
  if (!workspace) redirect("/tenants");
  return <FraudManagerDashboard capabilities={workspace.session.capabilities} />;
}
