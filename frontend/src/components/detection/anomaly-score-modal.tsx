"use client";

import { useId } from "react";
import { createPortal } from "react-dom";
import { useQuery } from "@tanstack/react-query";
import { X } from "lucide-react";

import { useWorkspaceTenant } from "@/components/workspace-session";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { anomalyApi, anomalyKeys } from "@/lib/anomaly-api";
import { constantConstraintError } from "@/lib/rule-catalogue";
import { useRuleCatalogue } from "@/lib/rule-catalogue-query";
import {
  ANOMALY_THRESHOLD_OPERATORS,
  anomalyThresholdError,
  buildAnomalyScoreAst,
  parseAnomalyScoreAst,
  type AnomalyThresholdOperator,
} from "@/lib/anomaly-functions";
import { DecisionEngineApiError } from "@/lib/decision-engine-api";
import { createFunctionOperand, type SimpleRuleCondition, type SimpleRuleFunctionOperand } from "@/lib/rule-builder";

const control = "h-10 w-full min-w-0 rounded-sm border border-slate-300 bg-white px-3 text-[14px] text-slate-900 outline-none disabled:bg-slate-50";
const OPERATOR_LABELS: Record<AnomalyThresholdOperator, string> = { gte: "≥ (at least)", gt: "> (above)", lte: "≤ (at most)", lt: "< (below)" };

export type AnomalyScoreModalDraft = {
  alias: string;
  label: string;
  /** Threshold comparison applied to the condition (left side only); empty keeps the condition's own. */
  operator: AnomalyThresholdOperator;
  threshold: string;
};

export function createAnomalyScoreDraft(): AnomalyScoreModalDraft {
  return { alias: "", label: "", operator: "gte", threshold: "" };
}

/** Builds an edit draft from a saved anomaly_score operand and its condition. */
export function anomalyScoreDraftFromOperand(operand: SimpleRuleFunctionOperand, condition: SimpleRuleCondition | null): AnomalyScoreModalDraft | null {
  const parsed = parseAnomalyScoreAst(operand.ast);
  if (!parsed) return null;
  const generated = createFunctionOperand({ ast: operand.ast }).label;
  const operator = ANOMALY_THRESHOLD_OPERATORS.find((item) => item === condition?.operator);
  const numeric = condition?.rightMode === "constant" && condition.right.trim() !== "" && Number.isFinite(Number(condition.right));
  return {
    alias: parsed.alias,
    label: operand.label === generated ? "" : operand.label,
    operator: operator ?? "gte",
    threshold: operator && numeric ? condition!.right : "",
  };
}

export function AnomalyScoreModal({
  draft,
  triggerObjectType,
  allowThreshold,
  onChange,
  onClose,
  onSave,
}: {
  draft: AnomalyScoreModalDraft;
  triggerObjectType: string;
  /** The function sits on the left of a comparison, so a threshold can be applied. */
  allowThreshold: boolean;
  onChange: (draft: AnomalyScoreModalDraft) => void;
  onClose: () => void;
  onSave: (operand: SimpleRuleFunctionOperand, threshold: { operator: AnomalyThresholdOperator; value: string } | null) => void;
}) {
  const titleId = useId();
  const tenantId = useWorkspaceTenant();
  const { catalogue } = useRuleCatalogue();
  const aliasError = draft.alias ? constantConstraintError(catalogue, "anomaly_score", "alias", draft.alias, "The alias name") : null;
  const aliasesQuery = useQuery({ queryKey: anomalyKeys.aliases(tenantId), queryFn: () => anomalyApi.listAliases(tenantId), enabled: Boolean(tenantId) });
  const aliases = aliasesQuery.data?.aliases ?? [];
  const usable = aliases.filter((alias) => !triggerObjectType || alias.object_type === triggerObjectType).sort((left, right) => left.name.localeCompare(right.name));
  const other = aliases.filter((alias) => triggerObjectType && alias.object_type !== triggerObjectType);
  const selected = aliases.find((alias) => alias.name === draft.alias);
  const listUnavailable = aliasesQuery.isError;
  const forbidden = aliasesQuery.error instanceof DecisionEngineApiError && aliasesQuery.error.status === 403;

  const errors: string[] = [];
  if (!draft.alias) errors.push("Select an alias.");
  else if (aliasError) errors.push(aliasError);
  else if (selected && triggerObjectType && selected.object_type !== triggerObjectType) errors.push(`Alias “${selected.name}” scores ${selected.object_type} records, not ${triggerObjectType}.`);
  const thresholdError = allowThreshold ? anomalyThresholdError(draft.threshold) : null;
  if (thresholdError) errors.push(thresholdError);

  if (typeof document === "undefined") return null;

  return createPortal(
    <div className="fixed inset-0 z-[100] flex items-center justify-center bg-slate-950/38 p-4">
      <div role="dialog" aria-modal="true" aria-labelledby={titleId} className="max-h-[calc(100vh-2rem)] w-full max-w-[640px] overflow-y-auto rounded-xl border border-slate-200 bg-white shadow-[0_24px_70px_rgba(15,23,42,0.14)]">
        <div className="relative border-b border-slate-200 px-6 py-5">
          <h3 id={titleId} className="text-[1.4rem] font-semibold tracking-tight text-slate-950">Anomaly score</h3>
          <p className="mt-1 text-[14px] text-slate-600">The 0–100 score of the trigger record from the model an alias points to (higher is more unusual).</p>
          <button type="button" onClick={onClose} aria-label="Close function editor" className="absolute right-4 top-4 rounded-lg p-2 text-slate-400 hover:bg-slate-100 hover:text-slate-900">
            <X className="size-4" />
          </button>
        </div>
        <div className="space-y-5 px-6 py-6">
          <label className="block space-y-2">
            <span className="text-[13px] font-medium text-slate-700">Alias</span>
            {listUnavailable ? (
              <Input aria-label="Alias" value={draft.alias} onChange={(event) => onChange({ ...draft, alias: event.target.value.trim() })} className="h-10 rounded-sm border-slate-300" placeholder="payments_anomaly" />
            ) : (
              <select aria-label="Alias" className={control} value={draft.alias} onChange={(event) => onChange({ ...draft, alias: event.target.value })}>
                <option value="">{aliasesQuery.isPending ? "Loading aliases…" : "Select an alias"}</option>
                {draft.alias && !selected ? <option value={draft.alias}>{draft.alias} (saved)</option> : null}
                {usable.map((alias) => (
                  <option key={alias.id} value={alias.name}>{alias.name}{alias.active_model_id ? " · active model" : " · no active model yet"}</option>
                ))}
                {other.map((alias) => (
                  <option key={alias.id} value={alias.name} disabled={alias.name !== draft.alias}>{alias.name} — scores {alias.object_type}</option>
                ))}
              </select>
            )}
            <span className="block text-[12px] text-slate-500">
              {listUnavailable
                ? `Aliases could not be listed${forbidden ? " (listing them needs the anomaly-models:read capability)" : `: ${aliasesQuery.error?.message}`}. Enter the alias name; validation checks it exists for ${triggerObjectType || "the trigger object"}.`
                : `Only aliases that score ${triggerObjectType || "the trigger object"} records can be used. Rules refer to the alias, never to a model, so approving a new model does not change the rule.`}
            </span>
          </label>

          {selected && !selected.active_model_id ? (
            <p role="note" aria-label="No active model" className="rounded-xl border border-amber-200 bg-amber-50 px-4 py-3 text-[13px] text-amber-900">
              <strong>{selected.name} has no active model yet.</strong> You can author the rule now, but it is skipped on every decision (the score is unknown) until a model is approved for this alias.
            </p>
          ) : null}

          {allowThreshold ? (
            <div className="space-y-2">
              <span className="text-[13px] font-medium text-slate-700">Threshold</span>
              <div className="flex gap-2">
                <select aria-label="Threshold comparison" className={`${control} w-48`} value={draft.operator} onChange={(event) => onChange({ ...draft, operator: event.target.value as AnomalyThresholdOperator })}>
                  {ANOMALY_THRESHOLD_OPERATORS.map((operator) => <option key={operator} value={operator}>{OPERATOR_LABELS[operator]}</option>)}
                </select>
                <Input aria-label="Threshold" type="number" min={0} max={100} step="any" value={draft.threshold} onChange={(event) => onChange({ ...draft, threshold: event.target.value })} className="h-10 min-w-0 rounded-sm border-slate-300" placeholder="0–100" />
              </div>
              <span className="block text-[12px] text-slate-500">Optional. Compares the score with a constant from 0 to 100; the promotion gate measures how a new model changes the alert rate at the thresholds live rules use.</span>
            </div>
          ) : null}

          {errors.length > 0 ? (
            <div role="alert" className="space-y-1 rounded-xl border border-red-200 bg-red-50 px-4 py-3 text-[13px] text-red-700">
              {errors.map((error) => <p key={error}>{error}</p>)}
            </div>
          ) : null}

          <label className="block space-y-2">
            <span className="text-[15px] font-medium text-slate-900">Label</span>
            <Input aria-label="Function label" value={draft.label} onChange={(event) => onChange({ ...draft, label: event.target.value })} placeholder="Optional" className="h-11 rounded-md border-slate-200" />
          </label>
        </div>
        <div className="flex items-center justify-end gap-3 border-t border-slate-200 px-6 py-4">
          <Button type="button" variant="outline" onClick={onClose} className="rounded-xl">Cancel</Button>
          <Button
            type="button"
            disabled={errors.length > 0}
            onClick={() => {
              if (errors.length > 0) return;
              const operand = createFunctionOperand({ ast: buildAnomalyScoreAst(draft.alias), label: draft.label.trim() });
              onSave(operand, allowThreshold && draft.threshold.trim() ? { operator: draft.operator, value: String(Number(draft.threshold)) } : null);
            }}
            className="rounded-xl bg-[#1f4f96] hover:bg-[#163f79]"
          >
            Save function
          </Button>
        </div>
      </div>
    </div>,
    document.body
  );
}
