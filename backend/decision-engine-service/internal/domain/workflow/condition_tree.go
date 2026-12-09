package workflow

import (
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"strings"
)

// Null semantics of a condition tree (ConditionTree.NullSemantics, set on the
// root node only).
//
//   - NullSemanticsTwoValued (also the meaning of an absent value, which every
//     tree stored before null semantics existed has): a payload comparison on
//     a missing field does not match, but a field that is present with a JSON
//     null is an ordinary value, so neq(null field, "x") matches and
//     eq(null field, null) matches. exists/not_exists test key presence.
//   - NullSemanticsThreeValued (the default for trees newly authored through
//     the workflow and screening editors): a missing field and a null field
//     are both unknown, like v3 rule semantics. A comparison on unknown is
//     unknown, all/any follow Kleene logic, and only a true root matches (an
//     unknown root does not, like SQL WHERE). exists is true only for a
//     present, non-null value; not_exists is its negation and never unknown.
//     A literal null comparison value is rejected: use exists / not_exists.
//
// A stored tree is never re-interpreted: changing its semantics requires
// saving it with the new value.
const (
	NullSemanticsTwoValued   = "two_valued"
	NullSemanticsThreeValued = "three_valued"
)

// ConditionTree is the bounded, persisted workflow editor contract. Payload leaves
// read one field from the evaluated object; they never perform related-record reads.
type ConditionTree struct {
	Kind     string          `json:"kind"`
	Children []ConditionTree `json:"children,omitempty"`
	Outcomes []string        `json:"outcomes,omitempty"`
	Field    string          `json:"field,omitempty"`
	Operator string          `json:"operator,omitempty"`
	Value    json.RawMessage `json:"value,omitempty"`
	// NullSemantics is allowed on the root only; empty means two_valued.
	NullSemantics string `json:"null_semantics,omitempty"`
}

// ThreeValued reports whether the tree (its root) uses three-valued null
// semantics.
func (n ConditionTree) ThreeValued() bool { return n.NullSemantics == NullSemanticsThreeValued }

// WithNullSemantics returns a copy of the tree whose root carries semantics.
func (n ConditionTree) WithNullSemantics(semantics string) ConditionTree {
	n.NullSemantics = semantics
	return n
}

func (n ConditionTree) Validate() error {
	switch n.NullSemantics {
	case "", NullSemanticsTwoValued, NullSemanticsThreeValued:
	default:
		return fmt.Errorf("null_semantics must be %s or %s", NullSemanticsTwoValued, NullSemanticsThreeValued)
	}
	threeValued := n.ThreeValued()
	count := 0
	var visit func(ConditionTree, int) error
	visit = func(n ConditionTree, depth int) error {
		count++
		if count > 64 || depth > 4 {
			return fmt.Errorf("conditions allow at most 64 nodes and 4 levels")
		}
		if depth > 1 && n.NullSemantics != "" {
			return fmt.Errorf("null_semantics is allowed on the root condition only")
		}
		group := n.Kind == "all" || n.Kind == "any"
		if !group && len(n.Children) != 0 {
			return fmt.Errorf("only groups may have children")
		}
		if n.Kind != "outcome_in" && len(n.Outcomes) != 0 {
			return fmt.Errorf("unexpected outcomes")
		}
		if n.Kind != "payload" && (n.Field != "" || n.Operator != "" || len(n.Value) != 0) {
			return fmt.Errorf("unexpected payload parameters")
		}
		switch n.Kind {
		case "all", "any":
			if len(n.Children) == 0 {
				return fmt.Errorf("condition groups cannot be empty")
			}
			for _, child := range n.Children {
				if err := visit(child, depth+1); err != nil {
					return err
				}
			}
		case "always", "never":
		case "outcome_in":
			if len(n.Outcomes) == 0 || len(n.Outcomes) > 4 {
				return fmt.Errorf("select decision outcomes")
			}
			seen := map[string]bool{}
			for _, value := range n.Outcomes {
				if !slices.Contains([]string{"approve", "review", "block_and_review", "decline"}, value) || seen[value] {
					return fmt.Errorf("invalid or duplicate outcome")
				}
				seen[value] = true
			}
		case "payload":
			if strings.TrimSpace(n.Field) == "" || len(n.Field) > 200 {
				return fmt.Errorf("payload field is required (maximum 200 bytes)")
			}
			if n.Operator == "exists" || n.Operator == "not_exists" {
				if len(n.Value) != 0 {
					return fmt.Errorf("existence conditions do not accept a value")
				}
				return nil
			}
			if !slices.Contains([]string{"eq", "neq", "gt", "gte", "lt", "lte", "contains"}, n.Operator) {
				return fmt.Errorf("invalid payload operator")
			}
			var value any
			if len(n.Value) > 2000 || json.Unmarshal(n.Value, &value) != nil {
				return fmt.Errorf("invalid payload value")
			}
			if value == nil && threeValued {
				return fmt.Errorf("a null comparison value never matches under three_valued null semantics; use exists or not_exists")
			}
			switch value.(type) {
			case nil, bool, string, float64:
			default:
				return fmt.Errorf("payload value must be a scalar")
			}
			if slices.Contains([]string{"gt", "gte", "lt", "lte"}, n.Operator) {
				if _, ok := value.(float64); !ok {
					return fmt.Errorf("numeric comparison requires a number")
				}
			}
			if n.Operator == "contains" {
				if _, ok := value.(string); !ok {
					return fmt.Errorf("contains requires text")
				}
			}
		default:
			return fmt.Errorf("unknown condition kind %q", n.Kind)
		}
		return nil
	}
	return visit(n, 1)
}

// Matches requires a validated tree. Under two-valued semantics (the root's
// NullSemantics empty or two_valued) missing fields do not match comparisons,
// including 'not equal', and use not_exists to explicitly match missing
// fields. Under three-valued semantics see NullSemanticsThreeValued.
func (n ConditionTree) Matches(outcome string, fields map[string]any) bool {
	if n.ThreeValued() {
		return n.matchKleene(outcome, fields) == kleeneTrue
	}
	return n.matchTwoValued(outcome, fields)
}

type kleene int8

const (
	kleeneFalse kleene = iota
	kleeneTrue
	kleeneUnknown
)

func kleeneOf(b bool) kleene {
	if b {
		return kleeneTrue
	}
	return kleeneFalse
}

// matchKleene evaluates the tree under three-valued semantics.
func (n ConditionTree) matchKleene(outcome string, fields map[string]any) kleene {
	switch n.Kind {
	case "all", "any":
		// all: false wins, else unknown wins; any: true wins, else unknown.
		decisive, result := kleeneFalse, kleeneTrue
		if n.Kind == "any" {
			decisive, result = kleeneTrue, kleeneFalse
		}
		for _, child := range n.Children {
			switch child.matchKleene(outcome, fields) {
			case decisive:
				return decisive
			case kleeneUnknown:
				result = kleeneUnknown
			}
		}
		return result
	case "payload":
		value, exists := fields[n.Field]
		present := exists && value != nil
		switch n.Operator {
		case "exists":
			return kleeneOf(present)
		case "not_exists":
			return kleeneOf(!present)
		}
		if !present {
			return kleeneUnknown
		}
		return kleeneOf(n.matchTwoValued(outcome, fields))
	default:
		return kleeneOf(n.matchTwoValued(outcome, fields))
	}
}

func (n ConditionTree) matchTwoValued(outcome string, fields map[string]any) bool {
	switch n.Kind {
	case "always":
		return true
	case "never":
		return false
	case "all", "any":
		for _, child := range n.Children {
			matched := child.matchTwoValued(outcome, fields)
			if n.Kind == "all" && !matched {
				return false
			}
			if n.Kind == "any" && matched {
				return true
			}
		}
		return n.Kind == "all"
	case "outcome_in":
		return slices.Contains(n.Outcomes, outcome)
	case "payload":
		value, exists := fields[n.Field]
		if n.Operator == "exists" {
			return exists
		}
		if n.Operator == "not_exists" {
			return !exists
		}
		if !exists {
			return false
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return false
		}
		var left, right any
		decode := func(raw []byte, target *any) error {
			d := json.NewDecoder(strings.NewReader(string(raw)))
			d.UseNumber()
			return d.Decode(target)
		}
		if decode(raw, &left) != nil || decode(n.Value, &right) != nil {
			return false
		}
		comparison, comparable := 0, false
		if a, ok := left.(json.Number); ok {
			if b, ok := right.(json.Number); ok {
				x, xok := new(big.Rat).SetString(string(a))
				y, yok := new(big.Rat).SetString(string(b))
				if xok && yok {
					comparison, comparable = x.Cmp(y), true
				}
			}
		}
		equal := false
		switch a := left.(type) {
		case nil:
			equal = right == nil
		case bool:
			b, ok := right.(bool)
			equal = ok && a == b
		case string:
			b, ok := right.(string)
			equal = ok && a == b
		case json.Number:
			equal = comparable && comparison == 0
		}
		switch n.Operator {
		case "eq":
			return equal
		case "neq":
			return !equal
		case "gt":
			return comparable && comparison > 0
		case "gte":
			return comparable && comparison >= 0
		case "lt":
			return comparable && comparison < 0
		case "lte":
			return comparable && comparison <= 0
		case "contains":
			a, aok := left.(string)
			b, bok := right.(string)
			return aok && bok && strings.Contains(a, b)
		}
	}
	return false
}
