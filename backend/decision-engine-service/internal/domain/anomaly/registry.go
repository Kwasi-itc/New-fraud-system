package anomaly

import (
	"encoding/json"
	"time"
)

// MaxActiveFeatureSetVersions bounds the versions evaluated per decision on
// one object type (each adds feature evaluation and one logged vector).
const MaxActiveFeatureSetVersions = 4

// FeatureSet is a named lineage of versions bound to one object type.
type FeatureSet struct {
	TenantID      string
	ID            string
	Name          string
	ObjectType    string
	Description   string
	LatestVersion int
	CreatedAt     time.Time
	CreatedBy     string
	// Revision counts metadata updates (1 as created); name and description
	// updates require it as expected_revision.
	Revision int64
	// UpdatedAt and UpdatedBy record the last metadata update (nil/"" when
	// never updated).
	UpdatedAt *time.Time
	UpdatedBy string
}

// FeatureSetEvent is one audited metadata update of a feature set
// (core.anomaly_feature_set_events, append-only).
type FeatureSetEvent struct {
	TenantID            string
	FeatureSetID        string
	Revision            int64
	Action              string
	PreviousName        string
	Name                string
	PreviousDescription string
	Description         string
	ActorType           string
	ActorID             string
	Reason              string
	CreatedAt           time.Time
}

// FeatureSetEventMetadataUpdated is the action of a name/description update.
const FeatureSetEventMetadataUpdated = "metadata_updated"

// FeatureSetVersion is one immutable, hashed version.
type FeatureSetVersion struct {
	TenantID       string
	ID             string
	FeatureSetID   string
	FeatureSetName string
	Version        int
	ObjectType     string
	ModelRevision  string
	Features       []Feature
	InputNames     []string
	ContentHash    string
	// Description is authored with the version and immutable. It is
	// metadata, not part of ContentHash.
	Description     string
	Status          string
	StatusReason    string
	StatusChangedAt time.Time
	StatusChangedBy string
	CreatedAt       time.Time
	CreatedBy       string
	// Bindings lists the tenant-model revisions the version is valid for.
	Bindings []Binding
}

// BoundTo reports whether the version was validated against revision.
func (v FeatureSetVersion) BoundTo(revision string) bool {
	for _, b := range v.Bindings {
		if b.ModelRevision == revision {
			return true
		}
	}
	return false
}

// Binding sources.
const (
	BindingSourceAuthored    = "authored"
	BindingSourceRevalidated = "revalidated"
)

// Binding records that a version's features were validated against a tenant
// model revision.
type Binding struct {
	TenantID            string
	FeatureSetVersionID string
	ModelRevision       string
	Source              string
	ValidatedAt         time.Time
	ValidatedBy         string
}

// ModelRecord is a registry row. Artifact is loaded only when needed.
type ModelRecord struct {
	TenantID            string
	ID                  string
	FeatureSetVersionID string
	Family              string
	Format              string
	Artifact            []byte
	ArtifactBytes       int
	Checksum            string
	SubmissionID        string
	TrainingRequestID   string
	TrainingMetadata    json.RawMessage
	NumTrees            int
	NumInputs           int
	NumNodes            int
	ParityVectors       int
	ParityResult        json.RawMessage
	Status              string
	StatusReason        string
	ShadowAliasID       string
	// Approximate marks a model trained on backfilled vectors.
	Approximate     bool
	SubmittedAt     time.Time
	SubmittedBy     string
	StatusChangedAt time.Time
	StatusChangedBy string
	// ShadowSkipReason says why an accepted model was stored trained
	// instead of entering shadow (ShadowSkip* codes); empty otherwise and for
	// models stored before the reason was recorded.
	ShadowSkipReason string
}

// Why an accepted model did not enter shadow (recorded at submission).
const (
	ShadowSkipNoAlias          = "no_alias_trains_feature_set"
	ShadowSkipAliasObjectType  = "alias_object_type_mismatch"
	ShadowSkipVersionNotActive = "feature_set_version_not_active"
	ShadowSkipNotRecorded      = "not_recorded"
	ShadowStateShadowing       = "shadowing"
	ShadowStateNotShadowing    = "not_shadowing"
)

// ShadowState reports whether an accepted model is being judged in shadow:
// "shadowing" while it is a shadow candidate; "not_shadowing" (with the
// reason) when it was accepted but stored trained without entering shadow,
// so no gate will judge it and only a person can activate it. Empty for
// every other model (rejected on submission, or already moved on: active,
// retired, rejected by a reviewer).
func (m ModelRecord) ShadowState() (state, reason string) {
	switch {
	case m.Status == ModelStatusShadow:
		return ShadowStateShadowing, ""
	case m.Status == ModelStatusTrained && m.Accepted():
		if m.ShadowSkipReason == "" {
			return ShadowStateNotShadowing, ShadowSkipNotRecorded
		}
		return ShadowStateNotShadowing, m.ShadowSkipReason
	default:
		return "", ""
	}
}

// Accepted reports whether the engine accepted the submission: its parity
// check passed (parity_result.passed), so it was stored as trained (and
// entered shadow when its alias and version allowed). It is fixed at
// submission; later status changes by people do not alter it.
func (m ModelRecord) Accepted() bool {
	var p struct {
		Passed bool `json:"passed"`
	}
	return len(m.ParityResult) > 0 && json.Unmarshal(m.ParityResult, &p) == nil && p.Passed
}

// Alias is a stable name rules use to reach the active model.
type Alias struct {
	TenantID      string
	ID            string
	Name          string
	ObjectType    string
	Description   string
	ActiveModelID string
	// FeatureSetID is the feature set the alias's candidates are trained
	// from (empty: the alias receives no candidates automatically).
	FeatureSetID string
	Revision     int64
	CreatedAt    time.Time
	CreatedBy    string
	UpdatedAt    time.Time
}

// AliasEvent is one entry of an alias's pointer history.
type AliasEvent struct {
	TenantID    string
	ID          string
	AliasID     string
	Revision    int64
	Action      string
	FromModelID string
	ToModelID   string
	ApprovalID  string
	ActorType   string
	ActorID     string
	Reason      string
	CreatedAt   time.Time
}

// Approval is one promotion approval record.
type Approval struct {
	TenantID        string
	ID              string
	AliasID         string
	ModelID         string
	PreviousModelID string
	Reason          string
	Status          string
	Comparison      json.RawMessage
	RequestedAt     time.Time
	RequestedBy     string
	DecidedAt       *time.Time
	DecidedBy       string
	DecisionNote    string
	// DecisionReason is the structured reason of a rejection (or
	// "superseded").
	DecisionReason string
	// Names for the reviewer, filled by the people's reads (empty on the
	// rows a mutation locks): the alias, its object type, and the
	// candidate model's feature set version.
	AliasName           string
	ObjectType          string
	FeatureSetVersionID string
	FeatureSetID        string
	FeatureSetName      string
	FeatureSetVersion   int
}

// Signal is one operator-visible signal row.
type Signal struct {
	TenantID      string
	ID            string
	Kind          string
	SubjectType   string
	SubjectID     string
	ModelRevision string
	Detail        json.RawMessage
	FirstSeenAt   time.Time
	LastSeenAt    time.Time
	Occurrences   int64
	ResolvedAt    *time.Time
	ResolvedBy    string
}

// Signal subject types.
const (
	SubjectFeatureSetVersion = "feature_set_version"
	SubjectModel             = "model"
	SubjectAlias             = "alias"
	SubjectFeatureLog        = "feature_log"
)

// Actor types recorded in alias history.
const (
	ActorUser    = "user"
	ActorService = "service"
	ActorSystem  = "system"
)

// FailsafeActor is the status_changed_by of a fail-safe disable.
const FailsafeActor = "system:anomaly-failsafe"

// LogRow is one feature-log row written in the decision transaction.
type LogRow struct {
	TenantID            string
	FeatureSetVersionID string
	EvaluatedAt         time.Time
	DecisionID          string
	ObjectType          string
	ObjectID            string
	ModelRevision       string
	// Values has one element per feature; nil = missing.
	Values []*float64
}

// Lineage is stored on each decision (core.decisions.anomaly_lineage).
type Lineage struct {
	FeatureSets []LineageFeatureSet `json:"feature_sets,omitempty"`
	Models      []LineageModel      `json:"models,omitempty"`
}

// LineageFeatureSet records one feature set version evaluated for the
// decision. LogDecisionID is the decision whose feature-log row holds the
// vector (a multi-scenario evaluation logs one vector per request and
// version); empty when the vector was not logged (NotLoggedReason says why).
type LineageFeatureSet struct {
	FeatureSetVersionID string `json:"feature_set_version_id"`
	FeatureSetID        string `json:"feature_set_id"`
	Version             int    `json:"version"`
	ContentHash         string `json:"content_hash"`
	Status              string `json:"status"`
	ModelRevision       string `json:"model_revision"`
	EvaluatedAt         string `json:"evaluated_at,omitempty"`
	LogDecisionID       string `json:"log_decision_id,omitempty"`
	NotLoggedReason     string `json:"not_logged_reason,omitempty"`
}

// LineageModel records one anomaly_score alias resolution of the decision.
type LineageModel struct {
	Alias               string   `json:"alias"`
	AliasRevision       int64    `json:"alias_revision,omitempty"`
	ModelID             string   `json:"model_id,omitempty"`
	ModelChecksum       string   `json:"model_checksum,omitempty"`
	FeatureSetVersionID string   `json:"feature_set_version_id,omitempty"`
	Score               *float64 `json:"score,omitempty"`
	NullReason          string   `json:"null_reason,omitempty"`
	// Explanation is the per-decision explanation of a scored alias (at
	// most MaxExplanationBytes encoded); nil when there is no score.
	Explanation *Explanation `json:"explanation,omitempty"`
}
