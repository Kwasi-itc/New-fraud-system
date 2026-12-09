"""Compact expression text: the form the tenant setup model writes expressions in.

The product's canonical AST (``{"function", "children", "named_children"}`` /
``{"constant"}``) is deep JSON. Asked to write it inside a JSON string field,
models produce bracket-nesting mistakes in deep expressions (aggregates with
filters and a time window are 12+ levels of alternating ``{}`` and ``[]``).
Structured output cannot help: the expression is a string to the decoder, and
the AST itself cannot be described by a strict schema (``named_children`` is an
open map; strict modes require closed objects, see
docs/AI_ASSIST_TENANT_SETUP.md "Expression format"). The model therefore writes
a small function-call language that this module parses, strictly and with
bounded cost, into exactly the canonical AST the validators already check.

Grammar (whitespace is allowed between tokens)::

    expression := literal | field | call | list
    literal    := number | string | true | false | null
    number     := -?digits[.digits][(e|E)[+-]digits]     (no dot or exponent: integer)
    string     := '...'       \\' is a quote, \\\\ one backslash; any other
                              backslash is kept as written, so '\\d+' is the
                              regular expression \\d+
    field      := $identifier               -> field_ref(field: 'identifier')
    call       := identifier ( [argument {, argument} [,]] )
    argument   := expression | identifier : expression   (positional first)
    list       := [ [literal {, literal}] ]               -> one constant array
    identifier := [A-Za-z_][A-Za-z0-9_]*

A literal is a constant node. ``name(a, b, key: c)`` is
``{"function": name, "children": [a, b], "named_children": {"key": c}}``;
empty children / named_children are omitted, as the rule editor does.

Helpers (reserved names, expanded deterministically):

- ``agg(table, field, aggregator, filter...)`` -> ``Aggregator`` with
  tableName/fieldName/aggregator constants and ``filters: List(filter...)``.
  table, field and aggregator are string literals.
- ``where(field, operator, value)``, only as an argument of ``agg`` ->
  ``Filter(tableName: <agg table>, fieldName: field, operator: operator, value: value)``.
- ``within(time_field, duration)``, only as an argument of ``agg`` -> the two
  filters ``time_field >= TimeAdd(timestampField: $time_field, duration, sign: '-')``
  and ``time_field <= $time_field``: the records in the ``duration`` up to and
  including the trigger record's own time.

Any other argument of ``agg`` after the first three is a filter expression
used as written (for example a raw ``Filter(...)`` on another table).

For compatibility the parser also accepts, leniently, a canonical AST given
as a JSON object (dict) or as a JSON string whose first non-blank character
is ``{`` (version-1 responses, replay files, providers that send objects).

Every result passes ``schema.check_ast`` (depth 32, 1000 nodes, finite
numbers); callers still run the Go validators. Errors carry a 0-based
position and a short snippet around it.
"""
from __future__ import annotations

import json
import math
import re

from .schema import AST_MAX_CHARS, AST_MAX_DEPTH, check_ast

HELPERS = ("agg", "where", "within")
MAX_TEXT_DEPTH = AST_MAX_DEPTH
SNIPPET_RADIUS = 40
_IDENT = re.compile(r"[A-Za-z_][A-Za-z0-9_]*")
_NUMBER = re.compile(r"-?(?:0|[1-9][0-9]*)(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?")
_SPACE = re.compile(r"\s*")


class ExpressionError(ValueError):
    """A parse failure with a 0-based ``position`` (None when the failure is
    not tied to a place in the text) and a ``snippet`` around it."""

    def __init__(self, message, text=None, position=None, code="invalid_expression"):
        self.reason, self.position, self.code = message, position, code
        self.snippet = snippet(text, position) if text is not None and position is not None else None
        detail = message
        if self.snippet is not None:
            line, column = location(text, position)
            detail = f"{message} (character {position + 1}, line {line} column {column}); near: {self.snippet}"
        super().__init__(detail)


def location(text, position):
    line = text.count("\n", 0, position) + 1
    return line, position - (text.rfind("\n", 0, position) + 1) + 1


def snippet(text, position, radius=SNIPPET_RADIUS):
    """``...before<HERE>after...`` around ``position`` (clamped to the text)."""
    position = max(0, min(position, len(text)))
    start, end = max(0, position - radius), min(len(text), position + radius)
    before = ("..." if start else "") + text[start:position]
    after = text[position:end] + ("..." if end < len(text) else "")
    return (before + "<HERE>" + after).replace("\n", " ")


def constant(value):
    return {"constant": value}


def node(name, children=(), named=None):
    out = {"function": name}
    if children:
        out["children"] = list(children)
    if named:
        out["named_children"] = dict(named)
    return out


def field(name):
    return node("field_ref", named={"field": constant(name)})


def parse_expression(value):
    """Canonical AST of a compact expression, a canonical JSON string or an
    already decoded canonical AST object. Raises ExpressionError."""
    if isinstance(value, dict):
        return _checked(value, None)
    if not isinstance(value, str):
        raise ExpressionError("an expression must be a string", code="invalid_expression")
    if len(value) > AST_MAX_CHARS:
        raise ExpressionError(f"expression exceeds {AST_MAX_CHARS} characters", code="expression_too_large")
    stripped = value.lstrip()
    if not stripped:
        raise ExpressionError("expression is empty", value, 0)
    if stripped.startswith("{"):
        return _parse_json(value)
    return _checked(_Parser(value).parse(), value)


def _checked(value, text):
    try:
        return check_ast(value)
    except (ValueError, TypeError, RecursionError) as failure:
        raise ExpressionError(f"not a valid canonical AST: {failure}", code="invalid_ast") from None


def _parse_json(text):
    def reject(_):
        raise ValueError("non-finite JSON number")
    try:
        value = json.loads(text, parse_constant=reject)
    except json.JSONDecodeError as failure:
        mismatch = bracket_mismatch(text)
        if mismatch is not None:
            position, message = mismatch
            raise ExpressionError(f"canonical AST JSON is not valid: {message} ({failure.msg})", text, position,
                                  code="invalid_ast") from None
        raise ExpressionError(f"canonical AST JSON is not valid: {failure.msg}", text, failure.pos, code="invalid_ast") from None
    except ValueError as failure:
        raise ExpressionError(f"canonical AST JSON is not valid: {failure}", code="invalid_ast") from None
    if not isinstance(value, dict):
        raise ExpressionError("canonical AST JSON must be an object", code="invalid_ast")
    return _checked(value, text)


_CLOSERS = {"}": "{", "]": "["}


def bracket_mismatch(text):
    """First bracket nesting error of JSON text, ignoring string contents:
    (position, message) or None. The live failure mode of AST JSON written by
    a model is a ']' where '}' is required or a missing final '}'."""
    stack, inside, escaped = [], False, False
    for index, char in enumerate(text):
        if inside:
            if escaped:
                escaped = False
            elif char == "\\":
                escaped = True
            elif char == '"':
                inside = False
            continue
        if char == '"':
            inside = True
        elif char in "{[":
            stack.append((char, index))
        elif char in "}]":
            if not stack:
                return index, f"'{char}' at character {index + 1} closes nothing"
            opener, at = stack.pop()
            if opener != _CLOSERS[char]:
                expected = "}" if opener == "{" else "]"
                return index, f"'{char}' at character {index + 1} cannot close '{opener}' opened at character {at + 1}; expected '{expected}'"
    if stack:
        opener, at = stack[-1]
        return len(text), f"'{opener}' opened at character {at + 1} is never closed ({len(stack)} bracket(s) left open)"
    return None


class _Parser:
    def __init__(self, text):
        self.text, self.pos = text, 0

    def fail(self, message, position=None):
        raise ExpressionError(message, self.text, self.pos if position is None else position)

    def space(self):
        self.pos = _SPACE.match(self.text, self.pos).end()

    def peek(self):
        self.space()
        return self.text[self.pos] if self.pos < len(self.text) else ""

    def parse(self):
        value = self.expression(0, None)
        if self.peek():
            self.fail("unexpected text after the end of the expression")
        return value

    def expression(self, depth, aggregate_table):
        if depth > MAX_TEXT_DEPTH:
            self.fail(f"expression nests deeper than {MAX_TEXT_DEPTH} levels")
        char = self.peek()
        start = self.pos
        if not char:
            self.fail("expected an expression, found the end of the text")
        if char == "$":
            self.pos += 1
            match = _IDENT.match(self.text, self.pos)
            if not match:
                self.fail("expected a field name after '$' (letters, digits and underscores)")
            self.pos = match.end()
            return field(match.group())
        if char == "[":
            return constant(self.list_literal(depth))
        if char in "'\"" or char == "-" or char.isdigit():
            return constant(self.literal())
        match = _IDENT.match(self.text, self.pos)
        if not match:
            self.fail(f"unexpected character {char!r}")
        name = match.group()
        self.pos = match.end()
        if self.peek() != "(":
            if name in ("true", "false", "null"):
                return constant({"true": True, "false": False, "null": None}[name])
            self.fail(f"bare word {name!r}: write ${name} for a field, '{name}' for text, or {name}(...) to call a function", start)
        self.pos += 1
        if name in ("where", "within"):
            self.fail(f"{name}() is only allowed as an argument of agg()", start)
        if name == "agg":
            return self.aggregate(depth, start)
        children, named = self.arguments(depth, name, start, aggregate_table)
        return node(name, children, named)

    def arguments(self, depth, name, start, aggregate_table):
        """Arguments after '(' through ')'. Returns (children, named)."""
        children, named = [], {}
        while True:
            if self.peek() == ")":
                self.pos += 1
                return children, named
            key_at = self.pos
            match = _IDENT.match(self.text, self.pos)
            key = None
            if match:
                after = _SPACE.match(self.text, match.end()).end()
                if self.text.startswith(":", after):
                    key = match.group()
                    self.pos = after + 1
            value = self.expression(depth + 1, aggregate_table)
            if key is None:
                if named:
                    self.fail(f"positional argument after a named argument in {name}(...); put positional arguments first", key_at)
                children.append(value)
            else:
                if key in named:
                    self.fail(f"named argument {key!r} is given twice in {name}(...)", key_at)
                named[key] = value
            self.separator(name, start)

    def separator(self, name, start):
        char = self.peek()
        if char == ",":
            self.pos += 1
        elif char != ")":
            found = f"found {char!r}" if char else "found the end of the text"
            self.fail(f"expected ',' or ')' in the arguments of {name}( opened at character {start + 1}; {found}")

    def aggregate(self, depth, start):
        header = []
        for label in ("table", "field", "aggregator"):
            if self.peek() == ")":
                self.fail(f"agg() needs the {label} name as a string literal")
            at = self.pos
            value = self.expression(depth + 1, None)
            if "constant" not in value or not isinstance(value["constant"], str) or not value["constant"]:
                self.fail(f"agg() {label} must be a non-empty string literal such as 'payments'", at)
            header.append(value["constant"])
            self.separator("agg", start)
        table, field_name, aggregator = header
        filters = []
        while True:
            char = self.peek()
            if char == ")":
                self.pos += 1
                break
            at = self.pos
            match = _IDENT.match(self.text, self.pos)
            helper = match.group() if match and match.group() in ("where", "within") else None
            if helper and self.text.startswith("(", _SPACE.match(self.text, match.end()).end()):
                self.pos = _SPACE.match(self.text, match.end()).end() + 1
                filters.extend(self.filter_helper(helper, depth + 1, at, table))
            else:
                value = self.expression(depth + 1, table)
                if ":" == self.peek():
                    self.fail("agg() takes no named arguments", at)
                filters.append(value)
            self.separator("agg", start)
        return node("Aggregator", named={"tableName": constant(table), "fieldName": constant(field_name),
                                         "aggregator": constant(aggregator), "filters": node("List", filters)})

    def filter_helper(self, helper, depth, start, table):
        children, named = self.arguments(depth, helper, start, table)
        if named:
            self.fail(f"{helper}() takes positional arguments only", start)
        if helper == "where":
            if len(children) != 3:
                self.fail(f"where(field, operator, value) takes 3 arguments, got {len(children)}", start)
            field_name, operator, value = children
            for label, item in (("field", field_name), ("operator", operator)):
                if "constant" not in item or not isinstance(item["constant"], str) or not item["constant"]:
                    self.fail(f"where() {label} must be a non-empty string literal", start)
            return [filter_node(table, field_name["constant"], operator["constant"], value)]
        if len(children) != 2 or any("constant" not in c or not isinstance(c["constant"], str) or not c["constant"] for c in children):
            self.fail("within(time_field, duration) takes 2 string literals, for example within('created_at', 'PT1H')", start)
        return within_filters(table, children[0]["constant"], children[1]["constant"])

    def literal(self):
        char = self.text[self.pos]
        if char == '"':
            self.fail("strings use single quotes: write 'text'")
        if char == "'":
            return self.string()
        match = _NUMBER.match(self.text, self.pos)
        if not match:
            self.fail("malformed number")
        text = match.group()
        self.pos = match.end()
        if _IDENT.match(self.text, self.pos):
            self.fail("malformed number", match.start())
        if "." in text or "e" in text or "E" in text:
            number = float(text)
            if not math.isfinite(number):
                self.fail("number is out of range", match.start())
            return number
        return int(text)

    def string(self):
        start = self.pos
        self.pos += 1
        out = []
        while self.pos < len(self.text):
            char = self.text[self.pos]
            if char == "\\" and self.pos + 1 < len(self.text) and self.text[self.pos + 1] in "'\\":
                out.append(self.text[self.pos + 1])
                self.pos += 2
                continue
            if char == "'":
                self.pos += 1
                return "".join(out)
            out.append(char)
            self.pos += 1
        self.fail("string is never closed (missing ')", start)

    def list_literal(self, depth):
        start = self.pos
        self.pos += 1
        values = []
        while True:
            char = self.peek()
            if char == "]":
                self.pos += 1
                return values
            if char == "[":
                if depth + 1 > MAX_TEXT_DEPTH:
                    self.fail(f"expression nests deeper than {MAX_TEXT_DEPTH} levels")
                values.append(self.list_literal(depth + 1))
            elif char and (char in "'\"-" or char.isdigit()):
                values.append(self.literal())
            else:
                match = _IDENT.match(self.text, self.pos)
                if match and match.group() in ("true", "false", "null"):
                    self.pos = match.end()
                    values.append({"true": True, "false": False, "null": None}[match.group()])
                else:
                    self.fail("a list holds literals only (numbers, strings, true, false, null or lists)")
            char = self.peek()
            if char == ",":
                self.pos += 1
            elif char != "]":
                self.fail(f"expected ',' or ']' in the list opened at character {start + 1}")


def filter_node(table, field_name, operator, value):
    return node("Filter", named={"tableName": constant(table), "fieldName": constant(field_name),
                                 "operator": constant(operator), "value": value})


def within_filters(table, time_field, duration):
    lower = node("TimeAdd", named={"timestampField": field(time_field), "duration": constant(duration), "sign": constant("-")})
    return [filter_node(table, time_field, ">=", lower), filter_node(table, time_field, "<=", field(time_field))]


# --- Formatting (canonical AST -> compact text) ---------------------------------------------------


class NotRepresentable(ValueError):
    """The AST has a shape the compact form cannot express (for example an
    object constant); keep the canonical JSON form for it."""


def format_expression(value):
    """Compact text whose parse is exactly ``value``. Uses the helpers where
    the shape matches. Raises NotRepresentable otherwise."""
    return _format(value)


def render_expression(value):
    """Compact text of a canonical AST, or None when it has no faithful
    compact form. Faithful means ``parse_expression(text)`` reproduces
    ``value`` exactly, compared as canonical JSON (so 1 and 1.0, or true and
    1, are different). Constructs without a compact form (documented in
    docs/RUNNING_AND_UNDERSTANDING_THE_REVIEWER.md, "Expression text"):
    object constants, a node with both function and constant, explicitly
    empty children / named_children, non-identifier function names or
    named-child keys, the reserved names agg/where/within/true/false/null as
    function names, legacy node keys (name) and lists nested deeper than the
    text depth limit."""
    from .schema import canonical
    try:
        text = _format(value)
        if len(text) > AST_MAX_CHARS or canonical(parse_expression(text)) != canonical(value):
            return None
    except (NotRepresentable, ExpressionError, ValueError, TypeError, RecursionError):
        return None
    return text


def _literal(value):
    if value is None:
        return "null"
    if value is True:
        return "true"
    if value is False:
        return "false"
    if isinstance(value, int):
        return str(value)
    if isinstance(value, float):
        if not math.isfinite(value):
            raise NotRepresentable("non-finite number")
        text = repr(value)
        return text if any(c in text for c in ".eE") else text + ".0"
    if isinstance(value, str):
        return "'" + value.replace("\\", "\\\\").replace("'", "\\'") + "'"
    if isinstance(value, list):
        return "[" + ", ".join(_literal(item) for item in value) + "]"
    raise NotRepresentable("object constants have no compact form")


def _string_constant(value):
    return isinstance(value, dict) and set(value) == {"constant"} and isinstance(value["constant"], str) and value["constant"] != ""


def _field_name(value):
    if (isinstance(value, dict) and value.get("function") == "field_ref" and set(value) == {"function", "named_children"}
            and set(value["named_children"]) == {"field"} and _string_constant(value["named_children"]["field"])
            and _IDENT.fullmatch(value["named_children"]["field"]["constant"])):
        return value["named_children"]["field"]["constant"]
    return None


def _format(value):
    if not isinstance(value, dict):
        raise NotRepresentable("AST node must be an object")
    if set(value) == {"constant"}:
        return _literal(value["constant"])
    name = value.get("function")
    if not isinstance(name, str) or not _IDENT.fullmatch(name) or "constant" in value or set(value) - {"function", "children", "named_children"}:
        raise NotRepresentable("function node has no compact form")
    if name in HELPERS or name in ("true", "false", "null"):
        raise NotRepresentable(f"function name {name!r} is reserved in the compact form")
    children, named = value.get("children", []), value.get("named_children", {})
    if ("children" in value and not children) or ("named_children" in value and not named):
        raise NotRepresentable("empty children lists have no compact form")
    reference = _field_name(value)
    if reference is not None:
        return "$" + reference
    if name == "Aggregator":
        text = _format_aggregate(value)
        if text is not None:
            return text
    for key in named:
        if not _IDENT.fullmatch(key):
            raise NotRepresentable("named child key is not an identifier")
    parts = [_format(child) for child in children] + [f"{key}: {_format(child)}" for key, child in named.items()]
    return f"{name}({', '.join(parts)})"


def _format_aggregate(value):
    named = value.get("named_children", {})
    if "children" in value or set(named) != {"tableName", "fieldName", "aggregator", "filters"}:
        return None
    if not all(_string_constant(named[k]) for k in ("tableName", "fieldName", "aggregator")):
        return None
    filters = named["filters"]
    if not isinstance(filters, dict) or filters.get("function") != "List" or set(filters) - {"function", "children"}:
        return None
    if "children" in filters and not filters["children"]:
        return None
    table = named["tableName"]["constant"]
    items, rest = [], list(filters.get("children", []))
    while rest:
        if len(rest) >= 2 and _within(table, rest[0], rest[1]) is not None:
            items.append(_within(table, rest[0], rest[1]))
            rest = rest[2:]
            continue
        current = rest.pop(0)
        items.append(_where(table, current) or _format(current))
    head = ", ".join(_literal(named[k]["constant"]) for k in ("tableName", "fieldName", "aggregator"))
    return f"agg({', '.join([head, *items])})"


def _filter_parts(table, value):
    if not isinstance(value, dict) or value.get("function") != "Filter" or set(value) != {"function", "named_children"}:
        return None
    named = value["named_children"]
    if set(named) != {"tableName", "fieldName", "operator", "value"}:
        return None
    if not all(_string_constant(named[k]) for k in ("tableName", "fieldName", "operator")) or named["tableName"]["constant"] != table:
        return None
    return named["fieldName"]["constant"], named["operator"]["constant"], named["value"]


def _where(table, value):
    parts = _filter_parts(table, value)
    if parts is None:
        return None
    field_name, operator, operand = parts
    return f"where({_literal(field_name)}, {_literal(operator)}, {_format(operand)})"


def _within(table, first, second):
    lower, upper = _filter_parts(table, first), _filter_parts(table, second)
    if lower is None or upper is None or lower[1] != ">=" or upper[1] != "<=" or lower[0] != upper[0]:
        return None
    time_field, time_add = lower[0], lower[2]
    duration = time_add.get("named_children", {}).get("duration") if isinstance(time_add, dict) else None
    if not _string_constant(duration) or [first, second] != within_filters(table, time_field, duration["constant"]):
        return None
    return f"within({_literal(time_field)}, {_literal(duration['constant'])})"
