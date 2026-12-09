package anomaly

import (
	"sync"
	"time"
)

// TenantSnapshot is the immutable in-memory view of one tenant's registry
// that decisions read. It is replaced as a whole when the registry
// generation changes; decisions never read the registry tables.
type TenantSnapshot struct {
	TenantID   string
	Generation int64
	LoadedAt   time.Time
	// Active lists, per object type, the versions the engine evaluates
	// (collecting or serving), ordered by feature set name then version.
	Active map[string][]*VersionEntry
	// Versions holds every version the snapshot knows: the active ones and
	// those bound to alias models (which may be disabled).
	Versions map[string]*VersionEntry
	Aliases  map[string]*AliasEntry
	// FeatureLogHorizon is the end of the last feature-log partition; rows at
	// or after it cannot be stored.
	FeatureLogHorizon time.Time
}

// VersionEntry is one version with its expanded inputs.
type VersionEntry struct {
	Version FeatureSetVersion
	Inputs  []Input
}

// AliasEntry is an alias and its active model (nil when none).
type AliasEntry struct {
	Alias Alias
	Model *LoadedModel
	// Shadows are the alias's candidate models in shadow (oldest first, at
	// most MaxShadowsPerAlias). They score live traffic for the gate and
	// never affect a decision.
	Shadows []*LoadedModel
}

// MaxShadowsPerAlias bounds the candidates scored per alias and request:
// the newest candidate and, at most, one older candidate awaiting approval.
const MaxShadowsPerAlias = 2

// LoadedModel is a registry model prepared for scoring in this process.
// Compiled is nil when the artifact could not be used; LoadReason is then a
// null reason (artifact_parity_failed or model_unavailable) and LoadError the
// detail.
type LoadedModel struct {
	Record   ModelRecord
	Compiled *Model
	// Explainer renders the model's per-decision explanations (set with
	// the compiled model; nil for a model that failed to load).
	Explainer  *Explainer
	LoadReason string
	LoadError  string
	scratch    sync.Pool
}

// NewLoadedModel wraps a compiled model.
func NewLoadedModel(record ModelRecord, compiled *Model) *LoadedModel {
	lm := &LoadedModel{Record: record, Compiled: compiled}
	if compiled != nil {
		lm.scratch.New = func() any { return compiled.NewScratch() }
	}
	return lm
}

// FailedModel records a model this process refused to load.
func FailedModel(record ModelRecord, reason, detail string) *LoadedModel {
	return &LoadedModel{Record: record, LoadReason: reason, LoadError: detail}
}

// Explain returns the explanation of the last contributions-enabled Score
// call on s; models without an explainer answer ExplanationUnavailable.
func (m *LoadedModel) Explain(s *Scratch, missing []bool) Explanation {
	if m.Explainer == nil {
		return UnavailableExplanation()
	}
	return m.Explainer.Explain(s, missing)
}

// GetScratch takes a scoring buffer; return it with PutScratch.
func (m *LoadedModel) GetScratch() *Scratch { return m.scratch.Get().(*Scratch) }

// PutScratch returns a scoring buffer.
func (m *LoadedModel) PutScratch(s *Scratch) { m.scratch.Put(s) }

// SignalEvent is raised by the decision path and written asynchronously.
type SignalEvent struct {
	TenantID      string
	Kind          string
	SubjectType   string
	SubjectID     string
	ModelRevision string
	Detail        map[string]any
	At            time.Time
}
