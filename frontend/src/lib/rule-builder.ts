import { aggregatorLabel } from "@/lib/rule-choices";
import type { ASTNodeDTO, JSONValue } from "@/lib/decision-engine-api";
import {
  isStatisticalFunctionName,
  statisticalFunctionLabel,
  statisticalFunctionValueType,
} from "@/lib/statistical-functions";
import { anomalyScoreLabel, isAnomalyScoreName } from "@/lib/anomaly-functions";

export type SimpleValueType = "string" | "number" | "boolean";

/**
 * An Aggregator `aggregator` constant. The accepted names come from the
 * function catalogue (see rule-choices.ts), so the client does not fix them.
 */
export type AggregatorOperator = string;

export type SimpleRuleFunctionOperand = {
  id: string;
  label: string;
  meta: string;
  valueType: SimpleValueType;
  ast: RuleAstNode;
};

export type SupportedRuleOperator =
  | "eq"
  | "neq"
  | "gt"
  | "gte"
  | "lt"
  | "lte"
  | "add"
  | "subtract"
  | "multiply"
  | "divide"
  | "contains"
  | "starts_with"
  | "ends_with"
  | "in"
  | "IsNotInList"
  | "StringNotContain"
  | "ContainsAnyOf"
  | "ContainsNoneOf"
  | "IsEmpty"
  | "IsNotEmpty";

export type RuleOperatorOption = {
  label: string;
  value: SupportedRuleOperator;
  usesList?: boolean;
  unary?: boolean;
  keywords?: string[];
  aliases?: string[];
};

export const simpleRuleOperatorOptions: RuleOperatorOption[] = [
  { label: "=", value: "eq", keywords: ["="], aliases: ["="] },
  { label: "!=", value: "neq", keywords: ["!=", "≠"], aliases: ["!=", "≠"] },
  { label: "<", value: "lt", keywords: ["<"], aliases: ["<"] },
  { label: "<=", value: "lte", keywords: ["<=", "≤"], aliases: ["<=", "≤"] },
  { label: ">", value: "gt", keywords: [">"], aliases: [">"] },
  { label: ">=", value: "gte", keywords: [">=", "≥"], aliases: [">=", "≥"] },
  { label: "+", value: "add", keywords: ["add", "+"], aliases: ["+"] },
  { label: "-", value: "subtract", keywords: ["subtract", "-"], aliases: ["-"] },
  { label: "*", value: "multiply", keywords: ["multiply", "*"], aliases: ["*"] },
  { label: "/", value: "divide", keywords: ["divide", "/"], aliases: ["/"] },
  { label: "Is in list", value: "in", usesList: true, keywords: ["IsInList", "in list"], aliases: ["IsInList"] },
  { label: "Is not in list", value: "IsNotInList", usesList: true },
  { label: "Contains", value: "contains", keywords: ["StringContains"], aliases: ["StringContains"] },
  { label: "Does not contain", value: "StringNotContain" },
  { label: "Starts with", value: "starts_with", keywords: ["StringStartsWith"], aliases: ["StringStartsWith"] },
  { label: "Ends with", value: "ends_with", keywords: ["StringEndsWith"], aliases: ["StringEndsWith"] },
  { label: "Contains any of", value: "ContainsAnyOf", usesList: true },
  { label: "Contains none of", value: "ContainsNoneOf", usesList: true },
  { label: "Is empty", value: "IsEmpty", unary: true },
  { label: "Is not empty", value: "IsNotEmpty", unary: true },
];

export function getRuleOperatorOption(operator: string | null | undefined) {
  if (!operator) {
    return null;
  }

  return (
    simpleRuleOperatorOptions.find(
      (option) =>
        option.value === operator ||
        option.aliases?.some((alias) => alias.toLowerCase() === operator.toLowerCase())
    ) ?? null
  );
}

export function isUnaryRuleOperator(
  operator: SupportedRuleOperator | string | null | undefined
) {
  return Boolean(getRuleOperatorOption(operator)?.unary);
}

function parseOperatorNodeName(
  operatorName: string | undefined
): SupportedRuleOperator | null {
  return getRuleOperatorOption(operatorName)?.value ?? null;
}

export type SimpleRuleCondition = {
  id: string;
  left: string;
  leftMode?: "field" | "function" | "custom_list" | "constant";
  leftFunction?: SimpleRuleFunctionOperand | null;
  operator: SupportedRuleOperator | "";
  right: string;
  rightMode?: "constant" | "custom_list" | "function" | "field";
  rightFunction?: SimpleRuleFunctionOperand | null;
  rightExpression?: ExpressionRuleNode | null;
  valueType: SimpleValueType;
  /**
   * What a comparison does when its data is missing (null), using the
   * decision engine's v3 idioms: `skip` is the plain comparison (unknown, so
   * the rule is skipped), `match` is `or(is_null(left), comparison)` and
   * `no_match` is `coalesce(comparison, false)`. Unary operators ignore it.
   */
  missingData?: MissingDataPolicy;
};

export type MissingDataPolicy = "skip" | "match" | "no_match";

export const MISSING_DATA_OPTIONS: Array<{ value: MissingDataPolicy; label: string; help: string; triggerHelp: string }> = [
  { value: "skip", label: "Treat as no match", help: "The comparison is unknown, so the rule is skipped and adds no score (v3 semantics).", triggerHelp: "The comparison is unknown, so the scenario is not triggered (v3 semantics)." },
  { value: "match", label: "Count as a match", help: "Saved as or(is_null(value), comparison): missing data makes the condition true.", triggerHelp: "Saved as or(is_null(value), comparison): missing data makes the condition true." },
  { value: "no_match", label: "Count as not a match (never skip)", help: "Saved as coalesce(comparison, false): missing data makes the condition false instead of unknown.", triggerHelp: "Saved as coalesce(comparison, false): missing data makes the condition false instead of unknown." },
];

export type SimpleRuleConditionGroup = {
  id: string;
  conditions: SimpleRuleCondition[];
  openBefore?: number;
  closeAfter?: number;
};

export type RuleAccessorKind = "payload" | "database" | "derived";

export type RuleAccessorOption = {
  id: string;
  kind: RuleAccessorKind;
  label: string;
  meta: string;
  astNode: RuleAstNode;
};

export type AdvancedRuleOperand =
  | {
      mode: "constant";
      value: string;
      valueType: SimpleValueType;
    }
  | {
      mode: "accessor";
      accessorId: string;
    };

export type AdvancedRuleCondition = {
  id: string;
  leftAccessorId: string;
  operator: SupportedRuleOperator | "";
  rightOperand: AdvancedRuleOperand;
};

export type AdvancedRuleConditionGroup = {
  id: string;
  conditions: AdvancedRuleCondition[];
};

export type ExpressionLeafMode = "accessor" | "constant" | "custom_list" | "function";

export type ExpressionRuleNode =
  | {
      id: string;
      kind: "operator";
      operator: SupportedRuleOperator | "";
      children: ExpressionRuleNode[];
    }
  | {
      id: string;
      kind: "leaf";
      mode: ExpressionLeafMode;
      accessorId: string;
      value: string;
      valueType: SimpleValueType;
      functionOperand?: SimpleRuleFunctionOperand | null;
    };

export type RuleAstNode = {
  function?: string;
  name?: string;
  constant?: JSONValue;
  children?: RuleAstNode[];
  named_children?: Record<string, RuleAstNode>;
};

type RuleConstantScalar = string | number | boolean;
type RuleConstantValue = RuleConstantScalar | RuleConstantScalar[];

type ASTNodeLike = RuleAstNode;

function getNodeFunction(node: ASTNodeLike | null | undefined) {
	return node?.function ?? node?.name;
}

function isEmptyRuleFormulaNode(node: ASTNodeLike | null | undefined) {
	return (
		Boolean(node) &&
		getNodeFunction(node) === undefined &&
		node?.constant === true &&
		(node.children?.length ?? 0) === 0 &&
		Object.keys(node.named_children ?? {}).length === 0
	);
}

function randomId(prefix: string) {
  return globalThis.crypto?.randomUUID?.() ?? `${prefix}-${Date.now()}-${Math.random()}`;
}

export function createSimpleRuleCondition(
  overrides: Partial<SimpleRuleCondition> = {}
): SimpleRuleCondition {
  const { leftFunction, rightFunction, ...rest } = overrides;
  const normalizedLeftFunction = normalizeFunctionOperand(leftFunction);
  const normalizedRightFunction = normalizeFunctionOperand(rightFunction);

  return {
    id: randomId("condition"),
    left: "",
    leftMode: "field",
    leftFunction: normalizedLeftFunction,
    operator: "",
    right: "",
    rightMode: "constant",
    rightFunction: normalizedRightFunction,
    rightExpression: null,
    valueType: "string",
    ...rest,
  };
}

export function createSimpleRuleGroup(
  overrides: Partial<SimpleRuleConditionGroup> = {}
): SimpleRuleConditionGroup {
  return {
    id: randomId("group"),
    conditions: [createSimpleRuleCondition()],
    openBefore: 0,
    closeAfter: 0,
    ...overrides,
  };
}

export function createAdvancedRuleCondition(
  accessorId = "",
  overrides: Partial<AdvancedRuleCondition> = {}
): AdvancedRuleCondition {
  return {
    id: randomId("advanced-condition"),
    leftAccessorId: accessorId,
    operator: "",
    rightOperand: {
      mode: "constant",
      value: "",
      valueType: "string",
    },
    ...overrides,
  };
}

export function createAdvancedRuleGroup(
  accessorId = "",
  overrides: Partial<AdvancedRuleConditionGroup> = {}
): AdvancedRuleConditionGroup {
  return {
    id: randomId("advanced-group"),
    conditions: [createAdvancedRuleCondition(accessorId)],
    ...overrides,
  };
}

export function createExpressionLeaf(
  overrides: Partial<Extract<ExpressionRuleNode, { kind: "leaf" }>> = {}
): Extract<ExpressionRuleNode, { kind: "leaf" }> {
  return {
    id: randomId("expression-leaf"),
    kind: "leaf",
    mode: "accessor",
    accessorId: "",
    value: "",
    valueType: "string",
    functionOperand: null,
    ...overrides,
  };
}

export function createExpressionOperator(
  overrides: Partial<Extract<ExpressionRuleNode, { kind: "operator" }>> = {}
): Extract<ExpressionRuleNode, { kind: "operator" }> {
  return {
    id: randomId("expression-operator"),
    kind: "operator",
    operator: "",
    children: [createExpressionLeaf(), createExpressionLeaf()],
    ...overrides,
  };
}

export function slugifyStableRuleId(value: string) {
  const slug = value
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "");

  return slug || "new-rule";
}

export function buildFieldRef(fieldName: string) {
  return {
    function: "field_ref",
    named_children: {
      field: { constant: fieldName },
    },
  };
}

export function buildCustomListAccess(listName: string): RuleAstNode {
  return {
    function: "CustomListAccess",
    named_children: {
      customListId: { constant: listName },
    },
  };
}

export function buildAggregatorAst(params: {
  aggregator: AggregatorOperator;
  tableName: string;
  fieldName: string;
  label: string;
  percentile?: number;
  filters?: Array<{
    tableName: string;
    fieldName: string;
    operator: string;
    rightMode: "literal" | "field";
    value: string;
  }>;
}): RuleAstNode {
  const parseFilterConstant = (value: string): JSONValue => {
    const trimmed = value.trim();
    if (trimmed.toLowerCase() === "true") {
      return true;
    }
    if (trimmed.toLowerCase() === "false") {
      return false;
    }
    if (trimmed.length > 0 && Number.isFinite(Number(trimmed))) {
      return Number(trimmed);
    }
    return value;
  };

  return {
    function: "Aggregator",
    named_children: {
      tableName: { constant: params.tableName },
      fieldName: { constant: params.fieldName },
      aggregator: { constant: params.aggregator },
      label: { constant: params.label },
      ...(params.filters && params.filters.length > 0
        ? {
            filters: {
              function: "List",
              children: params.filters.map((filter) => ({
                function: "Filter",
                named_children: {
                  tableName: { constant: filter.tableName },
                  fieldName: { constant: filter.fieldName },
                  operator: { constant: filter.operator },
                  value:
                    filter.rightMode === "field"
                      ? {
                          function: "field_ref",
                          named_children: {
                            field: { constant: filter.value },
                          },
                        }
                      : { constant: parseFilterConstant(filter.value) },
                },
              })),
            },
          }
        : {}),
      ...(params.percentile !== undefined
        ? {
            percentile: {
              constant: params.percentile,
            },
          }
        : {}),
    },
  };
}

export function buildTimeAddAst(params: {
  timestampAst: RuleAstNode;
  duration: string;
  sign: "+" | "-";
}): RuleAstNode {
  return {
    function: "TimeAdd",
    named_children: {
      timestampField: normalizeAstNode(params.timestampAst),
      duration: { constant: params.duration },
      sign: { constant: params.sign },
    },
  };
}

export function buildTimestampExtractAst(params: {
  timestampAst: RuleAstNode;
  /** A TimestampExtract part the function catalogue accepts. */
  part: string;
}): RuleAstNode {
  return {
    function: "TimestampExtract",
    named_children: {
      timestamp: normalizeAstNode(params.timestampAst),
      part: { constant: params.part },
    },
  };
}

const getAggregatorDisplayLabel = aggregatorLabel;

function describeFunctionArgument(node: ASTNodeLike | undefined) {
  if (!node) {
    return "value";
  }
  const functionName = getNodeFunction(node);
  if (functionName === "Payload" || functionName === "field_ref") {
    return formatPayloadAccessorLabel(node).label;
  }
  if (functionName === "DatabaseAccess") {
    return formatDatabaseAccessorLabel(node).label;
  }
  return summarizeRuleAstNode(node) ?? "value";
}

const MISSING_DATA_SUFFIX: Record<Exclude<MissingDataPolicy, "skip">, string> = {
  match: "missing data counts as a match",
  no_match: "missing data counts as not a match",
};

function buildDefaultFunctionLabel(ast: RuleAstNode) {
  const functionName = getNodeFunction(ast);
  const idiom = matchMissingDataIdiom(ast);
  if (idiom) {
    return `${summarizeRuleAstNode(idiom.comparison) ?? "comparison"} (${MISSING_DATA_SUFFIX[idiom.policy]})`;
  }
  if (functionName === "is_null") {
    return `${describeFunctionArgument(ast.children?.[0])} is missing`;
  }
  if (functionName === "Aggregator") {
    const aggregator =
      typeof ast.named_children?.aggregator?.constant === "string"
        ? ast.named_children.aggregator.constant
        : "COUNT";
    const fieldName =
      typeof ast.named_children?.fieldName?.constant === "string"
        ? ast.named_children.fieldName.constant
        : "field";

    return `${getAggregatorDisplayLabel(aggregator)} ${fieldName}`;
  }

  if (functionName === "TimeNow") {
    return "Current time";
  }

  if (functionName === "TimeAdd") {
    const sign =
      ast.named_children?.sign?.constant === "-"
        ? "-"
        : "+";
    const duration =
      typeof ast.named_children?.duration?.constant === "string"
        ? ast.named_children.duration.constant
        : "PT0S";

    return `Time ${sign === "+" ? "plus" : "minus"} ${duration}`;
  }

  if (functionName === "TimestampExtract") {
    const part =
      typeof ast.named_children?.part?.constant === "string"
        ? ast.named_children.part.constant
        : "part";

    return `Extract ${part}`;
  }

  if (functionName === "record_risk_level") {
    return "Record risk level";
  }

  if (functionName === "risk_signal_score" || functionName === "has_risk_signal") {
    const subjectType =
      typeof ast.named_children?.subject_type?.constant === "string"
        ? ast.named_children.subject_type.constant
        : "subject";
    const value = describeFunctionArgument(ast.named_children?.value);
    if (functionName === "risk_signal_score") {
      return `Risk signal score of ${subjectType} ${value}`;
    }
    const signal =
      typeof ast.named_children?.signal?.constant === "string"
        ? ast.named_children.signal.constant
        : "signal";
    return `${subjectType} ${value} has risk signal ${signal}`;
  }

  if (functionName === "matches_pattern") {
    const value = describeFunctionArgument(ast.children?.[0]);
    const pattern =
      typeof ast.children?.[1]?.constant === "string" ? ast.children[1].constant : "pattern";
    return `${value} matches /${pattern}/`;
  }

  const statisticalLabel = statisticalFunctionLabel(ast, describeFunctionArgument);
  if (statisticalLabel) {
    return statisticalLabel;
  }

  const anomalyLabel = anomalyScoreLabel(ast);
  if (anomalyLabel) {
    return anomalyLabel;
  }

  return functionName ?? "Function";
}

function buildFunctionMeta(ast: RuleAstNode) {
  const functionName = getNodeFunction(ast);
  if (matchMissingDataIdiom(ast) || functionName === "is_null") {
    return "Missing-data handling";
  }
  if (functionName === "Aggregator") {
    const tableName =
      typeof ast.named_children?.tableName?.constant === "string"
        ? ast.named_children.tableName.constant
        : "records";
    return `Aggregation on ${tableName}`;
  }

  if (functionName === "TimeNow") {
    return "Function";
  }

  if (functionName === "TimeAdd" || functionName === "TimestampExtract") {
    return "Date function";
  }

  if (functionName === "record_risk_level") {
    return "Platform function";
  }

  if (functionName === "risk_signal_score" || functionName === "has_risk_signal") {
    return "Carried risk state";
  }

  if (functionName === "matches_pattern") {
    return "Pattern match";
  }

  if (isStatisticalFunctionName(functionName)) {
    return "Statistical baseline";
  }

  if (isAnomalyScoreName(functionName)) {
    return "Anomaly model";
  }

  return "Function";
}

export function createFunctionOperand(params: {
  ast: RuleAstNode;
  label?: string;
  meta?: string;
}): SimpleRuleFunctionOperand {
  const normalized = normalizeAstNode(params.ast);

  return {
    id: randomId("function"),
    label: params.label?.trim() || buildDefaultFunctionLabel(normalized),
    meta: params.meta?.trim() || buildFunctionMeta(normalized),
    valueType: getFunctionValueType(normalized),
    ast: normalized,
  };
}

function normalizeFunctionOperand(
  operand: SimpleRuleFunctionOperand | null | undefined
): SimpleRuleFunctionOperand | null {
  if (!operand) {
    return null;
  }

  return {
    ...operand,
    ast: normalizeAstNode(operand.ast),
  };
}

function getFunctionValueType(ast: RuleAstNode): SimpleValueType {
  const functionName = getNodeFunction(ast);
  if (matchMissingDataIdiom(ast) || functionName === "is_null" || functionName === "and" || functionName === "or" || functionName === "not") {
    return "boolean";
  }
  if (functionName === "Aggregator") {
    return "number";
  }

  if (functionName === "TimestampExtract") {
    return "number";
  }

  if (functionName === "record_risk_level") {
    return "string";
  }

  if (functionName === "risk_signal_score" || functionName === "IPASN" || isAnomalyScoreName(functionName)) {
    return "number";
  }

  const statisticalType = statisticalFunctionValueType(functionName);
  if (statisticalType) {
    return statisticalType;
  }

  if (
    functionName === "IPGeoFound" ||
    functionName === "has_risk_signal" ||
    functionName === "matches_pattern"
  ) {
    return "boolean";
  }

  return "string";
}

function buildAccessorLookupId(node: ASTNodeLike, kind: RuleAccessorKind) {
  const nodeName = getNodeFunction(node);

  if (kind === "payload") {
    const fieldName =
      typeof node.children?.[0]?.constant === "string"
        ? node.children[0].constant
        : typeof node.named_children?.field?.constant === "string"
          ? node.named_children.field.constant
          : "";
    return `${kind}:${nodeName ?? "payload"}:${fieldName}`;
  }

  if (kind === "derived") {
    const source = node.children?.[0] ? normalizeAstNode(node.children[0]) : {};
    return `${kind}:${nodeName ?? "derived"}:${JSON.stringify(source)}`;
  }

  const fieldName =
    typeof node.named_children?.fieldName?.constant === "string"
      ? node.named_children.fieldName.constant
      : "";
  const path =
    Array.isArray(node.named_children?.path?.constant)
      ? node.named_children?.path?.constant.join(".")
      : "";
  const tableName =
    typeof node.named_children?.tableName?.constant === "string"
      ? node.named_children.tableName.constant
      : "";

  return `${kind}:${nodeName ?? "database"}:${tableName}:${path}:${fieldName}`;
}

function findAccessorLookupId(
  node: ASTNodeLike,
  accessorLookup: Map<string, RuleAccessorOption>
) {
  for (const kind of ["payload", "database", "derived"] as const) {
    const id = buildAccessorLookupId(node, kind);
    if (accessorLookup.has(id)) {
      return id;
    }
  }
  return null;
}

function normalizeAstNode(node: ASTNodeLike): RuleAstNode {
  return {
    ...(getNodeFunction(node) ? { function: getNodeFunction(node) } : {}),
    ...(node.constant !== undefined ? { constant: node.constant } : {}),
    ...(node.children?.length
      ? { children: node.children.map((child) => normalizeAstNode(child)) }
      : {}),
    ...(node.named_children
      ? {
          named_children: Object.fromEntries(
            Object.entries(node.named_children).map(([key, child]) => [key, normalizeAstNode(child)])
          ),
        }
      : {}),
  };
}

function formatPayloadAccessorLabel(node: ASTNodeLike) {
  const fieldName =
    typeof node.children?.[0]?.constant === "string"
      ? node.children[0].constant
      : typeof node.named_children?.field?.constant === "string"
        ? node.named_children.field.constant
        : "Unknown payload field";

  return {
    label: fieldName,
    meta: "Payload field",
  };
}

function formatDatabaseAccessorLabel(node: ASTNodeLike) {
  const fieldName =
    typeof node.named_children?.fieldName?.constant === "string"
      ? node.named_children.fieldName.constant
      : "field";
  const tableName =
    typeof node.named_children?.tableName?.constant === "string"
      ? node.named_children.tableName.constant
      : "record";
  const pathItems = Array.isArray(node.named_children?.path?.constant)
    ? node.named_children.path.constant.filter(
        (item): item is string => typeof item === "string"
      )
    : [];

  return {
    label: pathItems.length > 0 ? `${pathItems.join(" -> ")} -> ${fieldName}` : fieldName,
    meta: pathItems.length > 0 ? `Related field from ${tableName}` : `Field on ${tableName}`,
  };
}

const geoIPDerivedLabels: Record<string, { property: string; description: string }> = {
  IPCountry: { property: "country", description: "Country name" },
  IPCountryCode: { property: "country_code", description: "Country code" },
  IPRegion: { property: "region", description: "Region name" },
  IPRegionCode: { property: "region_code", description: "Region code" },
  IPContinentCode: { property: "continent_code", description: "Continent code" },
  IPGeoFound: { property: "location_found", description: "Location availability" },
};

const networkOwnerDerivedLabels: Record<string, { property: string; description: string }> = {
  IPASN: { property: "asn", description: "Autonomous system number" },
  IPASOrg: { property: "as_org", description: "Autonomous system organization" },
};

export function isNetworkOwnerAccessor(option: Pick<RuleAccessorOption, "kind" | "astNode">) {
  return option.kind === "derived" && Boolean(networkOwnerDerivedLabels[getNodeFunction(option.astNode) ?? ""]);
}

function formatDerivedAccessorLabel(node: ASTNodeLike) {
  const functionName = getNodeFunction(node) ?? "";
  const networkOwner = networkOwnerDerivedLabels[functionName];
  const derived = networkOwner ?? geoIPDerivedLabels[functionName] ?? {
    property: functionName || "value",
    description: "Derived value",
  };
  const source = node.children?.[0];
  const sourceFunction = source ? getNodeFunction(source) : null;
  const sourceLabel =
    source && sourceFunction === "DatabaseAccess"
      ? formatDatabaseAccessorLabel(source).label
      : source
        ? formatPayloadAccessorLabel(source).label
        : "ip_address";

  return {
    label: `(${sourceLabel}).${derived.property}`,
    meta: `${networkOwner ? "IP network owner" : "IP geolocation"} · ${derived.description}`,
  };
}

export function extractAccessorOptions(
  payloadAccessors: ASTNodeDTO[],
  databaseAccessors: ASTNodeDTO[],
  derivedAccessors: ASTNodeDTO[] = []
): RuleAccessorOption[] {
  const payloadOptions = payloadAccessors.map((node) => {
    const normalized = normalizeAstNode(node);
    const formatted = formatPayloadAccessorLabel(normalized);

    return {
      id: buildAccessorLookupId(normalized, "payload"),
      kind: "payload" as const,
      label: formatted.label,
      meta: formatted.meta,
      astNode: normalized,
    };
  });

  const databaseOptions = databaseAccessors.map((node) => {
    const normalized = normalizeAstNode(node);
    const formatted = formatDatabaseAccessorLabel(normalized);

    return {
      id: buildAccessorLookupId(normalized, "database"),
      kind: "database" as const,
      label: formatted.label,
      meta: formatted.meta,
      astNode: normalized,
    };
  });

  const derivedOptions = derivedAccessors.map((node) => {
    const normalized = normalizeAstNode(node);
    const formatted = formatDerivedAccessorLabel(normalized);

    return {
      id: buildAccessorLookupId(normalized, "derived"),
      kind: "derived" as const,
      label: formatted.label,
      meta: formatted.meta,
      astNode: normalized,
    };
  });

  return [...payloadOptions, ...databaseOptions, ...derivedOptions].sort((left, right) =>
    left.label.localeCompare(right.label)
  );
}

export function extractPayloadFieldNames(nodes: ASTNodeDTO[]) {
  return nodes
    .map((node) => {
      const normalized = normalizeAstNode(node);
      const formatted = formatPayloadAccessorLabel(normalized);
      return formatted.label;
    })
    .filter((value): value is string => Boolean(value))
    .sort((left, right) => left.localeCompare(right));
}

function normalizeConstantValue(
  rawValue: string,
  valueType: SimpleValueType,
  usesList: boolean
): RuleConstantValue {
  const normalizeScalarValue = (value: string): RuleConstantScalar => {
    if (valueType === "number") {
      return Number(value);
    }

    if (valueType === "boolean") {
      return value === "true";
    }

    return value;
  };

  if (usesList) {
    return rawValue
      .split(",")
      .map((item) => item.trim())
      .filter(Boolean)
      .map((item) => normalizeScalarValue(item));
  }

  return normalizeScalarValue(rawValue);
}

function buildListNode(rawValue: string, valueType: SimpleValueType): RuleAstNode {
  const items = rawValue
    .split(",")
    .map((item) => item.trim())
    .filter(Boolean)
    .map((item) => ({
      constant: normalizeConstantValue(item, valueType, false),
    }));

  return {
    function: "List",
    children: items,
  };
}

function parseListNode(constantNode: ASTNodeLike | null | undefined) {
  if (!constantNode) {
    return null;
  }

  const nodeFunction = getNodeFunction(constantNode);
  if (nodeFunction === "List" && Array.isArray(constantNode.children)) {
    const values = constantNode.children.map((child) => child.constant);
    const first = values[0];
    const valueType =
      typeof first === "number"
        ? "number"
        : typeof first === "boolean"
          ? "boolean"
          : "string";

    return {
      value: values.map((item) => String(item)).join(", "),
      valueType,
    } satisfies {
      value: string;
      valueType: SimpleValueType;
    };
  }

  if (Array.isArray(constantNode.constant)) {
    const first = constantNode.constant[0];
    const valueType =
      typeof first === "number"
        ? "number"
        : typeof first === "boolean"
          ? "boolean"
          : "string";

    return {
      value: constantNode.constant.map((item) => String(item)).join(", "),
      valueType,
    } satisfies {
      value: string;
      valueType: SimpleValueType;
    };
  }

  return null;
}

function buildSimpleFieldOperandAst(
  operandIdOrField: string,
  accessorLookup: Map<string, RuleAccessorOption>
) {
  const accessor = accessorLookup.get(operandIdOrField);
  if (accessor) {
    return normalizeAstNode(accessor.astNode);
  }

  return buildFieldRef(operandIdOrField);
}

export function compileConditionToAst(
  condition: SimpleRuleCondition,
  accessorLookup: Map<string, RuleAccessorOption> = new Map()
): RuleAstNode {
  const comparison = compileComparisonToAst(condition, accessorLookup);
  return applyMissingDataPolicy(comparison, condition);
}

/** The left operand a missing-data policy tests: the first positional child (or `value` of in_custom_list). */
function comparisonSubject(node: RuleAstNode): RuleAstNode | undefined {
  return node.children?.[0] ?? node.named_children?.value;
}

function applyMissingDataPolicy(comparison: RuleAstNode, condition: SimpleRuleCondition): RuleAstNode {
  const policy = condition.missingData ?? "skip";
  if (policy === "skip" || !condition.operator || isUnaryRuleOperator(condition.operator)) return comparison;
  const subject = comparisonSubject(comparison);
  if (!getNodeFunction(comparison) || !subject) return comparison;
  if (policy === "match") return { function: "or", children: [{ function: "is_null", children: [subject] }, comparison] };
  return { function: "coalesce", children: [comparison, { constant: false }] };
}

function sameAst(left: ASTNodeLike | undefined, right: ASTNodeLike | undefined) {
  return Boolean(left && right) && JSON.stringify(normalizeAstNode(left!)) === JSON.stringify(normalizeAstNode(right!));
}

/**
 * Recognises the two missing-data idioms around a comparison:
 * `or(is_null(x), cmp(x, ...))` and `coalesce(cmp, false)`. Returns the inner
 * comparison and the policy, or null when the node is neither.
 */
export function matchMissingDataIdiom(node: ASTNodeLike | null | undefined): { comparison: RuleAstNode; policy: Exclude<MissingDataPolicy, "skip"> } | null {
  if (!node) return null;
  const name = getNodeFunction(node);
  const children = node.children ?? [];
  if (name === "or" && children.length === 2 && getNodeFunction(children[0]) === "is_null" && (children[0]!.children?.length ?? 0) === 1) {
    const comparison = children[1]!;
    const operator = getRuleOperatorOption(getNodeFunction(comparison)) ?? (getNodeFunction(comparison) === "in_custom_list" ? getRuleOperatorOption("in") : null);
    if (!operator || operator.unary) return null;
    if (!sameAst(children[0]!.children![0], comparisonSubject(comparison))) return null;
    return { comparison: normalizeAstNode(comparison), policy: "match" };
  }
  if (name === "coalesce" && children.length === 2 && children[1]?.constant === false && !getNodeFunction(children[1]) && Object.keys(children[1]?.named_children ?? {}).length === 0) {
    const comparison = children[0]!;
    const operator = getRuleOperatorOption(getNodeFunction(comparison)) ?? (getNodeFunction(comparison) === "in_custom_list" ? getRuleOperatorOption("in") : null);
    if (!operator || operator.unary) return null;
    return { comparison: normalizeAstNode(comparison), policy: "no_match" };
  }
  return null;
}

function compileComparisonToAst(
  condition: SimpleRuleCondition,
  accessorLookup: Map<string, RuleAccessorOption>
): RuleAstNode {
  if (!condition.operator) {
    return { constant: true };
  }

  const operator = getRuleOperatorOption(condition.operator);
  if (!operator) {
    return { constant: true };
  }

  if (operator.unary) {
    return {
      function: condition.operator,
      children: [
        condition.leftMode === "function" && condition.leftFunction
          ? normalizeAstNode(condition.leftFunction.ast)
          : condition.leftMode === "custom_list"
            ? buildCustomListAccess(condition.left)
            : condition.leftMode === "constant"
              ? {
                  constant: normalizeConstantValue(
                    condition.left,
                    condition.valueType,
                    false
                  ),
                }
          : buildSimpleFieldOperandAst(condition.left, accessorLookup),
      ],
    };
  }

  const rightOperand = operator.value === "ContainsAnyOf" || operator.value === "ContainsNoneOf"
    ? buildListNode(condition.right, condition.valueType)
    : condition.rightExpression
      ? compileExpressionRuleNodeToAst(condition.rightExpression, [...accessorLookup.values()])
    : condition.rightMode === "field"
      ? buildSimpleFieldOperandAst(condition.right, accessorLookup)
    : condition.rightMode === "function" && condition.rightFunction
      ? normalizeAstNode(condition.rightFunction.ast)
    : condition.rightMode === "custom_list" &&
        (operator.value === "in" || operator.value === "IsNotInList")
      ? buildCustomListAccess(condition.right)
    : {
        constant: normalizeConstantValue(
          condition.right,
          condition.valueType,
          Boolean(operator.usesList)
        ),
      };

  return {
    function: condition.operator,
    children: [
      condition.leftMode === "function" && condition.leftFunction
        ? normalizeAstNode(condition.leftFunction.ast)
        : condition.leftMode === "custom_list"
          ? buildCustomListAccess(condition.left)
          : condition.leftMode === "constant"
            ? {
                constant: normalizeConstantValue(
                  condition.left,
                  condition.valueType,
                  false
                ),
              }
        : buildSimpleFieldOperandAst(condition.left, accessorLookup),
      rightOperand,
    ],
  };
}

function buildOperandAst(
  operand: AdvancedRuleOperand,
  accessorLookup: Map<string, RuleAccessorOption>,
  operator: RuleOperatorOption | null
): RuleAstNode {
  if (operand.mode === "accessor") {
    return normalizeAstNode(accessorLookup.get(operand.accessorId)?.astNode ?? {});
  }

  if (operator?.value === "ContainsAnyOf" || operator?.value === "ContainsNoneOf") {
    return buildListNode(operand.value, operand.valueType);
  }

  return {
    constant: normalizeConstantValue(
      operand.value,
      operand.valueType,
      Boolean(operator?.usesList)
    ) as RuleAstNode["constant"],
  };
}

export function compileAdvancedConditionGroupsToAst(
  groups: AdvancedRuleConditionGroup[],
  accessorOptions: RuleAccessorOption[]
): RuleAstNode {
  const accessorLookup = new Map(
    accessorOptions.map((option) => [option.id, option])
  );

  const compiledGroups = groups
    .map((group) => {
      const compiledConditions = group.conditions
        .filter((condition) => {
          if (!condition.leftAccessorId.trim()) {
            return false;
          }
          if (!condition.operator) {
            return false;
          }
          if (isUnaryRuleOperator(condition.operator)) {
            return true;
          }

          if (condition.rightOperand.mode === "accessor") {
            return Boolean(condition.rightOperand.accessorId.trim());
          }

          return condition.rightOperand.value.trim().length > 0;
        })
        .map((condition): RuleAstNode | null => {
          const leftOption = accessorLookup.get(condition.leftAccessorId);
          const operator = getRuleOperatorOption(condition.operator);
          if (!leftOption) {
            return null;
          }

          if (operator?.unary) {
            return {
              function: condition.operator,
              children: [normalizeAstNode(leftOption.astNode)],
            };
          }

          return {
            function: condition.operator,
            children: [
              normalizeAstNode(leftOption.astNode),
              buildOperandAst(
                condition.rightOperand,
                accessorLookup,
                condition.rightOperand.mode === "constant" ? operator ?? null : null
              ),
            ],
          };
        })
        .filter((item): item is RuleAstNode => item !== null);

      if (compiledConditions.length === 0) {
        return null;
      }

      if (compiledConditions.length === 1) {
        return compiledConditions[0];
      }

      return {
        function: "and",
        children: compiledConditions,
      };
    })
    .filter((group): group is RuleAstNode => group !== null);

  if (compiledGroups.length === 0) {
    return { constant: true };
  }

  if (compiledGroups.length === 1) {
    return compiledGroups[0];
  }

  return {
    function: "or",
    children: compiledGroups,
  };
}

export function compileConditionGroupsToAst(
  groups: SimpleRuleConditionGroup[],
  accessorOptions: RuleAccessorOption[] = []
): RuleAstNode {
  const accessorLookup = new Map(accessorOptions.map((option) => [option.id, option]));
  const compiledGroups = groups
    .map((group) => {
      const compiledConditions = group.conditions
        .filter(
          (condition) =>
            ((condition.leftMode === "function" && condition.leftFunction) ||
              condition.left.trim()) &&
            condition.operator &&
            (isUnaryRuleOperator(condition.operator) ||
              condition.rightExpression ||
              (condition.rightMode === "function" && condition.rightFunction) ||
              condition.right.trim())
        )
        .map((condition) => compileConditionToAst(condition, accessorLookup));

      if (compiledConditions.length === 0) {
        return null;
      }

      return {
        node:
          compiledConditions.length === 1
            ? compiledConditions[0]
            : {
                function: "and",
                children: compiledConditions,
              },
        openBefore: group.openBefore ?? 0,
        closeAfter: group.closeAfter ?? 0,
      };
    })
    .filter(
      (
        group
      ): group is {
        node: RuleAstNode;
        openBefore: number;
        closeAfter: number;
      } => Boolean(group)
    );

  if (compiledGroups.length === 0) {
    return { constant: true };
  }

  const nodeStack: RuleAstNode[] = [];
  const operatorStack: Array<"or" | "("> = [];

  function reduceOr() {
    if (nodeStack.length < 2) {
      return;
    }

    const right = nodeStack.pop();
    const left = nodeStack.pop();
    if (!left || !right) {
      return;
    }

    nodeStack.push({
      function: "or",
      children: [left, right],
    });
  }

  function pushOrOperator() {
    while (operatorStack[operatorStack.length - 1] === "or") {
      operatorStack.pop();
      reduceOr();
    }
    operatorStack.push("or");
  }

  compiledGroups.forEach((group, index) => {
    if (index > 0) {
      pushOrOperator();
    }

    for (let openIndex = 0; openIndex < group.openBefore; openIndex += 1) {
      operatorStack.push("(");
    }

    nodeStack.push(group.node);

    for (let closeIndex = 0; closeIndex < group.closeAfter; closeIndex += 1) {
      while (operatorStack.length > 0 && operatorStack[operatorStack.length - 1] === "or") {
        operatorStack.pop();
        reduceOr();
      }
      if (operatorStack[operatorStack.length - 1] === "(") {
        operatorStack.pop();
      }
    }
  });

  while (operatorStack.length > 0) {
    const operator = operatorStack.pop();
    if (operator === "or") {
      reduceOr();
    }
  }

  return nodeStack[0] ?? { constant: true };
}

function parsePrimitiveValue(constant: unknown): {
  value: string;
  valueType: SimpleValueType;
} | null {
  if (typeof constant === "string") {
    return { value: constant, valueType: "string" };
  }

  if (typeof constant === "number") {
    return { value: String(constant), valueType: "number" };
  }

  if (typeof constant === "boolean") {
    return { value: String(constant), valueType: "boolean" };
  }

  return null;
}

function parseRightOperand(
  node: ASTNodeLike,
  accessorLookup: Map<string, RuleAccessorOption>
): AdvancedRuleOperand | null {
  const nodeName = getNodeFunction(node);

  if (nodeName) {
    const accessorId = findAccessorLookupId(node, accessorLookup);

    if (accessorId) {
      return {
        mode: "accessor",
        accessorId,
      };
    }
  }

  const parsedConstant = parsePrimitiveValue(node.constant);
  if (!parsedConstant) {
    return null;
  }

  return {
    mode: "constant",
    value: parsedConstant.value,
    valueType: parsedConstant.valueType,
  };
}

function parseSimpleFunctionOperand(node: ASTNodeLike): SimpleRuleFunctionOperand | null {
  const functionName = getNodeFunction(node);
  if (!functionName) {
    return null;
  }

  if (
    functionName !== "field_ref" &&
    functionName !== "Payload" &&
    functionName !== "DatabaseAccess" &&
    functionName !== "CustomListAccess" &&
    !getRuleOperatorOption(functionName)
  ) {
    return createFunctionOperand({
      ast: normalizeAstNode(node),
    });
  }

  return null;
}

function parseSimpleOperandNode(
  node: ASTNodeLike | null | undefined,
  accessorLookup: Map<string, RuleAccessorOption> = new Map()
) {
  if (!node) {
    return null;
  }

  const functionName = getNodeFunction(node);

  const fieldName = node.named_children?.field?.constant;
  if (functionName === "field_ref" && typeof fieldName === "string") {
    const accessorId = buildAccessorLookupId(node, "payload");
    return {
      mode: "field" as const,
      value: accessorLookup.has(accessorId) ? accessorId : fieldName,
    };
  }

  const payloadFieldName = node.children?.[0]?.constant;
  if (functionName === "Payload" && typeof payloadFieldName === "string") {
    const accessorId = buildAccessorLookupId(node, "payload");
    return {
      mode: "field" as const,
      value: accessorLookup.has(accessorId) ? accessorId : payloadFieldName,
    };
  }

  if (functionName === "DatabaseAccess") {
    const accessorId = buildAccessorLookupId(node, "database");
    const fieldName =
      typeof node.named_children?.fieldName?.constant === "string"
        ? node.named_children.fieldName.constant
        : "";

    return {
      mode: "field" as const,
      value: accessorLookup.has(accessorId) ? accessorId : fieldName,
    };
  }

  if (functionName) {
    const accessorId = findAccessorLookupId(node, accessorLookup);
    if (accessorId) {
      return {
        mode: "field" as const,
        value: accessorId,
      };
    }
  }

  const functionOperand = parseSimpleFunctionOperand(node);
  if (!functionOperand) {
    const parsedConstant = parsePrimitiveValue(node.constant);
    if (parsedConstant) {
      return {
        mode: "constant" as const,
        value: parsedConstant.value,
        valueType: parsedConstant.valueType,
      };
    }

    if (functionName === "CustomListAccess") {
      const listName = node.named_children?.customListId?.constant;
      if (typeof listName !== "string") {
        return null;
      }

      return {
        mode: "custom_list" as const,
        value: listName,
      };
    }

    return null;
  }

  return {
    mode: "function" as const,
    functionOperand,
  };
}

function parseSimpleRightOperandNode(
  node: ASTNodeLike | null | undefined,
  accessorLookup: Map<string, RuleAccessorOption> = new Map()
) {
  if (!node) {
    return null;
  }

  const parsedFieldOperand = parseSimpleOperandNode(node, accessorLookup);
  if (parsedFieldOperand?.mode === "field") {
    return {
      mode: "field" as const,
      value: parsedFieldOperand.value,
      valueType: "string" as SimpleValueType,
    };
  }

  const functionOperand = parseSimpleFunctionOperand(node);
  if (functionOperand) {
    return {
      mode: "function" as const,
      functionOperand,
      valueType: functionOperand.valueType,
    };
  }

  const parsedValue = parsePrimitiveValue(node.constant);
  if (!parsedValue) {
    return null;
  }

  return {
    mode: "constant" as const,
    value: parsedValue.value,
    valueType: parsedValue.valueType,
  };
}

function parseConditionNode(
  node: ASTNodeLike,
  accessorLookup: Map<string, RuleAccessorOption> = new Map()
): SimpleRuleCondition | null {
  const idiom = matchMissingDataIdiom(node);
  if (idiom) {
    const inner = parseComparisonNode(idiom.comparison, accessorLookup);
    if (!inner || isUnaryRuleOperator(inner.operator)) return null;
    // Only accept the shape the compiler would write back, so a save never rewrites the rule.
    const recompiled = compileConditionToAst({ ...inner, missingData: idiom.policy }, accessorLookup);
    if (!sameAst(recompiled, node)) return null;
    return { ...inner, missingData: idiom.policy };
  }
  return parseComparisonNode(node, accessorLookup);
}

function parseComparisonNode(
  node: ASTNodeLike,
  accessorLookup: Map<string, RuleAccessorOption> = new Map()
): SimpleRuleCondition | null {
  if (getNodeFunction(node) === "in_custom_list") {
    const listName = node.named_children?.list?.constant;
    if (typeof listName !== "string") {
      return null;
    }

    const leftOperand = parseSimpleOperandNode(node.named_children?.value, accessorLookup);
    if (!leftOperand) {
      return null;
    }

    return createSimpleRuleCondition({
      left: leftOperand.mode === "function" ? "" : leftOperand.value,
      leftMode: leftOperand.mode,
      leftFunction: leftOperand.mode === "function" ? leftOperand.functionOperand : null,
      operator: "in",
      right: listName,
      rightMode: "custom_list",
      valueType: leftOperand.mode === "constant" ? leftOperand.valueType : "string",
    });
  }

  const operator = getRuleOperatorOption(getNodeFunction(node));

  if (!operator) {
    return null;
  }

  const children = node.children ?? [];
  if (operator.unary) {
    if (children.length !== 1) {
      return null;
    }

    const leftOperand = parseSimpleOperandNode(children[0], accessorLookup);
    if (!leftOperand) {
      return null;
    }

    return createSimpleRuleCondition({
      left: leftOperand.mode === "function" ? "" : leftOperand.value,
      leftMode: leftOperand.mode,
      leftFunction: leftOperand.mode === "function" ? leftOperand.functionOperand : null,
      operator: operator.value,
      right: "",
      valueType: leftOperand.mode === "constant" ? leftOperand.valueType : "string",
    });
  }

  if (children.length !== 2) {
    return null;
  }

  const leftOperand = parseSimpleOperandNode(children[0], accessorLookup);
  if (!leftOperand) {
    return null;
  }

  if (operator.usesList) {
    if (getNodeFunction(children[1]) === "CustomListAccess") {
      const listName = children[1]?.named_children?.customListId?.constant;
      if (typeof listName !== "string") {
        return null;
      }

      return createSimpleRuleCondition({
      left: leftOperand.mode === "function" ? "" : leftOperand.value,
      leftMode: leftOperand.mode,
      leftFunction: leftOperand.mode === "function" ? leftOperand.functionOperand : null,
      operator: operator.value,
      right: listName,
      rightMode: "custom_list",
      valueType: leftOperand.mode === "constant" ? leftOperand.valueType : "string",
    });
    }

    const parsedList = parseListNode(children[1]);
    if (!parsedList) {
      return null;
    }

    return createSimpleRuleCondition({
      left: leftOperand.mode === "function" ? "" : leftOperand.value,
      leftMode: leftOperand.mode,
      leftFunction: leftOperand.mode === "function" ? leftOperand.functionOperand : null,
      operator: operator.value,
      right: parsedList.value,
      rightMode: "constant",
      valueType:
        leftOperand.mode === "constant" ? leftOperand.valueType : parsedList.valueType,
    });
  }

  const rightOperand = parseSimpleRightOperandNode(children[1], accessorLookup);
  if (!rightOperand) {
    const rightExpression = tryParseAstToExpressionRuleNode(children[1], [...accessorLookup.values()]);
    if (!rightExpression || rightExpression.kind !== "operator") {
      return null;
    }

    return createSimpleRuleCondition({
      left: leftOperand.mode === "function" ? "" : leftOperand.value,
      leftMode: leftOperand.mode,
      leftFunction: leftOperand.mode === "function" ? leftOperand.functionOperand : null,
      operator: operator.value,
      right: "",
      rightMode: "constant",
      rightExpression,
      valueType: leftOperand.mode === "constant" ? leftOperand.valueType : "string",
    });
  }

  return createSimpleRuleCondition({
    left: leftOperand.mode === "function" ? "" : leftOperand.value,
    leftMode: leftOperand.mode,
    leftFunction: leftOperand.mode === "function" ? leftOperand.functionOperand : null,
    operator: operator.value,
    right:
      rightOperand.mode === "constant" || rightOperand.mode === "field"
        ? rightOperand.value
        : "",
    rightMode: rightOperand.mode,
    rightFunction: rightOperand.mode === "function" ? rightOperand.functionOperand : null,
    rightExpression: null,
    valueType:
      leftOperand.mode === "constant" ? leftOperand.valueType : rightOperand.valueType,
  });
}

function parseGroupNode(
  node: ASTNodeLike,
  accessorLookup: Map<string, RuleAccessorOption> = new Map()
): SimpleRuleConditionGroup | null {
  const nodeFunction = getNodeFunction(node);

  if (nodeFunction === "and") {
    const parsedConditions = (node.children ?? [])
      .map((child) => parseConditionNode(child, accessorLookup))
      .filter((condition): condition is SimpleRuleCondition => Boolean(condition));

    if (parsedConditions.length !== (node.children ?? []).length || parsedConditions.length === 0) {
      return null;
    }

    return createSimpleRuleGroup({
      conditions: parsedConditions,
    });
  }

  const singleCondition = parseConditionNode(node, accessorLookup);
  if (!singleCondition) {
    return null;
  }

  return createSimpleRuleGroup({
    conditions: [singleCondition],
  });
}

function flattenConditionGroupsFromOrNode(
  node: ASTNodeLike,
  accessorLookup: Map<string, RuleAccessorOption>,
  wrapped = false
): SimpleRuleConditionGroup[] | null {
  const nodeFunction = getNodeFunction(node);

  if (nodeFunction !== "or" || matchMissingDataIdiom(node)) {
    const parsedGroup = parseGroupNode(node, accessorLookup);
    if (!parsedGroup) {
      return null;
    }

    if (wrapped) {
      parsedGroup.openBefore = (parsedGroup.openBefore ?? 0) + 1;
      parsedGroup.closeAfter = (parsedGroup.closeAfter ?? 0) + 1;
    }

    return [parsedGroup];
  }

  const flattenedChildren = (node.children ?? []).map((child) => {
    const normalizedChild = normalizeAstNode(child);
    return flattenConditionGroupsFromOrNode(
      normalizedChild,
      accessorLookup,
      getNodeFunction(normalizedChild) === "or" && !matchMissingDataIdiom(normalizedChild)
    );
  });

  if (flattenedChildren.some((child) => child === null)) {
    return null;
  }

  const groups = flattenedChildren.flatMap((child) => child ?? []);
  if (groups.length === 0) {
    return null;
  }

  if (wrapped) {
    groups[0]!.openBefore = (groups[0]!.openBefore ?? 0) + 1;
    groups[groups.length - 1]!.closeAfter =
      (groups[groups.length - 1]!.closeAfter ?? 0) + 1;
  }

  return groups;
}

export function tryParseAstToConditionGroups(
  ast: unknown,
  accessorOptions: RuleAccessorOption[] = []
) {
  const accessorLookup = new Map(accessorOptions.map((option) => [option.id, option]));
	if (!ast || typeof ast !== "object" || Array.isArray(ast)) {
		return null;
	}

	const node = ast as ASTNodeLike;
	if (isEmptyRuleFormulaNode(node)) {
		return [createSimpleRuleGroup()];
	}
	const nodeFunction = getNodeFunction(node);

  if (nodeFunction === "or" && !matchMissingDataIdiom(node)) {
    const groups = flattenConditionGroupsFromOrNode(node, accessorLookup, false);
    if (!groups || groups.length === 0) {
      return null;
    }

    return groups;
  }

  const singleGroup = parseGroupNode(node, accessorLookup);
  if (!singleGroup) {
    return null;
  }

  return [singleGroup];
}

export function summarizeRuleFormula(ast: unknown) {
  const groups = tryParseAstToConditionGroups(ast);
  if (groups) {
    const renderedGroups = groups
      .map((group) => {
        const renderedConditions = group.conditions
          .map((condition) => {
            const operator = getRuleOperatorOption(condition.operator);
            if (!operator) {
              return null;
            }

            const left =
              condition.leftMode === "function" && condition.leftFunction
                ? condition.leftFunction.ast
                  ? summarizeRuleAstNode(condition.leftFunction.ast) ?? condition.leftFunction.label
                  : condition.leftFunction.label
                : condition.leftMode === "custom_list"
                  ? `List: ${condition.left}`
                  : condition.leftMode === "constant"
                    ? condition.valueType === "string"
                      ? `"${condition.left}"`
                      : condition.left
                    : condition.left;

            if (!left) {
              return null;
            }

            if (operator.unary) {
              return `${left} ${operator.label}`;
            }

            const right =
              condition.rightMode === "function" && condition.rightFunction
                ? condition.rightFunction.ast
                  ? summarizeRuleAstNode(condition.rightFunction.ast) ?? condition.rightFunction.label
                  : condition.rightFunction.label
                : condition.rightMode === "custom_list"
                  ? `List: ${condition.right}`
                  : condition.valueType === "string"
                    ? `"${condition.right}"`
                    : condition.right;

            if (!right) {
              return null;
            }

            const policy = condition.missingData ?? "skip";
            return policy === "skip" ? `${left} ${operator.label} ${right}` : `${left} ${operator.label} ${right} (${MISSING_DATA_SUFFIX[policy]})`;
          })
          .filter((item): item is string => Boolean(item));

        if (renderedConditions.length === 0) {
          return null;
        }

        const groupSummary = renderedConditions.join(" and ");
        const opens = "(".repeat(group.openBefore ?? 0);
        const closes = ")".repeat(group.closeAfter ?? 0);
        return `${opens}${groupSummary}${closes}`;
      })
      .filter((item): item is string => Boolean(item));

    if (renderedGroups.length > 0) {
      return renderedGroups.join(" or ");
    }
  }

  return summarizeRuleAstNode(ast);
}

function formatRuleSummaryConstant(value: JSONValue | undefined): string | null {
  if (typeof value === "string") {
    return `"${value}"`;
  }

  if (
    typeof value === "number" ||
    typeof value === "boolean" ||
    value === null
  ) {
    return String(value);
  }

  if (Array.isArray(value)) {
    return value.map((item) => formatRuleSummaryConstant(item)).join(", ");
  }

  return null;
}

function formatDurationHuman(iso: string): string {
  if (iso === "PT30M") return "30 minutes";
  if (iso === "PT1H") return "1 hour";
  if (iso === "PT24H" || iso === "P1D") return "24 hours";
  const m = iso.match(/^P(?:(\d+)D)?(?:T(?:(\d+)H)?(?:(\d+)M)?(?:(\d+)S)?)?$/);
  if (!m) return iso;
  const parts: string[] = [];
  if (m[1]) parts.push(`${m[1]} ${m[1] === "1" ? "day" : "days"}`);
  if (m[2]) parts.push(`${m[2]} ${m[2] === "1" ? "hour" : "hours"}`);
  if (m[3]) parts.push(`${m[3]} ${m[3] === "1" ? "minute" : "minutes"}`);
  if (m[4]) parts.push(`${m[4]} ${m[4] === "1" ? "second" : "seconds"}`);
  return parts.length > 0 ? parts.join(" ") : iso;
}

function summarizeAggregatorFilters(node: RuleAstNode) {
  const filtersNode = node.named_children?.filters;
  const filters = filtersNode?.children ?? [];
  const rendered = filters
    .map((filterNode) => {
      if (getNodeFunction(filterNode) !== "Filter") {
        return null;
      }

      const fieldName =
        typeof filterNode.named_children?.fieldName?.constant === "string"
          ? filterNode.named_children.fieldName.constant
          : "field";
      const operator =
        typeof filterNode.named_children?.operator?.constant === "string"
          ? filterNode.named_children.operator.constant
          : "=";
      const valNode = filterNode.named_children?.value;
      const value =
        summarizeRuleAstNode(valNode) ??
        formatRuleSummaryConstant(valNode?.constant);

      return value ? `${fieldName} ${operator} ${value}` : `${fieldName} ${operator}`;
    })
    .filter((item): item is string => Boolean(item));

  if (rendered.length === 0) {
    return null;
  }

  return rendered.join(" and ");
}

export function summarizeRuleAstNode(ast: unknown): string | null {
  if (!ast || typeof ast !== "object" || Array.isArray(ast)) {
    return null;
  }

  const node = normalizeAstNode(ast as ASTNodeLike);
  const functionName = getNodeFunction(node);

  if (!functionName) {
    return formatRuleSummaryConstant(node.constant);
  }

  const idiom = matchMissingDataIdiom(node);
  if (idiom) {
    return buildDefaultFunctionLabel(node);
  }

  if (functionName === "is_null") {
    return buildDefaultFunctionLabel(node);
  }

  if (functionName === "and" || functionName === "or") {
    const joiner = functionName === "and" ? " and " : " or ";
    const renderedChildren = (node.children ?? [])
      .map((child) => summarizeRuleAstNode(child))
      .filter((item): item is string => Boolean(item));

    if (renderedChildren.length === 0) {
      return null;
    }

    if (renderedChildren.length === 1) {
      return renderedChildren[0] ?? null;
    }

    return `(${renderedChildren.join(joiner)})`;
  }

  if (functionName === "not") {
    const target = summarizeRuleAstNode(node.children?.[0]);
    return target ? `not (${target})` : null;
  }

  if (functionName === "Payload" && typeof node.children?.[0]?.constant === "string") {
    return formatPayloadAccessorLabel(node).label;
  }

  if (functionName === "field_ref") {
    return typeof node.named_children?.field?.constant === "string"
      ? node.named_children.field.constant
      : null;
  }

  if (functionName === "related_field") {
    const path = node.named_children?.path?.constant;
    const field =
      typeof node.named_children?.field?.constant === "string"
        ? node.named_children.field.constant
        : "field";

    return typeof path === "string" ? `${path}.${field}` : field;
  }

  if (functionName === "in_custom_list") {
    const listName =
      typeof node.named_children?.list?.constant === "string"
        ? node.named_children.list.constant
        : "list";
    const value =
      summarizeRuleAstNode(node.named_children?.value) ?? "value";
    return `${value} is in list ${listName}`;
  }

  if (functionName === "Aggregator") {
    const aggregator =
      typeof node.named_children?.aggregator?.constant === "string"
        ? node.named_children.aggregator.constant
        : "COUNT";
    const fieldName =
      typeof node.named_children?.fieldName?.constant === "string"
        ? node.named_children.fieldName.constant
        : "field";
    const tableName =
      typeof node.named_children?.tableName?.constant === "string"
        ? node.named_children.tableName.constant
        : "records";
    const filters = summarizeAggregatorFilters(node);
    const summary = `${getAggregatorDisplayLabel(aggregator)} ${fieldName} on ${tableName}`;
    return filters ? `${summary} where ${filters}` : summary;
  }

  if (functionName === "past_decision_count") {
    const outcome =
      typeof node.named_children?.outcome?.constant === "string"
        ? node.named_children.outcome.constant
        : null;
    return outcome
      ? `Past decision count for ${outcome}`
      : "Past decision count";
  }

  if (functionName === "TimeAdd") {
    const timestamp =
      summarizeRuleAstNode(node.named_children?.timestampField) ?? "timestamp";
    const sign =
      node.named_children?.sign?.constant === "-"
        ? "-"
        : "+";
    const rawDuration =
      typeof node.named_children?.duration?.constant === "string"
        ? node.named_children.duration.constant
        : "PT0S";
    const duration = formatDurationHuman(rawDuration);
    return `${timestamp} ${sign} ${duration}`;
  }

  if (functionName === "TimestampExtract") {
    const part =
      typeof node.named_children?.part?.constant === "string"
        ? node.named_children.part.constant
        : "part";
    const timestamp =
      summarizeRuleAstNode(node.named_children?.timestamp) ?? "timestamp";
    return `${part} of ${timestamp}`;
  }

  if (
    functionName === "risk_signal_score" ||
    functionName === "has_risk_signal" ||
    functionName === "matches_pattern" ||
    isStatisticalFunctionName(functionName) ||
    isAnomalyScoreName(functionName)
  ) {
    return buildDefaultFunctionLabel(node);
  }

  if (functionName === "lower") {
    const target = summarizeRuleAstNode(node.children?.[0]);
    return target ? `lower(${target})` : "lower(...)";
  }

  const operator = getRuleOperatorOption(functionName);
  if (operator) {
    const renderedChildren = (node.children ?? [])
      .map((child) => summarizeRuleAstNode(child))
      .filter((item): item is string => Boolean(item));

    if (operator.unary) {
      return renderedChildren[0] ? `${renderedChildren[0]} ${operator.label}` : null;
    }

    if (renderedChildren.length === 2) {
      return `${renderedChildren[0]} ${operator.label} ${renderedChildren[1]}`;
    }
  }

  const positionalArgs = (node.children ?? [])
    .map((child) => summarizeRuleAstNode(child))
    .filter((item): item is string => Boolean(item));
  const namedArgs = Object.entries(node.named_children ?? {})
    .map(([key, child]) => {
      const rendered = summarizeRuleAstNode(child);
      return rendered ? `${key}: ${rendered}` : null;
    })
    .filter((item): item is string => Boolean(item));
  const args = [...positionalArgs, ...namedArgs];

  if (args.length === 0) {
    return buildDefaultFunctionLabel(node);
  }

  return `${buildDefaultFunctionLabel(node)}(${args.join(", ")})`;
}

function parseAdvancedConditionNode(
  node: ASTNodeLike,
  accessorLookup: Map<string, RuleAccessorOption>
): AdvancedRuleCondition | null {
  const operator = getRuleOperatorOption(getNodeFunction(node));
  if (!operator) {
    return null;
  }

  const children = node.children ?? [];
  if (operator.unary) {
    if (children.length !== 1) {
      return null;
    }

    const leftNode = normalizeAstNode(children[0]!);
    const leftAccessorId = findAccessorLookupId(leftNode, accessorLookup);

    if (!leftAccessorId) {
      return null;
    }

    return createAdvancedRuleCondition(leftAccessorId, {
      operator: operator.value,
      rightOperand: {
        mode: "constant",
        value: "",
        valueType: "string",
      },
    });
  }

  if (children.length !== 2) {
    return null;
  }

  const leftNode = normalizeAstNode(children[0]!);
  const leftAccessorId = findAccessorLookupId(leftNode, accessorLookup);

  if (!leftAccessorId) {
    return null;
  }

  if (operator.usesList) {
    const parsedList = parseListNode(children[1]);
    if (parsedList) {
      return createAdvancedRuleCondition(leftAccessorId, {
        operator: operator.value,
        rightOperand: {
          mode: "constant",
          value: parsedList.value,
          valueType: parsedList.valueType,
        },
      });
    }
  }

  const rightOperand = parseRightOperand(normalizeAstNode(children[1]!), accessorLookup);
  if (!rightOperand) {
    return null;
  }

  return createAdvancedRuleCondition(leftAccessorId, {
    operator: operator.value,
    rightOperand,
  });
}

function parseAdvancedGroupNode(
  node: ASTNodeLike,
  accessorLookup: Map<string, RuleAccessorOption>
): AdvancedRuleConditionGroup | null {
  const nodeFunction = getNodeFunction(node);

  if (nodeFunction === "and") {
    const parsedConditions = (node.children ?? [])
      .map((child) => parseAdvancedConditionNode(normalizeAstNode(child), accessorLookup))
      .filter((condition): condition is AdvancedRuleCondition => Boolean(condition));

    if (parsedConditions.length !== (node.children ?? []).length || parsedConditions.length === 0) {
      return null;
    }

    return createAdvancedRuleGroup(parsedConditions[0]?.leftAccessorId ?? "", {
      conditions: parsedConditions,
    });
  }

  const singleCondition = parseAdvancedConditionNode(node, accessorLookup);
  if (!singleCondition) {
    return null;
  }

  return createAdvancedRuleGroup(singleCondition.leftAccessorId, {
    conditions: [singleCondition],
  });
}

export function tryParseAstToAdvancedConditionGroups(
	ast: unknown,
	accessorOptions: RuleAccessorOption[]
) {
	if (!ast || typeof ast !== "object" || Array.isArray(ast)) {
    return null;
  }

	const accessorLookup = new Map(accessorOptions.map((option) => [option.id, option]));
	const node = normalizeAstNode(ast as ASTNodeLike);
	if (isEmptyRuleFormulaNode(node)) {
		return [createAdvancedRuleGroup(accessorOptions[0]?.id ?? "")];
	}
	const nodeFunction = getNodeFunction(node);

  if (nodeFunction === "or") {
    const groups = (node.children ?? [])
      .map((child) => parseAdvancedGroupNode(normalizeAstNode(child), accessorLookup))
      .filter((group): group is AdvancedRuleConditionGroup => Boolean(group));

    if (groups.length !== (node.children ?? []).length || groups.length === 0) {
      return null;
    }

    return groups;
  }

  const singleGroup = parseAdvancedGroupNode(node, accessorLookup);
  if (!singleGroup) {
    return null;
  }

  return [singleGroup];
}

function getExpressionOperatorArity(operator: SupportedRuleOperator | "") {
  return isUnaryRuleOperator(operator) ? 1 : 2;
}

function normalizeAccessorLeaf(
  node: ASTNodeLike,
  accessorLookup: Map<string, RuleAccessorOption>
): Extract<ExpressionRuleNode, { kind: "leaf" }> | null {
  const normalized = normalizeAstNode(node);
  const accessorId = findAccessorLookupId(normalized, accessorLookup);

  if (!accessorId) {
    return null;
  }

  return createExpressionLeaf({
    mode: "accessor",
    accessorId,
  });
}

function parseExpressionLeafNode(
  node: ASTNodeLike,
  accessorLookup: Map<string, RuleAccessorOption>
): Extract<ExpressionRuleNode, { kind: "leaf" }> | null {
  const nodeName = getNodeFunction(node);

  if (nodeName === "CustomListAccess") {
    const listId = node.named_children?.customListId?.constant;
    if (typeof listId !== "string") {
      return null;
    }

    return createExpressionLeaf({
      mode: "custom_list",
      value: listId,
      valueType: "string",
    });
  }

  const accessorLeaf = nodeName ? normalizeAccessorLeaf(node, accessorLookup) : null;
  if (accessorLeaf) {
    return accessorLeaf;
  }

  const functionOperand = parseSimpleFunctionOperand(node);
  if (functionOperand) {
    return createExpressionLeaf({
      mode: "function",
      functionOperand,
      valueType: functionOperand.valueType,
    });
  }

  const parsedValue = parsePrimitiveValue(node.constant);
  if (!parsedValue) {
    return null;
  }

  return createExpressionLeaf({
    mode: "constant",
    value: parsedValue.value,
    valueType: parsedValue.valueType,
  });
}

export function tryParseAstToExpressionRuleNode(
  ast: unknown,
  accessorOptions: RuleAccessorOption[]
): ExpressionRuleNode | null {
  if (!ast || typeof ast !== "object" || Array.isArray(ast)) {
    return null;
  }

  const accessorLookup = new Map(accessorOptions.map((option) => [option.id, option]));
  const node = normalizeAstNode(ast as ASTNodeLike);
  if (isEmptyRuleFormulaNode(node)) {
    return createExpressionOperator();
  }

  const operator = parseOperatorNodeName(getNodeFunction(node));
  if (!operator) {
    return parseExpressionLeafNode(node, accessorLookup);
  }

  const children = (node.children ?? [])
    .map((child) => tryParseAstToExpressionRuleNode(normalizeAstNode(child), accessorOptions))
    .filter((child): child is ExpressionRuleNode => Boolean(child));

  if (children.length !== (node.children ?? []).length) {
    return null;
  }

  const expectedArity = getExpressionOperatorArity(operator);
  if (children.length !== expectedArity) {
    return null;
  }

  return createExpressionOperator({
    operator,
    children,
  });
}

export function isExpressionRuleNodeComplete(node: ExpressionRuleNode): boolean {
  if (node.kind === "leaf") {
    if (node.mode === "accessor") {
      return Boolean(node.accessorId.trim());
    }

    if (node.mode === "function") {
      return Boolean(node.functionOperand);
    }

    return Boolean(node.value.trim());
  }

  if (!node.operator) {
    return false;
  }

  const expectedArity = getExpressionOperatorArity(node.operator);
  if (node.children.length !== expectedArity) {
    return false;
  }

  return node.children.every((child) => isExpressionRuleNodeComplete(child));
}

function buildExpressionLeafAst(
  node: Extract<ExpressionRuleNode, { kind: "leaf" }>,
  accessorLookup: Map<string, RuleAccessorOption>
): RuleAstNode {
  if (node.mode === "accessor") {
    return normalizeAstNode(accessorLookup.get(node.accessorId)?.astNode ?? {});
  }

  if (node.mode === "custom_list") {
    return buildCustomListAccess(node.value);
  }

  if (node.mode === "function" && node.functionOperand) {
    return normalizeAstNode(node.functionOperand.ast);
  }

  return {
    constant: normalizeConstantValue(node.value, node.valueType, false) as RuleAstNode["constant"],
  };
}

export function compileExpressionRuleNodeToAst(
  node: ExpressionRuleNode,
  accessorOptions: RuleAccessorOption[]
): RuleAstNode {
  const accessorLookup = new Map(accessorOptions.map((option) => [option.id, option]));

  function compile(current: ExpressionRuleNode): RuleAstNode {
    if (current.kind === "leaf") {
      return buildExpressionLeafAst(current, accessorLookup);
    }

    return {
      function: current.operator || "eq",
      children: current.children.map((child) => compile(child)),
    };
  }

  return compile(node);
}
