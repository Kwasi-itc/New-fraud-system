package adaptation

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// KindTenantSetup is the proposal kind of a tenant setup suggestion. Its
// content holds statistical definitions, an anomaly feature set and a starter
// scenario, each reviewed item by item and applied by section through the
// owning services. Nothing is published, bound to an alias or trained.
const KindTenantSetup = "tenant_setup"

// Setup item sections.
const (
	SectionDefinition = "definition"
	SectionFeatureSet = "feature_set"
	SectionFeature    = "feature"
	SectionScenario   = "scenario"
	SectionRule       = "rule"
)

// Setup item states. "pending" is never stored: it is the absence of a row.
const (
	ItemPending  = "pending"
	ItemAccepted = "accepted"
	ItemRejected = "rejected"
	ItemApplied  = "applied"
)

// Apply sections.
const (
	ApplyDefinitions = "definitions"
	ApplyFeatureSet  = "feature_set"
	ApplyScenario    = "scenario"
)

var itemIDPattern = regexp.MustCompile(`^[a-z0-9_-]{1,64}$`)

// ValidItemID reports whether id is a well-formed setup item identifier.
func ValidItemID(id string) bool { return itemIDPattern.MatchString(id) }

// SetupDependency is a statistical definition a feature, rule or trigger
// reads. Source "existing" names a definition that existed when the
// suggestion was generated; "proposed" names a definition item (ItemID) of
// the same suggestion.
type SetupDependency struct {
	Kind   string  `json:"kind"`
	Name   string  `json:"name"`
	Source string  `json:"source"`
	ItemID *string `json:"item_id"`
}

type SetupDefinition struct {
	ItemID          string  `json:"item_id"`
	Kind            string  `json:"kind"`
	Name            string  `json:"name"`
	TableName       string  `json:"table_name"`
	EntityField     string  `json:"entity_field"`
	TimeField       *string `json:"time_field"`
	ValueField      string  `json:"value_field"`
	PartitionField  *string `json:"partition_field"`
	SegmentField    *string `json:"segment_field"`
	ValueWindowDays *int    `json:"value_window_days"`
	MinSamples      *int    `json:"min_samples"`
	CardinalityCap  *int    `json:"cardinality_cap"`
	RetentionDays   *int    `json:"retention_days"`
	Reason          string  `json:"reason"`
	FraudPattern    string  `json:"fraud_pattern"`
}

type SetupFeature struct {
	ItemID           string            `json:"item_id"`
	Name             string            `json:"name"`
	Kind             string            `json:"kind"`
	ExpressionJSON   string            `json:"expression_json"`
	Categories       []string          `json:"categories"`
	Impute           float64           `json:"impute"`
	MissingIndicator bool              `json:"missing_indicator"`
	Reason           string            `json:"reason"`
	DependsOn        []SetupDependency `json:"depends_on"`
}

type SetupFeatureSet struct {
	ItemID      string         `json:"item_id"`
	Name        string         `json:"name"`
	ObjectType  string         `json:"object_type"`
	Description string         `json:"description"`
	Reason      string         `json:"reason"`
	Features    []SetupFeature `json:"features"`
}

type SetupRule struct {
	ItemID        string            `json:"item_id"`
	Name          string            `json:"name"`
	Description   string            `json:"description"`
	FormulaJSON   string            `json:"formula_json"`
	ScoreModifier int               `json:"score_modifier"`
	Reason        string            `json:"reason"`
	FraudPattern  string            `json:"fraud_pattern"`
	DependsOn     []SetupDependency `json:"depends_on"`
	// Lists names the tenant custom lists the rule reads (rule-pack imports
	// only). Applying the scenario creates the missing ones empty.
	Lists []string `json:"lists,omitempty"`
}

type SetupScenario struct {
	ItemID                       string            `json:"item_id"`
	Title                        string            `json:"title"`
	ObjectType                   string            `json:"object_type"`
	Description                  string            `json:"description"`
	TriggerFormulaJSON           string            `json:"trigger_formula_json"`
	ScoreReviewThreshold         int               `json:"score_review_threshold"`
	ScoreBlockAndReviewThreshold int               `json:"score_block_and_review_threshold"`
	ScoreDeclineThreshold        int               `json:"score_decline_threshold"`
	ThresholdReason              string            `json:"threshold_reason"`
	Rules                        []SetupRule       `json:"rules"`
	DependsOn                    []SetupDependency `json:"depends_on"`
}

// SetupContent is the stored content of a tenant_setup proposal revision.
// The worker also stores fields this service does not decode: the
// model-written compact expressions (expression_text, formula_text,
// trigger_formula_text) and dropped_items, the items it removed during
// validation (docs/AI_ASSIST_TENANT_SETUP.md). Dropped items are not items
// of the suggestion, so they can be neither decided nor applied.
type SetupContent struct {
	Kind        string            `json:"kind"`
	Definitions []SetupDefinition `json:"definitions"`
	FeatureSet  *SetupFeatureSet  `json:"feature_set"`
	Scenario    *SetupScenario    `json:"scenario"`
	// RulePack is set when the suggestion was generated from a starter rule
	// pack rather than by a model (see the rule-pack import service).
	RulePack *SetupRulePack `json:"rule_pack,omitempty"`
}

// GeneratorProviderNone is the generator provider recorded on suggestions
// that no model produced (starter rule-pack imports); the generator model
// then names the pack and its version.
const GeneratorProviderNone = "none"

// SetupRulePack records which pack produced a suggestion and how it was
// bound: the role-to-field mapping, the parameters, the lists its rules read
// and the rules that were left out with the reason.
type SetupRulePack struct {
	PackID      string                 `json:"pack_id"`
	PackVersion int                    `json:"pack_version"`
	Title       string                 `json:"title"`
	ObjectType  string                 `json:"object_type"`
	Roles       []SetupRoleBinding     `json:"roles"`
	Parameters  map[string]any         `json:"parameters"`
	Lists       []SetupList            `json:"lists"`
	Unavailable []SetupUnavailableRule `json:"unavailable_rules"`
	NotSelected []SetupUnavailableRule `json:"not_selected_rules"`
}

type SetupRoleBinding struct {
	Role  string `json:"role"`
	Label string `json:"label"`
	Field string `json:"field"`
}

// SetupList is a custom list a pack rule reads; it is created empty.
type SetupList struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type SetupUnavailableRule struct {
	RuleID       string   `json:"rule_id"`
	Name         string   `json:"name"`
	Reason       string   `json:"reason,omitempty"`
	MissingRoles []string `json:"missing_roles,omitempty"`
}

// MaxSetupLists bounds the lists of a rule-pack suggestion.
const MaxSetupLists = 10

// List returns the description of a rule-pack list by name.
func (c SetupContent) List(name string) (SetupList, bool) {
	if c.RulePack == nil {
		return SetupList{}, false
	}
	for _, l := range c.RulePack.Lists {
		if l.Name == name {
			return l, true
		}
	}
	return SetupList{}, false
}

// SetupItem is one reviewable item of a suggestion, in content order.
type SetupItem struct {
	ItemID    string
	Section   string
	DependsOn []SetupDependency
}

// Limits of a stored suggestion; the worker enforces the same bounds.
const (
	MaxSetupDefinitions = 10
	MaxSetupFeatures    = 30
	MaxSetupRules       = 25
)

// ParseSetupContent decodes and checks the structural invariants a review
// relies on: known sections, bounded sizes and unique, well-formed item IDs.
func ParseSetupContent(raw json.RawMessage) (SetupContent, error) {
	var c SetupContent
	if err := json.Unmarshal(raw, &c); err != nil || c.Kind != KindTenantSetup {
		return c, Invalid("Stored setup suggestion is unreadable.")
	}
	if len(c.Definitions) > MaxSetupDefinitions || (c.FeatureSet != nil && len(c.FeatureSet.Features) > MaxSetupFeatures) ||
		(c.Scenario != nil && len(c.Scenario.Rules) > MaxSetupRules) || (c.RulePack != nil && len(c.RulePack.Lists) > MaxSetupLists) {
		return c, Invalid("Stored setup suggestion exceeds its item limits.")
	}
	seen := map[string]bool{}
	for _, item := range c.Items() {
		if !ValidItemID(item.ItemID) || seen[item.ItemID] {
			return c, Invalid("Stored setup suggestion has invalid item identities.")
		}
		seen[item.ItemID] = true
	}
	return c, nil
}

// Items lists every reviewable item: definitions, the feature set and its
// features, then the scenario (trigger and thresholds) and its rules.
func (c SetupContent) Items() []SetupItem {
	var out []SetupItem
	for _, d := range c.Definitions {
		out = append(out, SetupItem{ItemID: d.ItemID, Section: SectionDefinition})
	}
	if c.FeatureSet != nil {
		out = append(out, SetupItem{ItemID: c.FeatureSet.ItemID, Section: SectionFeatureSet})
		for _, f := range c.FeatureSet.Features {
			out = append(out, SetupItem{ItemID: f.ItemID, Section: SectionFeature, DependsOn: f.DependsOn})
		}
	}
	if c.Scenario != nil {
		out = append(out, SetupItem{ItemID: c.Scenario.ItemID, Section: SectionScenario, DependsOn: c.Scenario.DependsOn})
		for _, r := range c.Scenario.Rules {
			out = append(out, SetupItem{ItemID: r.ItemID, Section: SectionRule, DependsOn: r.DependsOn})
		}
	}
	return out
}

// Item finds one item by ID.
func (c SetupContent) Item(id string) (SetupItem, bool) {
	for _, item := range c.Items() {
		if item.ItemID == id {
			return item, true
		}
	}
	return SetupItem{}, false
}

// SetupDecision is an accept/reject command for one item.
type SetupDecision struct {
	Revision        int    `json:"revision"`
	Decision        string `json:"decision"`
	Reason          string `json:"reason,omitempty"`
	ExpectedVersion int    `json:"expected_version"`
}

func (d SetupDecision) Validate() error {
	if d.Revision < 1 || d.ExpectedVersion < 0 {
		return Invalid("Revision and expected_version are required.")
	}
	if d.Decision != "accept" && d.Decision != "reject" {
		return Invalid("Decision must be accept or reject.")
	}
	if len(d.Reason) > 2000 {
		return Invalid("A reason can be at most 2000 bytes.")
	}
	return nil
}

// SetupApply applies the accepted items of one section.
type SetupApply struct {
	Revision int    `json:"revision"`
	Section  string `json:"section"`
}

func (c SetupApply) Validate() error {
	if c.Revision < 1 {
		return Invalid("Revision is required.")
	}
	switch c.Section {
	case ApplyDefinitions, ApplyFeatureSet, ApplyScenario:
		return nil
	}
	return Invalid("Section must be definitions, feature_set or scenario.")
}

// HashSetupCommand binds an idempotency key to one exact setup command.
func HashSetupCommand(operation, proposal, item string, command any) string {
	b, _ := json.Marshal(struct {
		Operation, Proposal, Item string
		Command                   any
	}{operation, proposal, item, command})
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

// DependencyProblem explains why a feature, rule or trigger cannot be applied
// yet: a proposed definition it reads is not applied (state pending,
// accepted or rejected).
type DependencyProblem struct {
	ItemID     string `json:"item_id"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	Dependency string `json:"dependency_item_id"`
	State      string `json:"state"`
}

// UnappliedDependencies lists proposed dependencies of the items whose
// definition item is not applied. states maps item ID to stored state.
func UnappliedDependencies(items []SetupItem, states map[string]string) []DependencyProblem {
	var out []DependencyProblem
	for _, item := range items {
		for _, d := range item.DependsOn {
			if d.Source != "proposed" {
				continue
			}
			dep := ""
			if d.ItemID != nil {
				dep = *d.ItemID
			}
			state := states[dep]
			if state == "" {
				state = ItemPending
			}
			if state != ItemApplied {
				out = append(out, DependencyProblem{ItemID: item.ItemID, Kind: d.Kind, Name: d.Name, Dependency: dep, State: state})
			}
		}
	}
	return out
}

// SameOptional compares an optional proposal field with a stored value where
// NULL and empty mean "not set".
func SameOptional(proposed *string, stored string) bool {
	p := ""
	if proposed != nil {
		p = strings.TrimSpace(*proposed)
	}
	return p == stored
}
