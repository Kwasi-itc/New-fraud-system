package rulepacks

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Template placeholders. A JSON object whose only key is one of these is
// replaced when a pack is instantiated; every other value is copied as is.
//
//	{"$role": "amount"}          the bound field, as {"function":"field_ref",...}
//	{"$field": "amount"}         the bound field name, as {"constant": "<field>"}
//	{"$table": true}             the bound table name, as a constant
//	{"$record_id": true}         the record lookup field name, as a constant
//	{"$param": "threshold"}      a rule or pack parameter value, as a constant
//	{"$definition": "key_ips"}   the tenant name of a pack definition, as a constant
//	{"$list": "revoked_keys"}    the tenant name of a pack list, as a constant
//
// Inside an array two more forms expand into two Aggregator filters on the
// pack's time role (the bounds keep a replayed decision from counting later
// records):
//
//	{"$recent": "window"}                    time >= t - window AND time <= t
//	{"$between": {"from": "a", "to": "b"}}   time >= t - a AND time < t - b
const (
	phRole       = "$role"
	phField      = "$field"
	phTable      = "$table"
	phRecordID   = "$record_id"
	phParam      = "$param"
	phDefinition = "$definition"
	phList       = "$list"
	phRecent     = "$recent"
	phBetween    = "$between"
)

type placeholderScope struct {
	pack  *Pack
	defs  map[string]bool
	lists map[string]bool
}

type usage struct {
	roles, params, defs, lists map[string]bool
}

func (u usage) sorted(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func decodeTemplate(raw json.RawMessage) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var v any
	if err := decoder.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// analyse checks a variant's placeholders against the pack and records which
// roles, parameters, definitions and lists it uses.
func (s placeholderScope) analyse(v *Variant, ruleParams []Parameter) error {
	if len(v.Formula) == 0 || len(v.Formula) > maxFormulaSize {
		return fmt.Errorf("formula is empty or larger than %d bytes", maxFormulaSize)
	}
	tree, err := decodeTemplate(v.Formula)
	if err != nil {
		return fmt.Errorf("formula is not JSON: %w", err)
	}
	u := usage{roles: map[string]bool{}, params: map[string]bool{}, defs: map[string]bool{}, lists: map[string]bool{}}
	known := map[string]bool{}
	for _, q := range s.pack.Parameters {
		known[q.ID] = true
	}
	for _, q := range ruleParams {
		known[q.ID] = true
	}
	if err := s.walk(tree, u, known); err != nil {
		return err
	}
	for d := range u.defs {
		def, _ := s.pack.Definition(d)
		// The segment role is optional: without it the profile has no peer group.
		for _, r := range []string{def.EntityRole, def.ValueRole} {
			if r != "" {
				u.roles[r] = true
			}
		}
		if def.Kind == KindProfile {
			u.roles[s.pack.TimeRole] = true
		}
	}
	v.roles, v.params, v.defs, v.lists = u.sorted(u.roles), u.sorted(u.params), u.sorted(u.defs), u.sorted(u.lists)
	return nil
}

func (s placeholderScope) walk(node any, u usage, known map[string]bool) error {
	switch n := node.(type) {
	case []any:
		for _, item := range n {
			if obj, ok := item.(map[string]any); ok && len(obj) == 1 {
				if p, ok := obj[phRecent].(string); ok {
					if !known[p] {
						return fmt.Errorf("%s names unknown parameter %q", phRecent, p)
					}
					u.params[p], u.roles[s.pack.TimeRole] = true, true
					continue
				}
				if b, ok := obj[phBetween].(map[string]any); ok {
					from, _ := b["from"].(string)
					to, _ := b["to"].(string)
					if len(b) != 2 || !known[from] || !known[to] {
						return fmt.Errorf("%s needs known from and to parameters", phBetween)
					}
					u.params[from], u.params[to], u.roles[s.pack.TimeRole] = true, true, true
					continue
				}
			}
			if err := s.walk(item, u, known); err != nil {
				return err
			}
		}
	case map[string]any:
		for key, value := range n {
			if !strings.HasPrefix(key, "$") {
				if err := s.walk(value, u, known); err != nil {
					return err
				}
				continue
			}
			if len(n) != 1 {
				return fmt.Errorf("placeholder %s must be the only key of its object", key)
			}
			name, _ := value.(string)
			switch key {
			case phRole, phField:
				if _, ok := s.pack.Role(name); !ok {
					return fmt.Errorf("%s names unknown role %q", key, name)
				}
				u.roles[name] = true
			case phParam:
				if !known[name] {
					return fmt.Errorf("%s names unknown parameter %q", key, name)
				}
				u.params[name] = true
			case phDefinition:
				if !s.defs[name] {
					return fmt.Errorf("%s names unknown definition %q", key, name)
				}
				u.defs[name] = true
			case phList:
				if !s.lists[name] {
					return fmt.Errorf("%s names unknown list %q", key, name)
				}
				u.lists[name] = true
			case phTable, phRecordID:
				if value != true {
					return fmt.Errorf("%s takes the value true", key)
				}
			default:
				return fmt.Errorf("unknown placeholder %s", key)
			}
		}
	}
	return nil
}

// binding is everything an expansion substitutes.
type binding struct {
	table    string
	recordID string
	fields   map[string]string // role -> field
	params   map[string]any
	defs     map[string]string // definition id -> tenant name
	lists    map[string]string // list id -> tenant name
	timeRole string
}

func constant(v any) map[string]any { return map[string]any{"constant": v} }

func fieldRef(field string) map[string]any {
	return map[string]any{"function": "field_ref", "named_children": map[string]any{"field": constant(field)}}
}

func (b binding) filter(field, operator string, value any) map[string]any {
	return map[string]any{"function": "Filter", "named_children": map[string]any{
		"tableName": constant(b.table), "fieldName": constant(field), "operator": constant(operator), "value": value}}
}

func (b binding) shifted(field, duration string) map[string]any {
	return map[string]any{"function": "TimeAdd", "named_children": map[string]any{
		"timestampField": fieldRef(field), "duration": constant(duration), "sign": constant("-")}}
}

// expand returns the concrete formula of a variant. Every placeholder was
// checked by analyse and every role it uses is bound by the caller.
func (b binding) expand(raw json.RawMessage) (json.RawMessage, error) {
	tree, err := decodeTemplate(raw)
	if err != nil {
		return nil, err
	}
	out, err := b.node(tree)
	if err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

func (b binding) node(node any) (any, error) {
	switch n := node.(type) {
	case []any:
		out := make([]any, 0, len(n))
		for _, item := range n {
			if obj, ok := item.(map[string]any); ok && len(obj) == 1 {
				timeField := b.fields[b.timeRole]
				if p, ok := obj[phRecent].(string); ok {
					d := fmt.Sprint(b.params[p])
					out = append(out, b.filter(timeField, ">=", b.shifted(timeField, d)), b.filter(timeField, "<=", fieldRef(timeField)))
					continue
				}
				if between, ok := obj[phBetween].(map[string]any); ok {
					from, to := fmt.Sprint(b.params[between["from"].(string)]), fmt.Sprint(b.params[between["to"].(string)])
					out = append(out, b.filter(timeField, ">=", b.shifted(timeField, from)), b.filter(timeField, "<", b.shifted(timeField, to)))
					continue
				}
			}
			v, err := b.node(item)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	case map[string]any:
		if len(n) == 1 {
			for key, value := range n {
				name, _ := value.(string)
				switch key {
				case phRole:
					return fieldRef(b.fields[name]), nil
				case phField:
					return constant(b.fields[name]), nil
				case phTable:
					return constant(b.table), nil
				case phRecordID:
					return constant(b.recordID), nil
				case phParam:
					return constant(b.params[name]), nil
				case phDefinition:
					return constant(b.defs[name]), nil
				case phList:
					return constant(b.lists[name]), nil
				}
			}
		}
		out := make(map[string]any, len(n))
		for key, value := range n {
			v, err := b.node(value)
			if err != nil {
				return nil, err
			}
			out[key] = v
		}
		return out, nil
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i, nil
		}
		return n.Float64()
	default:
		return n, nil
	}
}
