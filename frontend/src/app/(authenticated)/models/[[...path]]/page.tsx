import { platformSession } from "@/lib/server/auth";
import { ModelsWorkspace } from "@/components/models/models-workspace";

export default async function ModelsRoute({ params }: { params: Promise<{ path?: string[] }> }) {
  const identity = await platformSession();
  // The engine enforces every capability again; this only avoids showing a
  // workspace the session cannot read.
  if (!identity?.session.capabilities?.includes("anomaly-models:read"))
    return (
      <p role="alert" className="p-6 text-sm text-slate-600">
        You do not have permission to view anomaly models.
      </p>
    );
  const { session } = identity;
  const { path = [] } = await params;
  return (
    <ModelsWorkspace
      key={`${session.id}:${session.version}:${session.tenant_id}`}
      tenant={session.tenant_id}
      capabilities={session.capabilities}
      path={path}
    />
  );
}
