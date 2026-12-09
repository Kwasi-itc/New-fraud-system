import { platformSession } from "@/lib/server/auth";
import { StatisticalDefinitionsWorkspace } from "@/components/statistical-definitions/statistical-definitions-workspace";

export default async function StatisticalDefinitionsRoute() {
  const identity = await platformSession();
  // Ingestion enforces every capability again (records:read to list,
  // ingest:write to create and disable); this only avoids showing a
  // workspace the session cannot read.
  if (!identity?.session.capabilities?.includes("records:read"))
    return (
      <p role="alert" className="p-6 text-sm text-slate-600">
        You do not have permission to view statistical definitions.
      </p>
    );
  const { session } = identity;
  return (
    <StatisticalDefinitionsWorkspace
      key={`${session.id}:${session.version}:${session.tenant_id}`}
      tenant={session.tenant_id}
      capabilities={session.capabilities}
    />
  );
}
