import type { IdentityCapability } from "@/lib/identity-api";

export const capabilityAreas = [
  { id: "all", name: "All capabilities", prefixes: [] as string[] },
  { id: "cases", name: "Cases & inboxes", prefixes: ["cases", "inboxes", "reports"] },
  { id: "detection", name: "Detection", prefixes: ["scenarios", "decisions", "workflows", "adaptation", "training-exclusions", "anomaly-models", "monitors"] },
  { id: "data", name: "Data & ingestion", prefixes: ["models", "records", "ingest"] },
  { id: "screening", name: "Screening", prefixes: ["screening"] },
  { id: "sources", name: "Lists & sources", prefixes: ["lists", "sources", "private-lists", "source-notices"] },
  { id: "administration", name: "Account administration", prefixes: ["roles", "members", "invitations", "sessions", "audit", "clients"] },
  { id: "operations", name: "Operations", prefixes: ["executions", "metrics", "services"] },
];
export function capabilityArea(name: string) {
  return capabilityAreas.slice(1).find(area => area.prefixes.includes(name.split(":")[0])) ?? capabilityAreas[capabilityAreas.length - 1];
}
const subjects: Record<string, string> = { roles: "roles", members: "tenant members", invitations: "invitations", sessions: "application sessions", audit: "audit history", clients: "API clients", models: "the data model", records: "tenant records", ingest: "ingestion", scenarios: "scenarios", decisions: "decisions", workflows: "workflows", screening: "screening", inboxes: "inboxes", cases: "cases", reports: "reports", lists: "lists", sources: "sources", executions: "executions", metrics: "metrics", services: "service information", "private-lists": "private lists", "source-notices": "source notices" };
const actions: Record<string, string> = { read: "View", write: "Create and update", manage: "Manage", publish: "Publish", export: "Export", search: "Search", review: "Review", assign: "Assign", import: "Import", approve: "Approve", admin: "Administer" };
const titles: Record<string, string> = { "roles:manage": "Create and manage roles", "clients:approve-sensitive": "Approve sensitive client scopes", "models:index-write": "Manage data model indexes", "ingest:write": "Ingest tenant records", "decisions:evaluate": "Request decision evaluations", "cases:access-all": "Access all tenant cases", "cases:read": "View permitted cases", "cases:review": "Review case evidence", "inboxes:read": "View permitted inboxes", "training-exclusions:read": "View training exclusions", "training-exclusions:write": "Manage training exclusions", "anomaly-models:read": "View anomaly models, feature sets and approval requests", "anomaly-models:write": "Author anomaly feature sets, aliases and training settings", "anomaly-models:approve": "Approve, reject and roll back anomaly models", "monitors:read": "View monitors", "monitors:write": "Manage monitors" };
export function capabilityTitle(capability: Pick<IdentityCapability, "name">) {
  if(capability.name==="adaptation:read")return "View AI Assist findings and exported transaction evidence";
  if(capability.name==="adaptation:review")return "Reject AI Assist proposals and request revisions";
  if(capability.name==="adaptation:approve")return "Approve AI Assist proposals into scenario drafts";
  if (titles[capability.name]) return titles[capability.name];
  const [subject, action] = capability.name.split(":");
  return subjects[subject] && actions[action] ? `${actions[action]} ${subjects[subject]}` : capability.name;
}
