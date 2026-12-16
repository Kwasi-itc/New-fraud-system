import "server-only";
import { cookies } from "next/headers";

export const privateHeaders = { "Cache-Control": "private, no-store" };
export const workspaceCookie = "fraud_workspace";
export const profileCookie = "fraud_case_profile";
export const tenantPattern = /^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$/i;
export type Tenant = { id: string; name: string; status: string };

// Existing feature components take operation names to decide which controls
// to render. Every application operation is available in an open workspace.
const operations = [
  "adaptation:read",
  "adaptation:run",
  "adaptation:review",
  "adaptation:approve",
  "training-exclusions:read",
  "training-exclusions:write",
  "anomaly-models:read",
  "anomaly-models:write",
  "anomaly-models:approve",
  "monitors:read",
  "monitors:write",
  "models:read",
  "models:write",
  "models:publish",
  "records:read",
  "records:export",
  "ingest:write",
  "ingest:read",
  "scenarios:read",
  "scenarios:write",
  "scenarios:publish",
  "decisions:evaluate",
  "decisions:read",
  "workflows:read",
  "workflows:write",
  "screening:read",
  "screening:write",
  "screening:review",
  "screening:admin",
  "screening:search",
  "inboxes:read",
  "inboxes:manage",
  "cases:read",
  "cases:write",
  "cases:review",
  "cases:assign",
  "cases:access-all",
  "reports:read",
  "reports:write",
  "reports:export",
  "lists:read",
  "lists:write",
  "sources:read",
  "sources:manage",
  "executions:read",
  "executions:manage",
  "metrics:read",
  "services:read",
  "private-lists:read",
  "private-lists:import",
  "private-lists:approve",
  "source-notices:read",
  "models:index-write",
];

export async function listTenants(): Promise<Tenant[]> {
  const base = process.env.DATA_MODEL_SERVICE_URL;
  if (!base) throw new Error("Data Model service is not configured.");
  const response = await fetch(`${base.replace(/\/$/, "")}/v1/tenants`, {
    cache: "no-store", redirect: "error", signal: AbortSignal.timeout(10000),
  });
  if (!response.ok) throw new Error("Could not load tenants.");
  const { tenants } = await response.json();
  if (!Array.isArray(tenants)) throw new Error("Invalid tenant list.");
  // Both the directory and the switcher expose only these display fields.
  return tenants.map(({ id, name, status }: Tenant) => ({ id, name, status }));
}

// The selection is a display preference. No login or server-side session.
export async function currentWorkspace() {
  const jar = await cookies();
  const value = jar.get(workspaceCookie)?.value;
  if (!value) return null;
  let selection: Tenant;
  try {
    selection = JSON.parse(Buffer.from(value, "base64url").toString("utf8"));
  } catch { return null; }
  if (!selection || !tenantPattern.test(selection.id) || typeof selection.name !== "string") return null;
  const raw = jar.get(profileCookie)?.value;
  const caseProfile = raw?.startsWith(`${selection.id}.`) ? raw.slice(37) : undefined;
  return {
    session: { id: selection.id, tenant_id: selection.id, name: selection.name,
      user_id: "workspace", capabilities: operations, version: 1 },
    caseProfile,
  };
}
