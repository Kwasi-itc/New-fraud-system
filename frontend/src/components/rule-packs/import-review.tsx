"use client";
import type { AssistProposal, SetupContent } from "@/lib/adaptation-api";
import { SetupProposal } from "@/components/ai-assist/setup";
import { Badge, DisplayScope, Empty, enc, ErrorState, Loading, useRead } from "@/components/ai-assist/shared";
import Link from "next/link";
import { RulePackFrame, type RulePackScope } from "./workspace";

/** Review and apply of one rule-pack import, with the AI Assist setup review components. */
export function RulePackImportReview({ value, proposalId }: { value: RulePackScope; proposalId: string }) {
  return (
    <RulePackFrame value={value} current="Import review">
      <ImportReviewBody id={proposalId} />
    </RulePackFrame>
  );
}

function ImportReviewBody({ id }: { id: string }) {
  const query = useRead<AssistProposal>(`proposals/${enc(id)}`);
  if (query.isPending) return <Loading />;
  if (query.error) return <ErrorState error={query.error} retry={() => void query.refetch()} />;
  const p = query.data;
  const content = (p.content ?? {}) as SetupContent;
  if (p.kind !== "tenant_setup" || !content.rule_pack) return <Empty>This suggestion was not imported from a starter rule pack.</Empty>;
  return (
    <DisplayScope value={p}>
      <div className="ai-stack">
        <Link className="ai-link" href="/detection/rule-packs">All starter rule packs</Link>
        <div className="ai-row">
          <Badge value={p.status} />
          <Badge value="rule pack" />
        </div>
        <SetupProposal proposal={p} />
      </div>
    </DisplayScope>
  );
}
