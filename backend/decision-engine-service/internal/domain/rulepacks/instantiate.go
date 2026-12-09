package rulepacks

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// Selection is what a person chooses when importing a pack. Empty
// ObjectType and nil Roles ask for suggestions; nil Rules selects every
// available rule with its defaults.
type Selection struct {
	ObjectType string                     `json:"object_type,omitempty"`
	Roles      map[string]string          `json:"roles,omitempty"`
	Parameters map[string]json.RawMessage `json:"parameters,omitempty"`
	Rules      []RuleChoice               `json:"rules,omitempty"`
	Thresholds *Thresholds                `json:"thresholds,omitempty"`
}

// RuleChoice selects one rule, optionally with another score or parameters.
type RuleChoice struct {
	ID         string                     `json:"id"`
	Score      *int                       `json:"score,omitempty"`
	Parameters map[string]json.RawMessage `json:"parameters,omitempty"`
}

// Problem is one input error, addressed by a dotted path such as
// "roles.amount" or "rules.new_ip.parameters.lookback".
type Problem struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

// InputError lists every problem of a selection.
type InputError struct{ Problems []Problem }

func (e *InputError) Error() string {
	parts := make([]string, 0, len(e.Problems))
	for _, p := range e.Problems {
		parts = append(parts, p.Path+": "+p.Message)
	}
	return "invalid rule pack selection: " + strings.Join(parts, "; ")
}

// TableSuggestion ranks a table of the tenant model for a pack.
type TableSuggestion struct {
	Name        string `json:"name"`
	BoundRoles  int    `json:"bound_roles"`
	ActiveRules int    `json:"available_rules"`
}

// FieldCandidate is one field that can fill a role.
type FieldCandidate struct {
	Field string `json:"field"`
	Type  string `json:"type"`
	Score int    `json:"score"`
}

// RoleView is a role with its binding and candidates on the chosen table.
type RoleView struct {
	Role
	Field      string           `json:"field"`
	FieldType  string           `json:"field_type,omitempty"`
	Suggested  string           `json:"suggested"`
	Candidates []FieldCandidate `json:"candidates"`
	UsedBy     int              `json:"used_by_rules"`
}

// Resolution is how a pack definition is satisfied for the tenant.
type Resolution struct {
	Name   string `json:"name"`
	Source string `json:"source"` // proposed | existing
	Status string `json:"status,omitempty"`
}

// Resolver resolves the tenant name of a planned definition: an existing
// definition with the same structure is reused; a free name is proposed.
type Resolver func(PlannedDefinition) (Resolution, error)

// PlannedDefinition is a pack definition bound to tenant fields.
type PlannedDefinition struct {
	ID              string  `json:"id"`
	Kind            string  `json:"kind"`
	Name            string  `json:"name"`
	BaseName        string  `json:"-"`
	Description     string  `json:"description"`
	TableName       string  `json:"table_name"`
	EntityField     string  `json:"entity_field"`
	TimeField       *string `json:"time_field"`
	ValueField      string  `json:"value_field"`
	ValueType       string  `json:"value_type"`
	SegmentField    *string `json:"segment_field"`
	ValueWindowDays *int    `json:"value_window_days"`
	MinSamples      *int    `json:"min_samples"`
	CardinalityCap  *int    `json:"cardinality_cap"`
	RetentionDays   *int    `json:"retention_days"`
	Source          string  `json:"source"`
	Status          string  `json:"status,omitempty"`
}

// PlannedList is a custom list a selected rule reads.
type PlannedList struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

// PlannedRule is one rule of the pack with its availability for the binding.
type PlannedRule struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Rationale   string          `json:"rationale"`
	Score       int             `json:"score"`
	Parameters  map[string]any  `json:"parameters"`
	ParamSpecs  []Parameter     `json:"parameter_specs"`
	Available   bool            `json:"available"`
	Reason      string          `json:"unavailable_reason,omitempty"`
	MissingRole []string        `json:"missing_roles,omitempty"`
	Selected    bool            `json:"selected"`
	VariantNote string          `json:"variant_note,omitempty"`
	Formula     json.RawMessage `json:"formula,omitempty"`
	Definitions []string        `json:"definitions"`
	Lists       []string        `json:"lists"`
}

// Plan is a pack bound to one tenant table.
type Plan struct {
	PackID      string              `json:"pack_id"`
	PackVersion int                 `json:"pack_version"`
	ObjectType  string              `json:"object_type"`
	Roles       []RoleView          `json:"roles"`
	Parameters  map[string]any      `json:"parameters"`
	Thresholds  Thresholds          `json:"thresholds"`
	Trigger     json.RawMessage     `json:"trigger_formula"`
	TriggerNote string              `json:"trigger_note,omitempty"`
	Definitions []PlannedDefinition `json:"definitions"`
	Lists       []PlannedList       `json:"lists"`
	Rules       []PlannedRule       `json:"rules"`
}

// SelectedRules returns the selected, available rules in pack order.
func (p Plan) SelectedRules() []PlannedRule {
	var out []PlannedRule
	for _, r := range p.Rules {
		if r.Selected && r.Available {
			out = append(out, r)
		}
	}
	return out
}

func compatible(role Role, fieldType string) bool {
	for _, t := range role.Types {
		if t == fieldType {
			return true
		}
	}
	return false
}

func activeFields(model ports.TenantModel, table ports.TenantModelTable) map[string]ports.TenantModelField {
	managed := map[string]bool{}
	for _, f := range model.ManagedSystemFields {
		managed[f] = true
	}
	out := map[string]ports.TenantModelField{}
	for name, f := range table.Fields {
		if f.Archived || managed[name] || name == model.RecordLookupField {
			continue
		}
		out[name] = f
	}
	return out
}

// candidates ranks the fields of a table that can fill a role: name hints
// first (an exact match outranks a contained fragment), then the order of
// the role's preferred types.
func (p *Pack) candidates(role Role, fields map[string]ports.TenantModelField) []FieldCandidate {
	var out []FieldCandidate
	for name, f := range fields {
		if !compatible(role, f.Type) {
			continue
		}
		score := 0
		lower := strings.ToLower(name)
		for i, hint := range role.NameHints {
			weight := len(role.NameHints) - i
			switch {
			case lower == hint:
				score = max(score, 100+weight)
			case strings.Contains(lower, hint):
				score = max(score, 50+weight)
			}
		}
		for i, t := range role.Types {
			if t == f.Type {
				score += len(role.Types) - i
			}
		}
		out = append(out, FieldCandidate{Field: name, Type: f.Type, Score: score})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].Field < out[j].Field
	})
	return out
}

// SuggestRoles proposes a field for every role whose name hints match a
// compatible field of the table. Each field fills at most one role; the
// strongest matches are assigned first. Roles without a name match stay
// unbound: a type alone is not evidence of meaning.
func (p *Pack) SuggestRoles(model ports.TenantModel, tableName string) map[string]string {
	table, ok := model.Tables[tableName]
	out := map[string]string{}
	if !ok || table.Archived {
		return out
	}
	fields := activeFields(model, table)
	type option struct {
		role, field string
		score       int
	}
	var options []option
	for _, role := range p.Roles {
		for _, c := range p.candidates(role, fields) {
			if c.Score >= 50 {
				options = append(options, option{role.ID, c.Field, c.Score})
			}
		}
	}
	sort.SliceStable(options, func(i, j int) bool {
		if options[i].score != options[j].score {
			return options[i].score > options[j].score
		}
		if options[i].role != options[j].role {
			return p.roleIndex[options[i].role] < p.roleIndex[options[j].role]
		}
		return options[i].field < options[j].field
	})
	used := map[string]bool{}
	for _, o := range options {
		if _, done := out[o.role]; done || used[o.field] {
			continue
		}
		out[o.role] = o.field
		used[o.field] = true
	}
	return out
}

// SuggestTables ranks the active tables by the rules the pack could offer
// with suggested roles, then by bound roles.
func (p *Pack) SuggestTables(model ports.TenantModel) []TableSuggestion {
	var out []TableSuggestion
	for name, table := range model.Tables {
		if table.Archived {
			continue
		}
		roles := p.SuggestRoles(model, name)
		rules := 0
		for _, r := range p.Rules {
			if _, ok := p.variantFor(r.Variants, roles); ok {
				rules++
			}
		}
		out = append(out, TableSuggestion{Name: name, BoundRoles: len(roles), ActiveRules: rules})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ActiveRules != out[j].ActiveRules {
			return out[i].ActiveRules > out[j].ActiveRules
		}
		if out[i].BoundRoles != out[j].BoundRoles {
			return out[i].BoundRoles > out[j].BoundRoles
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// variantFor returns the first variant whose roles are all bound.
func (p *Pack) variantFor(variants []Variant, roles map[string]string) (Variant, bool) {
	for _, v := range variants {
		ok := true
		for _, r := range v.roles {
			if roles[r] == "" {
				ok = false
				break
			}
		}
		if ok {
			return v, true
		}
	}
	return Variant{}, false
}

// missingRoles lists the unbound roles of the simplest variant (the one that
// needs the least), which is what the person must bind to enable the rule.
func (p *Pack) missingRoles(variants []Variant, roles map[string]string) []string {
	var best []string
	for i, v := range variants {
		var missing []string
		for _, r := range v.roles {
			if roles[r] == "" {
				missing = append(missing, r)
			}
		}
		if i == 0 || len(missing) < len(best) {
			best = missing
		}
	}
	return best
}

func decodeParam(q Parameter, raw json.RawMessage) (any, error) {
	var v any
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	if err := decoder.Decode(&v); err != nil {
		return nil, fmt.Errorf("is not valid JSON")
	}
	return q.Normalize(v)
}

// Instantiate binds the pack to a table. It reports every input problem at
// once; rules whose roles are not bound are returned unavailable with the
// reason rather than dropped. resolve names the definitions of the selected
// rules.
func (p *Pack) Instantiate(model ports.TenantModel, sel Selection, resolve Resolver) (Plan, error) {
	plan := Plan{PackID: p.ID, PackVersion: p.Version, ObjectType: sel.ObjectType, Parameters: map[string]any{}}
	var problems []Problem
	add := func(path, format string, args ...any) {
		problems = append(problems, Problem{Path: path, Message: fmt.Sprintf(format, args...)})
	}
	table, ok := model.Tables[sel.ObjectType]
	if !ok || table.Archived {
		add("object_type", "table %q is not an active table of the tenant data model", sel.ObjectType)
		return plan, &InputError{problems}
	}
	fields := activeFields(model, table)
	bound := map[string]string{}
	for roleID, field := range sel.Roles {
		role, ok := p.Role(roleID)
		if !ok {
			add("roles."+roleID, "is not a role of this pack")
			continue
		}
		if field == "" {
			continue
		}
		f, ok := fields[field]
		if !ok {
			add("roles."+roleID, "field %q is not an active field of %s", field, sel.ObjectType)
			continue
		}
		if !compatible(role, f.Type) {
			add("roles."+roleID, "field %q has type %s; %s needs %s", field, f.Type, role.Label, strings.Join(role.Types, " or "))
			continue
		}
		bound[roleID] = field
	}
	seenFields := map[string]string{}
	for _, role := range p.Roles {
		if f := bound[role.ID]; f != "" {
			if other, dup := seenFields[f]; dup {
				add("roles."+role.ID, "field %q already fills %s; bind each field to one role", f, other)
			}
			seenFields[f] = role.ID
		}
	}
	suggested := p.SuggestRoles(model, sel.ObjectType)
	for _, q := range p.Parameters {
		value := q.Default
		if raw, ok := sel.Parameters[q.ID]; ok {
			v, err := decodeParam(q, raw)
			if err != nil {
				add("parameters."+q.ID, "%v", err)
				continue
			}
			value = v
		}
		plan.Parameters[q.ID] = value
	}
	for id := range sel.Parameters {
		if !containsParam(p.Parameters, id) {
			add("parameters."+id, "is not a parameter of this pack")
		}
	}
	plan.Thresholds = p.Scenario.Thresholds
	if sel.Thresholds != nil {
		th := *sel.Thresholds
		if th.Review < 0 || th.Review > th.BlockAndReview || th.BlockAndReview > th.Decline {
			add("thresholds", "must satisfy 0 <= review <= block_and_review <= decline")
		}
		plan.Thresholds = th
	}
	choices := map[string]RuleChoice{}
	for _, c := range sel.Rules {
		if _, ok := p.Rule(c.ID); !ok {
			add("rules."+c.ID, "is not a rule of this pack")
			continue
		}
		if _, dup := choices[c.ID]; dup {
			add("rules."+c.ID, "is selected twice")
		}
		choices[c.ID] = c
	}
	usedBy := map[string]int{}
	neededDefs := map[string]bool{}
	neededLists := map[string]bool{}
	for _, r := range p.Rules {
		pr := PlannedRule{ID: r.ID, Name: r.Name, Description: r.Description, Rationale: r.Rationale, Score: r.Score,
			Parameters: map[string]any{}, ParamSpecs: r.Parameters, Definitions: []string{}, Lists: []string{}}
		choice, chosen := choices[r.ID]
		pr.Selected = sel.Rules == nil || chosen
		if chosen && choice.Score != nil {
			if *choice.Score < -1000 || *choice.Score > 1000 {
				add("rules."+r.ID+".score", "must be between -1000 and 1000")
			} else {
				pr.Score = *choice.Score
			}
		}
		for _, q := range r.Parameters {
			value := q.Default
			if raw, ok := choice.Parameters[q.ID]; ok {
				v, err := decodeParam(q, raw)
				if err != nil {
					add("rules."+r.ID+".parameters."+q.ID, "%v", err)
					continue
				}
				value = v
			}
			pr.Parameters[q.ID] = value
		}
		for id := range choice.Parameters {
			if !containsParam(r.Parameters, id) {
				add("rules."+r.ID+".parameters."+id, "is not a parameter of this rule")
			}
		}
		for _, v := range r.Variants {
			for _, role := range v.roles {
				usedBy[role]++
			}
		}
		variant, ok := p.variantFor(r.Variants, bound)
		if !ok {
			pr.MissingRole = p.missingRoles(r.Variants, bound)
			labels := make([]string, 0, len(pr.MissingRole))
			for _, id := range pr.MissingRole {
				role, _ := p.Role(id)
				labels = append(labels, role.Label)
			}
			pr.Reason = "Needs a field for: " + strings.Join(labels, ", ") + "."
			plan.Rules = append(plan.Rules, pr)
			continue
		}
		pr.Available, pr.VariantNote = true, variant.Note
		pr.Definitions, pr.Lists = variant.Definitions(), variant.Lists()
		if pr.Selected {
			for _, d := range variant.defs {
				neededDefs[d] = true
			}
			for _, l := range variant.lists {
				neededLists[l] = true
			}
		}
		plan.Rules = append(plan.Rules, pr)
	}
	for _, role := range p.Roles {
		view := RoleView{Role: role, Field: bound[role.ID], Suggested: suggested[role.ID], Candidates: p.candidates(role, fields), UsedBy: usedBy[role.ID]}
		if view.Candidates == nil {
			view.Candidates = []FieldCandidate{}
		}
		if f, ok := fields[view.Field]; ok {
			view.FieldType = f.Type
		}
		plan.Roles = append(plan.Roles, view)
	}
	if len(problems) > 0 {
		return plan, &InputError{problems}
	}
	recordID := model.RecordLookupField
	if recordID == "" {
		recordID = "object_id"
	}
	b := binding{table: sel.ObjectType, recordID: recordID, fields: bound, params: map[string]any{}, defs: map[string]string{}, lists: map[string]string{}, timeRole: p.TimeRole}
	for _, d := range p.Definitions {
		if !neededDefs[d.ID] {
			continue
		}
		planned := p.planDefinition(d, sel.ObjectType, bound, fields, recordID)
		if resolve != nil {
			res, err := resolve(planned)
			if err != nil {
				return plan, err
			}
			planned.Name, planned.Source, planned.Status = res.Name, res.Source, res.Status
		}
		b.defs[d.ID] = planned.Name
		plan.Definitions = append(plan.Definitions, planned)
	}
	for _, l := range p.Lists {
		if neededLists[l.ID] {
			b.lists[l.ID] = p.ListName(l)
			plan.Lists = append(plan.Lists, PlannedList{ID: l.ID, Name: p.ListName(l), Description: l.Description})
		}
	}
	for k, v := range plan.Parameters {
		b.params[k] = v
	}
	trigger, _ := p.variantFor(p.Scenario.Trigger, bound)
	if len(trigger.Formula) == 0 {
		return plan, &InputError{[]Problem{{Path: "roles", Message: "no trigger variant of this pack can be built from the bound roles"}}}
	}
	var err error
	if plan.Trigger, err = b.expand(trigger.Formula); err != nil {
		return plan, err
	}
	plan.TriggerNote = trigger.Note
	for i, pr := range plan.Rules {
		if !pr.Available {
			continue
		}
		r, _ := p.Rule(pr.ID)
		variant, _ := p.variantFor(r.Variants, bound)
		rb := b
		rb.params = map[string]any{}
		for k, v := range plan.Parameters {
			rb.params[k] = v
		}
		for k, v := range pr.Parameters {
			rb.params[k] = v
		}
		if plan.Rules[i].Formula, err = rb.expand(variant.Formula); err != nil {
			return plan, err
		}
	}
	return plan, nil
}

func containsParam(params []Parameter, id string) bool {
	for _, q := range params {
		if q.ID == id {
			return true
		}
	}
	return false
}

func (p *Pack) planDefinition(d Definition, table string, bound map[string]string, fields map[string]ports.TenantModelField, recordID string) PlannedDefinition {
	name := p.DefinitionName(d)
	out := PlannedDefinition{ID: d.ID, Kind: d.Kind, Name: name, BaseName: name, Description: d.Description, TableName: table,
		EntityField: bound[d.EntityRole], ValueWindowDays: d.ValueWindowDays, MinSamples: d.MinSamples,
		CardinalityCap: d.CardinalityCap, RetentionDays: d.RetentionDays, Source: "proposed"}
	if d.ValueRole != "" {
		out.ValueField = bound[d.ValueRole]
		out.ValueType = fields[out.ValueField].Type
	} else {
		out.ValueField, out.ValueType = recordID, "lookup_count"
	}
	if d.Kind == KindProfile {
		t := bound[p.TimeRole]
		out.TimeField = &t
		if d.SegmentRole != "" && bound[d.SegmentRole] != "" {
			s := bound[d.SegmentRole]
			out.SegmentField = &s
		}
	}
	return out
}
