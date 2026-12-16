import { redirect } from "next/navigation";
import { RulePackImportReview } from "@/components/rule-packs/import-review";
import { currentWorkspace } from "@/lib/server/workspace";

export default async function RulePackImportPage({ params }: { params: Promise<{ proposalId: string }> }) {
  const identity = await currentWorkspace();
  if (!identity) redirect("/tenants");
  const { session } = identity;
  const { proposalId } = await params;
  return (
    <RulePackImportReview
      key={`${session.id}:${session.version}:${session.tenant_id}`}
      proposalId={proposalId}
      value={{ tenant: session.tenant_id, scope: `${session.id}:${session.version}`, capabilities: session.capabilities, actorId: session.user_id }}
    />
  );
}
