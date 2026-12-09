import { platformSession } from "@/lib/server/auth";
import { MonitorsWorkspace } from "@/components/monitors/monitors-workspace";

export default async function MonitorsRoute({ params }: { params: Promise<{ path?: string[] }> }) {
  const identity = await platformSession();
  // The engine enforces every capability again; this only avoids showing a
  // workspace the session cannot read.
  if (!identity?.session.capabilities?.includes("monitors:read"))
    return (
      <p role="alert" className="p-6 text-sm text-slate-600">
        You do not have permission to view monitors.
      </p>
    );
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
