import { RuleDetailPage } from "@/components/detection/rule-detail-page";
import { canViewRulePerformance } from "@/lib/rule-performance-api";
import { currentWorkspace } from "@/lib/server/workspace";

export default async function DetectionRuleDetailPage({
  params,
  searchParams,
}: {
  params: Promise<{ scenarioId: string; ruleId: string }>;
  searchParams?: Promise<{ iterationId?: string }>;
}) {
  const { scenarioId, ruleId } = await params;
  const resolvedSearchParams = searchParams ? await searchParams : undefined;
  const identity = await currentWorkspace();

  return (
    <RuleDetailPage
      scenarioId={scenarioId}
      ruleId={ruleId}
      initialIterationId={resolvedSearchParams?.iterationId ?? null}
      showRulePerformance={canViewRulePerformance(identity?.session.capabilities ?? [])}
    />
  );
}
