"use client";

import { useId } from "react";
import { createPortal } from "react-dom";
import { X } from "lucide-react";

import { RuleOperandSelector, type OperandOption, type OperandOptionGroup } from "@/components/detection/rule-operand-selector";
import { buildFieldOperandSources } from "@/components/detection/rule-operand-sources";
import { useWorkspaceTenant } from "@/components/workspace-session";
import { constantConstraintError, type RuleCatalogue } from "@/lib/rule-catalogue";
import { useRuleCatalogue } from "@/lib/rule-catalogue-query";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { type ProfileDefinitionWithRollup, type SeenValueSetDefinition } from "@/lib/ingestion-api";
import { useProfileDefinitions, useSeenValueSetDefinitions } from "@/lib/ingestion-query";
import {
  buildStatisticalAst,
  lookbackConstant,
  lookbackDays,
  lookbackError,
  maxLookbackDays,
  parseStatisticalAst,
  STATISTICAL_FUNCTIONS,
  statisticLabel,
  statisticNeedsValues,
  statisticsFor,
  type LookbackUnit,
  type StatisticalFunctionDraft,
  type StatisticalFunctionName,
} from "@/lib/statistical-functions";
import {
  createFunctionOperand,
  summarizeRuleAstNode,
  type RuleAccessorOption,
  type RuleAstNode,
  type SimpleRuleFunctionOperand,
} from "@/lib/rule-builder";

const SAVED_OPERAND = "statistical-function:saved-operand";
const control = "h-10 w-full min-w-0 rounded-sm border border-slate-300 bg-white px-3 text-[14px] text-slate-900 outline-none disabled:bg-slate-50";

export type StatisticalFunctionModalDraft = StatisticalFunctionDraft & {
  operandId: string;
  /** The saved operand when it matches no listed field or variable. */
  savedOperandAst: RuleAstNode | null;
};

export function createStatisticalFunctionDraft(functionName: StatisticalFunctionName, catalogue?: RuleCatalogue): StatisticalFunctionModalDraft {
  const stats = statisticsFor(functionName, catalogue);
  const preferred = functionName === "ratio_to_baseline" ? stats.find((stat) => stat.name === "hourly_sum_p99") : undefined;
  return {
    functionName,
    profile: "",
    set: "",
    stat: (preferred ?? stats[0])?.name ?? "",
    lookbackAmount: 30,
    lookbackUnit: "days",
    lookbackRaw: null,
    label: "",
    operandId: "",
    savedOperandAst: null,
  };
}

/**
 * Opens the definitions workspace in a new tab so the rule being edited stays
 * open; the two definition lists below refetch when the window regains focus.
 */
function ManageDefinitionsLink({ anchor, children }: { anchor: "profiles" | "seen-value-sets"; children: string }) {
  return (
    <a href={`/statistical-definitions#${anchor}`} target="_blank" rel="noopener" className="inline-block text-[12px] font-semibold text-[#1f4f96] underline-offset-2 hover:underline">
      {children} <span className="sr-only">(opens in a new tab)</span>
    </a>
  );
}

function functionOperandValue(operand: SimpleRuleFunctionOperand) {
  return `function:${operand.id}`;
}

/** Builds an edit draft for a saved statistical function operand. */
export function statisticalFunctionDraftFromOperand(
  operand: SimpleRuleFunctionOperand,
  accessorOptions: RuleAccessorOption[],
  functionOperands: SimpleRuleFunctionOperand[]
): StatisticalFunctionModalDraft | null {
  const parsed = parseStatisticalAst(operand.ast);
  if (!parsed) return null;
  const operandJson = parsed.operand ? JSON.stringify(parsed.operand) : "";
  const accessor = accessorOptions.find((option) => JSON.stringify(option.astNode) === operandJson);
  const variable = accessor ? undefined : functionOperands.find((item) => item.id !== operand.id && JSON.stringify(item.ast) === operandJson);
  const generated = createFunctionOperand({ ast: operand.ast }).label;
  return {
    ...parsed.draft,
    label: operand.label === generated ? "" : operand.label,
    operandId: accessor ? accessor.id : variable ? functionOperandValue(variable) : parsed.operand ? SAVED_OPERAND : "",
    savedOperandAst: accessor || variable ? null : parsed.operand,
  };
}

function isTimestampOperand(operand: SimpleRuleFunctionOperand) {
  const name = operand.ast.function ?? operand.ast.name;
  return name === "TimeNow" || name === "TimeAdd" || name === "ParseTime";
}

function eligibleVariables(functionName: StatisticalFunctionName, functionOperands: SimpleRuleFunctionOperand[]) {
  const argument = STATISTICAL_FUNCTIONS[functionName].operand?.name;
  if (argument === "timestamp") return functionOperands.filter(isTimestampOperand);
  if (functionName === "is_novel") return functionOperands.filter((operand) => operand.valueType !== "boolean");
  return functionOperands.filter((operand) => operand.valueType === "number");
}

type ProfileChoice = { name: string; disabledReason: string | null; status: string; table: string; countOnly: boolean; peerGroup: boolean };

/**
 * One choice per profile name. The entity scope decides usability; a
 * peer-group definition of the same name is only a fallback.
 */
function profileChoices(definitions: ProfileDefinitionWithRollup[], triggerObjectType: string, needsValues: boolean): ProfileChoice[] {
  const byName = new Map<string, ProfileDefinitionWithRollup[]>();
  for (const definition of definitions) {
    byName.set(definition.profile.name, [...(byName.get(definition.profile.name) ?? []), definition]);
  }
  return [...byName.entries()]
    .map(([name, items]) => {
      const entity = items.find((item) => item.profile.scope === "entity") ?? items[0];
      const { status, table_name: table, value_type: valueType } = entity.rollup;
      const countOnly = valueType === "lookup_count";
      const disabledReason =
        status !== "ready" ? status
          : triggerObjectType && table !== triggerObjectType ? `profiles ${table}, not ${triggerObjectType}`
            : needsValues && countOnly ? "count-only profile"
              : null;
      return { name, disabledReason, status, table, countOnly, peerGroup: items.some((item) => item.profile.scope === "peer_group") };
    })
    .sort((left, right) => Number(Boolean(left.disabledReason)) - Number(Boolean(right.disabledReason)) || left.name.localeCompare(right.name));
}

function setChoices(definitions: SeenValueSetDefinition[], triggerObjectType: string) {
  return definitions
    .map((definition) => ({
      definition,
      disabledReason:
        definition.status !== "active" ? definition.status
          : triggerObjectType && definition.table_name !== triggerObjectType ? `records ${definition.table_name}, not ${triggerObjectType}`
            : null,
    }))
    .sort((left, right) => Number(Boolean(left.disabledReason)) - Number(Boolean(right.disabledReason)) || left.definition.name.localeCompare(right.definition.name));
}

export function StatisticalFunctionModal({
  draft,
  accessorOptions,
  functionOperands,
  triggerObjectType,
  onChange,
  onClose,
  onSave,
}: {
  draft: StatisticalFunctionModalDraft;
  accessorOptions: RuleAccessorOption[];
  functionOperands: SimpleRuleFunctionOperand[];
  triggerObjectType: string;
  onChange: (draft: StatisticalFunctionModalDraft) => void;
  onClose: () => void;
  onSave: (operand: SimpleRuleFunctionOperand) => void;
}) {
  const titleId = useId();
  const tenantId = useWorkspaceTenant();
  const { catalogue } = useRuleCatalogue();
  const spec = STATISTICAL_FUNCTIONS[draft.functionName];
  // Definitions created in the workspace tab show up on returning here.
  const profileList = useProfileDefinitions(tenantId, { enabled: spec.profile, refetchOnWindowFocus: true });
  const setList = useSeenValueSetDefinitions(tenantId, { enabled: !spec.profile, refetchOnWindowFocus: true });
  const profilesQuery = profileList.query;
  const setsQuery = setList.query;
  const definitionList = spec.profile ? profileList : setList;

  // Operand choices: trigger fields, existing variables of a fitting type, and a saved expression.
  const { fieldSelectorOptions, fieldDiscoveryGroups } = buildFieldOperandSources({ accessorOptions, triggerObjectType });
  const variables = eligibleVariables(draft.functionName, functionOperands);
  const variableOptions: OperandOption[] = variables.map((operand) => ({
    value: functionOperandValue(operand),
    label: operand.label,
    meta: operand.meta,
    keywords: [operand.label, operand.meta],
  }));
  const savedOption: OperandOption[] = draft.savedOperandAst
    ? [{ value: SAVED_OPERAND, label: summarizeRuleAstNode(draft.savedOperandAst) ?? "Saved value", meta: "Saved value" }]
    : [];
  const operandGroups: OperandOptionGroup[] = [
    ...fieldDiscoveryGroups,
    ...(variableOptions.length ? [{ id: "statistical-variables", label: "Variables", options: variableOptions }] : []),
    ...(savedOption.length ? [{ id: "statistical-saved", label: "Saved value", options: savedOption }] : []),
  ];
  const operandAst =
    draft.operandId === SAVED_OPERAND ? draft.savedOperandAst
      : draft.operandId.startsWith("function:") ? variables.find((operand) => functionOperandValue(operand) === draft.operandId)?.ast ?? null
        : accessorOptions.find((option) => option.id === draft.operandId)?.astNode ?? null;

  // Constants.
  const statNeedsValues = Boolean(spec.stat) && statisticNeedsValues(draft.stat);
  const profiles = profileChoices(profileList.definitions, triggerObjectType, Boolean(spec.needsValues) || statNeedsValues);
  const sets = setChoices(setList.definitions, triggerObjectType);
  const selectedProfile = profiles.find((item) => item.name === draft.profile);
  const selectedSet = sets.find((item) => item.definition.name === draft.set);
  const stats = statisticsFor(draft.functionName, catalogue);
  const maxDays = maxLookbackDays(catalogue);
  const statListed = stats.some((stat) => stat.name === draft.stat);

  const errors: string[] = [];
  if (spec.operand && !operandAst) errors.push(`Select the ${spec.operand.label.toLowerCase()}.`);
  if (spec.profile && !draft.profile) errors.push("Select a profile.");
  if (spec.profile && selectedProfile?.disabledReason) errors.push(`Profile “${draft.profile}” cannot be used here (${selectedProfile.disabledReason}).`);
  if (!spec.profile && !draft.set) errors.push("Select a seen-value set.");
  if (!spec.profile && selectedSet?.disabledReason) errors.push(`Set “${draft.set}” cannot be used here (${selectedSet.disabledReason}).`);
  if (spec.stat && !draft.stat) errors.push("Select a statistic.");
  const nameArgument = spec.profile ? "profile" : "set";
  const nameError = constantConstraintError(catalogue, draft.functionName, nameArgument, spec.profile ? draft.profile : draft.set, spec.profile ? "The profile name" : "The set name");
  if (nameError && (spec.profile ? draft.profile : draft.set)) errors.push(nameError);
  if (draft.functionName === "is_novel" && draft.lookbackRaw === null) {
    const error = lookbackError(draft.lookbackAmount, draft.lookbackUnit, maxDays);
    if (error) errors.push(error);
    else if (selectedSet && lookbackDays(draft.lookbackAmount, draft.lookbackUnit) > selectedSet.definition.retention_days) {
      errors.push(`The lookback exceeds the set's ${selectedSet.definition.retention_days}-day retention, so the answer would always be unknown.`);
    }
  }
  const definitionsError = spec.profile ? profilesQuery.error : setsQuery.error;

  if (typeof document === "undefined") {
    return null;
  }

  return createPortal(
    <div className="fixed inset-0 z-[100] flex items-center justify-center bg-slate-950/38 p-4">
      <div role="dialog" aria-modal="true" aria-labelledby={titleId} className="max-h-[calc(100vh-2rem)] w-full max-w-[720px] overflow-y-auto rounded-xl border border-slate-200 bg-white shadow-[0_24px_70px_rgba(15,23,42,0.14)]">
        <div className="relative border-b border-slate-200 px-6 py-5">
          <h3 id={titleId} className="text-[1.4rem] font-semibold tracking-tight text-slate-950">{spec.label}</h3>
          <p className="mt-1 text-[14px] text-slate-600">{spec.description}.</p>
          <button type="button" onClick={onClose} aria-label="Close function editor" className="absolute right-4 top-4 rounded-lg p-2 text-slate-400 hover:bg-slate-100 hover:text-slate-900">
            <X className="size-4" />
          </button>
        </div>

        <div className="space-y-5 px-6 py-6">
          {spec.operand ? (
            <div className="space-y-2">
              <span className="text-[13px] font-medium text-slate-700">{spec.operand.label}</span>
              <RuleOperandSelector
                className="min-w-0"
                value={draft.operandId}
                options={[...fieldSelectorOptions, ...variableOptions, ...savedOption]}
                groups={operandGroups}
                prefix="Tt"
                invalid={!operandAst}
                placeholder="Select a field or variable..."
                searchPlaceholder="Search fields and variables"
                emptyLabel="Nothing matched your search."
                onChange={(value) => onChange({ ...draft, operandId: value })}
              />
              <p className="text-[12px] text-slate-500">{spec.operand.help} A null value skips the rule.</p>
            </div>
          ) : null}

          {definitionList.hasMore ? (
            <div role="group" aria-label="More definitions" className="flex flex-wrap items-center gap-3 rounded-xl border border-slate-200 bg-slate-50 px-4 py-3 text-[13px] text-slate-700">
              <span>More {spec.profile ? "profiles" : "seen-value sets"} exist than are listed below (sorted by name).</span>
              <button type="button" className="rounded-md border border-slate-300 bg-white px-3 py-1 text-[13px] font-semibold text-slate-800 hover:bg-slate-100 disabled:opacity-50" disabled={definitionList.query.isFetchingNextPage} onClick={() => void definitionList.query.fetchNextPage()}>
                {definitionList.query.isFetchingNextPage ? "Loading…" : `Load more ${spec.profile ? "profiles" : "sets"}`}
              </button>
            </div>
          ) : null}

          {definitionsError ? (
            <p role="alert" className="rounded-xl border border-amber-200 bg-amber-50 px-4 py-3 text-[13px] text-amber-800">
              {spec.profile ? "Profiles" : "Seen-value sets"} could not be loaded: {definitionsError.message} Listing them needs the records:read capability.
            </p>
          ) : null}

          <div className="grid gap-4 md:grid-cols-2">
            {spec.profile ? (
              <label className="block space-y-2">
                <span className="text-[13px] font-medium text-slate-700">Profile</span>
                <select aria-label="Profile" className={control} value={draft.profile} onChange={(event) => onChange({ ...draft, profile: event.target.value })}>
                  <option value="">{profilesQuery.isPending ? "Loading profiles…" : "Select a profile"}</option>
                  {draft.profile && !selectedProfile ? <option value={draft.profile}>{draft.profile} (saved)</option> : null}
                  {profiles.map((item) => (
                    <option key={item.name} value={item.name} disabled={Boolean(item.disabledReason) && item.name !== draft.profile}>
                      {item.name}{item.disabledReason ? ` — ${item.disabledReason}` : item.peerGroup ? " · peer-group fallback" : ""}
                    </option>
                  ))}
                </select>
                <span className="block text-[12px] text-slate-500">
                  Only ready profiles of {triggerObjectType || "the trigger object"} can be used. The entity comes from the profile&apos;s entity field on the trigger record.
                </span>
                <ManageDefinitionsLink anchor="profiles">Manage profiles</ManageDefinitionsLink>
              </label>
            ) : (
              <label className="block space-y-2">
                <span className="text-[13px] font-medium text-slate-700">Seen-value set</span>
                <select aria-label="Seen-value set" className={control} value={draft.set} onChange={(event) => onChange({ ...draft, set: event.target.value })}>
                  <option value="">{setsQuery.isPending ? "Loading sets…" : "Select a set"}</option>
                  {draft.set && !selectedSet ? <option value={draft.set}>{draft.set} (saved)</option> : null}
                  {sets.map(({ definition, disabledReason }) => (
                    <option key={definition.id} value={definition.name} disabled={Boolean(disabledReason) && definition.name !== draft.set}>
                      {definition.name} ({definition.entity_field} → {definition.value_field}){disabledReason ? ` — ${disabledReason}` : ""}
                    </option>
                  ))}
                </select>
                <span className="block text-[12px] text-slate-500">
                  {selectedSet
                    ? `Records ${selectedSet.definition.value_field} per ${selectedSet.definition.entity_field}; retention ${selectedSet.definition.retention_days} days.`
                    : "Only active sets of the trigger object can be used."}
                </span>
                <ManageDefinitionsLink anchor="seen-value-sets">Manage seen-value sets</ManageDefinitionsLink>
              </label>
            )}

            {spec.stat ? (
              <label className="block space-y-2">
                <span className="text-[13px] font-medium text-slate-700">Statistic</span>
                {stats.length === 0 ? (
                  <Input aria-label="Statistic" value={draft.stat} onChange={(event) => onChange({ ...draft, stat: event.target.value.trim() })} placeholder="Statistic name" className="h-10 min-w-0 rounded-sm border-slate-300" />
                ) : (
                <select aria-label="Statistic" className={control} value={draft.stat} onChange={(event) => onChange({ ...draft, stat: event.target.value })}>
                  <option value="">Select a statistic</option>
                  {draft.stat && !statListed ? <option value={draft.stat}>{draft.stat} (saved)</option> : null}
                  {stats.map((stat) => (
                    <option key={stat.name} value={stat.name} disabled={stat.values && Boolean(selectedProfile?.countOnly)}>
                      {stat.known ? `${stat.label} · ${stat.name}` : stat.name}
                    </option>
                  ))}
                </select>
                )}
                <span className="block text-[12px] text-slate-500">
                  {draft.functionName === "ratio_to_baseline"
                    ? "Location statistics only. Choose one in the numerator's unit, for example a value-per-hour percentile for an hourly sum."
                    : `Selected: ${statisticLabel(draft.stat) || "none"}. Winsorized statistics are capped at the profile cap; raw statistics are exact.`}
                </span>
              </label>
            ) : null}

            {draft.functionName === "is_novel" ? (
              <div className="space-y-2">
                <span className="text-[13px] font-medium text-slate-700">Lookback</span>
                {draft.lookbackRaw !== null ? (
                  <div className="space-y-1 text-[12px] text-slate-600">
                    <p>Saved lookback: <code>{draft.lookbackRaw}</code></p>
                    <button type="button" className="font-medium text-[#1f4f96]" onClick={() => onChange({ ...draft, lookbackRaw: null })}>Replace with days or hours</button>
                  </div>
                ) : (
                  <div className="flex gap-2">
                    <Input
                      aria-label="Lookback"
                      type="number"
                      min={1}
                      step={1}
                      value={Number.isFinite(draft.lookbackAmount) && draft.lookbackAmount > 0 ? String(draft.lookbackAmount) : ""}
                      onChange={(event) => onChange({ ...draft, lookbackAmount: event.target.value ? Number(event.target.value) : 0 })}
                      className="h-10 min-w-0 rounded-sm border-slate-300"
                    />
                    <select aria-label="Lookback unit" className={`${control} w-auto`} value={draft.lookbackUnit} onChange={(event) => onChange({ ...draft, lookbackUnit: event.target.value as LookbackUnit })}>
                      <option value="days">days</option>
                      <option value="hours">hours</option>
                    </select>
                  </div>
                )}
                <span className="block text-[12px] text-slate-500">
                  Saved as <code>{lookbackConstant(draft)}</code>.{maxDays !== null ? ` At most ${Number.isInteger(maxDays) ? maxDays : maxDays.toFixed(2)} days.` : ""} The answer is unknown (the rule is skipped) when the window starts before the set&apos;s coverage or more than its retention before the evaluation time, or the entity exceeded the set&apos;s value cap.
                </span>
              </div>
            ) : null}
          </div>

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
            disabled={errors.length > 0}
            onClick={() => {
              if (errors.length > 0) return;
              onSave(createFunctionOperand({ ast: buildStatisticalAst(draft, operandAst), label: draft.label.trim() }));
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
