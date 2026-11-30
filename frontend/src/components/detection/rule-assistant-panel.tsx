"use client";

import { useState } from "react";
import { AlertTriangle, CheckCircle2, Loader2, X } from "lucide-react";

import { Button } from "@/components/ui/button";
import { Card, CardContent } from "@/components/ui/card";
import {
  generateRuleWithAssistant,
  RuleAssistantApiError,
  type RuleAssistantRequest,
  type RuleAssistantResponse,
} from "@/lib/rule-assistant-api";
import { summarizeRuleFormula } from "@/lib/rule-builder";

export function RuleAssistantPanel({
  scenarioId,
  mode,
  disabled = false,
  currentRule,
  schemaContext,
  onApply,
  onClose,
}: {
  scenarioId: string;
  mode: "create" | "refine";
  disabled?: boolean;
  currentRule?: RuleAssistantRequest["currentRule"];
  schemaContext: RuleAssistantRequest["schemaContext"];
  onApply: (draft: RuleAssistantResponse["draft"]) => void;
  onClose?: () => void;
}) {
  const [prompt, setPrompt] = useState("");
  const [isGenerating, setIsGenerating] = useState(false);
  const [errorMessage, setErrorMessage] = useState<string | null>(null);
  const [result, setResult] = useState<RuleAssistantResponse | null>(null);

  const handleGenerate = async () => {
    const trimmed = prompt.trim();
    if (!trimmed || isGenerating || disabled) {
      return;
    }

    setIsGenerating(true);
    setErrorMessage(null);
    try {
      const response = await generateRuleWithAssistant({
        scenarioId,
        prompt: trimmed,
        mode,
        currentRule,
        schemaContext,
      });
      setResult(response);
    } catch (error) {
      if (error instanceof RuleAssistantApiError) {
        setErrorMessage(error.message);
      } else if (error instanceof Error) {
        setErrorMessage(error.message);
      } else {
        setErrorMessage("Failed to generate rule.");
      }
    } finally {
      setIsGenerating(false);
    }
  };

  const formulaSummary = result
    ? summarizeRuleFormula(result.draft.formula)
    : null;

  return (
    <Card className="rounded-xl border border-slate-200 bg-white shadow-none">
      <CardContent className="space-y-4 p-5">
        <div className="flex items-center justify-between gap-3">
          <div>
            <h3 className="text-[14px] font-semibold text-slate-950">
              {mode === "refine"
                ? "Refine rule from description"
                : "Draft rule from description"}
            </h3>
            <p className="mt-0.5 text-[12px] text-slate-500">
              Generates a validated AST draft for review before saving.
            </p>
          </div>
          {onClose ? (
            <button
              type="button"
              onClick={onClose}
              aria-label="Close assistant"
              className="inline-flex size-7 items-center justify-center rounded-lg text-slate-500 hover:bg-slate-100 hover:text-slate-700"
            >
              <X className="size-4" />
            </button>
          ) : null}
        </div>

        <div className="space-y-2.5">
          <textarea
            value={prompt}
            disabled={disabled || isGenerating}
            maxLength={2000}
            rows={3}
            onChange={(event) => setPrompt(event.target.value)}
            placeholder={
              mode === "refine"
                ? "Describe how to adjust this rule (e.g., also require country in high_risk_countries)..."
                : "Describe the condition to detect (e.g., flag transactions over 5000 when country is high-risk)..."
            }
            className="w-full resize-none rounded-lg border border-slate-200 bg-white px-3 py-2.5 text-[13px] text-slate-900 outline-none placeholder:text-slate-400 focus:border-[#2d63b8] disabled:bg-slate-50"
          />
          <div className="flex items-center justify-between gap-3">
            <span className="text-[12px] text-slate-400">
              {prompt.length}/2000
            </span>
            <Button
              type="button"
              onClick={() => void handleGenerate()}
              disabled={disabled || isGenerating || !prompt.trim()}
              className="h-9 rounded-lg bg-[#1f4f96] px-4 text-[13px] font-medium shadow-none hover:bg-[#163f79]"
            >
              {isGenerating ? (
                <>
                  <Loader2 className="size-3.5 animate-spin" />
                  Generating...
                </>
              ) : mode === "refine" ? (
                "Refine draft"
              ) : (
                "Generate draft"
              )}
            </Button>
          </div>
        </div>

        {errorMessage ? (
          <div className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2.5 text-[13px] text-red-700">
            <AlertTriangle className="mt-0.5 size-4 shrink-0" />
            <span>{errorMessage}</span>
          </div>
        ) : null}

        {result ? (
          <div className="space-y-3 border-t border-slate-200 pt-4">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-[13px]">
                <span className="font-semibold text-slate-950">
                  {result.draft.name}
                </span>
                <span className="text-slate-500">
                  Score:{" "}
                  <span className="font-medium text-slate-800">
                    {result.draft.score_modifier}
                  </span>
                </span>
                {result.draft.rule_group ? (
                  <span className="text-slate-500">
                    Group:{" "}
                    <span className="font-medium text-slate-800">
                      {result.draft.rule_group}
                    </span>
                  </span>
                ) : null}
              </div>
              <div className="text-[12px] font-medium">
                {result.validation.valid ? (
                  <span className="inline-flex items-center gap-1 text-emerald-700">
                    <CheckCircle2 className="size-3.5" />
                    Valid{result.repaired ? " (repaired)" : ""}
                  </span>
                ) : (
                  <span className="inline-flex items-center gap-1 text-amber-700">
                    <AlertTriangle className="size-3.5" />
                    Validation issues
                  </span>
                )}
              </div>
            </div>

            <p className="text-[13px] leading-5 text-slate-700">
              {result.draft.explanation}
            </p>

            {formulaSummary ? (
              <pre className="whitespace-pre-wrap break-words rounded-lg border border-slate-200 bg-slate-50 px-3 py-2.5 font-mono text-[12px] leading-5 text-slate-800">
                {formulaSummary}
              </pre>
            ) : null}

            {!result.validation.valid && result.validation.errors.length > 0 ? (
              <div className="space-y-1 rounded-lg border border-amber-200 bg-amber-50 px-3 py-2 text-[12px] text-amber-800">
                {result.validation.errors.map((err, index) => (
                  <p key={`${err}-${index}`}>{err}</p>
                ))}
              </div>
            ) : null}

            <div className="flex items-center justify-end gap-2 pt-1">
              <Button
                type="button"
                variant="outline"
                onClick={() => setResult(null)}
                className="h-8 rounded-lg border-slate-200 px-3 text-[12px] text-slate-700 shadow-none hover:bg-slate-50"
              >
                Discard
              </Button>
              <Button
                type="button"
                onClick={() => onApply(result.draft)}
                disabled={disabled}
                className="h-8 rounded-lg bg-[#1f4f96] px-3.5 text-[12px] font-medium shadow-none hover:bg-[#163f79]"
              >
                Apply to draft
              </Button>
            </div>
          </div>
        ) : null}
      </CardContent>
    </Card>
  );
}
