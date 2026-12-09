"use client";

import { useId, useState } from "react";
import { Plus, Trash2 } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { RISK_SUBJECT_TYPE_SUGGESTIONS } from "@/lib/platform-functions";
import { useRuleCatalogue } from "@/lib/rule-catalogue-query";
import { summarizeRuleAstNode } from "@/lib/rule-builder";
import { compileSubjectExpression, parseSubjectExpression, subjectFunctions } from "@/lib/subject-expression";
import { SubjectExpressionEditor } from "./subject-expression-editor";

import {
  createRiskSignal,
  usesSubjectExpression,
  MAX_RISK_SIGNAL_WEIGHT,
  MAX_RISK_SIGNALS_PER_RULE,
  preferredTtlUnit,
  riskSignalErrors,
  TTL_UNIT_SECONDS,
  type TtlUnit,
  type WorkflowRiskSignal,
} from "./workflow-risk-signals";

export type RiskSubjectFieldOption = { name: string; type: string };

/**
 * Trigger-object fields that can identify a subject. `fields` is null while
 * the scenario or data model is unavailable; `message` then explains why.
 */
export type RiskSubjectFields = { fields: RiskSubjectFieldOption[] | null; message?: string };

const control = "h-10 min-w-0 w-full rounded-xl border border-slate-200 bg-white px-3 text-[14px] text-slate-900 outline-none";
const outlineButton = "h-9 rounded-xl border-slate-200 px-3.5 text-[13px] shadow-none";

function RiskSignalRow({ index, signal, subjectFields, onChange, onRemove }: {
  index: number;
  signal: WorkflowRiskSignal;
  subjectFields: RiskSubjectFields;
  onChange: (signal: WorkflowRiskSignal) => void;
  onRemove: () => void;
}) {
  const suggestionsId = useId();
  const [weightText, setWeightText] = useState(String(signal.weight));
  const [unit, setUnit] = useState<TtlUnit>(() => preferredTtlUnit(signal.ttl_seconds));
  const amount = signal.ttl_seconds / TTL_UNIT_SECONDS[unit];
  // Keep a partial entry such as "-" while typing, but follow external resets
  // (for example Cancel restoring the saved rule).
  const typed = Number(weightText);
  const shownWeight = typed === signal.weight || (signal.weight === 0 && (!weightText.trim() || !Number.isFinite(typed))) ? weightText : String(signal.weight);
  const fieldNames = subjectFields.fields ? new Set(subjectFields.fields.map(field => field.name)) : null;
  const { catalogue, features } = useRuleCatalogue();
  const errors = riskSignalErrors(signal, fieldNames, catalogue);
  const expression = usesSubjectExpression(signal);
  const editable = expression ? parseSubjectExpression(signal.subject_expression, catalogue) : null;
  const currentField = signal.subject_field ?? "";
  const fieldListed = !!subjectFields.fields?.some(field => field.name === currentField);

  return (
    <section aria-label={`Risk signal ${index + 1}`} className="space-y-3 rounded-xl border border-slate-200 bg-slate-50/60 p-3">
      <div className="flex items-center justify-between gap-2">
        <span className="text-[13px] font-semibold text-slate-700">Signal {index + 1}</span>
        <button type="button" aria-label={`Remove risk signal ${index + 1}`} onClick={onRemove} className="rounded-lg p-2 text-slate-500 hover:bg-slate-100"><Trash2 className="size-4" /></button>
      </div>
      <div className="grid gap-3">
        <label className="block space-y-1">
          <span className="text-[12px] font-medium text-slate-600">Subject type</span>
          <Input aria-label="Subject type" list={suggestionsId} maxLength={64} value={signal.subject_type}
            onChange={event => onChange({ ...signal, subject_type: event.target.value.trim() })}
            className="h-10 rounded-xl border-slate-200 text-[14px] shadow-none" />
          <datalist id={suggestionsId}>{RISK_SUBJECT_TYPE_SUGGESTIONS.map(item => <option key={item} value={item} />)}</datalist>
        </label>
        <fieldset className="space-y-2">
          <legend className="text-[12px] font-medium text-slate-600">Subject</legend>
          <div role="radiogroup" aria-label="Subject source" className="flex gap-4 text-[13px] text-slate-700">
            <label className="flex items-center gap-1.5"><input type="radio" name={`${suggestionsId}-source`} checked={!expression}
              onChange={() => onChange({ ...signal, subject_expression: undefined, subject_field: signal.subject_field ?? "" })} />Trigger field</label>
            <label className="flex items-center gap-1.5"><input type="radio" name={`${suggestionsId}-source`} checked={expression}
              onChange={() => onChange({ ...signal, subject_field: undefined, subject_expression: signal.subject_field ? { function: "Payload", children: [{ constant: signal.subject_field }] } : null })} />Expression</label>
          </div>
          {expression ? (editable ? (
            <SubjectExpressionEditor value={editable} fields={subjectFields.fields ?? []} functions={subjectFunctions(catalogue, features)}
              onChange={next => onChange({ ...signal, subject_expression: compileSubjectExpression(next) })} />
          ) : (
            <div className="space-y-1 text-[13px]">
              <p aria-label="Subject expression" className="break-words rounded-xl border border-slate-200 bg-white px-3 py-2 font-mono text-[12px] text-slate-800">
                {summarizeRuleAstNode(signal.subject_expression) ?? JSON.stringify(signal.subject_expression)}
              </p>
              <p className="text-[12px] text-slate-500">This expression uses parts this editor cannot change (for example named inputs or functions with named arguments). It is kept unchanged when you save; choose Trigger field or rebuild it to replace it.</p>
              <button type="button" className="text-[12px] font-medium text-[#1f4f96]" onClick={() => onChange({ ...signal, subject_expression: null })}>Rebuild the expression</button>
            </div>
          )) : (
            <label className="block space-y-1">
              <span className="sr-only">Subject field</span>
              <select aria-label="Subject field" value={currentField} onChange={event => onChange({ ...signal, subject_field: event.target.value })} className={control}>
                <option value="">Select a trigger field</option>
                {currentField && !fieldListed && <option value={currentField}>{currentField} (saved)</option>}
                {(subjectFields.fields ?? []).map(field => <option key={field.name} value={field.name}>{field.name} · {field.type === "ip_address" ? "IP address" : "text"}</option>)}
              </select>
            </label>
          )}
          {subjectFields.message && <span className="block text-[12px] text-slate-500">{subjectFields.message}</span>}
          {expression && <p className="text-[12px] text-slate-500">The expression must give text or an IP address. If it gives nothing for a decision, no signal is written for that decision.</p>}
        </fieldset>
        <label className="block space-y-1">
          <span className="text-[12px] font-medium text-slate-600">Signal name</span>
          <Input aria-label="Signal name" maxLength={100} placeholder="declined_payment" value={signal.signal}
            onChange={event => onChange({ ...signal, signal: event.target.value.trim() })}
            className="h-10 rounded-xl border-slate-200 text-[14px] shadow-none" />
        </label>
        <div className="grid grid-cols-2 gap-3">
          <label className="block space-y-1">
            <span className="text-[12px] font-medium text-slate-600">Weight</span>
            <Input aria-label="Weight" type="number" step={1} min={-MAX_RISK_SIGNAL_WEIGHT} max={MAX_RISK_SIGNAL_WEIGHT} value={shownWeight}
              onChange={event => {
                setWeightText(event.target.value);
                const parsed = Number(event.target.value);
                // An empty or partial entry is stored as 0, which validation rejects.
                onChange({ ...signal, weight: event.target.value.trim() && Number.isFinite(parsed) ? parsed : 0 });
              }}
              className="h-10 rounded-xl border-slate-200 text-[14px] shadow-none" />
          </label>
          <div className="space-y-1">
            <span className="text-[12px] font-medium text-slate-600">Lifetime</span>
            <div className="flex gap-2">
              <Input aria-label="Lifetime" type="number" step={1} min={1} value={Number.isFinite(amount) ? String(Math.round(amount * 1000) / 1000) : ""}
                onChange={event => {
                  const parsed = Number(event.target.value);
                  onChange({ ...signal, ttl_seconds: event.target.value.trim() && Number.isFinite(parsed) ? Math.round(parsed * TTL_UNIT_SECONDS[unit]) : 0 });
                }}
                className="h-10 min-w-0 rounded-xl border-slate-200 text-[14px] shadow-none" />
              <select aria-label="Lifetime unit" value={unit} className={`${control} w-auto`}
                onChange={event => {
                  const next = event.target.value as TtlUnit;
                  setUnit(next);
                  // Keep the number the author typed and reinterpret it in the new unit.
                  onChange({ ...signal, ttl_seconds: Math.round(amount * TTL_UNIT_SECONDS[next]) });
                }}>
                <option value="minutes">minutes</option><option value="hours">hours</option><option value="days">days</option>
              </select>
            </div>
          </div>
        </div>
      </div>
      {errors.length > 0 && <div role="alert" className="space-y-1 rounded-xl border border-red-200 bg-red-50 px-3 py-2 text-[12px] text-red-700">{errors.map(error => <p key={error}>{error}</p>)}</div>}
    </section>
  );
}

export function WorkflowRiskSignalEditor({ signals, minimum, subjectFields, onChange }: {
  signals: WorkflowRiskSignal[];
  minimum: number;
  subjectFields: RiskSubjectFields;
  onChange: (signals: WorkflowRiskSignal[]) => void;
}) {
  const defaultField = subjectFields.fields?.length === 1 ? subjectFields.fields[0].name : "";
  return (
    <div className="space-y-3" role="group" aria-label="Risk signals">
      <div className="flex items-center justify-between gap-3">
        <span className="text-[14px] font-semibold text-slate-950">Set risk signals</span>
        <Button type="button" variant="outline" className={outlineButton} disabled={signals.length >= MAX_RISK_SIGNALS_PER_RULE}
          onClick={() => onChange([...signals, createRiskSignal(defaultField)])}><Plus className="size-4" />Add signal</Button>
      </div>
      <p className="text-[12px] text-slate-500">
        Each signal adds its weight to <code>risk_signal_score</code> for the subject until it expires. Rules in later decisions read it with Risk signal score or Has risk signal. Up to {MAX_RISK_SIGNALS_PER_RULE} signals.
      </p>
      {signals.length < minimum && <p role="alert" className="text-[12px] text-red-700">Add at least {minimum === 1 ? "one signal" : `${minimum} signals`}.</p>}
      {signals.map((signal, index) => (
        <RiskSignalRow key={signal.id} index={index} signal={signal} subjectFields={subjectFields}
          onChange={next => onChange(signals.map(item => item.id === signal.id ? next : item))}
          onRemove={() => onChange(signals.filter(item => item.id !== signal.id))} />
      ))}
    </div>
  );
}
