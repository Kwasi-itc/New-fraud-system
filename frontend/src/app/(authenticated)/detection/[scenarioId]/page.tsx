import { ScenarioDetailPage } from "@/components/detection/scenario-detail-page";
import { canViewRulePerformance } from "@/lib/rule-performance-api";
import { currentWorkspace } from "@/lib/server/workspace";

export default async function DetectionScenarioPage({
  params,
}: {
  params: Promise<{ scenarioId: string }>;
}) {
  const { scenarioId } = await params;
  const identity = await currentWorkspace();

  return <ScenarioDetailPage scenarioId={scenarioId} showRulePerformance={canViewRulePerformance(identity?.session.capabilities ?? [])} />;
}
