"""Compact expression text: grammar, helpers, strict errors, limits, the
lenient canonical forms, the instruction examples and the live failures."""
import json
from pathlib import Path
import re
import unittest

from adaptation_review.expression_text import (ExpressionError, NotRepresentable, bracket_mismatch, format_expression,
                                               parse_expression)
from adaptation_review.schema import AST_MAX_CHARS, ast

FIXTURES = Path(__file__).with_name("fixtures")
DEMO = json.loads((FIXTURES / "demo_spec_asts.json").read_text(encoding="utf-8"))
LIVE = json.loads((FIXTURES / "live_setup_expressions.json").read_text(encoding="utf-8"))
INSTRUCTIONS = (Path(__file__).parents[1] / "adaptation_review" / "setup_instructions.txt").read_text(encoding="utf-8")


def c(value):
    return {"constant": value}


def ref(name):
    return {"function": "field_ref", "named_children": {"field": c(name)}}


def instruction_examples():
    block = INSTRUCTIONS.split("EXAMPLES (each line is exactly what the validator receives)\n", 1)[1].split("\nThe names in these examples", 1)[0]
    return dict(re.match(r"^- ([^:]+): (.+)$", line).groups() for line in block.splitlines())


class GrammarTests(unittest.TestCase):
    def test_literals_fields_and_calls(self):
        self.assertEqual(parse_expression("true"), c(True))
        self.assertEqual(parse_expression(" null "), c(None))
        self.assertEqual(parse_expression("-12"), c(-12))
        self.assertEqual(parse_expression("0.95"), c(0.95))
        self.assertEqual(parse_expression("1e3"), c(1000.0))
        self.assertEqual(parse_expression("'it\\'s'"), c("it's"))
        self.assertEqual(parse_expression("'a\\\\b'"), c("a\\b"))
        self.assertEqual(parse_expression("'\\d+'"), c("\\d+"))            # other backslashes kept as written
        self.assertEqual(parse_expression("$amount"), ref("amount"))
        self.assertEqual(parse_expression("['web', 'app', 1, [true]]"), c(["web", "app", 1, [True]]))
        self.assertEqual(parse_expression("gte( $amount , 5 , )"), {"function": "gte", "children": [ref("amount"), c(5)]})
        self.assertEqual(parse_expression("TimeNow()"), {"function": "TimeNow"})
        self.assertEqual(parse_expression("f(1, k: 'v')"), {"function": "f", "children": [c(1)], "named_children": {"k": c("v")}})
        self.assertEqual(parse_expression("f(k: 'v')"), {"function": "f", "named_children": {"k": c("v")}})

    def test_aggregate_helpers_expand_to_the_demo_shapes(self):
        within_two = parse_expression("agg('t', 'object_id', 'COUNT', within('created_at', 'PT1H'))")
        filters = within_two["named_children"]["filters"]["children"]
        self.assertEqual([f["named_children"]["operator"]["constant"] for f in filters], [">=", "<="])
        self.assertEqual(filters[0]["named_children"]["value"], {"function": "TimeAdd", "named_children": {
            "timestampField": ref("created_at"), "duration": c("PT1H"), "sign": c("-")}})
        self.assertEqual(parse_expression("agg('t', 'f', 'SUM')")["named_children"]["filters"], {"function": "List"})
        raw = parse_expression("agg('t', 'f', 'SUM', Filter(tableName: 'u', fieldName: 'x', operator: '=', value: 1))")
        self.assertEqual(raw["named_children"]["filters"]["children"][0]["named_children"]["tableName"], c("u"))

    def test_instruction_examples_expand_exactly_to_the_demo_spec_asts(self):
        examples = instruction_examples()
        self.assertEqual(set(examples), set(DEMO["examples"]))
        for label, text in examples.items():
            with self.subTest(label):
                self.assertEqual(parse_expression(text), DEMO["examples"][label])

    def test_every_demo_ast_round_trips_through_the_compact_form(self):
        for name, value in {**DEMO["demo_rules"], **DEMO["demo_features"]}.items():
            with self.subTest(name):
                text = format_expression(value)
                self.assertEqual(parse_expression(text), value)
                self.assertLess(len(text), len(json.dumps(value)))

    def test_canonical_object_and_json_string_give_the_same_ast(self):
        for label, value in DEMO["examples"].items():
            if "function" not in value:
                continue
            with self.subTest(label):
                text = instruction_examples()[label]
                self.assertEqual(parse_expression(value), parse_expression(text))
                self.assertEqual(parse_expression(json.dumps(value)), parse_expression(text))
                self.assertEqual(parse_expression("  \n" + json.dumps(value, indent=2)), value)
                self.assertEqual(ast(json.dumps(value)), parse_expression(text))

    def test_format_refuses_shapes_without_a_compact_form(self):
        for value in ({"function": "in", "children": [ref("a"), c({"x": 1})]}, {"function": "agg"},
                      {"function": "x", "children": []}, {"function": "constant", "constant": 42}):
            with self.assertRaises(NotRepresentable):
                format_expression(value)


class ErrorTests(unittest.TestCase):
    def failure(self, text):
        with self.assertRaises(ExpressionError) as caught:
            parse_expression(text)
        return caught.exception

    def test_errors_name_the_position_and_show_the_text_around_it(self):
        cases = {
            "gte($amount 5)": (12, "expected ',' or ')' in the arguments of gte( opened at character 1"),
            'eq($a, "x")': (7, "strings use single quotes"),
            "gte(amount, 5)": (4, "bare word 'amount': write $amount"),
            "gte($a, 1))": (10, "unexpected text after the end"),
            "eq($a, 'x)": (7, "string is never closed"),
            "f(a: 1, 2)": (8, "positional argument after a named argument"),
            "f(a: 1, a: 2)": (8, "named argument 'a' is given twice"),
            "[1, $x]": (4, "a list holds literals only"),
            "gte($a, 1e999)": (8, "number is out of range"),
            "where('a', '=', 1)": (0, "only allowed as an argument of agg()"),
            "agg('t', 'f')": (12, "needs the aggregator name"),
            "agg($t, 'f', 'COUNT')": (4, "table must be a non-empty string literal"),
            "agg('t', 'f', 'COUNT', within('created_at'))": (23, "within(time_field, duration) takes 2 string literals"),
            "agg('t', 'f', 'COUNT', where('a', 1))": (23, "where(field, operator, value) takes 3 arguments"),
            "gte($a, 12abc)": (8, "malformed number"),
            "gte($, 1)": (5, "expected a field name after '$'"),
            "gte($a, @)": (8, "unexpected character '@'"),
            "gte($a,": (7, "found the end of the text"),
        }
        for text, (position, message) in cases.items():
            with self.subTest(text):
                error = self.failure(text)
                self.assertEqual(error.position, position, str(error))
                self.assertIn(message, str(error))
                self.assertIn("<HERE>", error.snippet)
                self.assertEqual(error.snippet.replace("<HERE>", ""), text.replace("\n", " "))
                self.assertIn(f"character {position + 1}", str(error))

    def test_snippet_is_bounded_around_the_position(self):
        text = "and(" + ", ".join(["gte($amount, 1)"] * 20) + " gte($b, 2), " + ", ".join(["gte($amount, 1)"] * 20) + ")"
        error = self.failure(text)
        self.assertLessEqual(len(error.snippet), 2 * 40 + len("<HERE>") + 6)
        self.assertTrue(error.snippet.startswith("...") and error.snippet.endswith("..."))
        self.assertIn("line 1 column", str(error))

    def test_limits(self):
        self.assertEqual(self.failure("").reason, "expression is empty")
        self.assertEqual(self.failure("x" * (AST_MAX_CHARS + 1)).code, "expression_too_large")
        deep = "not(" * 40 + "true" + ")" * 40
        self.assertIn("nests deeper than 32", str(self.failure(deep)))
        wide = "and(" + ", ".join(["eq($a, 1)"] * 400) + ")"      # 1601 nodes
        self.assertEqual(self.failure(wide).code, "invalid_ast")
        self.assertIn("depth/node limit", str(self.failure(wide)))
        with self.assertRaises(ExpressionError):
            parse_expression(12)

    def test_canonical_json_is_checked_like_the_hourly_contract(self):
        self.assertEqual(self.failure('{"function": "gte", "extra": 1}').code, "invalid_ast")
        self.assertIn("non-finite", str(self.failure('{"constant": NaN}')))
        self.assertEqual(self.failure({"function": "x", "children": "no"}).code, "invalid_ast")
        error = self.failure('{"function":"gte","children":[{"constant":1}]')
        self.assertIn("is never closed", str(error))
        self.assertEqual(error.code, "invalid_ast")

    def test_live_bracket_failures_are_reported_with_position_and_snippet(self):
        self.assertEqual(len(LIVE["failing"]), 18)
        for item in LIVE["failing"]:
            text = item.get("expression_json") or item["formula_json"]
            with self.subTest(attempt=item["attempt"], item=item["item_id"]):
                error = self.failure(text)
                self.assertEqual(error.code, "invalid_ast")
                self.assertRegex(str(error), r"cannot close '\{' opened at character \d+; expected '\}'|is never closed")
                self.assertIsNotNone(error.position)
                self.assertIn("<HERE>", error.snippet)
                # The marker sits on the offending bracket (or the end of the text).
                self.assertEqual(error.position, bracket_mismatch(text)[0])
        for item in LIVE["valid"]:
            text = item.get("expression_json") or item["formula_json"]
            value = parse_expression(text)
            self.assertEqual(parse_expression(format_expression(value)), value)

    def test_compact_form_of_the_live_expressions_is_much_smaller(self):
        before = sum(len((i.get("expression_json") or i["formula_json"]).encode()) for i in LIVE["valid"])
        after = sum(len(format_expression(parse_expression(i.get("expression_json") or i["formula_json"])).encode()) for i in LIVE["valid"])
        self.assertLess(after, before * 0.35)


if __name__ == "__main__":
    unittest.main()
