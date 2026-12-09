import { redirect } from "next/navigation";
import { RulePackImportReview } from "@/components/rule-packs/import-review";
import { platformSession } from "@/lib/server/auth";

export default async function RulePackImportPage({ params }: { params: Promise<{ proposalId: string }> }) {
  const identity = await platformSession();
  if (!identity) redirect("/login");
  const { session } = identity;
  if (!session.capabilities?.includes("adaptation:read"))
    return (
      <p role="alert" className="p-6 text-sm text-slate-600">
        Reviewing a rule-pack import requires the adaptation:read permission.
      </p>
    );
  const { proposalId } = await params;
  return (
    <RulePackImportReview
      key={`${session.id}:${session.version}:${session.tenant_id}`}
      proposalId={proposalId}
      value={{ tenant: session.tenant_id, scope: `${session.id}:${session.version}`, capabilities: session.capabilities, actorId: session.user_id }}
    />
  );
}
