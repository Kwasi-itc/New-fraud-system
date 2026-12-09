import { platformSession } from "@/lib/server/auth";
import { AiAssistWorkspace } from "@/components/ai-assist/workspace";
import { redirect } from "next/navigation";

export default async function AiAssistRoute({
  params,
  searchParams,
}: {
  params: Promise<{ path?: string[] }>;
  searchParams: Promise<Record<string, string | string[] | undefined>>;
}) {
  const identity = await platformSession();
  if (!identity?.session.capabilities?.includes("adaptation:read"))
    return (
      <p role="alert" className="p-6 text-sm text-slate-600">
        You do not have permission to view AI Assist.
      </p>
    );
  const { session } = identity;
  const { path = [] } = await params;
  const search = await searchParams;
  if (
    path[0] === "observations" &&
    search.from === undefined &&
    search.period !== "all"
  ) {
    const query = new URLSearchParams();
    for (const [key, value] of Object.entries(search)) {
      if (typeof value === "string") query.set(key, value);
      else if (Array.isArray(value)) value.forEach((v) => query.append(key, v));
    }
    const start = new Date();
    start.setUTCDate(start.getUTCDate() - 7);
    start.setUTCHours(0, 0, 0, 0);
    query.set("from", start.toISOString());
    query.delete("cursor");
    redirect(`/ai-assist/observations?${query}`);
  }
  return (
    <AiAssistWorkspace
      key={`${session.id}:${session.version}:${session.tenant_id}`}
      tenant={session.tenant_id}
      scope={`${session.id}:${session.version}`}
      capabilities={session.capabilities}
      actorId={session.user_id}
      path={path}
    />
  );
}
