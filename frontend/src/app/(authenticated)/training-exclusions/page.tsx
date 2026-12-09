import { platformSession } from "@/lib/server/auth";
import { TrainingExclusionsWorkspace } from "@/components/training-exclusions/training-exclusions-workspace";

export default async function TrainingExclusionsRoute() {
  const identity = await platformSession();
  // The engine enforces every capability again; this only avoids showing a
  // workspace the session cannot read.
  if (!identity?.session.capabilities?.includes("training-exclusions:read"))
    return (
      <p role="alert" className="p-6 text-sm text-slate-600">
        You do not have permission to view training exclusions.
      </p>
    );
  const { session } = identity;
  return (
    <TrainingExclusionsWorkspace
      key={`${session.id}:${session.version}:${session.tenant_id}`}
      tenant={session.tenant_id}
      capabilities={session.capabilities}
    />
  );
}
