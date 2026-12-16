import { redirect } from "next/navigation";
import { RulePackWorkspace } from "@/components/rule-packs/workspace";
import { currentWorkspace } from "@/lib/server/workspace";

export default async function RulePacksPage() {
  const identity = await currentWorkspace();
  if (!identity) redirect("/tenants");
  const { session } = identity;
  return (
    <RulePackWorkspace
      key={`${session.id}:${session.version}:${session.tenant_id}`}
      value={{ tenant: session.tenant_id, scope: `${session.id}:${session.version}`, capabilities: session.capabilities, actorId: session.user_id }}
    />
  );
}
