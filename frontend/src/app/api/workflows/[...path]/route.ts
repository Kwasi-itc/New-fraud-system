import { platformSession, privateHeaders } from "@/lib/server/auth";

type Context = { params: Promise<{ path: string[] }> };
const uuid = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
/**
 * The decision engine's workflow-authoring body cap (327,680 bytes: the largest
 * valid rule measured 252,798 bytes plus about 25% for formatting). The proxy
 * enforces the same limit so a rule the engine accepts is never refused here,
 * and answers in the engine's error shape.
 */
const WORKFLOW_BODY_LIMIT_BYTES = 327_680;
function failure(status: number, error: string, code?: string, details?: Record<string, unknown>) {
  return Response.json({ error, ...(code ? { code } : {}), ...(details ? { details } : {}) }, { status, headers: privateHeaders });
}
const tooLarge = () => failure(413, "Workflow configuration is too large.", "workflow_body_too_large", { limit_bytes: WORKFLOW_BODY_LIMIT_BYTES });
async function proxy(request: Request, context: Context) {
  try {
    if (request.method !== "GET") {
      const origin = process.env.APP_ORIGIN;
      if (!origin) return failure(503, "Application origin is not configured.");
      if (request.headers.get("origin") !== new URL(origin).origin) return failure(403, "Invalid request origin.");
    }
    const identity = await platformSession();
    if (!identity) return failure(401, "Sign in required.");
    const { session } = identity;
    const canEdit = session.capabilities.includes("workflows:write");
    if (!session.capabilities.includes("workflows:read")) return failure(403,"Access required.");
    if (request.method !== "GET" && !canEdit) return failure(403, "Workflow editing permission is required.");
    const { path } = await context.params;
    if (path[0] !== "scenarios" || !uuid.test(path[1] ?? "") ||
      (request.method === "GET" ? path.length !== 2 : path.length !== 4 || path[2] !== "rules" || !uuid.test(path[3]))) return failure(400, "Invalid workflow path.");
    const base = process.env.DECISION_ENGINE_SERVICE_URL;
    if (!base) return failure(503, "Workflow authoring is not configured.");
    let body: Uint8Array<ArrayBuffer> | undefined;
    if (request.method !== "GET") {
      const declared = Number(request.headers.get("content-length") ?? "");
      if (Number.isFinite(declared) && declared > WORKFLOW_BODY_LIMIT_BYTES) return tooLarge();
      const chunks: Uint8Array[] = []; let length = 0;
      const reader = request.body?.getReader();
      if (reader) for (;;) {
        const { value, done } = await reader.read(); if (done) break;
        length += value.byteLength;
        if (length > WORKFLOW_BODY_LIMIT_BYTES) { await reader.cancel(); return tooLarge(); }
        chunks.push(value);
      }
      body = new Uint8Array(Buffer.concat(chunks));
    }
    const response = await fetch(`${base.replace(/\/$/, "")}/internal/workflow-authoring/tenants/${encodeURIComponent(session.tenant_id)}/${path.join("/")}`, {
      method: request.method, body,
      headers: { Authorization: `Bearer ${identity.access_token}`, "Content-Type": "application/json" },
      cache: "no-store", redirect: "manual", signal: AbortSignal.timeout(15000),
    });
    if (response.status >= 300 && response.status < 400) return failure(502, "Unexpected service redirect.");
    const data = await response.json();
    return Response.json(response.ok && request.method === "GET" ? { ...data, tenant_id: session.tenant_id, user_id: session.user_id, can_edit: canEdit } : data, { status: response.status, headers: privateHeaders });
  } catch { return failure(503, "Workflow service is unavailable. Refresh before retrying."); }
}
export const GET = proxy;
export const PUT = proxy;
export const DELETE = proxy;
