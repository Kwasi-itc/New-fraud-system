"use client";

import type { RuleFunction } from "@/lib/decision-engine-api";
import { SUBJECT_SCOPE, type SubjectNode } from "@/lib/subject-expression";
import { ExpressionTreeEditor, type ExpressionFieldOption } from "./expression-tree-editor";

/** A risk signal's text-valued subject expression. */
export function SubjectExpressionEditor({ value, fields, functions, onChange }: {
  value: SubjectNode;
  fields: ExpressionFieldOption[];
  functions: RuleFunction[];
  onChange: (value: SubjectNode) => void;
}) {
  return <ExpressionTreeEditor label="Subject expression" value={value} fields={fields} functions={functions} constants={SUBJECT_SCOPE.constants} onChange={onChange} />;
}
