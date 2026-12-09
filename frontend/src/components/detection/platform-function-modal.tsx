"use client";

import { useId } from "react";
import { createPortal } from "react-dom";
import { X } from "lucide-react";

import { RuleOperandSelector, type OperandOption } from "@/components/detection/rule-operand-selector";
import { buildFieldOperandSources } from "@/components/detection/rule-operand-sources";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import {
  buildPlatformFunctionAst,
  maxPatternBytes,
  parsePlatformFunctionAst,
  PLATFORM_FUNCTION_LABELS,
  platformFunctionDraftErrors,
  RISK_SUBJECT_TYPE_SUGGESTIONS,
  type PlatformFunctionDraft,
  type PlatformFunctionName,
} from "@/lib/platform-functions";
import {
  createFunctionOperand,
  summarizeRuleAstNode,
  type RuleAccessorOption,
  type RuleAstNode,
  type SimpleRuleFunctionOperand,
} from "@/lib/rule-builder";
import { useRuleCatalogue } from "@/lib/rule-catalogue-query";

const CURRENT_VALUE = "platform-function:current-value";

export type PlatformFunctionModalDraft = PlatformFunctionDraft & {
  valueId: string;
  /** The saved argument when it does not correspond to a listed field. */
  currentValueAst: RuleAstNode | null;
};

export function createPlatformFunctionDraft(functionName: PlatformFunctionName): PlatformFunctionModalDraft {
  return {
    functionName,
    subjectType: functionName === "matches_pattern" ? "" : "ip",
    signal: "",
    pattern: "",
    label: "",
    valueId: "",
    currentValueAst: null,
  };
}

/** Builds an edit draft for a saved risk or pattern function operand. */
export function platformFunctionDraftFromOperand(
  operand: SimpleRuleFunctionOperand,
  accessorOptions: RuleAccessorOption[]
): PlatformFunctionModalDraft | null {
  const parsed = parsePlatformFunctionAst(operand.ast);
  if (!parsed) return null;
  const valueJson = parsed.valueAst ? JSON.stringify(parsed.valueAst) : "";
  const accessor = accessorOptions.find((option) => JSON.stringify(option.astNode) === valueJson);
  // Keep only labels the author typed; generated labels are rebuilt on save.
  const generated = createFunctionOperand({ ast: operand.ast }).label;
  return {
    ...parsed.draft,
    label: operand.label === generated ? "" : operand.label,
    valueId: accessor ? accessor.id : parsed.valueAst ? CURRENT_VALUE : "",
    currentValueAst: accessor ? null : parsed.valueAst,
  };
}

function resolveValueAst(draft: PlatformFunctionModalDraft, accessorOptions: RuleAccessorOption[]) {
  if (draft.valueId === CURRENT_VALUE) return draft.currentValueAst;
  return accessorOptions.find((option) => option.id === draft.valueId)?.astNode ?? null;
}

export function PlatformFunctionModal({
  draft,
  accessorOptions,
  triggerObjectType,
  onChange,
  onClose,
  onSave,
}: {
  draft: PlatformFunctionModalDraft;
  accessorOptions: RuleAccessorOption[];
  triggerObjectType: string;
  onChange: (draft: PlatformFunctionModalDraft) => void;
  onClose: () => void;
  onSave: (operand: SimpleRuleFunctionOperand) => void;
}) {
  const titleId = useId();
  const suggestionsId = useId();
  const { fieldSelectorOptions, fieldDiscoveryGroups } = buildFieldOperandSources({ accessorOptions, triggerObjectType });
  const currentValueOption: OperandOption[] =
    draft.currentValueAst
      ? [{ value: CURRENT_VALUE, label: summarizeRuleAstNode(draft.currentValueAst) ?? "Saved value", meta: "Saved value" }]
      : [];
  const valueAst = resolveValueAst(draft, accessorOptions);
  const { catalogue } = useRuleCatalogue();
  const patternLimit = maxPatternBytes(catalogue);
  const errors = platformFunctionDraftErrors(draft, Boolean(valueAst), catalogue);
  const { label: title, description } = PLATFORM_FUNCTION_LABELS[draft.functionName];
  const isPattern = draft.functionName === "matches_pattern";

  if (typeof document === "undefined") {
    return null;
  }

  return createPortal(
    <div className="fixed inset-0 z-[100] flex items-center justify-center bg-slate-950/38 p-4">
      <div role="dialog" aria-modal="true" aria-labelledby={titleId} className="w-full max-w-[720px] rounded-xl border border-slate-200 bg-white shadow-[0_24px_70px_rgba(15,23,42,0.14)]">
        <div className="relative border-b border-slate-200 px-6 py-5">
          <h3 id={titleId} className="text-[1.4rem] font-semibold tracking-tight text-slate-950">{title}</h3>
          <p className="mt-1 text-[14px] text-slate-600">{description}.</p>
          <button type="button" onClick={onClose} aria-label="Close function editor" className="absolute right-4 top-4 rounded-lg p-2 text-slate-400 hover:bg-slate-100 hover:text-slate-900">
            <X className="size-4" />
          </button>
        </div>

        <div className="space-y-5 px-6 py-6">
          <div className="space-y-2">
            <span className="text-[13px] font-medium text-slate-700">{isPattern ? "Text value" : "Subject value"}</span>
            <RuleOperandSelector
              className="min-w-0"
              value={draft.valueId}
              options={[...fieldSelectorOptions, ...currentValueOption]}
              groups={currentValueOption.length ? undefined : fieldDiscoveryGroups}
              prefix="Tt"
              invalid={!valueAst}
              placeholder="Select a field..."
              searchPlaceholder="Search fields"
              emptyLabel="No fields matched your search."
              onChange={(value) => onChange({ ...draft, valueId: value })}
            />
            <p className="text-[12px] text-slate-500">
              {isPattern
                ? "A null value skips the rule."
                : "For example the IP address or API key field. A null value skips the rule."}
            </p>
          </div>

          {isPattern ? (
            <label className="block space-y-2">
              <span className="text-[13px] font-medium text-slate-700">Pattern</span>
              <Input
                aria-label="Pattern"
                value={draft.pattern}
                onChange={(event) => onChange({ ...draft, pattern: event.target.value })}
                placeholder="(?i)^(curl|python-requests)/"
                className="h-10 rounded-sm border-slate-300 font-mono"
              />
              <span className="block text-[12px] text-slate-500">
                Go RE2 syntax{patternLimit ? `, at most ${patternLimit} bytes` : ""}. Use ^ and $ to anchor. The decision engine compiles the pattern when the rule is validated and reports syntax errors in the validation panel.
              </span>
            </label>
          ) : (
            <div className="grid gap-4 md:grid-cols-2">
              <label className="block space-y-2">
                <span className="text-[13px] font-medium text-slate-700">Subject type</span>
                <Input
                  aria-label="Subject type"
                  list={suggestionsId}
                  value={draft.subjectType}
                  onChange={(event) => onChange({ ...draft, subjectType: event.target.value.trim() })}
                  placeholder="ip"
                  className="h-10 rounded-sm border-slate-300"
                />
                <datalist id={suggestionsId}>{RISK_SUBJECT_TYPE_SUGGESTIONS.map((item) => <option key={item} value={item} />)}</datalist>
                <span className="block text-[12px] text-slate-500">Must match the subject type used by the workflow that sets the signals.</span>
              </label>
              {draft.functionName === "has_risk_signal" ? (
                <label className="block space-y-2">
                  <span className="text-[13px] font-medium text-slate-700">Signal name</span>
                  <Input
                    aria-label="Signal name"
                    value={draft.signal}
                    onChange={(event) => onChange({ ...draft, signal: event.target.value.trim() })}
                    placeholder="reconnaissance"
                    className="h-10 rounded-sm border-slate-300"
                  />
                </label>
              ) : null}
            </div>
          )}

          {errors.length > 0 ? (
            <div role="alert" className="space-y-1 rounded-xl border border-red-200 bg-red-50 px-4 py-3 text-[13px] text-red-700">
              {errors.map((error) => <p key={error}>{error}</p>)}
            </div>
          ) : null}

          <label className="block space-y-2">
            <span className="text-[15px] font-medium text-slate-900">Label</span>
            <Input
              aria-label="Function label"
              value={draft.label}
              onChange={(event) => onChange({ ...draft, label: event.target.value })}
              placeholder="Optional"
              className="h-11 rounded-md border-slate-200"
            />
          </label>
        </div>

        <div className="flex items-center justify-end gap-3 border-t border-slate-200 px-6 py-4">
          <Button type="button" variant="outline" onClick={onClose} className="rounded-xl">Cancel</Button>
          <Button
            type="button"
            disabled={errors.length > 0 || !valueAst}
            onClick={() => {
              if (!valueAst || errors.length > 0) return;
              onSave(createFunctionOperand({ ast: buildPlatformFunctionAst(draft, valueAst), label: draft.label.trim() }));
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
