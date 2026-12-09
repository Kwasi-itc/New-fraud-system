"""Compact expression text in the review evidence bundle.

The review model writes rule formulas and scenario triggers in the compact
text form (expression_text.py, response schema_version 5). So that it reads
the same form it writes, the bundle shows every existing expression in that
form next to its canonical AST:

- active_rules[].formula_text and historical_rules[].formula_text
- active_scenarios[].trigger_formula_text and historical_iterations[].trigger_formula_text
- contract.rule_functions[].example_text (the catalogue examples)

The canonical AST (formula, trigger_formula, example) stays: it is the
authoritative value, the stored run evidence the UI shows and what the
scoring check compares an "unchanged" rule with. A text is added only when it
is faithful (expression_text.render_expression: parsing the text gives the
AST back exactly); otherwise the field is absent and the model copies the
canonical AST, which the parser accepts as a JSON object string. Row ids and
evidence ids are unchanged.
"""
from __future__ import annotations

import json

from .expression_text import render_expression

# (bundle section, AST key, text key)
EXPRESSION_FIELDS = (("active_rules", "formula", "formula_text"),
                     ("historical_rules", "formula", "formula_text"),
                     ("active_scenarios", "trigger_formula", "trigger_formula_text"),
                     ("historical_iterations", "trigger_formula", "trigger_formula_text"))


def _decoded(value):
    if isinstance(value, str):
        try:
            return json.loads(value)
        except ValueError:
            return None
    return value


def annotate_expressions(bundle):
    """Add the faithful compact text of every expression in place. Returns
    {"rendered": n, "canonical_only": n} for the run log."""
    rendered = fallback = 0
    for section, ast_key, text_key in EXPRESSION_FIELDS:
        for row in bundle.get(section) or []:
            if not isinstance(row, dict) or row.get(ast_key) is None:
                continue
            text = render_expression(_decoded(row[ast_key]))
            if text is None:
                row.pop(text_key, None)
                fallback += 1
            else:
                row[text_key] = text
                rendered += 1
    contract = bundle.get("contract")
    if isinstance(contract, dict) and isinstance(contract.get("rule_functions"), list):
        functions = []
        for entry in contract["rule_functions"]:
            if isinstance(entry, dict) and isinstance(entry.get("example"), str):
                text = render_expression(_decoded(entry["example"]))
                entry = {key: value for key, value in entry.items() if key != "example_text"}
                if text is None:
                    fallback += 1
                else:
                    entry["example_text"] = text
                    rendered += 1
            functions.append(entry)
        # A copy: the caller's contract (compared after validation) is not mutated.
        bundle["contract"] = {**contract, "rule_functions": functions}
    return {"rendered": rendered, "canonical_only": fallback}
