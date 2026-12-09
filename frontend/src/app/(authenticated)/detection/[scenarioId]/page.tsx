import { ScenarioDetailPage } from "@/components/detection/scenario-detail-page";
import { canViewRulePerformance } from "@/lib/rule-performance-api";
import { platformSession } from "@/lib/server/auth";

export default async function DetectionScenarioPage({
  params,
}: {
  params: Promise<{ scenarioId: string }>;
}) {
  const { scenarioId } = await params;
  const identity = await platformSession();

  return <ScenarioDetailPage scenarioId={scenarioId} showRulePerformance={canViewRulePerformance(identity?.session.capabilities ?? [])} />;
}
