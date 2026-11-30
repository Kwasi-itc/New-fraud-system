import assert from "node:assert/strict";
import test from "node:test";

// @ts-expect-error Node 24 test runner requires explicit .ts extension
import { buildRuleAssistantPrompt } from "./prompt.ts";
// @ts-expect-error Node 24 test runner requires explicit .ts extension
import { isValidAstNode, parseGeneratedRuleDraft } from "./schema.ts";

test("isValidAstNode accepts valid binary and nested AST nodes", () => {
  assert.equal(
    isValidAstNode({
      function: "and",
      children: [
        {
          function: "gt",
          children: [
            {
              function: "field_ref",
              named_children: { field: { constant: "amount" } },
            },
            { constant: 5000 },
          ],
        },
        {
          function: "IsNotEmpty",
          children: [
            {
              function: "field_ref",
              named_children: { field: { constant: "email" } },
            },
          ],
        },
      ],
    }),
    true
  );
});

test("isValidAstNode rejects empty objects and non-object values", () => {
  assert.equal(isValidAstNode({}), false);
  assert.equal(isValidAstNode(null), false);
  assert.equal(isValidAstNode("gt"), false);
  assert.equal(
    isValidAstNode({
      function: "gt",
      children: [{ invalid: true }],
    }),
    false
  );
});

test("parseGeneratedRuleDraft parses valid payload and rejects malformed ones", () => {
  const validJson = JSON.stringify({
    name: "  High value payment  ",
    description: "Flags amounts over 5000",
    explanation: "Triggers when transaction amount is greater than 5000.",
    score_modifier: 25,
    rule_group: "Velocity",
    formula: {
      function: "gt",
      children: [
        {
          function: "field_ref",
          named_children: { field: { constant: "amount" } },
        },
        { constant: 5000 },
      ],
    },
  });

  const parsed = parseGeneratedRuleDraft(validJson);
  assert.ok(parsed);
  assert.equal(parsed.name, "High value payment");
  assert.equal(parsed.score_modifier, 25);

  assert.equal(parseGeneratedRuleDraft("not json"), null);
  assert.equal(
    parseGeneratedRuleDraft(JSON.stringify({ name: "Missing fields" })),
    null
  );
});

test("buildRuleAssistantPrompt includes schema, refine context, and repair errors", () => {
  const prompt = buildRuleAssistantPrompt({
    prompt: "Flag high amounts",
    mode: "refine",
    scenarioName: "Card Fraud",
    triggerObjectType: "transactions",
    currentRule: {
      name: "Existing rule",
      description: "Old desc",
      score_modifier: 10,
      rule_group: "General",
      formula: { constant: true },
    },
    schemaContext: {
      accessors: [{ id: "amount", label: "Amount", meta: "Payload field" }],
      operators: [{ label: ">", value: "gt" }],
      customLists: [{ id: "list-1", name: "high_risk_countries" }],
      ruleGroups: ["General", "Velocity"],
    },
    repairContext: {
      failedFormula: { function: "bad_op" } as never,
      validationErrors: ['unknown function "bad_op"'],
    },
  });

  assert.match(prompt, /Trigger Object Type: transactions/);
  assert.match(prompt, /amount \(Amount; Payload field\)/);
  assert.match(prompt, /high_risk_countries/);
  assert.match(prompt, /Current rule being edited:/);
  assert.match(prompt, /unknown function "bad_op"/);
});
