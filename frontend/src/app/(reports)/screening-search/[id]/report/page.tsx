import { redirect, notFound } from "next/navigation";
import { currentWorkspace } from "@/lib/server/workspace";
import { ScreeningReport } from "@/components/screening/screening-report";

export default async function ScreeningReportPage({ params }: { params: Promise<{ id: string }> }) {
  const session = await currentWorkspace();
  if (!session) redirect("/tenants");
  const { id } = await params;
  if (!/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(id)) notFound();
  return <ScreeningReport id={id} scope={`${session.session.tenant_id}:${session.session.user_id}`} />;
}
