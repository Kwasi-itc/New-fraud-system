/**
 * Which top-level workspace areas a session's capabilities can open, and where
 * a signed-in user lands. The services enforce every capability again; this
 * only keeps the browser from opening areas whose first reads would be refused.
 */

export type WorkspaceArea = {
  href: string;
  label: string;
  description: string;
};

/** The dashboard's sections and the capability each one reads with. */
export function dashboardAccess(capabilities: readonly string[]) {
  return {
    scenarios: capabilities.includes("scenarios:read"),
    writeScenarios: capabilities.includes("scenarios:write"),
    dataModel: capabilities.includes("models:read"),
    decisions: capabilities.includes("decisions:read"),
    lists: capabilities.includes("lists:read"),
  };
}

export type DashboardAccess = ReturnType<typeof dashboardAccess>;

/** True when at least one dashboard section can be read. */
export function canViewDashboard(capabilities: readonly string[]) {
  const access = dashboardAccess(capabilities);
  return access.scenarios || access.dataModel || access.decisions;
}

/** The case queue's first reads (case session, inboxes, tags, queue) need both. */
export function canOpenCases(capabilities: readonly string[]) {
  return capabilities.includes("cases:read") && capabilities.includes("inboxes:read");
}

/** Manual screening's first read (provider capabilities) and its history need screening:search. */
export function canOpenScreening(capabilities: readonly string[]) {
  return capabilities.includes("screening:search");
}

const areas: { area: WorkspaceArea; allowed: (capabilities: readonly string[]) => boolean }[] = [
  {
    area: { href: "/dashboard", label: "Dashboard", description: "Protection status and decision outcomes." },
    allowed: canViewDashboard,
  },
  {
    area: { href: "/cases", label: "Cases", description: "Your case inbox and investigations." },
    allowed: canOpenCases,
  },
  {
    area: { href: "/screening-search", label: "Screening", description: "Screen people and organisations against watchlists." },
    allowed: canOpenScreening,
  },
  {
    area: { href: "/monitors", label: "Monitors", description: "Monitor signals and their evidence." },
    allowed: (capabilities) => capabilities.includes("monitors:read"),
  },
  {
    area: { href: "/models", label: "Models", description: "Anomaly models and approval requests." },
    allowed: (capabilities) => capabilities.includes("anomaly-models:read"),
  },
  {
    area: { href: "/ai-assist", label: "AI Assist", description: "Adaptation runs and proposals." },
    allowed: (capabilities) => capabilities.includes("adaptation:read"),
  },
  {
    area: { href: "/training-exclusions", label: "Training exclusions", description: "Records kept out of model training." },
    allowed: (capabilities) => capabilities.includes("training-exclusions:read"),
  },
  {
    area: { href: "/statistical-definitions", label: "Statistical definitions", description: "Profiles and rollups used by rules." },
    allowed: (capabilities) => capabilities.includes("records:read"),
  },
];

const accountArea: WorkspaceArea = { href: "/my-account", label: "My Account", description: "Your profile and sign-in settings." };

/** The areas this session can open, in landing priority order; My Account is always last. */
export function workspaceAreas(capabilities: readonly string[]): WorkspaceArea[] {
  return [...areas.filter((item) => item.allowed(capabilities)).map((item) => item.area), accountArea];
}

/** Where a signed-in user lands: the first area their role can open. */
export function landingPath(capabilities: readonly string[]) {
  return workspaceAreas(capabilities)[0].href;
}
