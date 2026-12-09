"use client";

import { useWorkspaceTenant } from "@/components/workspace-session";

import Link from "next/link";
import { useEffect, useMemo } from "react";
import { useQueries, useQuery } from "@tanstack/react-query";
import {
  ArrowRight,
  Check,
  Database,
  FileWarning,
  List,
  Package,
  Radio,
  Route,
  Scale,
  ShieldCheck,
} from "lucide-react";

import { Button } from "@/components/ui/button";
import { Card, CardContent } from "@/components/ui/card";
import { useAssembledDataModelQuery } from "@/lib/data-model-query";
import { DecisionEngineApiError, decisionEngineApi, type Scenario } from "@/lib/decision-engine-api";
import {
  markFraudManagerOnboardingCompleted,
  useFraudManagerOnboardingCompleted,
} from "@/lib/fraud-manager-onboarding";
import { useTenantFeatures } from "@/lib/rule-catalogue-query";
import { cn } from "@/lib/utils";
import {
  canOpenCases,
  dashboardAccess,
  type DashboardAccess,
  type WorkspaceArea,
} from "@/lib/workspace-areas";
import { LiveOperations, type LiveDashboardAccess } from "./live-operations";

const scenarioQueryKey = (tenantId: string) =>
  ["decision-engine", "scenarios", tenantId] as const;

function formatCount(value: number) {
  return new Intl.NumberFormat("en-US").format(value);
}

function DashboardSkeleton() {
  return (
    <div className="space-y-5" aria-label="Loading dashboard">
      <div className="h-24 animate-pulse rounded-2xl bg-slate-100" />
      <div className="grid gap-4 md:grid-cols-3">
        {[0, 1, 2].map((item) => (
          <div key={item} className="h-36 animate-pulse rounded-2xl bg-slate-100" />
        ))}
      </div>
      <div className="h-72 animate-pulse rounded-2xl bg-slate-100" />
    </div>
  );
}

const machineCode = /^[a-z][a-z0-9]*(?:[_.-][a-z0-9]+)+$/;

/**
 * Plain wording for a failed dashboard read. Services answer some failures
 * with a machine code (for example `insufficient_permissions`); those are never
 * shown as they are.
 */
export function dashboardErrorMessage(error: unknown, fallback: string) {
  const status = error instanceof DecisionEngineApiError ? error.status : undefined;
  const message = error instanceof Error ? error.message.trim() : "";
  const code = machineCode.test(message);
  if (status === 401 || (code && /unauthori[sz]ed|session/i.test(message))) {
    return "Your session has ended. Sign in again to continue.";
  }
  if (status === 403 || (code && /permission|forbidden/i.test(message))) {
    return "Your role doesn't include this information.";
  }
  if (!message || code || /^Request failed with status \d+$/.test(message)) return fallback;
  return message;
}

function DashboardError({ message }: { message: string }) {
  return (
    <Card className="rounded-2xl border border-rose-200 bg-rose-50 shadow-none">
      <CardContent className="flex items-start gap-3 p-5">
        <FileWarning className="mt-0.5 size-5 shrink-0 text-rose-600" />
        <div>
          <h2 className="font-semibold text-rose-900">Dashboard data is unavailable</h2>
          <p className="mt-1 text-sm leading-6 text-rose-700">{message}</p>
        </div>
      </CardContent>
    </Card>
  );
}

function GettingStartedChecklist({
  hasDataModel,
  scenarios,
  hasRule,
  rulesAreLoading,
  scenarioWithRuleId,
  canWriteScenarios,
}: {
  hasDataModel: boolean;
  scenarios: Scenario[];
  hasRule: boolean;
  rulesAreLoading: boolean;
  scenarioWithRuleId?: string;
  canWriteScenarios: boolean;
}) {
  const scenario =
    scenarios.find((item) => item.id === scenarioWithRuleId) ?? scenarios[0];
  const completedCount = [hasDataModel, scenarios.length > 0, hasRule, false].filter(Boolean)
    .length;
  const progress = Math.round((completedCount / 4) * 100);
  const ruleHref = scenario ? `/detection/${scenario.id}/edit?tab=Rules` : "/detection";

  const steps = [
    {
      title: "Create your data model",
      description: "Define the events and entities your fraud rules can evaluate.",
      complete: hasDataModel,
      href: "/your-data",
      action: hasDataModel ? "View data model" : "Create data model",
      icon: Database,
    },
    {
      title: "Create a scenario",
      description: "Choose the event that starts evaluation for a specific fraud risk.",
      complete: scenarios.length > 0,
      href: "/detection?action=new-scenario",
      action: scenarios.length > 0 ? "View scenarios" : "Create scenario",
      icon: Route,
    },
    {
      title: "Add your first rule",
      description: "Describe the behavior to detect and the score it contributes.",
      complete: hasRule,
      pending: rulesAreLoading,
      href: ruleHref,
      action: hasRule ? "Review rules" : "Add a rule",
      icon: ShieldCheck,
    },
    {
      title: "Publish your protection",
      description: "Publish a scenario version to make all of its rules live.",
      complete: false,
      href: scenario ? `/detection/${scenario.id}/edit` : "/detection",
      action: "Review and publish",
      icon: Radio,
    },
  ];

  return (
    <div className="space-y-6">
      <section className="overflow-hidden rounded-[14px] border border-slate-200 bg-white text-slate-900">
        <div className="grid gap-8 px-6 py-8 lg:grid-cols-[1fr_340px] lg:px-10 lg:py-10">
          <div>
            <p className="text-xs font-semibold uppercase tracking-[0.09em] text-slate-500">
              Fraud manager setup
            </p>
            <h1 className="mt-3 max-w-2xl text-3xl font-semibold tracking-tight sm:text-4xl">
              Build and publish your first fraud protection
            </h1>
            <p className="mt-4 max-w-2xl text-sm leading-7 text-slate-600 sm:text-base">
              Complete the configuration steps below. No transactions or decision requests are
              required to finish setup.
            </p>
          </div>
          <div className="self-end rounded-xl border border-slate-200 bg-slate-50 p-5">
            <div className="flex items-end justify-between gap-4">
              <div>
                <p className="text-sm text-slate-500">Setup progress</p>
                <p className="mt-1 text-2xl font-semibold">{completedCount} of 4 complete</p>
              </div>
              <span className="text-2xl font-semibold text-[#1f4f96]">{progress}%</span>
            </div>
            <div
              className="mt-4 h-2 overflow-hidden rounded-full bg-slate-200"
              role="progressbar"
              aria-label="Fraud manager setup progress"
              aria-valuemin={0}
              aria-valuemax={4}
              aria-valuenow={completedCount}
            >
              <div
                className="h-full rounded-full bg-[#1f4f96] transition-[width] duration-500"
                style={{ width: `${progress}%` }}
              />
            </div>
          </div>
        </div>
      </section>

      <Card className="rounded-2xl border border-slate-200 shadow-none">
        <CardContent className="p-0">
          <div className="border-b border-slate-200 px-5 py-4 sm:px-6">
            <h2 className="text-lg font-semibold text-slate-950">Getting started</h2>
            <p className="mt-1 text-sm text-slate-600">
              Your progress is based on saved workspace configuration.
            </p>
          </div>
          {canWriteScenarios ? <StarterRulePackShortcut /> : null}
          <div className="divide-y divide-slate-100">
            {steps.map((step, index) => {
              const Icon = step.icon;
              const isAvailable = index === 0 || steps.slice(0, index).every((item) => item.complete);

              return (
                <div
                  key={step.title}
                  className={cn(
                    "flex flex-col gap-4 px-5 py-5 sm:flex-row sm:items-center sm:px-6",
                    !isAvailable && "bg-slate-50/70"
                  )}
                >
                  <div
                    className={cn(
                      "flex size-11 shrink-0 items-center justify-center rounded-2xl border",
                      step.complete
                        ? "border-emerald-200 bg-emerald-50 text-emerald-600"
                        : isAvailable
                          ? "border-blue-200 bg-blue-50 text-[#1f4f96]"
                          : "border-slate-200 bg-white text-slate-400"
                    )}
                  >
                    {step.complete ? <Check className="size-5" /> : <Icon className="size-5" />}
                  </div>
                  <div className="min-w-0 flex-1">
                    <div className="flex flex-wrap items-center gap-2">
                      <h3 className="font-semibold text-slate-950">{step.title}</h3>
                      <span
                        className={cn(
                          "rounded-full px-2.5 py-1 text-[11px] font-semibold uppercase tracking-wide",
                          step.complete
                            ? "bg-emerald-100 text-emerald-700"
                            : step.pending
                              ? "bg-slate-100 text-slate-500"
                            : isAvailable
                              ? "bg-blue-50 text-[#1f4f96]"
                              : "bg-slate-100 text-slate-500"
                        )}
                      >
                        {step.complete
                          ? "Complete"
                          : step.pending
                            ? "Checking"
                            : isAvailable
                              ? "Next step"
                              : "Locked"}
                      </span>
                    </div>
                    <p className="mt-1 text-sm leading-6 text-slate-600">{step.description}</p>
                  </div>
                  {isAvailable && !step.pending ? (
                    <Button
                      asChild
                      variant={step.complete ? "outline" : "accent"}
                      size="sm"
                      className="self-start rounded-xl shadow-none sm:self-auto"
                    >
                      <Link href={step.href}>
                        {step.action}
                        <ArrowRight className="size-4" />
                      </Link>
                    </Button>
                  ) : (
                    <Button
                      variant={step.complete ? "outline" : "accent"}
                      size="sm"
                      className="self-start rounded-xl shadow-none sm:self-auto"
                      disabled
                    >
                      {step.action}
                      <ArrowRight className="size-4" />
                    </Button>
                  )}
                </div>
              );
            })}
          </div>
        </CardContent>
      </Card>
    </div>
  );
}

/**
 * An optional shortcut in the setup checklist for roles that can write
 * scenarios: a starter rule pack creates a draft scenario with rules. It is
 * not a step of its own, so it does not change the progress count; the steps
 * below complete as the pack's scenario and rules are saved and published.
 */
function StarterRulePackShortcut() {
  return (
    <div className="flex flex-col gap-4 border-b border-slate-100 bg-blue-50/40 px-5 py-5 sm:flex-row sm:items-center sm:px-6">
      <div className="flex size-11 shrink-0 items-center justify-center rounded-2xl border border-blue-200 bg-blue-50 text-[#1f4f96]">
        <Package className="size-5" aria-hidden />
      </div>
      <div className="min-w-0 flex-1">
        <div className="flex flex-wrap items-center gap-2">
          <h3 className="font-semibold text-slate-950">Start from a starter rule pack</h3>
          <span className="rounded-full bg-slate-100 px-2.5 py-1 text-[11px] font-semibold uppercase tracking-wide text-slate-600">
            Optional
          </span>
        </div>
        <p className="mt-1 text-sm leading-6 text-slate-600">
          Begin with a reviewed set of rules for a common fraud risk, then adapt it to your data.
        </p>
      </div>
      <Button asChild variant="outline" size="sm" className="self-start rounded-xl shadow-none sm:self-auto">
        <Link href="/detection/rule-packs">
          Browse rule packs
          <ArrowRight className="size-4" />
        </Link>
      </Button>
    </div>
  );
}

/** Shown instead of the dashboard to a role that can read none of its sections. */
export function DashboardUnavailableForRole({ areas }: { areas: WorkspaceArea[] }) {
  return (
    <div className="mx-auto max-w-2xl space-y-5">
      <section>
        <h1 className="text-2xl font-semibold tracking-tight text-slate-950">
          Your role doesn&apos;t include the dashboard
        </h1>
        <p className="mt-2 text-sm leading-6 text-slate-600">
          The dashboard summarises scenarios, the data model and decisions. You can open these
          areas instead:
        </p>
      </section>
      <ul aria-label="Areas you can open" className="space-y-3">
        {areas.map((area) => (
          <li key={area.href}>
            <Link
              href={area.href}
              className="flex items-center gap-4 rounded-2xl border border-slate-200 bg-white p-4 transition hover:border-blue-200 hover:bg-blue-50/40"
            >
              <span className="min-w-0 flex-1">
                <span className="block font-semibold text-slate-950">{area.label}</span>
                <span className="mt-1 block text-xs leading-5 text-slate-500">{area.description}</span>
              </span>
              <ArrowRight className="size-4 shrink-0 text-slate-400" />
            </Link>
          </li>
        ))}
      </ul>
    </div>
  );
}

function OperationsDashboard({
  scenarios,
  access,
  live,
}: {
  scenarios: Scenario[];
  access: DashboardAccess;
  live: LiveDashboardAccess;
}) {
  const liveScenarios = scenarios.filter((scenario) => Boolean(scenario.live_iteration_id)).length;

  return (
    <div className="space-y-6">
      <section className="flex flex-col gap-4 sm:flex-row sm:items-end sm:justify-between">
        <div>
          <p className="text-sm font-semibold uppercase tracking-[0.14em] text-[#1f4f96]">
            Fraud operations
          </p>
          <h1 className="mt-2 text-3xl font-semibold tracking-tight text-slate-950">
            Dashboard
          </h1>
          <p className="mt-2 text-sm leading-6 text-slate-600">
            Monitor your live protection and the outcomes produced by your scenarios.
          </p>
        </div>
        {access.scenarios && access.writeScenarios ? (
          <Button asChild variant="accent" className="self-start rounded-xl shadow-none sm:self-auto">
            <Link href="/detection?action=new-scenario">
              Create scenario
              <ArrowRight className="size-4" />
            </Link>
          </Button>
        ) : null}
      </section>

      {access.scenarios ? (
        <section className="grid gap-4 md:grid-cols-2" aria-label="Scenarios">
          {[
            {
              label: "Total scenarios",
              value: scenarios.length,
              description: "All draft and published scenarios",
              icon: Route,
            },
            {
              label: "Live scenarios",
              value: liveScenarios,
              description: "Scenario versions currently protecting events",
              icon: Radio,
            },
          ].map((item) => {
            const Icon = item.icon;
            return (
              <Link key={item.label} href="/detection" className="group block">
                <Card className="h-full rounded-2xl border border-slate-200 shadow-none transition group-hover:border-blue-200 group-hover:bg-blue-50/30">
                  <CardContent className="p-5">
                    <div className="flex items-start justify-between gap-4">
                      <div>
                        <p className="text-sm font-medium text-slate-600">{item.label}</p>
                        <p className="mt-3 text-3xl font-semibold tracking-tight text-slate-950">
                          {formatCount(item.value)}
                        </p>
                      </div>
                      <span className="flex size-10 items-center justify-center rounded-2xl bg-blue-50 text-[#1f4f96]">
                        <Icon className="size-5" />
                      </span>
                    </div>
                    <p className="mt-4 text-sm leading-6 text-slate-500">{item.description}</p>
                  </CardContent>
                </Card>
              </Link>
            );
          })}
        </section>
      ) : null}

      <LiveOperations access={live} />

      <section className="grid gap-4 md:grid-cols-3">
        {[
          {
            title: "Manage scenarios",
            description: "Create drafts, edit rules, and publish new versions.",
            href: "/detection",
            icon: Route,
            visible: access.scenarios,
          },
          {
            title: "Manage lists",
            description: "Maintain reusable watchlists, allowlists, and IP lists.",
            href: "/detection?tab=Lists",
            icon: List,
            visible: access.lists,
          },
          {
            title: "Review decisions",
            description: "Inspect outcomes, scores, and the rules that were triggered.",
            href: "/detection?tab=Decisions",
            icon: Scale,
            visible: access.decisions,
          },
        ].filter((item) => item.visible).map((item) => {
          const Icon = item.icon;
          return (
            <Link
              key={item.title}
              href={item.href}
              className="flex items-center gap-4 rounded-2xl border border-slate-200 bg-white p-4 transition hover:border-blue-200 hover:bg-blue-50/40"
            >
              <span className="flex size-10 shrink-0 items-center justify-center rounded-2xl bg-slate-100 text-slate-700">
                <Icon className="size-5" />
              </span>
              <span className="min-w-0 flex-1">
                <span className="block font-semibold text-slate-950">{item.title}</span>
                <span className="mt-1 block text-xs leading-5 text-slate-500">{item.description}</span>
              </span>
              <ArrowRight className="size-4 shrink-0 text-slate-400" />
            </Link>
          );
        })}
      </section>
    </div>
  );
}

export function FraudManagerDashboard({ capabilities }: { capabilities: readonly string[] }) {
  const tenantId = useWorkspaceTenant();
  const access = useMemo(() => dashboardAccess(capabilities), [capabilities]);
  // Monitors can be switched off per tenant; the tenant features read needs
  // scenarios:read, and without it the monitor section is shown and its read
  // answers for itself (as the navigation does).
  const canReadMonitors = capabilities.includes("monitors:read");
  const { features, isPending: featuresPending } = useTenantFeatures(canReadMonitors && access.scenarios);
  const live = useMemo<LiveDashboardAccess>(
    () => ({
      decisions: access.decisions,
      monitors: canReadMonitors && !featuresPending && features?.monitors !== false,
      cases: capabilities.includes("cases:read"),
      openCaseQueue: canOpenCases(capabilities),
    }),
    [access.decisions, canReadMonitors, capabilities, features?.monitors, featuresPending]
  );
  // The setup checklist reads scenarios and the data model; a role missing
  // either sees only the operations sections it can read.
  const checklistReadable = access.scenarios && access.dataModel;
  const persistedCompletion = useFraudManagerOnboardingCompleted(tenantId);
  const assembledModelQuery = useAssembledDataModelQuery(tenantId, checklistReadable);
  const scenariosQuery = useQuery({
    queryKey: scenarioQueryKey(tenantId),
    queryFn: () => decisionEngineApi.listScenarios(tenantId),
    enabled: Boolean(tenantId) && access.scenarios,
  });
  const scenarios = useMemo(
    () => scenariosQuery.data?.scenarios ?? [],
    [scenariosQuery.data?.scenarios]
  );
  const hasLiveScenario = scenarios.some((scenario) => Boolean(scenario.live_iteration_id));

  const publicationQueries = useQueries({
    queries: scenarios.map((scenario) => ({
      queryKey: ["decision-engine", "publications", tenantId, scenario.id],
      queryFn: () => decisionEngineApi.listPublications(tenantId, scenario.id),
      enabled: Boolean(tenantId && checklistReadable && !persistedCompletion && !hasLiveScenario),
    })),
  });
  const hasPublishedHistory = publicationQueries.some((query) =>
    query.data?.publications.some((publication) => publication.action === "publish")
  );
  const onboardingComplete = persistedCompletion || hasLiveScenario || hasPublishedHistory;

  useEffect(() => {
    if (tenantId && (hasLiveScenario || hasPublishedHistory)) {
      markFraudManagerOnboardingCompleted(tenantId);
    }
  }, [hasLiveScenario, hasPublishedHistory, tenantId]);

  const iterationQueries = useQueries({
    queries: scenarios.map((scenario) => ({
      queryKey: ["decision-engine", "iterations", tenantId, scenario.id],
      queryFn: () => decisionEngineApi.listIterations(tenantId, scenario.id),
      enabled: Boolean(tenantId && checklistReadable && !onboardingComplete),
    })),
  });
  const iterationReferences = useMemo(
    () =>
      scenarios.flatMap((scenario, scenarioIndex) =>
        (iterationQueries[scenarioIndex]?.data?.iterations ?? []).map((iteration) => ({
          scenarioId: scenario.id,
          iterationId: iteration.id,
        }))
      ),
    [iterationQueries, scenarios]
  );
  const ruleQueries = useQueries({
    queries: iterationReferences.map((reference) => ({
      queryKey: [
        "decision-engine",
        "rules",
        tenantId,
        reference.scenarioId,
        reference.iterationId,
      ],
      queryFn: () =>
        decisionEngineApi.listRules(
          tenantId,
          reference.scenarioId,
          reference.iterationId
        ),
      enabled: Boolean(tenantId && checklistReadable && !onboardingComplete),
    })),
  });
  const firstRuleQueryIndex = ruleQueries.findIndex(
    (query) => (query.data?.rules.length ?? 0) > 0
  );
  const hasRule = firstRuleQueryIndex >= 0;
  const scenarioWithRuleId =
    firstRuleQueryIndex >= 0
      ? iterationReferences[firstRuleQueryIndex]?.scenarioId
      : undefined;
  const rulesAreLoading =
    !onboardingComplete &&
    (iterationQueries.some((query) => query.isLoading) || ruleQueries.some((query) => query.isLoading));

  const modelTables = Object.values(assembledModelQuery.data?.data_model.tables ?? {});
  const hasDataModel = modelTables.some(
    (table) => !table.archived && Object.values(table.fields).some((field) => !field.archived)
  );
  const publicationHistoryIsLoading =
    !persistedCompletion &&
    !hasLiveScenario &&
    publicationQueries.some((query) => query.isLoading);
  const showChecklist = checklistReadable && !onboardingComplete;
  const initialLoading =
    scenariosQuery.isLoading ||
    (showChecklist && (assembledModelQuery.isLoading || publicationHistoryIsLoading));
  const initialError =
    scenariosQuery.error ?? (showChecklist ? assembledModelQuery.error : null);

  if (!tenantId) {
    return (
      <DashboardError message="Your workspace is unavailable. Sign in again to continue." />
    );
  }

  if (initialLoading) {
    return <DashboardSkeleton />;
  }

  if (initialError) {
    return (
      <DashboardError
        message={dashboardErrorMessage(initialError, "Workspace details could not be loaded. Try again shortly.")}
      />
    );
  }

  if (showChecklist) {
    return (
      <GettingStartedChecklist
        hasDataModel={hasDataModel}
        scenarios={scenarios}
        hasRule={hasRule}
        rulesAreLoading={rulesAreLoading}
        scenarioWithRuleId={scenarioWithRuleId}
        canWriteScenarios={access.writeScenarios}
      />
    );
  }

  return <OperationsDashboard scenarios={scenarios} access={access} live={live} />;
}
