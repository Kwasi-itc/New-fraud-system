import { redirect } from "next/navigation";
import { RulePackWorkspace } from "@/components/rule-packs/workspace";
import { platformSession } from "@/lib/server/auth";

export default async function RulePacksPage() {
  const identity = await platformSession();
  if (!identity) redirect("/login");
  const { session } = identity;
  if (!session.capabilities?.includes("scenarios:read"))
    return (
      <p role="alert" className="p-6 text-sm text-slate-600">
        You do not have permission to view starter rule packs.
      </p>
    );
  return (
    <RulePackWorkspace
      key={`${session.id}:${session.version}:${session.tenant_id}`}
      value={{ tenant: session.tenant_id, scope: `${session.id}:${session.version}`, capabilities: session.capabilities, actorId: session.user_id }}
    />
  );
}
