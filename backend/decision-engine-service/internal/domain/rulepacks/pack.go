// Package rulepacks holds the starter rule packs shipped with the decision
// engine: versioned, tenant-agnostic rule templates organised into packs.
//
// A template never names a tenant table or field. It declares semantic roles
// (amount, API key, source IP, event time...) and refers to them through
// placeholders; importing a pack binds every role to a field of one tenant
// table, fills in parameters and produces concrete rule formulas for the
// decision engine's own validators. The packs are JSON files embedded at build
// time (packs/*.json) and checked structurally by Load; every shipped
// template is also validated against a reference data model with the real
// rule validators in the service tests.
package rulepacks

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"math"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"

	asteval "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/runtime/ast_eval"
)

//go:embed packs/*.json
var packFiles embed.FS

// Structural limits. MaxRules and MaxDefinitions match the tenant setup
// proposal limits (adaptation.MaxSetupRules, MaxSetupDefinitions), because an
// import is reviewed and applied as a setup proposal.
const (
	MaxRules       = 25
	MaxDefinitions = 10
	MaxLists       = 10
	MaxRoles       = 24
	MaxParameters  = 16
	maxTextBytes   = 2000
	maxNameBytes   = 120
	maxFormulaSize = 32768
)

// Field types of the tenant data model a role can bind to.
var fieldTypes = map[string]bool{"string": true, "int": true, "float": true, "bool": true, "timestamp": true, "ip_address": true}

// Parameter types.
const (
	ParamNumber   = "number"
	ParamInteger  = "integer"
	ParamDuration = "duration"
	ParamText     = "text"
	ParamPattern  = "pattern"
)

// Definition kinds (the statistical reference kinds of the rule validators).
const (
	KindProfile      = asteval.StatisticalReferenceProfile
	KindSeenValueSet = asteval.StatisticalReferenceSeenValueSet
)

var (
	packIDPattern  = regexp.MustCompile(`^[a-z][a-z0-9-]{2,47}$`)
	localIDPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)
	prefixPattern  = regexp.MustCompile(`^[a-z][a-z0-9]{1,7}$`)
)

// Pack is one starter rule pack: the roles it binds, the statistical
// definitions and lists its rules read, and one scenario of rules.
type Pack struct {
	ID          string `json:"id"`
	Version     int    `json:"version"`
	Title       string `json:"title"`
	Summary     string `json:"summary"`
	Description string `json:"description"`
	// Prefix starts the names of the definitions and lists the pack creates
	// (for example "rpk" gives "rpk_key_source_ips").
	Prefix string `json:"prefix"`
	// TimeRole is the role of the event time used by recent-window filters.
	TimeRole    string       `json:"time_role"`
	Roles       []Role       `json:"roles"`
	Parameters  []Parameter  `json:"parameters"`
	Definitions []Definition `json:"definitions"`
	Lists       []List       `json:"lists"`
	Scenario    Scenario     `json:"scenario"`
	Rules       []Rule       `json:"rules"`
	Limitations []string     `json:"limitations"`
	roleIndex   map[string]int
}

// Role is a semantic slot a tenant field fills.
type Role struct {
	ID          string   `json:"id"`
	Label       string   `json:"label"`
	Description string   `json:"description"`
	Types       []string `json:"types"`
	// NameHints are lower-case field name fragments that suggest the role,
	// strongest first.
	NameHints []string `json:"name_hints"`
}

// Parameter is an adjustable constant of a pack or of one rule.
type Parameter struct {
	ID          string   `json:"id"`
	Label       string   `json:"label"`
	Description string   `json:"description"`
	Type        string   `json:"type"`
	Default     any      `json:"default"`
	Min         *float64 `json:"min,omitempty"`
	Max         *float64 `json:"max,omitempty"`
	MaxBytes    int      `json:"max_bytes,omitempty"`
}

// Definition is an entity profile or seen-value set (owned by ingestion) a
// rule reads. Name is the suffix after the pack prefix.
type Definition struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Name        string `json:"name"`
	Description string `json:"description"`
	EntityRole  string `json:"entity_role"`
	// ValueRole is the profiled numeric value or the remembered value. A
	// profile without ValueRole counts records (value = record lookup field).
	ValueRole       string `json:"value_role,omitempty"`
	SegmentRole     string `json:"segment_role,omitempty"`
	ValueWindowDays *int   `json:"value_window_days,omitempty"`
	MinSamples      *int   `json:"min_samples,omitempty"`
	CardinalityCap  *int   `json:"cardinality_cap,omitempty"`
	RetentionDays   *int   `json:"retention_days,omitempty"`
}

// List is a tenant custom list a rule reads. It is created empty; the tenant
// maintains its entries. Name is the suffix after the pack prefix.
type List struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

// Thresholds are the scenario's score bands.
type Thresholds struct {
	Review         int `json:"review"`
	BlockAndReview int `json:"block_and_review"`
	Decline        int `json:"decline"`
}

// Scenario describes the scenario an import creates as an unpublished draft.
type Scenario struct {
	Title       string     `json:"title"`
	Description string     `json:"description"`
	Thresholds  Thresholds `json:"thresholds"`
	// Trigger variants: the first whose roles are all bound is used.
	Trigger []Variant `json:"trigger"`
}

// Variant is one formula of a rule or trigger. Variants of one rule are
// ordered from the richest (most roles) to the simplest.
type Variant struct {
	Formula json.RawMessage `json:"formula"`
	Note    string          `json:"note,omitempty"`
	roles   []string
	params  []string
	defs    []string
	lists   []string
}

// Rule is one rule template.
type Rule struct {
	ID          string      `json:"id"`
	Name        string      `json:"name"`
	Description string      `json:"description"`
	Rationale   string      `json:"rationale"`
	Score       int         `json:"score"`
	Parameters  []Parameter `json:"parameters"`
	Variants    []Variant   `json:"variants"`
}

// Roles lists the roles the variant binds, sorted.
func (v Variant) Roles() []string { return append([]string(nil), v.roles...) }

// Definitions lists the definition IDs the variant reads, sorted. An empty
// result is non-nil so it serializes as a JSON array in rule-pack previews.
func (v Variant) Definitions() []string { return append([]string{}, v.defs...) }

// Lists lists the list IDs the variant reads, sorted, with the same empty
// result semantics as Definitions.
func (v Variant) Lists() []string { return append([]string{}, v.lists...) }

// Role returns the role with the given ID.
func (p *Pack) Role(id string) (Role, bool) {
	if i, ok := p.roleIndex[id]; ok {
		return p.Roles[i], true
	}
	return Role{}, false
}

// Definition returns the definition with the given ID.
func (p *Pack) Definition(id string) (Definition, bool) {
	for _, d := range p.Definitions {
		if d.ID == id {
			return d, true
		}
	}
	return Definition{}, false
}

// List returns the list with the given ID.
func (p *Pack) List(id string) (List, bool) {
	for _, l := range p.Lists {
		if l.ID == id {
			return l, true
		}
	}
	return List{}, false
}

// Rule returns the rule with the given ID.
func (p *Pack) Rule(id string) (Rule, bool) {
	for _, r := range p.Rules {
		if r.ID == id {
			return r, true
		}
	}
	return Rule{}, false
}

// DefinitionName is the tenant definition name a pack definition gets
// (before any collision suffix).
func (p *Pack) DefinitionName(d Definition) string { return p.Prefix + "_" + d.Name }

// ListName is the tenant custom list name a pack list gets.
func (p *Pack) ListName(l List) string { return p.Prefix + "_" + l.Name }

// Generator is the generator model recorded on proposals created from the
// pack, so the review UI can say which pack and version produced them.
func (p *Pack) Generator() string { return fmt.Sprintf("rule-pack:%s@%d", p.ID, p.Version) }

var (
	catalogueOnce sync.Once
	catalogue     []*Pack
	catalogueErr  error
)

// Catalogue returns the embedded packs ordered by ID. The error is non-nil
// when an embedded file is invalid, which the package tests prevent from
// shipping.
func Catalogue() ([]*Pack, error) {
	catalogueOnce.Do(func() {
		catalogue, catalogueErr = Load(packFiles)
	})
	return catalogue, catalogueErr
}

// Find returns the embedded pack with the given ID.
func Find(id string) (*Pack, bool, error) {
	packs, err := Catalogue()
	if err != nil {
		return nil, false, err
	}
	for _, p := range packs {
		if p.ID == id {
			return p, true, nil
		}
	}
	return nil, false, nil
}

// Load parses and checks every packs/*.json file of fsys.
func Load(fsys embed.FS) ([]*Pack, error) {
	names, err := fsys.ReadDir("packs")
	if err != nil {
		return nil, err
	}
	var out []*Pack
	seen := map[string]bool{}
	prefixes := map[string]bool{}
	for _, entry := range names {
		if entry.IsDir() || path.Ext(entry.Name()) != ".json" {
			continue
		}
		raw, err := fsys.ReadFile("packs/" + entry.Name())
		if err != nil {
			return nil, err
		}
		p, err := Parse(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", entry.Name(), err)
		}
		if seen[p.ID] {
			return nil, fmt.Errorf("%s: duplicate pack id %q", entry.Name(), p.ID)
		}
		if prefixes[p.Prefix] {
			return nil, fmt.Errorf("%s: duplicate prefix %q", entry.Name(), p.Prefix)
		}
		seen[p.ID], prefixes[p.Prefix] = true, true
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// Parse decodes one pack (unknown keys rejected) and checks it.
func Parse(raw []byte) (*Pack, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	decoder.UseNumber()
	var p Pack
	if err := decoder.Decode(&p); err != nil {
		return nil, err
	}
	if err := p.check(); err != nil {
		return nil, err
	}
	return &p, nil
}

func text(label, value string, required bool) error {
	if required && strings.TrimSpace(value) == "" {
		return fmt.Errorf("%s is required", label)
	}
	if len(value) > maxTextBytes {
		return fmt.Errorf("%s is longer than %d bytes", label, maxTextBytes)
	}
	return nil
}

func (p *Pack) check() error {
	if !packIDPattern.MatchString(p.ID) {
		return fmt.Errorf("pack id %q must match %s", p.ID, packIDPattern)
	}
	if p.Version < 1 {
		return fmt.Errorf("pack %s: version must be positive", p.ID)
	}
	if !prefixPattern.MatchString(p.Prefix) {
		return fmt.Errorf("pack %s: prefix must match %s", p.ID, prefixPattern)
	}
	for label, value := range map[string]string{"title": p.Title, "summary": p.Summary} {
		if err := text("pack "+label, value, true); err != nil {
			return err
		}
	}
	if len(p.Title) > maxNameBytes {
		return fmt.Errorf("pack title is longer than %d bytes", maxNameBytes)
	}
	if len(p.Roles) == 0 || len(p.Roles) > MaxRoles || len(p.Rules) == 0 || len(p.Rules) > MaxRules ||
		len(p.Definitions) > MaxDefinitions || len(p.Lists) > MaxLists || len(p.Parameters) > MaxParameters {
		return fmt.Errorf("pack %s exceeds its limits (roles 1-%d, rules 1-%d, definitions %d, lists %d, parameters %d)",
			p.ID, MaxRoles, MaxRules, MaxDefinitions, MaxLists, MaxParameters)
	}
	p.roleIndex = map[string]int{}
	for i, r := range p.Roles {
		if !localIDPattern.MatchString(r.ID) {
			return fmt.Errorf("role id %q must match %s", r.ID, localIDPattern)
		}
		if _, dup := p.roleIndex[r.ID]; dup {
			return fmt.Errorf("duplicate role %q", r.ID)
		}
		if err := text("role "+r.ID+" label", r.Label, true); err != nil {
			return err
		}
		if len(r.Types) == 0 {
			return fmt.Errorf("role %s declares no field types", r.ID)
		}
		for _, t := range r.Types {
			if !fieldTypes[t] {
				return fmt.Errorf("role %s: unknown field type %q", r.ID, t)
			}
		}
		for _, h := range r.NameHints {
			if h == "" || strings.ToLower(h) != h {
				return fmt.Errorf("role %s: name hints must be lower-case and non-empty", r.ID)
			}
		}
		p.roleIndex[r.ID] = i
	}
	time, ok := p.Role(p.TimeRole)
	if !ok || len(time.Types) != 1 || time.Types[0] != "timestamp" {
		return fmt.Errorf("pack %s: time_role must name a timestamp role", p.ID)
	}
	if err := checkParameters("pack", p.Parameters, nil); err != nil {
		return err
	}
	names := map[string]bool{}
	defIDs := map[string]bool{}
	for _, d := range p.Definitions {
		if !localIDPattern.MatchString(d.ID) || defIDs[d.ID] {
			return fmt.Errorf("definition id %q is invalid or duplicated", d.ID)
		}
		defIDs[d.ID] = true
		name := p.DefinitionName(d)
		if !localIDPattern.MatchString(d.Name) || len(name) > 56 || names[name] {
			return fmt.Errorf("definition %s: name %q is invalid or duplicated", d.ID, name)
		}
		names[name] = true
		if err := text("definition "+d.ID+" description", d.Description, true); err != nil {
			return err
		}
		if _, ok := p.Role(d.EntityRole); !ok {
			return fmt.Errorf("definition %s: unknown entity role %q", d.ID, d.EntityRole)
		}
		for _, r := range []string{d.ValueRole, d.SegmentRole} {
			if _, ok := p.Role(r); r != "" && !ok {
				return fmt.Errorf("definition %s: unknown role %q", d.ID, r)
			}
		}
		switch d.Kind {
		case KindProfile:
			if d.CardinalityCap != nil || d.RetentionDays != nil {
				return fmt.Errorf("profile %s: cardinality_cap and retention_days belong to seen-value sets", d.ID)
			}
			if !inRange(d.ValueWindowDays, 1, 90) || !inRange(d.MinSamples, 1, 100000) {
				return fmt.Errorf("profile %s: value_window_days 1-90, min_samples 1-100000", d.ID)
			}
		case KindSeenValueSet:
			if d.ValueRole == "" || d.SegmentRole != "" || d.ValueWindowDays != nil || d.MinSamples != nil {
				return fmt.Errorf("seen-value set %s needs value_role and takes only cardinality_cap and retention_days", d.ID)
			}
			if !inRange(d.CardinalityCap, 1, 100000) || !inRange(d.RetentionDays, 1, 1095) {
				return fmt.Errorf("seen-value set %s: cardinality_cap 1-100000, retention_days 1-1095", d.ID)
			}
		default:
			return fmt.Errorf("definition %s: kind must be %s or %s", d.ID, KindProfile, KindSeenValueSet)
		}
	}
	listIDs := map[string]bool{}
	for _, l := range p.Lists {
		if !localIDPattern.MatchString(l.ID) || listIDs[l.ID] || !localIDPattern.MatchString(l.Name) {
			return fmt.Errorf("list %q is invalid or duplicated", l.ID)
		}
		listIDs[l.ID] = true
		if err := text("list "+l.ID+" description", l.Description, true); err != nil {
			return err
		}
	}
	th := p.Scenario.Thresholds
	if err := text("scenario title", p.Scenario.Title, true); err != nil {
		return err
	}
	if th.Review < 0 || th.Review > th.BlockAndReview || th.BlockAndReview > th.Decline {
		return fmt.Errorf("pack %s: thresholds must satisfy 0 <= review <= block_and_review <= decline", p.ID)
	}
	scope := placeholderScope{pack: p, defs: defIDs, lists: listIDs}
	if len(p.Scenario.Trigger) == 0 {
		return fmt.Errorf("pack %s: the scenario needs at least one trigger variant", p.ID)
	}
	for i := range p.Scenario.Trigger {
		if err := scope.analyse(&p.Scenario.Trigger[i], nil); err != nil {
			return fmt.Errorf("trigger variant %d: %w", i+1, err)
		}
	}
	ruleIDs := map[string]bool{}
	ruleNames := map[string]bool{}
	for ri := range p.Rules {
		r := &p.Rules[ri]
		if !localIDPattern.MatchString(r.ID) || ruleIDs[r.ID] {
			return fmt.Errorf("rule id %q is invalid or duplicated", r.ID)
		}
		ruleIDs[r.ID] = true
		if strings.TrimSpace(r.Name) == "" || len(r.Name) > maxNameBytes || ruleNames[r.Name] {
			return fmt.Errorf("rule %s: name is empty, too long or duplicated", r.ID)
		}
		ruleNames[r.Name] = true
		for label, value := range map[string]string{"description": r.Description, "rationale": r.Rationale} {
			if err := text("rule "+r.ID+" "+label, value, true); err != nil {
				return err
			}
		}
		if r.Score < -1000 || r.Score > 1000 {
			return fmt.Errorf("rule %s: score must be between -1000 and 1000", r.ID)
		}
		if err := checkParameters("rule "+r.ID, r.Parameters, p.Parameters); err != nil {
			return err
		}
		if len(r.Variants) == 0 {
			return fmt.Errorf("rule %s has no variants", r.ID)
		}
		for vi := range r.Variants {
			if err := scope.analyse(&r.Variants[vi], r.Parameters); err != nil {
				return fmt.Errorf("rule %s variant %d: %w", r.ID, vi+1, err)
			}
		}
	}
	return nil
}

func inRange(v *int, lo, hi int) bool { return v == nil || (*v >= lo && *v <= hi) }

func checkParameters(owner string, params, shadowed []Parameter) error {
	ids := map[string]bool{}
	for _, s := range shadowed {
		ids[s.ID] = false
	}
	for i := range params {
		q := &params[i]
		if !localIDPattern.MatchString(q.ID) {
			return fmt.Errorf("%s: parameter id %q must match %s", owner, q.ID, localIDPattern)
		}
		if _, dup := ids[q.ID]; dup {
			return fmt.Errorf("%s: parameter %q is duplicated or shadows a pack parameter", owner, q.ID)
		}
		ids[q.ID] = true
		if err := text(owner+" parameter "+q.ID+" label", q.Label, true); err != nil {
			return err
		}
		value, err := q.Normalize(q.Default)
		if err != nil {
			return fmt.Errorf("%s: default of parameter %s: %w", owner, q.ID, err)
		}
		q.Default = value
	}
	return nil
}

// Normalize checks a parameter value and returns its canonical form
// (float64 for number, int64 for integer, string otherwise).
func (q Parameter) Normalize(value any) (any, error) {
	switch q.Type {
	case ParamNumber, ParamInteger:
		var f float64
		switch v := value.(type) {
		case json.Number:
			parsed, err := v.Float64()
			if err != nil {
				return nil, fmt.Errorf("must be a number")
			}
			f = parsed
		case float64:
			f = v
		case int:
			f = float64(v)
		case int64:
			f = float64(v)
		default:
			return nil, fmt.Errorf("must be a number")
		}
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("must be a finite number")
		}
		if q.Type == ParamInteger && (f != math.Trunc(f) || math.Abs(f) > 1e15) {
			return nil, fmt.Errorf("must be a whole number")
		}
		if (q.Min != nil && f < *q.Min) || (q.Max != nil && f > *q.Max) {
			return nil, fmt.Errorf("must be between %s and %s", bound(q.Min, "-inf"), bound(q.Max, "inf"))
		}
		if q.Type == ParamInteger {
			return int64(f), nil
		}
		return f, nil
	case ParamDuration:
		s, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("must be an ISO 8601 duration such as P30D or PT10M")
		}
		if _, err := asteval.ParseIsNovelLookback(s); err != nil {
			return nil, fmt.Errorf("must be a positive ISO 8601 duration of at most 1095 days: %v", err)
		}
		return strings.TrimSpace(s), nil
	case ParamText, ParamPattern:
		s, ok := value.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return nil, fmt.Errorf("must be a non-empty string")
		}
		limit := q.MaxBytes
		if limit <= 0 || limit > 1000 {
			limit = 1000
		}
		if len(s) > limit {
			return nil, fmt.Errorf("must be at most %d bytes", limit)
		}
		if q.Type == ParamPattern {
			if _, err := regexp.Compile(s); err != nil {
				return nil, fmt.Errorf("must be a valid RE2 regular expression")
			}
		}
		return s, nil
	}
	return nil, fmt.Errorf("unknown parameter type %q", q.Type)
}

func bound(v *float64, fallback string) string {
	if v == nil {
		return fallback
	}
	return fmt.Sprint(*v)
}
