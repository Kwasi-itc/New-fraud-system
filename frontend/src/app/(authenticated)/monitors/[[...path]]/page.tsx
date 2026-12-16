import { redirect } from "next/navigation";
import { currentWorkspace } from "@/lib/server/workspace";
import { MonitorsWorkspace } from "@/components/monitors/monitors-workspace";

export default async function MonitorsRoute({ params }: { params: Promise<{ path?: string[] }> }) {
  const identity = await currentWorkspace();
  if (!identity) redirect("/tenants");
  const { session } = identity;
  const { path = [] } = await params;
  return (
    <MonitorsWorkspace
      key={`${session.id}:${session.version}:${session.tenant_id}`}
      tenant={session.tenant_id}
      capabilities={session.capabilities}
      path={path}
    />
  );
}
