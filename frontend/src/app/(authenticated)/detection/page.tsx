import { redirect } from "next/navigation";
import DetectionWorkspace from "@/components/detection/detection-workspace";
import { currentWorkspace } from "@/lib/server/workspace";

export default async function DetectionPage() {
  const current = await currentWorkspace();
  if (!current) redirect("/tenants");
  const tenant = current.session.tenant_id;
  return <DetectionWorkspace tenant={tenant} session={`${current.session.id}:${current.session.version}`} />;
}
