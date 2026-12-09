"""Fidelity of the compact-text renderer the review bundle uses.

parse(render(ast)) == ast (compared as canonical JSON, so 1 / 1.0 / true stay
distinct) for every construct the validators accept, over: the demo scenario
rules and features (demo_specs.py itself and the fixture copy), the setup
fixtures, the Go catalogue (every function, its example and synthetic
positional / named shapes; the catalogue fixture is kept identical to the
contract's export by cmd/adaptation-contract), the instruction examples, and
seeded random trees. render(parse(text)) is a normal form: rendering it again
is stable and parses to the same AST. Constructs without a compact form fall
back to the canonical AST; the documented list is asserted here.
"""
import json
from pathlib import Path
import random
import re
import sys
import unittest

from adaptation_review.expression_text import (HELPERS, format_expression, parse_expression, render_expression)
from adaptation_review.review_bundle import annotate_expressions
from adaptation_review.schema import canonical, check_ast

FIXTURES = Path(__file__).with_name("fixtures")
PACKAGE = Path(__file__).parents[1] / "adaptation_review"
CATALOG = json.loads((FIXTURES / "rule_function_catalog.json").read_text(encoding="utf-8"))
DEMO = json.loads((FIXTURES / "demo_spec_asts.json").read_text(encoding="utf-8"))
LIVE = json.loads((FIXTURES / "live_setup_expressions.json").read_text(encoding="utf-8"))
LOCAL_DEMO = Path(__file__).resolve().parents[5] / "tools" / "local-demo"


def c(value):
    return {"constant": value}


def ref(name):
    return {"function": "field_ref", "named_children": {"field": c(name)}}


def same(left, right):
    return canonical(left) == canonical(right)


def round_trips(test, value, label):
    text = render_expression(value)
    test.assertIsNotNone(text, f"{label}: no compact form for {canonical(value)[:300]}")
    test.assertTrue(same(parse_expression(text), value), f"{label}: {text}")
    test.assertEqual(text, format_expression(value), label)
    return text


def demo_specs():
    """The demo tenants' rules and features, built by demo_specs.py itself."""
    sys.path.insert(0, str(LOCAL_DEMO))
    try:
        import demo_specs
    finally:
        sys.path.remove(str(LOCAL_DEMO))
    out = {}
    for spec in demo_specs.tenants("P30D"):
        out.update({f"{spec.slug}/rule/{rule.stable_id}": rule.formula for rule in spec.rules})
        out.update({f"{spec.slug}/feature/{f['name']}": f["expression"] for f in spec.feature_set["features"]})
    return out


# --- Catalogue shapes -----------------------------------------------------------------------------

SAMPLE_VALUES = [c("text with 'quote' and \\ backslash"), c(42), c(-0.5), c(True), c(None), c(["a", 1, None, [2.5]]),
                 ref("amount"), {"function": "Payload", "children": [c("amount")]}]


def catalogue_shapes():
    """(label, AST) for every catalogue function: its example and synthetic
    nodes with its positional arity, every named argument (required only and
    all), and named plus positional children when the function takes both."""
    shapes = []
    for function in CATALOG:
        name = function["name"]
        shapes.append((f"{name}/example", json.loads(function["example"])))
        if name == "constant":
            continue
        arity = function.get("positional_arity")
        named = [a for a in function["arguments"] if a.get("position") in (None, 0)]
        positional_counts = [arity] if arity is not None else [0, 1, 3]
        for count in positional_counts:
            children = [SAMPLE_VALUES[(i + len(name)) % len(SAMPLE_VALUES)] for i in range(count)]
            for subset in ("none", "required", "all") if function["supports_named_args"] else ("none",):
                chosen = [] if subset == "none" else [a for a in named if subset == "all" or a["required"]]
                values = {a["name"]: (c("constant_" + a["name"]) if a.get("value_kind") == "constant" else SAMPLE_VALUES[i % len(SAMPLE_VALUES)])
                          for i, a in enumerate(chosen)}
                node = {"function": name}
                if children:
                    node["children"] = children
                if values:
                    node["named_children"] = values
                shapes.append((f"{name}/{count}/{subset}", node))
    return shapes


# Catalogue entries without a compact form: the 'constant' example is a node
# with both function and constant (legacy authoring form); the ScoreComputation
# and Switch examples call the legacy operator function ">" (not an identifier).
CATALOGUE_FALLBACKS = {"constant/example", "ScoreComputation/example", "Switch/example"}


def random_ast(rng, depth=0):
    """A random canonical AST over catalogue function names."""
    kind = rng.random()
    if depth >= 5 or kind < 0.3:
        choice = rng.randrange(8)
        if choice == 0:
            return ref(rng.choice(["amount", "created_at", "client_id", "x_1"]))
        if choice == 1:
            return c(rng.choice(["", "payout", "it's", "a\\b", "\\d+", "multi\nline", "unicode é ✓", "'", "\\'"]))
        if choice == 2:
            return c(rng.choice([0, -1, 7, 2**53, -2**40]))
        if choice == 3:
            return c(rng.choice([0.0, -0.0, 0.1, 1.5e-7, 1e21, -3.25, 123456.789]))
        if choice == 4:
            return c(rng.choice([True, False, None]))
        if choice == 5:
            return c(rng.choice([[], ["web", "app"], [1, 2.5, None, True], [["nested"], []]]))
        if choice == 6:
            return {"function": "TimeNow"}
        return {"function": "Payload", "children": [c("amount")]}
    if kind < 0.45:
        table = rng.choice(["payments", "disbursement_payouts"])
        filters = []
        for _ in range(rng.randrange(0, 3)):
            if rng.random() < 0.5:
                filters.append({"function": "Filter", "named_children": {"tableName": c(table), "fieldName": c("client_id"),
                                                                         "operator": c(rng.choice(["=", ">=", "<"])), "value": random_ast(rng, depth + 2)}})
            else:
                time_field = rng.choice(["created_at", "event_time"])
                lower = {"function": "TimeAdd", "named_children": {"timestampField": ref(time_field), "duration": c("PT1H"), "sign": c("-")}}
                filters += [{"function": "Filter", "named_children": {"tableName": c(table), "fieldName": c(time_field), "operator": c(">="), "value": lower}},
                            {"function": "Filter", "named_children": {"tableName": c(table), "fieldName": c(time_field), "operator": c("<="), "value": ref(time_field)}}]
        list_node = {"function": "List"}
        if filters:
            list_node["children"] = filters
        named = {"tableName": c(table), "fieldName": c("amount"), "aggregator": c(rng.choice(["SUM", "COUNT"])), "filters": list_node}
        if rng.random() < 0.2:
            named["label"] = c("hourly")
        return {"function": "Aggregator", "named_children": named}
    function = rng.choice(CATALOG)
    name = function["name"]
    if name in ("constant", "Aggregator"):
        name = "and"
    node = {"function": name}
    count = function.get("positional_arity")
    count = rng.randrange(0, 4) if count is None else count
    if count:
        node["children"] = [random_ast(rng, depth + 1) for _ in range(count)]
    if function["supports_named_args"] and function["arguments"] and rng.random() < 0.7:
        node["named_children"] = {a["name"]: random_ast(rng, depth + 1) for a in function["arguments"] if a.get("position") in (None, 0)}
        if not node["named_children"]:
            del node["named_children"]
    return node


class RenderFidelityTests(unittest.TestCase):
    def test_demo_scenario_rules_and_features_round_trip(self):
        specs = demo_specs()
        self.assertGreaterEqual(len(specs), 30)
        for label, value in specs.items():
            round_trips(self, check_ast(value), label)
        for group in ("examples", "demo_rules", "demo_features"):
            for label, value in DEMO[group].items():
                round_trips(self, value, f"{group}/{label}")

    def test_setup_fixtures_round_trip(self):
        for entry in LIVE["valid"]:
            key = next(k for k in entry if k.endswith("_json"))
            round_trips(self, parse_expression(entry[key]), entry["item_id"])

    def test_every_catalogue_function_shape_round_trips_or_is_a_documented_fallback(self):
        names = {f["name"] for f in CATALOG}
        self.assertGreaterEqual(len(names), 80)
        self.assertFalse(names & set(HELPERS), "a catalogue function would clash with a compact helper")
        covered, fallbacks = set(), set()
        for label, value in catalogue_shapes():
            check_ast(value)
            if render_expression(value) is None:
                fallbacks.add(label)
                continue
            round_trips(self, value, label)
            covered.add(label.split("/")[0])
        self.assertEqual(fallbacks, CATALOGUE_FALLBACKS)
        # 'constant' is the legacy spelling of a constant node; constant nodes
        # ({"constant": value}) render as literals (see the literal tests).
        self.assertEqual(covered, names - {"constant"})
        round_trips(self, c(42), "constant node")

    def test_seeded_random_trees_round_trip(self):
        rng = random.Random(20261207)
        rendered = 0
        for case in range(3000):
            value = random_ast(rng)
            check_ast(value)
            text = render_expression(value)
            self.assertIsNotNone(text, canonical(value)[:300])
            self.assertTrue(same(parse_expression(text), value), f"case {case}: {text}")
            rendered += 1
        self.assertEqual(rendered, 3000)

    def test_integer_float_and_boolean_constants_stay_distinct(self):
        for value in (c(1), c(1.0), c(True), c(-0.0), c(1e300), c(2**63), c([1, 1.0, True])):
            text = round_trips(self, value, canonical(value))
            self.assertEqual(canonical(parse_expression(text)), canonical(value))

    def test_documented_fallbacks_have_no_compact_text(self):
        deep_list = []
        for _ in range(40):
            deep_list = [deep_list]
        cases = {
            "object constant": c({"a": 1}),
            "object inside a list constant": c([{"a": 1}]),
            "function and constant on one node": {"function": "constant", "constant": 42},
            "explicitly empty children": {"function": "TimeNow", "children": []},
            "explicitly empty named_children": {"function": "TimeNow", "named_children": {}},
            "non-identifier function name": {"function": "is-null", "children": [c(1)]},
            "legacy operator function name": {"function": ">", "children": [ref("amount"), c(1000)]},
            "non-identifier named-child key": {"function": "StringTemplate", "children": [c("x")], "named_children": {"variable-name": c(1)}},
            "reserved helper name": {"function": "agg", "children": [c(1)]},
            "reserved literal name": {"function": "true"},
            "legacy name key": {"name": "Payload", "children": [c("amount")]},
            "list nested deeper than the text depth limit": c(deep_list),
        }
        for label, value in cases.items():
            self.assertIsNone(render_expression(value), label)

    def test_rendering_a_parsed_text_is_a_stable_normal_form(self):
        texts = ["gte( $amount ,20000 )", "and(eq($a,'x'),\n gte($b, 1.50))", "in($channel, [ 'web','app' ])",
                 "gte(agg('t', 'amount', 'SUM', where('client_id', '=', $client_id), within('created_at', 'PT1H')), 5)",
                 "agg('t','f','COUNT',Filter(tableName: 'other', fieldName: 'x', operator: '=', value: 1))",
                 "z_score(value: $amount, profile: 'p')", "'\\d+'", "'it\\'s'", "-0.0", "1e3", "true"]
        instructions = (PACKAGE / "instructions.txt").read_text(encoding="utf-8")
        block = instructions.split("- Examples (names are illustrative; use this tenant's tables, fields and profiles):\n", 1)[1]
        texts += [line.strip() for line in block.split("\n- Existing expressions", 1)[0].splitlines() if line.strip()]
        setup = (PACKAGE / "setup_instructions.txt").read_text(encoding="utf-8")
        examples = setup.split("EXAMPLES (each line is exactly what the validator receives)\n", 1)[1].split("\nThe names in these examples", 1)[0]
        texts += [re.match(r"^- [^:]+: (.+)$", line).group(1) for line in examples.splitlines()]
        for text in texts:
            value = parse_expression(text)
            normal = render_expression(value)
            self.assertIsNotNone(normal, text)
            self.assertTrue(same(parse_expression(normal), value), text)
            self.assertEqual(render_expression(parse_expression(normal)), normal, text)


class BundleAnnotationTests(unittest.TestCase):
    def test_existing_expressions_get_faithful_text_and_fallbacks_keep_only_the_ast(self):
        rule = DEMO["demo_rules"]["wa_large_payout"]
        contract = {"model": {"RevisionID": "r"}, "rule_functions": [{"name": f["name"], "example": f["example"]} for f in CATALOG]}
        bundle = {"active_rules": [{"id": "rule-1", "formula": rule}, {"id": "rule-2", "formula": c({"object": 1})}],
                  "historical_rules": [{"id": "rule-3", "formula": json.dumps(rule)}],
                  "active_scenarios": [{"id": "s", "trigger_formula": c(True)}],
                  "historical_iterations": [{"id": "i", "trigger_formula": {"function": "TimeNow", "children": []}}],
                  "contract": contract}
        summary = annotate_expressions(bundle)
        self.assertEqual(bundle["active_rules"][0]["formula_text"], format_expression(rule))
        self.assertTrue(same(parse_expression(bundle["active_rules"][0]["formula_text"]), rule))
        self.assertNotIn("formula_text", bundle["active_rules"][1])
        self.assertEqual(bundle["historical_rules"][0]["formula_text"], format_expression(rule))
        self.assertEqual(bundle["active_scenarios"][0]["trigger_formula_text"], "true")
        self.assertNotIn("trigger_formula_text", bundle["historical_iterations"][0])
        examples = {f["name"]: f.get("example_text") for f in bundle["contract"]["rule_functions"]}
        self.assertIsNone(examples["constant"])
        self.assertEqual({name for name, text in examples.items() if not text}, {"constant", "ScoreComputation", "Switch"})
        self.assertNotIn("example_text", contract["rule_functions"][1])  # the caller's contract is not mutated
        self.assertEqual(summary, {"rendered": 3 + len(CATALOG) - 3, "canonical_only": 2 + 3})
        # Ids are untouched.
        self.assertEqual([r["id"] for r in bundle["active_rules"]], ["rule-1", "rule-2"])


if __name__ == "__main__":
    unittest.main()
