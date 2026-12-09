"use client";

import { useState } from "react";
import { useMutation } from "@tanstack/react-query";
import { anomalyApi, type AnomalyFeature, type AnomalyFeatureKind, type AnomalyFeatureSetVersion } from "@/lib/anomaly-api";
import type { JSONValue, RuleFunction } from "@/lib/decision-engine-api";
import { useAssembledDataModelQuery } from "@/lib/data-model-query";
import { compileExpressionTree, expressionHasEmpty, parseExpressionTree, positionalFunctions, type ExprNode } from "@/lib/expression-tree";
import { FEATURE_SCOPE, featureEncoding, splitFeatureSetErrors } from "@/lib/feature-expression";
import type { RuleCatalogue } from "@/lib/rule-catalogue";
import { useRuleCatalogue } from "@/lib/rule-catalogue-query";
import { summarizeRuleAstNode } from "@/lib/rule-builder";
import { ExpressionTreeEditor, type ExpressionFieldOption } from "@/components/detection/expression-tree-editor";
import { errorText, inputClass, Notice, primaryButton, secondaryButton, textareaClass, useModels } from "./shared";

// Feature expressions are rule-language AST nodes over the trigger object.
// They are built visually from fields, constants and positional catalogue
// functions (the rule builder's picker, without a scenario); an expression the
// visual editor cannot hold exactly (named arguments, for example statistical
// baselines or Aggregators) is edited as the AST JSON the API takes. The engine
// validates every expression (types, allowed functions, data model).

const NAME = /^[a-z][a-z0-9_]{0,62}$/;
const MAX_FEATURES = 64;

/** In visual mode `tree` is the expression; in JSON mode `expression` is. */
type FeatureDraft = { key: number; name: string; kind: AnomalyFeatureKind; mode: "visual" | "json"; tree: ExprNode; expression: string; categories: string; impute: string; missingIndicator: boolean };

let nextKey = 1;
function draftFrom(catalogue: RuleCatalogue, feature?: AnomalyFeature): FeatureDraft {
  const tree = feature ? parseExpressionTree(feature.expression, catalogue, FEATURE_SCOPE) : { kind: "empty" as const };
  return {
    key: nextKey++,
    name: feature?.name ?? "",
    kind: feature?.kind ?? "numeric",
    mode: tree ? "visual" : "json",
    tree: tree ?? { kind: "empty" },
    expression: feature ? JSON.stringify(feature.expression, null, 2) : "",
    categories: feature?.categories?.join(", ") ?? "",
    impute: feature?.null_policy?.impute !== undefined ? String(feature.null_policy.impute) : "",
    missingIndicator: Boolean(feature?.null_policy?.missing_indicator),
  };
}

function parseExpression(text: string): { value?: JSONValue; error?: string } {
  if (!text.trim()) return { error: "Enter the expression." };
  try {
    const value = JSON.parse(text) as JSONValue;
    if (!value || typeof value !== "object" || Array.isArray(value)) return { error: "The expression must be one AST node (a JSON object)." };
    return { value };
  } catch {
    return { error: "The expression is not valid JSON." };
  }
}

function visualExpression(tree: ExprNode): { value?: JSONValue; error?: string } {
  if (tree.kind === "empty") return { error: "Choose what the feature computes." };
  if (expressionHasEmpty(tree)) return { error: "Fill every input of the expression." };
  if (tree.kind === "constant") return { error: "The expression must be a field or a function, not a constant." };
  return { value: compileExpressionTree(tree) as JSONValue };
}

function draftExpression(draft: FeatureDraft) {
  return draft.mode === "visual" ? visualExpression(draft.tree) : parseExpression(draft.expression);
}

function toFeature(draft: FeatureDraft): { feature?: AnomalyFeature; errors: string[] } {
  const errors: string[] = [];
  const label = draft.name || "unnamed feature";
  if (!NAME.test(draft.name)) errors.push(`${label}: the name must start with a lowercase letter and use lowercase letters, digits and underscores (at most 63).`);
  const expression = draftExpression(draft);
  if (expression.error) errors.push(`${label}: ${expression.error}`);
  const categories = draft.categories.split(",").map((item) => item.trim()).filter(Boolean);
  if (draft.kind === "categorical" && (categories.length < 1 || categories.length > 64 || new Set(categories).size !== categories.length)) errors.push(`${label}: a categorical feature needs 1 to 64 distinct categories.`);
  const impute = draft.impute.trim() ? Number(draft.impute) : undefined;
  if (impute !== undefined && !Number.isFinite(impute)) errors.push(`${label}: the impute value must be a number.`);
  if (errors.length) return { errors };
  const nullPolicy = { ...(impute !== undefined ? { impute } : {}), ...(draft.missingIndicator ? { missing_indicator: true } : {}) };
  return {
    errors,
    feature: {
      name: draft.name,
      kind: draft.kind,
      expression: expression.value as JSONValue,
      ...(draft.kind === "categorical" ? { categories } : {}),
      ...(Object.keys(nullPolicy).length ? { null_policy: nullPolicy } : {}),
    },
  };
}

function FeatureRow({ draft, index, catalogue, fields, functions, serverErrors, onChange, onRemove, canRemove }: {
  draft: FeatureDraft; index: number; catalogue: RuleCatalogue; fields: ExpressionFieldOption[]; functions: RuleFunction[]; serverErrors: string[];
  onChange: (draft: FeatureDraft) => void; onRemove: () => void; canRemove: boolean;
}) {
  const [modeError, setModeError] = useState("");
  const parsed = draftExpression(draft);
  const summary = draft.mode === "json" && parsed.value ? summarizeRuleAstNode(parsed.value) : null;
  const categories = draft.categories.split(",").map((item) => item.trim()).filter(Boolean);
  const impute = draft.impute.trim() && Number.isFinite(Number(draft.impute)) ? Number(draft.impute) : undefined;
  const encoding = featureEncoding({ name: draft.name, kind: draft.kind, categories, null_policy: { ...(impute !== undefined ? { impute } : {}), ...(draft.missingIndicator ? { missing_indicator: true } : {}) } });
  const toJson = () => {
    setModeError("");
    const compiled = draft.tree.kind === "empty" ? null : compileExpressionTree(draft.tree);
    onChange({ ...draft, mode: "json", expression: compiled ? JSON.stringify(compiled, null, 2) : draft.expression });
  };
  const toVisual = () => {
    const json = parseExpression(draft.expression);
    if (!draft.expression.trim()) { setModeError(""); return onChange({ ...draft, mode: "visual", tree: { kind: "empty" } }); }
    const tree = json.value ? parseExpressionTree(json.value, catalogue, FEATURE_SCOPE) : null;
    if (!tree) return setModeError(json.error ?? "This expression uses parts the visual editor cannot show without changing them (for example named arguments). Keep editing it as JSON.");
    setModeError("");
    onChange({ ...draft, mode: "visual", tree });
  };
  return (
    <fieldset className="space-y-3 rounded-xl border border-slate-200 p-4">
      <legend className="px-1 text-[13px] font-semibold text-slate-700">Feature {index + 1}</legend>
      <div className="grid gap-3 md:grid-cols-[minmax(0,1fr)_180px]">
        <label className="block space-y-1"><span className="text-[13px] font-medium text-slate-700">Name</span><input aria-label={`Feature ${index + 1} name`} className={inputClass} value={draft.name} onChange={(event) => onChange({ ...draft, name: event.target.value })} /></label>
        <label className="block space-y-1"><span className="text-[13px] font-medium text-slate-700">Kind</span>
          <select aria-label={`Feature ${index + 1} kind`} className={inputClass} value={draft.kind} onChange={(event) => onChange({ ...draft, kind: event.target.value as AnomalyFeatureKind })}>
            <option value="numeric">numeric (a number)</option><option value="boolean">boolean (1/0)</option><option value="categorical">categorical (index in categories)</option>
          </select>
        </label>
      </div>
      <div className="space-y-1">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <span className="text-[13px] font-medium text-slate-700">Expression</span>
          <label className="flex items-center gap-2 text-[12px] text-slate-600"><input type="checkbox" aria-label={`Feature ${index + 1} edit as JSON`} checked={draft.mode === "json"} onChange={(event) => (event.target.checked ? toJson() : toVisual())} /> Edit as JSON (advanced)</label>
        </div>
        {draft.mode === "visual" ? (
          <ExpressionTreeEditor label={`Feature ${index + 1} expression`} value={draft.tree} fields={fields} functions={functions} constants={FEATURE_SCOPE.constants} onChange={(tree) => onChange({ ...draft, tree })} />
        ) : (
          <>
            <textarea aria-label={`Feature ${index + 1} expression`} rows={4} spellCheck={false} className={`${textareaClass} font-mono text-[12px]`} value={draft.expression} onChange={(event) => onChange({ ...draft, expression: event.target.value })} placeholder={'{"function": "Payload", "children": [{"constant": "amount"}]}'} />
            <span className="block text-[12px] text-slate-500">{parsed.error ? parsed.error : `Reads as: ${summary ?? "an expression the summary cannot render; the engine validates it"}`}</span>
          </>
        )}
        {draft.mode === "visual" && parsed.error ? <span className="block text-[12px] text-slate-500">{parsed.error}</span> : null}
        {modeError ? <p role="alert" className="text-[12px] text-amber-800">{modeError}</p> : null}
      </div>
      <div className="grid gap-3 md:grid-cols-3">
        {draft.kind === "categorical" ? <label className="block space-y-1 md:col-span-3"><span className="text-[13px] font-medium text-slate-700">Categories</span><input aria-label={`Feature ${index + 1} categories`} className={inputClass} value={draft.categories} onChange={(event) => onChange({ ...draft, categories: event.target.value })} placeholder="web, mobile, pos" /><span className="block text-[12px] text-slate-500">Any other value encodes as the number of categories.</span></label> : null}
        <label className="block space-y-1"><span className="text-[13px] font-medium text-slate-700">Impute when missing</span><input aria-label={`Feature ${index + 1} impute`} className={inputClass} inputMode="decimal" value={draft.impute} onChange={(event) => onChange({ ...draft, impute: event.target.value })} placeholder="None" /></label>
        <label className="flex items-center gap-2 self-end pb-2 text-[13px] text-slate-700"><input type="checkbox" checked={draft.missingIndicator} onChange={(event) => onChange({ ...draft, missingIndicator: event.target.checked })} /> Add a missing-value input ({draft.name || "name"}__missing)</label>
        {canRemove ? <button type="button" className={`${secondaryButton} self-end`} onClick={onRemove}>Remove feature</button> : null}
      </div>
      <p aria-label={`Feature ${index + 1} encoding`} className="text-[12px] text-slate-600">Model input{encoding.inputs.length === 1 ? "" : "s"}: <code>{encoding.inputs.join(", ")}</code> · encoded as {encoding.text}.</p>
      {serverErrors.length ? <div role="alert" aria-label={`Feature ${index + 1} problems`} className="rounded-md border border-red-200 bg-red-50 px-3 py-2 text-[12px] text-red-800">{serverErrors.map((error) => <p key={error}>The engine refused this feature: {error}</p>)}</div> : null}
    </fieldset>
  );
}

/**
 * Authors a feature set version. With `base` the name and object type are
 * fixed and its features are the starting point; the engine returns the
 * existing version when the definition is identical.
 */
export function FeatureSetVersionEditor({ base, onCreated, onCancel }: { base?: AnomalyFeatureSetVersion; onCreated: (version: AnomalyFeatureSetVersion, created: boolean) => void; onCancel?: () => void }) {
  const { tenant } = useModels();
  const ruleCatalogue = useRuleCatalogue();
  const model = useAssembledDataModelQuery(tenant);
  const [name, setName] = useState(base?.feature_set_name ?? "");
  const [objectType, setObjectType] = useState(base?.object_type ?? "");
  const [description, setDescription] = useState("");
  const [status, setStatus] = useState<"collecting" | "serving">("collecting");
  const [features, setFeatures] = useState<FeatureDraft[] | null>(null);
  // Saved expressions are opened visually only once the catalogue is known, so none is misread as unsupported.
  if (features === null && !ruleCatalogue.isLoading) {
    setFeatures(base?.features.length ? base.features.map((feature) => draftFrom(ruleCatalogue.catalogue, feature)) : [draftFrom(ruleCatalogue.catalogue)]);
  }
  const table = Object.values(model.data?.data_model.tables ?? {}).find((item) => item.name === objectType.trim());
  const fields: ExpressionFieldOption[] = Object.values(table?.fields ?? {})
    .filter((field) => !field.archived)
    .map((field) => ({ name: field.name, type: field.data_type }))
    .sort((left, right) => left.name.localeCompare(right.name));
  const functions = positionalFunctions(ruleCatalogue.catalogue, ruleCatalogue.features, FEATURE_SCOPE);
  const drafts = features ?? [];
  const converted = drafts.map(toFeature);
  const errors = [
    ...(!NAME.test(name) ? ["Feature set name: start with a lowercase letter and use lowercase letters, digits and underscores."] : []),
    ...(!objectType.trim() ? ["Enter the object type the features read."] : []),
    ...(new Set(drafts.map((item) => item.name)).size !== drafts.length ? ["Feature names must be unique."] : []),
    ...converted.flatMap((item) => item.errors),
  ];
  const mutation = useMutation({
    mutationFn: () => anomalyApi.createFeatureSetVersion(tenant, {
      name,
      object_type: objectType.trim(),
      ...(description.trim() ? { description: description.trim() } : {}),
      features: converted.map((item) => item.feature!),
      status,
    }),
    onSuccess: (result) => onCreated(result.feature_set_version, result.created),
  });
  const serverErrors = mutation.isError
    ? splitFeatureSetErrors(errorText(mutation.error))
    : { byFeature: new Map<string, string[]>(), general: [] as string[] };
  return (
    <form
      aria-label={base ? "New feature set version" : "New feature set"}
      className="space-y-4"
      onSubmit={(event) => {
        event.preventDefault();
        if (errors.length === 0) mutation.mutate();
      }}
    >
      <div className="grid gap-3 md:grid-cols-2">
        <label className="block space-y-1"><span className="text-[13px] font-medium text-slate-700">Feature set name</span><input aria-label="Feature set name" className={inputClass} value={name} disabled={Boolean(base)} onChange={(event) => setName(event.target.value)} /></label>
        <label className="block space-y-1"><span className="text-[13px] font-medium text-slate-700">Object type</span><input aria-label="Object type" className={inputClass} value={objectType} disabled={Boolean(base)} onChange={(event) => setObjectType(event.target.value)} placeholder="transactions" /></label>
        {!base ? <label className="block space-y-1 md:col-span-2"><span className="text-[13px] font-medium text-slate-700">Description</span><input aria-label="Description" className={inputClass} maxLength={2000} value={description} onChange={(event) => setDescription(event.target.value)} /></label> : null}
        <label className="block space-y-1"><span className="text-[13px] font-medium text-slate-700">Initial status</span>
          <select aria-label="Initial status" className={inputClass} value={status} onChange={(event) => setStatus(event.target.value as "collecting" | "serving")}>
            <option value="collecting">collecting (log vectors only)</option><option value="serving">serving (log and let models score)</option>
          </select>
        </label>
      </div>
      <p className="text-[12px] text-slate-500">Features are evaluated once per decision of the object type with v2 semantics. Allowed: pure functions, cached local reads (lists, tags, IP flags and geo, risk signals), statistical baselines and at most 8 Aggregators per set. anomaly_score, past_decision_count, related lookups, fuzzy matching, string building, ScoreComputation and Switch are refused.</p>
      {features === null ? <p className="text-[13px] text-slate-500">Loading the function catalogue…</p> : null}
      {!model.data && !model.error ? null : !table && objectType.trim() ? <p className="text-[12px] text-slate-500">“{objectType.trim()}” is not a table of the data model, so no fields are offered; the engine checks every field when the version is created.</p> : null}
      {model.error ? <p className="text-[12px] text-amber-800">Fields could not be loaded ({errorText(model.error)}); fields are not offered in the visual editor until they load.</p> : null}
      {drafts.map((draft, index) => (
        <FeatureRow key={draft.key} draft={draft} index={index} catalogue={ruleCatalogue.catalogue} fields={fields} functions={functions}
          serverErrors={serverErrors.byFeature.get(draft.name) ?? []} canRemove={drafts.length > 1}
          onChange={(next) => setFeatures(drafts.map((item) => (item.key === draft.key ? next : item)))}
          onRemove={() => setFeatures(drafts.filter((item) => item.key !== draft.key))} />
      ))}
      {features !== null && drafts.length < MAX_FEATURES ? <button type="button" className={secondaryButton} onClick={() => setFeatures([...drafts, draftFrom(ruleCatalogue.catalogue)])}>Add feature</button> : null}
      {errors.length ? <Notice tone="warning" label="Fix before saving">{errors.map((error) => <p key={error}>{error}</p>)}</Notice> : null}
      {mutation.isError ? (
        <Notice tone="error">
          {serverErrors.byFeature.size ? "The engine refused the version; the problems are shown under each feature." : "The engine refused the version."}
          {serverErrors.general.map((error) => <span key={error} className="block">{error}</span>)}
        </Notice>
      ) : null}
      <div className="flex gap-2">
        <button type="submit" className={primaryButton} disabled={features === null || mutation.isPending || errors.length > 0}>{mutation.isPending ? "Saving…" : base ? "Create version" : "Create feature set"}</button>
        {onCancel ? <button type="button" className={secondaryButton} onClick={onCancel}>Cancel</button> : null}
      </div>
    </form>
  );
}
