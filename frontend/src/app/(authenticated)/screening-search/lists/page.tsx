import { redirect } from "next/navigation";
import { PrivateScreeningLists } from "@/components/screening/private-lists";
import { currentWorkspace } from "@/lib/server/workspace";
export default async function PrivateListsPage() {
  const session = await currentWorkspace();
  if (!session) redirect("/tenants");
  return <PrivateScreeningLists key={`${session.session.tenant_id}:${session.session.user_id}`} />;
}
