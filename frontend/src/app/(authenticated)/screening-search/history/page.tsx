import { redirect } from "next/navigation";
import { ScreeningHistoryPage } from "@/components/screening/screening-history-page";
import { currentWorkspace } from "@/lib/server/workspace";

export default async function ScreeningHistoryRoute() {
  const session = await currentWorkspace();
  if (!session) redirect("/tenants");
  return <ScreeningHistoryPage scope={`${session.session.tenant_id}:${session.session.user_id}`} canReadPrivateLists />;
}

