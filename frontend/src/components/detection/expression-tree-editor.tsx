"use client";

import type { RuleFunction } from "@/lib/decision-engine-api";
import {
  describeExpressionTree,
  emptyFunctionNode,
  MAX_EXPRESSION_TREE_DEPTH,
  type ConstantKind,
  type ExprNode,
} from "@/lib/expression-tree";
import { RuleOperandSelector, type OperandOption, type OperandOptionGroup } from "./rule-operand-selector";
import { buildLiteralSearchOptions, decodeLiteralSelection } from "./rule-operand-sources";

// Builds a rule-language expression with the rule builder's operand picker.
// It depends only on the fields, functions and constant kinds it is given,
// not on a scenario's rule-editing state.

export type ExpressionFieldOption = { name: string; type: string };

const FIELD_TYPE_LABELS: Record<string, string> = { ip_address: "IP address", string: "Text", float: "Number", int: "Number", bool: "Boolean", timestamp: "Timestamp" };

function selection(node: ExprNode) {
  if (node.kind === "field") return `field:${node.field}`;
  if (node.kind === "constant") return `literal:${typeof node.value}:${String(node.value)}`;
  if (node.kind === "function") return `function:${node.name}`;
  return "";
}

function constantFrom(value: string): ExprNode | null {
  const literal = decodeLiteralSelection(value);
  if (!literal) return null;
  if (literal.valueType === "number") return Number.isFinite(Number(literal.rawValue)) ? { kind: "constant", value: Number(literal.rawValue) } : null;
  if (literal.valueType === "boolean") return { kind: "constant", value: literal.rawValue === "true" };
  return { kind: "constant", value: literal.rawValue };
}

type SlotProps = {
  label: string;
  node: ExprNode;
  fields: ExpressionFieldOption[];
  functions: RuleFunction[];
  constants: ReadonlySet<ConstantKind>;
  depth: number;
  onChange: (node: ExprNode) => void;
};

function Slot({ label, node, fields, functions, constants, depth, onChange }: SlotProps) {
  const fieldOptions: OperandOption[] = fields.map((field) => ({ value: `field:${field.name}`, label: field.name, meta: `${FIELD_TYPE_LABELS[field.type] ?? field.type} field`, keywords: [field.name] }));
  // Functions are offered while another level fits within the depth bound.
  const functionOptions: OperandOption[] = depth < MAX_EXPRESSION_TREE_DEPTH
    ? functions.map((fn) => ({ value: `function:${fn.name}`, label: fn.name, meta: fn.description, keywords: [fn.name, fn.category] }))
    : [];
  const options = [...fieldOptions, ...functionOptions];
  if (node.kind === "constant") options.push({ value: selection(node), label: JSON.stringify(node.value), meta: "Constant" });
  const groups: OperandOptionGroup[] = [
    { id: "fields", label: "Trigger fields", options: fieldOptions },
    ...(functionOptions.length ? [{ id: "functions", label: "Functions", options: functionOptions }] : []),
  ];
  const choose = (value: string) => {
    if (value.startsWith("field:")) return onChange({ kind: "field", field: value.slice("field:".length) });
    if (value.startsWith("function:")) {
      const fn = functions.find((item) => item.name === value.slice("function:".length));
      if (fn) onChange(emptyFunctionNode(fn));
      return;
    }
    const constant = constantFrom(value);
    if (constant) onChange(constant);
  };
  const literalSearch = (search: string) => {
    if (!search.trim()) return [];
    return buildLiteralSearchOptions(search).filter((option) => {
      const kind = option.value.split(":")[1] as ConstantKind;
      return constants.has(kind);
    });
  };
  const fn = node.kind === "function" ? functions.find((item) => item.name === node.name) : undefined;
  const argumentLabel = (index: number) => {
    // Catalogue positions are 1-based.
    const argument = fn?.arguments.find((item) => item.position === index + 1) ?? fn?.arguments[index];
    return argument?.name ?? `input ${index + 1}`;
  };
  return (
    <div className="space-y-2">
      <div aria-label={label} role="group">
        <RuleOperandSelector
          value={selection(node)}
          options={options}
          groups={groups}
          placeholder="Choose a field or function"
          searchPlaceholder="Search fields and functions, or type a value"
          emptyLabel="No matching field or function"
          searchOptionsBuilder={literalSearch}
          invalid={node.kind === "empty"}
          onChange={choose}
        />
      </div>
      {node.kind === "function" && node.args.length > 0 ? (
        <div className="space-y-2 border-l-2 border-blue-100 pl-3">
          {node.args.map((arg, index) => (
            <div key={index} className="space-y-1">
              <span className="text-[12px] text-slate-500">{node.name} · {argumentLabel(index)}</span>
              <Slot label={`${label} › ${node.name} ${argumentLabel(index)}`} node={arg} fields={fields} functions={functions} constants={constants} depth={depth + 1}
                onChange={(next) => onChange({ ...node, args: node.args.map((item, i) => (i === index ? next : item)) })} />
            </div>
          ))}
        </div>
      ) : null}
    </div>
  );
}

export function ExpressionTreeEditor({ label, value, fields, functions, constants, onChange }: {
  label: string;
  value: ExprNode;
  fields: ExpressionFieldOption[];
  functions: RuleFunction[];
  constants: ReadonlySet<ConstantKind>;
  onChange: (value: ExprNode) => void;
}) {
  return (
    <div className="space-y-2">
      <Slot label={label} node={value} fields={fields} functions={functions} constants={constants} depth={1} onChange={onChange} />
      <p className="text-[12px] text-slate-600">Reads as: <code aria-label={`${label} reads as`} className="font-mono text-slate-900">{describeExpressionTree(value)}</code></p>
    </div>
  );
}
