"""The demo's is_novel lookback: how long it can be, and rolling it out to the live scenarios (pure, no I/O).

How ambiguity arises (ingestion, backend/ingestion-service/internal/domain/ingestion/seen_values.go):
a seen-value row's last_seen_at is only rewritten when a sighting is at least
SeenValueLastSeenThrottle (24 h) after the stored value. So the recorded last sighting k can be up to
24 h older than the real one. For the window [Te - lookback, Te), is_novel is null
(`last_seen_throttle_ambiguous`) whenever k lies in [Te - lookback - 24 h, Te - lookback): an
unrecorded sighting may or may not fall inside the window. A value used at least every G hours has
Te - k < 24 h + G, so a lookback of at least 24 h + G answers it definitely; with a 15-minute lookback
almost every repeat value is ambiguous.

What bounds the lookback: the window must start at or after the set's coverage_start_at (the set's
creation; otherwise null `incomplete_coverage`) and the lookback may not exceed retention_days. Coverage
only gets older, so a lookback no longer than the coverage's age when the scenario is published stays
valid for every later decision. The longest valid lookback therefore grows with the set's age, and
`demo.sh seed` recomputes it on every run.
"""

from __future__ import annotations

import copy
from dataclasses import dataclass
from datetime import datetime, timedelta
from typing import Any, Iterable

MIN_LOOKBACK = "15m"
LAST_SEEN_THROTTLE = timedelta(hours=24)


def longest_valid_lookback(coverage_starts: Iterable[datetime], retention_days: Iterable[int], now: datetime,
                           minimum: str = MIN_LOOKBACK) -> str:
    """The longest lookback every one of the sets can answer for any decision from `now` on: the age of
    the youngest set's coverage, capped by the smallest retention, rounded down to whole days from one
    day, else whole hours. Below one hour the fixed `minimum` is used (novelty answers null until the
    coverage is that old, as right after a fresh seed)."""
    starts, retentions = list(coverage_starts), list(retention_days)
    if not starts:
        return minimum
    age = now - max(starts)
    if retentions:
        age = min(age, timedelta(days=min(retentions)))
    if age >= timedelta(days=1):
        return f"{age.days * 24}h"
    hours = int(age.total_seconds() // 3600)
    return f"{hours}h" if hours >= 1 else minimum


def lookbacks(formula: Any) -> set[str]:
    """The lookback constants of every is_novel node in a formula."""
    found: set[str] = set()
    stack = [formula]
    while stack:
        node = stack.pop()
        if isinstance(node, dict):
            if node.get("function") == "is_novel":
                constant = ((node.get("named_children") or {}).get("lookback") or {}).get("constant")
                if isinstance(constant, str):
                    found.add(constant)
            stack.extend(v for v in node.values() if isinstance(v, (dict, list)))
        elif isinstance(node, list):
            stack.extend(node)
    return found


def with_lookback(formula: Any, lookback: str) -> Any:
    """A copy of the formula with every is_novel lookback constant set to `lookback`; nothing else changes."""
    out = copy.deepcopy(formula)
    stack = [out]
    while stack:
        node = stack.pop()
        if isinstance(node, dict):
            if node.get("function") == "is_novel":
                named = node.get("named_children") or {}
                if isinstance(named.get("lookback"), dict) and "constant" in named["lookback"]:
                    named["lookback"]["constant"] = lookback
            stack.extend(v for v in node.values() if isinstance(v, (dict, list)))
        elif isinstance(node, list):
            stack.extend(node)
    return out


def with_described_lookback(description: str, old: Iterable[str], new: str) -> str:
    """The demo's rule descriptions name the lookback ("in the last 15m", "(lookback 15m)"); keep them true."""
    for value in old:
        description = (description.replace(f"in the last {value}", f"in the last {new}")
                       .replace(f"(lookback {value})", f"(lookback {new})"))
    return description


@dataclass(frozen=True)
class RuleChange:
    rule: dict[str, Any]
    formula: Any
    description: str


def plan_lookback_rollout(rules: list[dict[str, Any]], lookback: str) -> list[RuleChange]:
    """The rule updates that bring every is_novel lookback to `lookback`. Empty when they all already
    have it (re-running seed then changes nothing)."""
    changes = []
    for rule in rules:
        current = lookbacks(rule.get("formula"))
        if not current or current == {lookback}:
            continue
        changes.append(RuleChange(rule, with_lookback(rule["formula"], lookback),
                                  with_described_lookback(rule.get("description", ""), current, lookback)))
    return changes


def same_rules_except_lookback(draft: list[dict[str, Any]], live: list[dict[str, Any]], lookback: str) -> bool:
    """True when a draft holds exactly the live rules with the lookback already set to `lookback` (a draft
    left by an interrupted rollout, safe to resume)."""
    def key(rule: dict[str, Any]) -> tuple[Any, ...]:
        return (rule.get("stable_rule_id"), rule.get("name"), rule.get("score_modifier"), rule.get("rule_group"),
                rule.get("display_order"))

    if len(draft) != len(live):
        return False
    by_key = {key(r): r for r in draft}
    for rule in live:
        other = by_key.get(key(rule))
        if other is None or other.get("formula") != with_lookback(rule.get("formula"), lookback):
            return False
    return True
