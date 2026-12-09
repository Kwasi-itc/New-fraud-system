import type { RuleFunction } from "@/lib/decision-engine-api";
import { isFunctionAvailable, type RuleCatalogue, type TenantFeatures } from "@/lib/rule-catalogue";

// A rule-language expression edited as a tree of trigger fields, constants and
// positional catalogue functions, independent of any scenario. Used for
// risk-signal subjects and anomaly features. An AST the tree cannot hold
// exactly (named children, functions with named arguments, unknown functions)
// does not parse, so callers keep it as JSON instead of altering it.

export const MAX_EXPRESSION_TREE_DEPTH = 4;

export type ConstantKind = "string" | "number" | "boolean";

export type ExprNode =
  | { kind: "empty" }
  | { kind: "field"; field: string }
  | { kind: "constant"; value: string | number | boolean }
  | { kind: "function"; name: string; args: ExprNode[] };

/** What an editor may compose: function return types (null = any), data reads, constant kinds. */
export type ExpressionScope = {
  returnTypes: ReadonlySet<string> | null;
  allowDataRead: boolean;
  constants: ReadonlySet<ConstantKind>;
};

type AstNode = { function?: unknown; name?: unknown; constant?: unknown; children?: unknown; named_children?: unknown };

function record(value: unknown): value is AstNode {
  return !!value && typeof value === "object" && !Array.isArray(value);
}

function functionFits(fn: RuleFunction, scope: ExpressionScope) {
  return fn.name !== "Payload" &&
    typeof fn.positional_arity === "number" && fn.positional_arity > 0 &&
    !fn.supports_named_args &&
    (scope.allowDataRead || !fn.requires_data_read) &&
    (!scope.returnTypes || scope.returnTypes.has(fn.return_type));
}

/** Catalogue functions an editor in `scope` offers, gated by tenant features. */
export function positionalFunctions(catalogue: RuleCatalogue, features: TenantFeatures | null, scope: ExpressionScope): RuleFunction[] {
  return [...catalogue.values()]
    .filter((fn) => functionFits(fn, scope) && isFunctionAvailable(catalogue, features, fn.name))
    .sort((a, b) => a.name.localeCompare(b.name));
}

function constantKind(value: unknown): ConstantKind | null {
  if (typeof value === "string") return "string";
  if (typeof value === "number" && Number.isFinite(value)) return "number";
  if (typeof value === "boolean") return "boolean";
  return null;
}

function parseNode(value: unknown, catalogue: RuleCatalogue, scope: ExpressionScope, depth: number): ExprNode | null {
  // An unfilled input of an expression being edited (never sent: validation blocks it).
  if (value === null) return { kind: "empty" };
  if (!record(value) || depth > MAX_EXPRESSION_TREE_DEPTH || value.named_children !== undefined || value.name !== undefined) return null;
  if (value.function === undefined) {
    const kind = constantKind(value.constant);
    return kind && scope.constants.has(kind) && value.children === undefined ? { kind: "constant", value: value.constant as string | number | boolean } : null;
  }
  if (value.constant !== undefined || typeof value.function !== "string" || !Array.isArray(value.children)) return null;
  if (value.function === "Payload") {
    const [child, ...rest] = value.children;
    if (rest.length || !record(child) || typeof child.constant !== "string" || !child.constant || Object.keys(child).length !== 1) return null;
    return { kind: "field", field: child.constant };
  }
  const fn = catalogue.get(value.function);
  if (!fn || !functionFits(fn, scope) || fn.positional_arity !== value.children.length) return null;
  const args: ExprNode[] = [];
  for (const child of value.children) {
    const parsed = parseNode(child, catalogue, scope, depth + 1);
    if (!parsed) return null;
    args.push(parsed);
  }
  return { kind: "function", name: value.function, args };
}

export function compileExpressionTree(node: ExprNode): Record<string, unknown> | null {
  switch (node.kind) {
    case "empty":
      return null;
    case "field":
      return { function: "Payload", children: [{ constant: node.field }] };
    case "constant":
      return { constant: node.value };
    case "function":
      return { function: node.name, children: node.args.map((arg) => compileExpressionTree(arg)) };
  }
}

/**
 * The editable tree of an AST, or null when the tree cannot hold it exactly.
 * Accepted only if compiling it back gives the same JSON, so editing never
 * alters what was stored.
 */
export function parseExpressionTree(value: unknown, catalogue: RuleCatalogue, scope: ExpressionScope): ExprNode | null {
  const node = parseNode(value, catalogue, scope, 1);
  if (!node) return null;
  return JSON.stringify(compileExpressionTree(node)) === JSON.stringify(value ?? null) ? node : null;
}

export function emptyFunctionNode(fn: RuleFunction): ExprNode {
  return { kind: "function", name: fn.name, args: Array.from({ length: fn.positional_arity ?? 0 }, () => ({ kind: "empty" as const })) };
}

/** Plain-language reading, e.g. lower(api_key). */
export function describeExpressionTree(node: ExprNode): string {
  switch (node.kind) {
    case "empty":
      return "…";
    case "field":
      return node.field;
    case "constant":
      return JSON.stringify(node.value);
    case "function":
      return `${node.name}(${node.args.map(describeExpressionTree).join(", ")})`;
  }
}

export function expressionHasEmpty(node: ExprNode): boolean {
  return node.kind === "empty" || (node.kind === "function" && node.args.some(expressionHasEmpty));
}

export function expressionFields(node: ExprNode): string[] {
  if (node.kind === "field") return [node.field];
  if (node.kind === "function") return node.args.flatMap(expressionFields);
  return [];
}
