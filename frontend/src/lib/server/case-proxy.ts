import "server-only";
import { currentWorkspace } from "./workspace";

export const privateHeaders = { "Cache-Control": "private, no-store" };
export function failure(message: string, status: number) {
  return Response.json({ error: message }, { status, headers: privateHeaders });
}

export async function caseTenant() {
  return (await currentWorkspace())?.session.tenant_id;
}

export async function caseFetch(path: string, init: RequestInit = {}, contentType = "application/json") {
  const workspace = await currentWorkspace();
  if (!workspace) return failure("Select a tenant.", 400);
  const base = process.env.CASE_MANAGER_SERVICE_URL;
  if (!base) return failure("Case management is not configured.", 503);
  try {
    return await fetch(`${base.replace(/\/$/, "")}/v1/${path}`, {
      ...init, headers: { "Content-Type": contentType, "X-Tenant-ID": workspace.session.tenant_id,
        ...(workspace.caseProfile && ((init.method ?? "GET") !== "GET" || path.endsWith("/case-session")) ? { "X-Case-Profile": workspace.caseProfile } : {}) },
      cache: "no-store", redirect: "manual", signal: AbortSignal.timeout(15000),
    });
  } catch { return failure("Case service is unavailable. Please try again.", 503); }
}

export async function relay(response: Response) {
  if (response.status >= 300 && response.status < 400) return failure("Unexpected service redirect.", 502);
  return new Response(response.status === 204 ? null : await response.text(), {
    status: response.status, headers: { ...privateHeaders, "Content-Type": "application/json" },
  });
}
