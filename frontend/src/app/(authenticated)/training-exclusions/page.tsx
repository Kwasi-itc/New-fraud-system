import { redirect } from "next/navigation";
import { currentWorkspace } from "@/lib/server/workspace";
import { TrainingExclusionsWorkspace } from "@/components/training-exclusions/training-exclusions-workspace";

export default async function TrainingExclusionsRoute() {
  const identity = await currentWorkspace();
  if (!identity) redirect("/tenants");
  const { session } = identity;
  return (
    <TrainingExclusionsWorkspace
      key={`${session.id}:${session.version}:${session.tenant_id}`}
      tenant={session.tenant_id}
      capabilities={session.capabilities}
    />
  );
}
