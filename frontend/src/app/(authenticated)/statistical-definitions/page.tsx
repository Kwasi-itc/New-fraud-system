import { redirect } from "next/navigation";
import { currentWorkspace } from "@/lib/server/workspace";
import { StatisticalDefinitionsWorkspace } from "@/components/statistical-definitions/statistical-definitions-workspace";

export default async function StatisticalDefinitionsRoute() {
  const identity = await currentWorkspace();
  if (!identity) redirect("/tenants");
  const { session } = identity;
  return (
    <StatisticalDefinitionsWorkspace
      key={`${session.id}:${session.version}:${session.tenant_id}`}
      tenant={session.tenant_id}
      capabilities={session.capabilities}
    />
  );
}
