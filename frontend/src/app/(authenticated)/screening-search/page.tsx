import { redirect } from "next/navigation";
import { ManualScreening } from "@/components/screening/manual-screening";
import { currentWorkspace } from "@/lib/server/workspace";

export default async function ScreeningSearchPage() {
  const session = await currentWorkspace();
  if (!session) redirect("/tenants");
  return <ManualScreening scope={`${session.session.tenant_id}:${session.session.user_id}`} canReadPrivateLists />;
}
