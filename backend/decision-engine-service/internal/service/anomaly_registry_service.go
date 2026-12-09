package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	asteval "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/runtime/ast_eval"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

// Capabilities of the anomaly registry API. They must be registered in the
// shared platform-auth catalog before the routes are served; see
// AnomalyCapabilitiesRegistered.
const (
	// Read feature sets, versions, aliases, alias history, models, signals.
	CapabilityAnomalyModelsRead = "anomaly-models:read"
	// Author feature sets, change version status, re-bind versions, create
	// aliases, resolve signals.
	CapabilityAnomalyModelsWrite = "anomaly-models:write"
	// Human approval: point an alias at a model (activate, rollback,
	// deactivate) and reject or retire models.
	CapabilityAnomalyModelsApprove = "anomaly-models:approve"
	// Service capability of the trainer: submit model artifacts.
	CapabilityAnomalyModelsSubmit = "anomaly-models:submit"
)

// AnomalyCapabilitiesRegistered reports whether the shared catalog knows
// every anomaly capability. Routes declared with an unregistered capability
// would panic at startup, so the router serves the API only when this is
// true.
func AnomalyCapabilitiesRegistered() bool {
	for _, c := range []string{CapabilityAnomalyModelsRead, CapabilityAnomalyModelsWrite, CapabilityAnomalyModelsApprove, CapabilityAnomalyModelsSubmit} {
		if _, ok := auth.LookupCapability(c); !ok {
			return false
		}
	}
	return true
}

// MaxFeatureSetVersions bounds the versions of one feature set.
const MaxFeatureSetVersions = 1000

// ErrAnomalyModelUnavailable is returned when the tenant data model cannot
// be read to validate a command.
var ErrAnomalyModelUnavailable = errors.New("tenant data model is unavailable")

// AnomalyRegistryService implements the anomaly registry API: feature set
// authoring, aliases and their approvals, artifact submission by the
// trainer, signals, and the data-model fail-safe.
type AnomalyRegistryService struct {
	Tx         ports.TransactionManager
	Store      ports.AnomalyRegistryStore
	Queries    ports.AnomalyQueries
	Model      ports.DataModelReader
	Statistics statisticalReferenceChecker
	Runtime    *AnomalyRuntime
	IDs        ports.IDGenerator
	Clock      ports.Clock
	Limits     anomaly.Limits
	// Promotion serves the scheduler, gate, comparison and backfill reads
	// (Phase 5).
	Promotion ports.AnomalyPromotionReads
	// Partitions creates past feature-log partitions for the backfill.
	Partitions ports.AnomalyPartitionMaintainer
	// FeatureLogRetentionDays bounds the backfill window (feature-log
	// partitions older than this are dropped); 0 means 90.
	FeatureLogRetentionDays int
	// Capability overrides for tests (registered substitutes).
	DecisionReadCapability string
	ReadCapability         string
	WriteCapability        string
	ApproveCapability      string
	SubmitCapability       string
}

// SetStatisticsReaders enables the check of profiles and seen-value sets
// named by feature expressions.
func (s *AnomalyRegistryService) SetStatisticsReaders(profiles ports.ProfileReader, seenValues ports.SeenValueReader) {
	s.Statistics = statisticalReferenceChecker{profiles: profiles, seenValues: seenValues}
}

func pick(override, def string) string {
	if override != "" {
		return override
	}
	return def
}

func (s AnomalyRegistryService) limits() anomaly.Limits {
	if s.Limits.MaxBytes == 0 {
		return anomaly.DefaultLimits()
	}
	return s.Limits
}

func (s AnomalyRegistryService) human(ctx context.Context, tenantID, capability string) (auth.Principal, error) {
	p, ok := auth.FromContext(ctx)
	if !ok || !p.IsHuman() || p.TenantID.String() != tenantID || !p.Can(capability) {
		return auth.Principal{}, auth.Forbidden()
	}
	return p, nil
}

func (s AnomalyRegistryService) service(ctx context.Context, tenantID string) (auth.Principal, error) {
	p, ok := auth.FromContext(ctx)
	if !ok || !p.IsService() || p.TenantID.String() != tenantID || !p.Can(pick(s.SubmitCapability, CapabilityAnomalyModelsSubmit)) {
		return auth.Principal{}, auth.Forbidden()
	}
	return p, nil
}

func requireUUID(value, field string) error {
	id, err := uuid.Parse(value)
	if err != nil || id == uuid.Nil || id.String() != value {
		return anomaly.Invalid("%s must be a nonzero lowercase UUID", field)
	}
	return nil
}

// refresh invalidates this process's snapshot after a committed change.
// Other processes see it within their poll interval.
func (s AnomalyRegistryService) refresh(ctx context.Context, tenantID string) {
	if s.Runtime == nil {
		return
	}
	if err := s.Runtime.Refresh(ctx, tenantID); err != nil {
		slog.Default().Warn("anomaly registry refresh after change failed; the poller will retry", "tenant_id", tenantID, "error", err)
	}
}

func (s AnomalyRegistryService) tenantModel(ctx context.Context, tenantID string) (ports.TenantModel, error) {
	model, err := s.Model.GetTenantModel(ctx, tenantID)
	if err != nil {
		return ports.TenantModel{}, fmt.Errorf("%w: %v", ErrAnomalyModelUnavailable, err)
	}
	return model, nil
}

// validateFeatures checks every feature expression against the tenant
// model: the allow-list, the declared kind against the result type, the
// aggregator budget and the statistical references. It returns one message
// per problem.
func (s AnomalyRegistryService) validateFeatures(ctx context.Context, tenantID string, model ports.TenantModel, objectType string, features []anomaly.Feature) ([]anomaly.Detail, error) {
	table, ok := model.Tables[objectType]
	if !ok || table.Archived {
		return []anomaly.Detail{{Code: anomaly.DetailCodeObjectTypeInactive, Message: fmt.Sprintf("object type %q is not an active table of the tenant model", objectType)}}, nil
	}
	var errs []anomaly.Detail
	aggregators := 0
	formulas := make([]json.RawMessage, 0, len(features))
	for _, f := range features {
		valueType, n, featureErrs := asteval.ValidateFeatureExpression(f.Expression, model, objectType)
		aggregators += n
		for _, e := range featureErrs {
			errs = append(errs, anomaly.Detail{Feature: f.Name, Code: anomaly.DetailCodeInvalidExpression, Message: e})
		}
		if len(featureErrs) == 0 {
			want := map[string]domainast.ValueType{
				anomaly.FeatureKindNumeric:     domainast.ValueTypeNumber,
				anomaly.FeatureKindBoolean:     domainast.ValueTypeBool,
				anomaly.FeatureKindCategorical: domainast.ValueTypeString,
			}[f.Kind]
			if valueType != want && valueType != domainast.ValueTypeUnknown {
				errs = append(errs, anomaly.Detail{Feature: f.Name, Code: anomaly.DetailCodeKindMismatch,
					Message: fmt.Sprintf("kind %s needs a %s expression, got %s", f.Kind, want, valueType)})
			}
		}
		raw, err := json.Marshal(f.Expression)
		if err != nil {
			return nil, err
		}
		formulas = append(formulas, raw)
	}
	if aggregators > asteval.MaxFeatureAggregators {
		errs = append(errs, anomaly.Detail{Code: anomaly.DetailCodeTooManyAggregators,
			Message: fmt.Sprintf("a feature set may use at most %d Aggregator nodes (has %d)", asteval.MaxFeatureAggregators, aggregators)})
	}
	if len(errs) == 0 && statisticalFormulasPresent(formulas) {
		refErrs, err := s.Statistics.check(ctx, tenantID, model, objectType, formulas...)
		if err != nil {
			return nil, err
		}
		// References are checked across the whole set (one read per
		// distinct reference), so they are not attributed to a feature.
		for _, e := range refErrs {
			errs = append(errs, anomaly.Detail{Code: anomaly.DetailCodeInvalidReference, Message: e})
		}
	}
	return errs, nil
}

// --- feature sets -----------------------------------------------------------

// CreateFeatureSetVersionCommand authors a new immutable version of a named
// feature set (creating the set on first use).
type CreateFeatureSetVersionCommand struct {
	Name       string `json:"name"`
	ObjectType string `json:"object_type"`
	// Description is stored on the new version (immutable version
	// metadata, not part of the content hash) and, when the set is created
	// by this call, as the set's description. Change the set's description
	// with UpdateFeatureSet.
	Description string            `json:"description,omitempty"`
	Features    []anomaly.Feature `json:"features"`
	// Status is the initial status: collecting (default), serving, or
	// disabled. A disabled version is stored and bound but neither evaluated
	// nor logged until a person moves it to collecting.
	Status string `json:"status,omitempty"`
	// StatusReason is recorded with a disabled initial status (at most 2000
	// bytes); it is rejected with an active status.
	StatusReason string `json:"status_reason,omitempty"`
}

// CreateFeatureSetVersion validates and stores a new version. An identical
// definition (same content hash) as an existing version of the set returns
// that version with created=false.
func (s AnomalyRegistryService) CreateFeatureSetVersion(ctx context.Context, tenantID string, cmd CreateFeatureSetVersionCommand) (anomaly.FeatureSetVersion, bool, error) {
	p, err := s.human(ctx, tenantID, pick(s.WriteCapability, CapabilityAnomalyModelsWrite))
	if err != nil {
		return anomaly.FeatureSetVersion{}, false, err
	}
	cmd.Name = strings.TrimSpace(cmd.Name)
	cmd.ObjectType = strings.TrimSpace(cmd.ObjectType)
	cmd.Description = strings.TrimSpace(cmd.Description)
	// Feature-set names follow the alias name rule; GET /v1/rule-functions
	// publishes the same pattern (name_constraints.anomaly_feature_set).
	if !asteval.ValidAnomalyAliasName(cmd.Name) {
		return anomaly.FeatureSetVersion{}, false, anomaly.Invalid("name must match %s", asteval.AnomalyAliasPattern())
	}
	if cmd.ObjectType == "" || len(cmd.ObjectType) > 128 {
		return anomaly.FeatureSetVersion{}, false, anomaly.Invalid("object_type is required")
	}
	if len(cmd.Description) > 2000 {
		return anomaly.FeatureSetVersion{}, false, anomaly.Invalid("description must be at most 2000 bytes")
	}
	if cmd.Status == "" {
		cmd.Status = anomaly.FeatureSetStatusCollecting
	}
	cmd.StatusReason = strings.TrimSpace(cmd.StatusReason)
	if !anomaly.FeatureSetStatusActive(cmd.Status) && cmd.Status != anomaly.FeatureSetStatusDisabled {
		return anomaly.FeatureSetVersion{}, false, anomaly.Invalid("status must be collecting, serving or disabled")
	}
	if cmd.StatusReason != "" && cmd.Status != anomaly.FeatureSetStatusDisabled {
		return anomaly.FeatureSetVersion{}, false, anomaly.Invalid("status_reason is accepted only with status disabled")
	}
	if len(cmd.StatusReason) > 2000 {
		return anomaly.FeatureSetVersion{}, false, anomaly.Invalid("status_reason must be at most 2000 bytes")
	}
	features, err := anomaly.NormalizeFeatures(cmd.Features)
	if err != nil {
		return anomaly.FeatureSetVersion{}, false, err
	}
	if err := anomaly.ValidateFeatureList(features); err != nil {
		return anomaly.FeatureSetVersion{}, false, err
	}
	// Network and reference reads before the transaction: no lock is held
	// across them.
	model, err := s.tenantModel(ctx, tenantID)
	if err != nil {
		return anomaly.FeatureSetVersion{}, false, err
	}
	errs, err := s.validateFeatures(ctx, tenantID, model, cmd.ObjectType, features)
	if err != nil {
		return anomaly.FeatureSetVersion{}, false, err
	}
	if len(errs) > 0 {
		return anomaly.FeatureSetVersion{}, false, anomaly.InvalidFeatureSet("feature set is invalid: ", errs)
	}
	hash, err := anomaly.ContentHash(cmd.ObjectType, features)
	if err != nil {
		return anomaly.FeatureSetVersion{}, false, err
	}
	inputs := anomaly.Inputs(features)
	inputNames := make([]string, len(inputs))
	for i, in := range inputs {
		inputNames[i] = in.Name
	}
	now := s.Clock.Now().UTC()
	var out anomaly.FeatureSetVersion
	created := false
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := s.Store.InTx(store.RawTx())
		if _, err := tx.BumpGeneration(ctx, tenantID, now); err != nil {
			return err
		}
		set, found, err := tx.GetFeatureSetByNameForUpdate(ctx, tenantID, cmd.Name)
		if err != nil {
			return err
		}
		if !found {
			set = anomaly.FeatureSet{TenantID: tenantID, ID: s.IDs.New().String(), Name: cmd.Name, ObjectType: cmd.ObjectType,
				Description: cmd.Description, CreatedAt: now, CreatedBy: p.Subject}
			if err := tx.InsertFeatureSet(ctx, set); err != nil {
				return err
			}
		} else if set.ObjectType != cmd.ObjectType {
			return anomaly.Conflict("feature set %q is bound to object type %q", cmd.Name, set.ObjectType)
		} else if existing, ok, err := tx.FindVersionByHash(ctx, tenantID, set.ID, hash); err != nil {
			return err
		} else if ok {
			// The description is version metadata outside the content hash.
			// A replay that omits it, or repeats it, returns the existing
			// version; a different description is never silently dropped.
			if cmd.Description != "" && cmd.Description != existing.Description {
				return anomaly.Conflict("feature set %q version %d has identical content and a different description; versions are immutable (update the feature set description instead)", cmd.Name, existing.Version)
			}
			out = existing
			return nil
		}
		if set.LatestVersion >= MaxFeatureSetVersions {
			return anomaly.Conflict("feature set %q already has %d versions", cmd.Name, MaxFeatureSetVersions)
		}
		active := 0
		if anomaly.FeatureSetStatusActive(cmd.Status) {
			// A disabled version is not evaluated, so it does not count
			// against the per-object-type budget of active versions.
			active, err = tx.CountActiveVersions(ctx, tenantID, cmd.ObjectType)
			if err != nil {
				return err
			}
		}
		if active >= anomaly.MaxActiveFeatureSetVersions {
			return anomaly.Conflict("object type %q already has %d collecting or serving versions; disable one first", cmd.ObjectType, anomaly.MaxActiveFeatureSetVersions)
		}
		out = anomaly.FeatureSetVersion{
			TenantID: tenantID, ID: s.IDs.New().String(), FeatureSetID: set.ID, FeatureSetName: set.Name,
			Version: set.LatestVersion + 1, ObjectType: cmd.ObjectType, ModelRevision: model.RevisionID, Features: features,
			InputNames: inputNames, ContentHash: hash, Description: cmd.Description, Status: cmd.Status, StatusReason: cmd.StatusReason, StatusChangedAt: now,
			StatusChangedBy: p.Subject, CreatedAt: now, CreatedBy: p.Subject,
		}
		if err := tx.InsertFeatureSetVersion(ctx, out); err != nil {
			return err
		}
		if err := tx.SetFeatureSetLatestVersion(ctx, tenantID, set.ID, out.Version); err != nil {
			return err
		}
		binding := anomaly.Binding{TenantID: tenantID, FeatureSetVersionID: out.ID, ModelRevision: model.RevisionID,
			Source: anomaly.BindingSourceAuthored, ValidatedAt: now, ValidatedBy: p.Subject}
		if _, err := tx.InsertBinding(ctx, binding); err != nil {
			return err
		}
		out.Bindings = []anomaly.Binding{binding}
		created = true
		return nil
	})
	if err != nil {
		return anomaly.FeatureSetVersion{}, false, err
	}
	if created {
		s.refresh(ctx, tenantID)
	}
	return out, created, nil
}

// UpdateFeatureSetCommand changes a feature set's name and/or description.
// ExpectedRevision is required (optimistic concurrency). A nil field is left
// unchanged; an empty description clears it. Versions are immutable and are
// not affected; their per-version descriptions stay as authored.
type UpdateFeatureSetCommand struct {
	ExpectedRevision *int64  `json:"expected_revision"`
	Name             *string `json:"name,omitempty"`
	Description      *string `json:"description,omitempty"`
	Reason           string  `json:"reason,omitempty"`
}

// UpdateFeatureSet renames a feature set or changes its description,
// appending one audit event (ListFeatureSetEvents). The new name must be
// unused in the tenant; later CreateFeatureSetVersion calls address the set
// by its new name. Lock order as every registry mutation: the registry
// state row, then the feature set row; the runtime snapshot (which carries
// the name) is refreshed after commit.
func (s AnomalyRegistryService) UpdateFeatureSet(ctx context.Context, tenantID, id string, cmd UpdateFeatureSetCommand) (anomaly.FeatureSet, error) {
	p, err := s.human(ctx, tenantID, pick(s.WriteCapability, CapabilityAnomalyModelsWrite))
	if err != nil {
		return anomaly.FeatureSet{}, err
	}
	if err := requireUUID(id, "feature set id"); err != nil {
		return anomaly.FeatureSet{}, err
	}
	if cmd.ExpectedRevision == nil || *cmd.ExpectedRevision < 1 {
		return anomaly.FeatureSet{}, anomaly.Invalid("expected_revision is required")
	}
	if cmd.Name == nil && cmd.Description == nil {
		return anomaly.FeatureSet{}, anomaly.Invalid("name or description is required")
	}
	var name, description string
	if cmd.Name != nil {
		name = strings.TrimSpace(*cmd.Name)
		if !asteval.ValidAnomalyAliasName(name) {
			return anomaly.FeatureSet{}, anomaly.Invalid("name must match %s", asteval.AnomalyAliasPattern())
		}
	}
	if cmd.Description != nil {
		description = strings.TrimSpace(*cmd.Description)
		if len(description) > 2000 {
			return anomaly.FeatureSet{}, anomaly.Invalid("description must be at most 2000 bytes")
		}
	}
	reason := strings.TrimSpace(cmd.Reason)
	if len(reason) > 2000 {
		return anomaly.FeatureSet{}, anomaly.Invalid("reason must be at most 2000 bytes")
	}
	if len(p.Subject) == 0 || len(p.Subject) > 256 {
		return anomaly.FeatureSet{}, auth.Forbidden()
	}
	now := s.Clock.Now().UTC()
	var out anomaly.FeatureSet
	changed := false
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := s.Store.InTx(store.RawTx())
		// Registry lock order: the tenant's registry state row first
		// (README "Lock order"), then the feature set row. A rejected
		// update rolls the bump back.
		if _, err := tx.BumpGeneration(ctx, tenantID, now); err != nil {
			return err
		}
		set, err := tx.GetFeatureSetForUpdate(ctx, tenantID, id)
		if err != nil {
			return err
		}
		if set.Revision != *cmd.ExpectedRevision {
			return anomaly.Conflict("feature set revision is %d, not %d", set.Revision, *cmd.ExpectedRevision)
		}
		next := set
		if cmd.Name != nil {
			next.Name = name
		}
		if cmd.Description != nil {
			next.Description = description
		}
		if next.Name == set.Name && next.Description == set.Description {
			out = set // nothing to change: no revision, no event
			return nil
		}
		if next.Name != set.Name {
			taken, err := tx.FeatureSetNameTaken(ctx, tenantID, next.Name, set.ID)
			if err != nil {
				return err
			}
			if taken {
				return anomaly.Conflict("feature set name %q is already used", next.Name)
			}
		}
		next.Revision = set.Revision + 1
		next.UpdatedAt = &now
		next.UpdatedBy = p.Subject
		event := anomaly.FeatureSetEvent{TenantID: tenantID, FeatureSetID: set.ID, Revision: next.Revision,
			Action: anomaly.FeatureSetEventMetadataUpdated, PreviousName: set.Name, Name: next.Name,
			PreviousDescription: set.Description, Description: next.Description, ActorType: "user", ActorID: p.Subject,
			Reason: reason, CreatedAt: now}
		if err := tx.UpdateFeatureSetMetadata(ctx, next, event); err != nil {
			return err
		}
		out = next
		changed = true
		return nil
	})
	if err != nil {
		return anomaly.FeatureSet{}, err
	}
	if changed {
		s.refresh(ctx, tenantID)
	}
	return out, nil
}

// ListFeatureSetEvents pages a feature set's metadata update history,
// newest first.
func (s AnomalyRegistryService) ListFeatureSetEvents(ctx context.Context, tenantID, id string, page ports.AnomalyPage) ([]anomaly.FeatureSetEvent, string, error) {
	if _, err := s.GetFeatureSet(ctx, tenantID, id); err != nil {
		return nil, "", err
	}
	return s.Queries.ListFeatureSetEvents(ctx, tenantID, id, page)
}

// SetFeatureSetVersionStatusCommand changes a version's status.
type SetFeatureSetVersionStatusCommand struct {
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// SetFeatureSetVersionStatus moves a version between collecting, serving and
// disabled. Re-enabling a disabled version requires a binding to the
// current data model revision.
func (s AnomalyRegistryService) SetFeatureSetVersionStatus(ctx context.Context, tenantID, versionID string, cmd SetFeatureSetVersionStatusCommand) (anomaly.FeatureSetVersion, error) {
	p, err := s.human(ctx, tenantID, pick(s.WriteCapability, CapabilityAnomalyModelsWrite))
	if err != nil {
		return anomaly.FeatureSetVersion{}, err
	}
	if err := requireUUID(versionID, "version id"); err != nil {
		return anomaly.FeatureSetVersion{}, err
	}
	cmd.Reason = strings.TrimSpace(cmd.Reason)
	if len(cmd.Reason) > 2000 {
		return anomaly.FeatureSetVersion{}, anomaly.Invalid("reason must be at most 2000 bytes")
	}
	switch cmd.Status {
	case anomaly.FeatureSetStatusCollecting, anomaly.FeatureSetStatusServing, anomaly.FeatureSetStatusDisabled:
	default:
		return anomaly.FeatureSetVersion{}, anomaly.Invalid("status must be collecting, serving or disabled")
	}
	revision := ""
	if anomaly.FeatureSetStatusActive(cmd.Status) {
		model, err := s.tenantModel(ctx, tenantID)
		if err != nil {
			return anomaly.FeatureSetVersion{}, err
		}
		revision = model.RevisionID
	}
	now := s.Clock.Now().UTC()
	var out anomaly.FeatureSetVersion
	changed := false
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := s.Store.InTx(store.RawTx())
		if _, err := tx.BumpGeneration(ctx, tenantID, now); err != nil {
			return err
		}
		v, err := tx.GetFeatureSetVersionForUpdate(ctx, tenantID, versionID)
		if err != nil {
			return err
		}
		if v.Status == cmd.Status {
			out = v
			return nil
		}
		if !anomaly.CanTransitionFeatureSet(v.Status, cmd.Status) {
			return anomaly.Conflict("feature set version cannot move from %s to %s", v.Status, cmd.Status)
		}
		if anomaly.FeatureSetStatusActive(cmd.Status) && !v.BoundTo(revision) {
			return anomaly.Conflict("feature set version is not validated for the current data model revision %q; re-bind it first", revision)
		}
		if v.Status == anomaly.FeatureSetStatusDisabled {
			active, err := tx.CountActiveVersions(ctx, tenantID, v.ObjectType)
			if err != nil {
				return err
			}
			if active >= anomaly.MaxActiveFeatureSetVersions {
				return anomaly.Conflict("object type %q already has %d collecting or serving versions", v.ObjectType, anomaly.MaxActiveFeatureSetVersions)
			}
		}
		if err := tx.SetFeatureSetVersionStatus(ctx, tenantID, versionID, cmd.Status, cmd.Reason, p.Subject, now); err != nil {
			return err
		}
		v.Status, v.StatusReason, v.StatusChangedAt, v.StatusChangedBy = cmd.Status, cmd.Reason, now, p.Subject
		out = v
		changed = true
		return nil
	})
	if err != nil {
		return anomaly.FeatureSetVersion{}, err
	}
	if changed {
		s.refresh(ctx, tenantID)
	}
	return out, nil
}

// BindFeatureSetVersion re-validates a version against the current data
// model revision and, when every feature is still valid, records the
// binding so the engine evaluates, logs and scores it again under that
// revision. An operator decides this explicitly: a type-compatible field can
// still have changed meaning.
func (s AnomalyRegistryService) BindFeatureSetVersion(ctx context.Context, tenantID, versionID string) (anomaly.FeatureSetVersion, error) {
	p, err := s.human(ctx, tenantID, pick(s.WriteCapability, CapabilityAnomalyModelsWrite))
	if err != nil {
		return anomaly.FeatureSetVersion{}, err
	}
	if err := requireUUID(versionID, "version id"); err != nil {
		return anomaly.FeatureSetVersion{}, err
	}
	version, err := s.Queries.GetFeatureSetVersion(ctx, tenantID, versionID)
	if err != nil {
		return anomaly.FeatureSetVersion{}, err
	}
	model, err := s.tenantModel(ctx, tenantID)
	if err != nil {
		return anomaly.FeatureSetVersion{}, err
	}
	errs, err := s.validateFeatures(ctx, tenantID, model, version.ObjectType, version.Features)
	if err != nil {
		return anomaly.FeatureSetVersion{}, err
	}
	if len(errs) > 0 {
		return anomaly.FeatureSetVersion{}, anomaly.InvalidFeatureSet(fmt.Sprintf("feature set version is not valid for data model revision %q: ", model.RevisionID), errs)
	}
	now := s.Clock.Now().UTC()
	var out anomaly.FeatureSetVersion
	created := false
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := s.Store.InTx(store.RawTx())
		if _, err := tx.BumpGeneration(ctx, tenantID, now); err != nil {
			return err
		}
		v, err := tx.GetFeatureSetVersionForUpdate(ctx, tenantID, versionID)
		if err != nil {
			return err
		}
		b := anomaly.Binding{TenantID: tenantID, FeatureSetVersionID: versionID, ModelRevision: model.RevisionID,
			Source: anomaly.BindingSourceRevalidated, ValidatedAt: now, ValidatedBy: p.Subject}
		if created, err = tx.InsertBinding(ctx, b); err != nil {
			return err
		}
		if created {
			v.Bindings = append(v.Bindings, b)
		}
		out = v
		return nil
	})
	if err != nil {
		return anomaly.FeatureSetVersion{}, err
	}
	if created {
		s.refresh(ctx, tenantID)
	}
	return out, nil
}

// RevalidateAfterRevisionChange is the fail-safe behind the
// feature_set_revision_changed signal. The engine has already answered null
// and stopped logging the version under the new revision. If the new
// revision makes a feature invalid (a field removed or retyped, a profile
// gone), the version is disabled by the engine (actor
// anomaly.FailsafeActor) and feature_set_disabled_by_failsafe is raised; if
// it is still valid, it stays unbound until an operator re-binds it.
func (s AnomalyRegistryService) RevalidateAfterRevisionChange(ctx context.Context, tenantID, versionID, revision string) {
	logger := slog.Default().With("tenant_id", tenantID, "feature_set_version_id", versionID, "model_revision", revision)
	model, err := s.Model.GetTenantModel(ctx, tenantID)
	if err != nil {
		logger.Warn("anomaly fail-safe could not read the tenant model", "error", err)
		return
	}
	if model.RevisionID != revision {
		return // a newer revision is live; its own signal will follow
	}
	version, err := s.Queries.GetFeatureSetVersion(ctx, tenantID, versionID)
	if err != nil {
		logger.Warn("anomaly fail-safe could not read the version", "error", err)
		return
	}
	if !anomaly.FeatureSetStatusActive(version.Status) || version.BoundTo(revision) {
		return
	}
	errs, err := s.validateFeatures(ctx, tenantID, model, version.ObjectType, version.Features)
	if err != nil {
		logger.Warn("anomaly fail-safe validation failed", "error", err)
		return
	}
	if len(errs) == 0 {
		return
	}
	reason := fmt.Sprintf("disabled by the engine: data model revision %q invalidates the version: %s", revision, anomaly.JoinDetails(errs))
	if len(reason) > 2000 {
		reason = reason[:2000]
	}
	now := s.Clock.Now().UTC()
	disabled := false
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := s.Store.InTx(store.RawTx())
		if _, err := tx.BumpGeneration(ctx, tenantID, now); err != nil {
			return err
		}
		v, err := tx.GetFeatureSetVersionForUpdate(ctx, tenantID, versionID)
		if err != nil {
			return err
		}
		if !anomaly.FeatureSetStatusActive(v.Status) || v.BoundTo(revision) {
			return nil
		}
		disabled = true
		return tx.SetFeatureSetVersionStatus(ctx, tenantID, versionID, anomaly.FeatureSetStatusDisabled, reason, anomaly.FailsafeActor, now)
	})
	if err != nil {
		logger.Warn("anomaly fail-safe could not disable the version", "error", err)
		return
	}
	if disabled {
		logger.Warn("anomaly feature set version disabled by the fail-safe", "errors", errs)
		if s.Runtime != nil {
			s.Runtime.Raise(anomaly.SignalEvent{TenantID: tenantID, Kind: anomaly.SignalFeatureSetDisabled, SubjectType: anomaly.SubjectFeatureSetVersion,
				SubjectID: versionID, ModelRevision: revision, Detail: map[string]any{"errors": errs}})
		}
		s.refresh(ctx, tenantID)
	}
}

// --- aliases ------------------------------------------------------------------

type CreateAliasCommand struct {
	Name        string `json:"name"`
	ObjectType  string `json:"object_type"`
	Description string `json:"description,omitempty"`
	// FeatureSetID optionally names the training source (Phase 5): the
	// feature set whose versions train the alias's candidates.
	FeatureSetID string `json:"feature_set_id,omitempty"`
}

func (s AnomalyRegistryService) CreateAlias(ctx context.Context, tenantID string, cmd CreateAliasCommand) (anomaly.Alias, error) {
	p, err := s.human(ctx, tenantID, pick(s.WriteCapability, CapabilityAnomalyModelsWrite))
	if err != nil {
		return anomaly.Alias{}, err
	}
	cmd.Name, cmd.ObjectType, cmd.Description = strings.TrimSpace(cmd.Name), strings.TrimSpace(cmd.ObjectType), strings.TrimSpace(cmd.Description)
	if !asteval.ValidAnomalyAliasName(cmd.Name) {
		return anomaly.Alias{}, anomaly.Invalid("name must match %s", asteval.AnomalyAliasPattern())
	}
	if len(cmd.Description) > 2000 {
		return anomaly.Alias{}, anomaly.Invalid("description must be at most 2000 bytes")
	}
	model, err := s.tenantModel(ctx, tenantID)
	if err != nil {
		return anomaly.Alias{}, err
	}
	if table, ok := model.Tables[cmd.ObjectType]; !ok || table.Archived {
		return anomaly.Alias{}, anomaly.Invalid("object type %q is not an active table of the tenant model", cmd.ObjectType)
	}
	if cmd.FeatureSetID != "" {
		if err := requireUUID(cmd.FeatureSetID, "feature_set_id"); err != nil {
			return anomaly.Alias{}, err
		}
		set, err := s.Queries.GetFeatureSet(ctx, tenantID, cmd.FeatureSetID)
		if err != nil {
			return anomaly.Alias{}, err
		}
		if set.ObjectType != cmd.ObjectType {
			return anomaly.Alias{}, anomaly.Invalid("feature set %q scores %q records, not %q", set.Name, set.ObjectType, cmd.ObjectType)
		}
	}
	now := s.Clock.Now().UTC()
	alias := anomaly.Alias{TenantID: tenantID, ID: s.IDs.New().String(), Name: cmd.Name, ObjectType: cmd.ObjectType,
		Description: cmd.Description, FeatureSetID: cmd.FeatureSetID, Revision: 1, CreatedAt: now, CreatedBy: p.Subject, UpdatedAt: now}
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := s.Store.InTx(store.RawTx())
		if _, err := tx.BumpGeneration(ctx, tenantID, now); err != nil {
			return err
		}
		if _, found, err := tx.GetAliasByNameForUpdate(ctx, tenantID, cmd.Name); err != nil {
			return err
		} else if found {
			return anomaly.Conflict("alias %q already exists", cmd.Name)
		}
		if cmd.FeatureSetID != "" {
			if other, taken, err := tx.GetAliasByFeatureSetForUpdate(ctx, tenantID, cmd.FeatureSetID); err != nil {
				return err
			} else if taken {
				return anomaly.Conflict("the feature set already trains alias %q", other.Name)
			}
		}
		if err := tx.InsertAlias(ctx, alias); err != nil {
			return err
		}
		return tx.InsertAliasEvent(ctx, anomaly.AliasEvent{TenantID: tenantID, ID: s.IDs.New().String(), AliasID: alias.ID, Revision: 1,
			Action: anomaly.AliasActionCreate, ActorType: anomaly.ActorUser, ActorID: p.Subject, CreatedAt: now})
	})
	if err != nil {
		return anomaly.Alias{}, err
	}
	s.refresh(ctx, tenantID)
	return alias, nil
}

// AliasChangeCommand moves an alias pointer. Note is the reviewer's
// approval note (required). ExpectedRevision, when set, must equal the
// alias's current revision (optimistic concurrency for reviewers acting on
// what they saw).
type AliasChangeCommand struct {
	ModelID          string `json:"model_id,omitempty"`
	ExpectedRevision *int64 `json:"expected_revision,omitempty"`
	Note             string `json:"note"`
	// approvalID, set by ApproveCandidate, requires that this open approval
	// request is the one approved (it may not have been decided meanwhile).
	approvalID string
}

// AliasChangeResult is the alias after the change and its history entry.
type AliasChangeResult struct {
	Alias    anomaly.Alias
	Event    anomaly.AliasEvent
	Approval *anomaly.Approval
}

// ActivateAlias points the alias at a trained or shadow model, with the
// caller's approval. RollbackAlias points it back at the model the last
// activation replaced. DeactivateAlias clears it (anomaly_score answers
// null with no_active_model).
func (s AnomalyRegistryService) ActivateAlias(ctx context.Context, tenantID, aliasName string, cmd AliasChangeCommand) (AliasChangeResult, error) {
	return s.changeAlias(ctx, tenantID, aliasName, anomaly.AliasActionActivate, cmd)
}

func (s AnomalyRegistryService) RollbackAlias(ctx context.Context, tenantID, aliasName string, cmd AliasChangeCommand) (AliasChangeResult, error) {
	return s.changeAlias(ctx, tenantID, aliasName, anomaly.AliasActionRollback, cmd)
}

func (s AnomalyRegistryService) DeactivateAlias(ctx context.Context, tenantID, aliasName string, cmd AliasChangeCommand) (AliasChangeResult, error) {
	return s.changeAlias(ctx, tenantID, aliasName, anomaly.AliasActionDeactivate, cmd)
}

func (s AnomalyRegistryService) changeAlias(ctx context.Context, tenantID, aliasName, action string, cmd AliasChangeCommand) (AliasChangeResult, error) {
	p, err := s.human(ctx, tenantID, pick(s.ApproveCapability, CapabilityAnomalyModelsApprove))
	if err != nil {
		return AliasChangeResult{}, err
	}
	cmd.Note = strings.TrimSpace(cmd.Note)
	if cmd.Note == "" || len(cmd.Note) > 2000 {
		return AliasChangeResult{}, anomaly.Invalid("note is required (at most 2000 bytes): it is the approval record")
	}
	switch action {
	case anomaly.AliasActionActivate:
		if err := requireUUID(cmd.ModelID, "model_id"); err != nil {
			return AliasChangeResult{}, err
		}
	default:
		if cmd.ModelID != "" {
			return AliasChangeResult{}, anomaly.Invalid("model_id is only accepted by activate")
		}
	}
	now := s.Clock.Now().UTC()
	var result AliasChangeResult
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := s.Store.InTx(store.RawTx())
		// Lock order: registry state (tenant), alias, models by id, approval.
		if _, err := tx.BumpGeneration(ctx, tenantID, now); err != nil {
			return err
		}
		alias, found, err := tx.GetAliasByNameForUpdate(ctx, tenantID, aliasName)
		if err != nil {
			return err
		}
		if !found {
			return anomaly.NotFound("alias not found")
		}
		if cmd.ExpectedRevision != nil && *cmd.ExpectedRevision != alias.Revision {
			return anomaly.Conflict("alias revision is %d, not %d", alias.Revision, *cmd.ExpectedRevision)
		}
		target := cmd.ModelID
		if action == anomaly.AliasActionRollback {
			events, err := tx.LatestAliasEvents(ctx, tenantID, alias.ID, 1)
			if err != nil {
				return err
			}
			if len(events) == 0 || (events[0].Action != anomaly.AliasActionActivate && events[0].Action != anomaly.AliasActionRollback) || events[0].FromModelID == "" {
				return anomaly.Conflict("the alias's last change did not replace a model, so there is nothing to roll back to")
			}
			target = events[0].FromModelID
		}
		previous := alias.ActiveModelID
		if action == anomaly.AliasActionDeactivate && previous == "" {
			return anomaly.Conflict("alias has no active model")
		}
		if target != "" && target == previous {
			return anomaly.Conflict("alias already points to model %s", target)
		}
		// The alias's shadow candidates are locked with the two models: an
		// approval may supersede another candidate's open request.
		shadowIDs, err := tx.ShadowModelIDs(ctx, tenantID, alias.ID)
		if err != nil {
			return err
		}
		ids := []string{}
		for _, id := range append([]string{previous, target}, shadowIDs...) {
			if id != "" {
				ids = append(ids, id)
			}
		}
		models, err := tx.GetModelsForUpdate(ctx, tenantID, ids)
		if err != nil {
			return err
		}
		var approval *anomaly.Approval
		if target != "" {
			m, ok := models[target]
			if !ok {
				return anomaly.NotFound("model not found")
			}
			switch {
			case action == anomaly.AliasActionActivate && m.Status != anomaly.ModelStatusTrained && m.Status != anomaly.ModelStatusShadow:
				return anomaly.Conflict("only a trained or shadow model can be activated (model is %s)", m.Status)
			case action == anomaly.AliasActionRollback && m.Status != anomaly.ModelStatusRetired:
				return anomaly.Conflict("the rollback target is %s, not retired", m.Status)
			}
			version, err := tx.GetFeatureSetVersionForUpdate(ctx, tenantID, m.FeatureSetVersionID)
			if err != nil {
				return err
			}
			if version.ObjectType != alias.ObjectType {
				return anomaly.Conflict("model scores %q records but the alias is for %q", version.ObjectType, alias.ObjectType)
			}
			if version.Status != anomaly.FeatureSetStatusServing {
				return anomaly.Conflict("the model's feature set version is %s; set it to serving first", version.Status)
			}
			approval, err = s.recordApproval(ctx, tx, tenantID, alias.ID, target, previous, p.Subject, cmd.Note, cmd.approvalID, models, now)
			if err != nil {
				return err
			}
			if err := settleCandidate(ctx, tx, tenantID, target, anomaly.CandidateApproved, approval.Reason, approval.ID, now); err != nil {
				return err
			}
		} else if cmd.approvalID != "" {
			return anomaly.Conflict("approval is no longer open")
		}
		if previous != "" {
			if err := tx.SetModelStatus(ctx, tenantID, previous, anomaly.ModelStatusRetired, "replaced on alias "+alias.Name, p.Subject, now); err != nil {
				return err
			}
		}
		if target != "" {
			if err := tx.SetModelStatus(ctx, tenantID, target, anomaly.ModelStatusActive, "", p.Subject, now); err != nil {
				return err
			}
		}
		alias.Revision++
		alias.ActiveModelID = target
		alias.UpdatedAt = now
		if err := tx.SetAliasPointer(ctx, tenantID, alias.ID, target, alias.Revision, now); err != nil {
			return err
		}
		event := anomaly.AliasEvent{TenantID: tenantID, ID: s.IDs.New().String(), AliasID: alias.ID, Revision: alias.Revision,
			Action: action, FromModelID: previous, ToModelID: target, ActorType: anomaly.ActorUser, ActorID: p.Subject,
			Reason: cmd.Note, CreatedAt: now}
		if approval != nil {
			event.ApprovalID = approval.ID
		}
		if err := tx.InsertAliasEvent(ctx, event); err != nil {
			return err
		}
		result = AliasChangeResult{Alias: alias, Event: event, Approval: approval}
		return nil
	})
	if err != nil {
		return AliasChangeResult{}, err
	}
	s.refresh(ctx, tenantID)
	return result, nil
}

// recordApproval approves the open Phase 5 request for this model, or
// supersedes an open request for another model and records a direct manual
// approval. The approver is the verified token subject.
func (s AnomalyRegistryService) recordApproval(ctx context.Context, tx ports.AnomalyRegistryTx, tenantID, aliasID, modelID, previous, subject, note, requiredApprovalID string,
	locked map[string]anomaly.ModelRecord, now time.Time) (*anomaly.Approval, error) {
	open, found, err := tx.GetOpenApprovalForUpdate(ctx, tenantID, aliasID)
	if err != nil {
		return nil, err
	}
	if requiredApprovalID != "" && (!found || open.ID != requiredApprovalID || open.ModelID != modelID) {
		return nil, anomaly.Conflict("approval %s is no longer the open request of the alias", requiredApprovalID)
	}
	if found {
		// Any pointer change settles the alias's open request: the
		// reviewer-facing signal is resolved with it.
		if err := tx.ResolveSignals(ctx, tenantID, anomaly.SignalApprovalPending, aliasID, subject, now); err != nil {
			return nil, err
		}
	}
	if found && open.ModelID == modelID {
		if err := tx.DecideApprovalWithReason(ctx, tenantID, open.ID, anomaly.ApprovalStatusApproved, subject, "", note, now); err != nil {
			return nil, err
		}
		open.Status, open.DecidedAt, open.DecidedBy, open.DecisionNote = anomaly.ApprovalStatusApproved, &now, subject, note
		return &open, nil
	}
	if found {
		reason := "superseded by a manual approval of model " + modelID
		if err := tx.DecideApprovalWithReason(ctx, tenantID, open.ID, anomaly.ApprovalStatusSuperseded, "", "superseded", reason, now); err != nil {
			return nil, err
		}
		// The superseded request's candidate leaves shadow (its evidence
		// compared it with a model that is no longer active).
		if m, ok := locked[open.ModelID]; ok && m.Status == anomaly.ModelStatusShadow {
			if err := tx.SetModelStatus(ctx, tenantID, open.ModelID, anomaly.ModelStatusRetired, reason, subject, now); err != nil {
				return nil, err
			}
		}
		if err := settleCandidate(ctx, tx, tenantID, open.ModelID, anomaly.CandidateSuperseded, reason, "", now); err != nil {
			return nil, err
		}
	}
	a := anomaly.Approval{TenantID: tenantID, ID: s.IDs.New().String(), AliasID: aliasID, ModelID: modelID, PreviousModelID: previous,
		Reason: anomaly.ApprovalReasonManual, Status: anomaly.ApprovalStatusApproved, RequestedAt: now, RequestedBy: subject,
		DecidedAt: &now, DecidedBy: subject, DecisionNote: note}
	if err := tx.InsertApproval(ctx, a); err != nil {
		return nil, err
	}
	return &a, nil
}

// ModelStatusCommand rejects or retires a model that is not active.
type ModelStatusCommand struct {
	Status string `json:"status"`
	Note   string `json:"note"`
}

func (s AnomalyRegistryService) SetModelStatus(ctx context.Context, tenantID, modelID string, cmd ModelStatusCommand) (anomaly.ModelRecord, error) {
	p, err := s.human(ctx, tenantID, pick(s.ApproveCapability, CapabilityAnomalyModelsApprove))
	if err != nil {
		return anomaly.ModelRecord{}, err
	}
	if err := requireUUID(modelID, "model id"); err != nil {
		return anomaly.ModelRecord{}, err
	}
	cmd.Note = strings.TrimSpace(cmd.Note)
	if cmd.Note == "" || len(cmd.Note) > 2000 {
		return anomaly.ModelRecord{}, anomaly.Invalid("note is required (at most 2000 bytes)")
	}
	if cmd.Status != anomaly.ModelStatusRejected && cmd.Status != anomaly.ModelStatusRetired {
		return anomaly.ModelRecord{}, anomaly.Invalid("status must be rejected or retired; activation goes through the alias")
	}
	now := s.Clock.Now().UTC()
	var out anomaly.ModelRecord
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := s.Store.InTx(store.RawTx())
		if _, err := tx.BumpGeneration(ctx, tenantID, now); err != nil {
			return err
		}
		models, err := tx.GetModelsForUpdate(ctx, tenantID, []string{modelID})
		if err != nil {
			return err
		}
		m, ok := models[modelID]
		if !ok {
			return anomaly.NotFound("model not found")
		}
		if m.Status == anomaly.ModelStatusActive {
			return anomaly.Conflict("an active model leaves service only through its alias (deactivate or activate another model)")
		}
		if !anomaly.CanTransitionModel(m.Status, cmd.Status) {
			return anomaly.Conflict("model cannot move from %s to %s", m.Status, cmd.Status)
		}
		if m.ShadowAliasID != "" {
			// A candidate taken out of shadow directly: its open approval
			// request (if any) is settled with it.
			open, found, err := tx.GetOpenApprovalForUpdate(ctx, tenantID, m.ShadowAliasID)
			if err != nil {
				return err
			}
			if found && open.ModelID == modelID {
				status, reason := anomaly.ApprovalStatusSuperseded, "superseded"
				if cmd.Status == anomaly.ModelStatusRejected {
					status, reason = anomaly.ApprovalStatusRejected, "other"
				}
				if err := tx.DecideApprovalWithReason(ctx, tenantID, open.ID, status, p.Subject, reason, cmd.Note, now); err != nil {
					return err
				}
				if err := tx.ResolveSignals(ctx, tenantID, anomaly.SignalApprovalPending, m.ShadowAliasID, p.Subject, now); err != nil {
					return err
				}
			}
		}
		if err := tx.SetModelStatus(ctx, tenantID, modelID, cmd.Status, cmd.Note, p.Subject, now); err != nil {
			return err
		}
		settled := anomaly.CandidateWithdrawn
		if cmd.Status == anomaly.ModelStatusRejected {
			settled = anomaly.CandidateRejected
		}
		if err := settleCandidate(ctx, tx, tenantID, modelID, settled, "model "+cmd.Status+" directly: "+cmd.Note, "", now); err != nil {
			return err
		}
		m.Status, m.StatusReason, m.StatusChangedAt, m.StatusChangedBy = cmd.Status, cmd.Note, now, p.Subject
		out = m
		return nil
	})
	if err != nil {
		return anomaly.ModelRecord{}, err
	}
	s.refresh(ctx, tenantID)
	return out, nil
}

// --- artifact submission (trainer) ------------------------------------------

// SubmitModelCommand is one artifact submission. Artifact is the exact
// bytes; Checksum must be "sha256:<hex>" of them. SubmissionID makes the
// call idempotent. Every submission names the training request it answers
// (TrainingRequestID) and carries the lease token of the current claim
// (LeaseToken); the token is never logged or echoed.
type SubmitModelCommand struct {
	SubmissionID        string
	FeatureSetVersionID string
	Checksum            string
	TrainingRequestID   string
	LeaseToken          string
	Artifact            []byte
}

// SubmitModelResult reports the stored model. Created is false for an
// idempotent replay. A model that failed its parity check is stored as
// rejected with the failing vector in ParityResult (Model.Accepted() is
// false).
type SubmitModelResult struct {
	Model   anomaly.ModelRecord
	Created bool
}

// SubmissionStateError is a trainer-protocol refusal that names an existing
// submission (submission_conflict, training_request_has_model): the trainer
// reads its status from the error instead of inferring it.
type SubmissionStateError struct {
	Err        *anomaly.Error
	Submission anomaly.ModelRecord
}

func (e *SubmissionStateError) Error() string { return e.Err.Message }

// Unwrap exposes the coded error (status mapping and errors.As callers).
func (e *SubmissionStateError) Unwrap() error { return e.Err }

func submissionState(code string, m anomaly.ModelRecord, format string, args ...any) error {
	m.Artifact = nil
	return &SubmissionStateError{Err: &anomaly.Error{Code: code, Message: fmt.Sprintf(format, args...)}, Submission: m}
}

type parityResult struct {
	Passed  bool                   `json:"passed"`
	Vectors int                    `json:"vectors"`
	Failure *anomaly.ParityFailure `json:"failure,omitempty"`
}

// SubmitModel verifies and stores an artifact: checksum, size, format,
// limits, binding to the feature set version (id and content hash, input
// names and impute values) and the parity vectors.
//
// Idempotency: a replay of the same submission id with the same checksum,
// version and training request returns the stored model (200); any other
// reuse of the id is submission_conflict carrying the stored submission.
//
// Every submission is fenced by a training request's lease: a model enters
// the registry (and possibly shadow) only as the answer to a request the
// scheduler issued and the caller claimed. There is no unsolicited path: a
// submission without Anomaly-Training-Request-Id is invalid_request.
// LeaseToken must hold the request under the lease rules (see leaseHeld),
// checked first without a lock (so a stale trainer learns lease_lost before
// the artifact is parsed) and again, authoritatively, with the request row
// locked in the transaction that inserts the model (replays included). A
// reclaim that races the submission therefore either runs first (the
// submission sees the request pending or claimed under another token:
// lease_lost, nothing stored) or skips the locked row (the model lands
// under the still-valid lease). A request has at most one accepted model:
// a later submission for it is training_request_has_model carrying the
// accepted one. Parity-rejected submissions are stored for audit and do not
// count.
//
// Lock order (one transaction): registry state (BumpGeneration) -> training
// request -> alias -> shadow models (id order) -> feature set version ->
// candidate evaluations (enterShadow). Claim, reclaim, heartbeat and
// complete lock training request rows first and nothing that a submission
// locks before its request row.
func (s AnomalyRegistryService) SubmitModel(ctx context.Context, tenantID string, cmd SubmitModelCommand) (SubmitModelResult, error) {
	p, err := s.service(ctx, tenantID)
	if err != nil {
		return SubmitModelResult{}, err
	}
	if err := requireUUID(cmd.SubmissionID, "submission_id"); err != nil {
		return SubmitModelResult{}, err
	}
	if err := requireUUID(cmd.FeatureSetVersionID, "feature_set_version_id"); err != nil {
		return SubmitModelResult{}, err
	}
	if cmd.TrainingRequestID == "" {
		return SubmitModelResult{}, anomaly.Invalid("a submission must answer a claimed training request: send Anomaly-Training-Request-Id and the claim's Anomaly-Lease-Token")
	}
	if err := requireUUID(cmd.TrainingRequestID, "training_request_id"); err != nil {
		return SubmitModelResult{}, err
	}
	if err := requireUUID(cmd.LeaseToken, "Anomaly-Lease-Token"); err != nil {
		return SubmitModelResult{}, anomaly.Invalid("a submission for a training request needs the Anomaly-Lease-Token header: the claim's lease token (nonzero lowercase UUID)")
	}
	limits := s.limits()
	if len(cmd.Artifact) == 0 || len(cmd.Artifact) > limits.MaxBytes {
		return SubmitModelResult{}, anomaly.Invalid("artifact must be 1 to %d bytes", limits.MaxBytes)
	}
	if got := anomaly.Checksum(cmd.Artifact); got != cmd.Checksum {
		return SubmitModelResult{}, &anomaly.Error{Code: "checksum_mismatch", Message: fmt.Sprintf("artifact checksum is %s, not %s", got, cmd.Checksum)}
	}
	{
		// Fail fast, without a lock, before parsing and compiling. The lease
		// is judged by the database clock, like every lease check.
		req, dbNow, err := s.Queries.GetTrainingRequestLease(ctx, tenantID, cmd.TrainingRequestID)
		if err != nil {
			if isCode(err, "not_found") {
				return SubmitModelResult{}, anomaly.Invalid("training_request_id does not name a training request of this tenant")
			}
			return SubmitModelResult{}, err
		}
		if req.FeatureSetVersionID != cmd.FeatureSetVersionID {
			return SubmitModelResult{}, anomaly.Invalid("training_request_id does not name a training request of this feature set version")
		}
		if err := leaseHeld(req, cmd.LeaseToken, dbNow); err != nil {
			return SubmitModelResult{}, err
		}
	}
	artifact, err := anomaly.ParseArtifact(cmd.Artifact, limits)
	if err != nil {
		return SubmitModelResult{}, err
	}
	if artifact.FeatureSet.VersionID != cmd.FeatureSetVersionID {
		return SubmitModelResult{}, anomaly.Invalid("artifact feature_set.version_id is %s, not %s", artifact.FeatureSet.VersionID, cmd.FeatureSetVersionID)
	}
	version, err := s.Queries.GetFeatureSetVersion(ctx, tenantID, cmd.FeatureSetVersionID)
	if err != nil {
		return SubmitModelResult{}, err
	}
	if err := artifact.CheckInputsMatch(version.ID, version.ContentHash, version.Features); err != nil {
		return SubmitModelResult{}, err
	}
	compiled, err := anomaly.Compile(artifact)
	if err != nil {
		return SubmitModelResult{}, anomaly.Invalid("artifact cannot be compiled: %v", err)
	}
	parity := parityResult{Passed: true, Vectors: len(artifact.Parity.Vectors)}
	status, statusReason := anomaly.ModelStatusTrained, ""
	if perr := anomaly.VerifyParity(compiled, artifact.Parity); perr != nil {
		var failure *anomaly.ParityFailure
		if !errors.As(perr, &failure) {
			return SubmitModelResult{}, perr
		}
		parity = parityResult{Passed: false, Vectors: len(artifact.Parity.Vectors), Failure: failure}
		status, statusReason = anomaly.ModelStatusRejected, "parity check failed on submission: "+failure.Error()
		if len(statusReason) > 2000 {
			statusReason = statusReason[:2000]
		}
	}
	parityJSON, err := json.Marshal(parity)
	if err != nil {
		return SubmitModelResult{}, err
	}
	metadata, err := artifact.TrainingMetadataJSON()
	if err != nil {
		return SubmitModelResult{}, err
	}
	now := s.Clock.Now().UTC()
	record := anomaly.ModelRecord{
		TenantID: tenantID, ID: s.IDs.New().String(), FeatureSetVersionID: version.ID, Family: artifact.Model.Family,
		Format: anomaly.ArtifactFormatTag, Artifact: cmd.Artifact, ArtifactBytes: len(cmd.Artifact), Checksum: cmd.Checksum,
		SubmissionID: cmd.SubmissionID, TrainingRequestID: cmd.TrainingRequestID, TrainingMetadata: metadata,
		NumTrees: compiled.NumTrees(), NumInputs: compiled.NumInputs(), NumNodes: compiled.NumNodes(),
		ParityVectors: len(artifact.Parity.Vectors), ParityResult: parityJSON, Status: status, StatusReason: statusReason,
		SubmittedAt: now, SubmittedBy: p.Subject, StatusChangedAt: now, StatusChangedBy: p.Subject,
	}
	result := SubmitModelResult{Model: record, Created: true}
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := s.Store.InTx(store.RawTx())
		if _, err := tx.BumpGeneration(ctx, tenantID, now); err != nil {
			return err
		}
		// The training request is locked before the alias, models and
		// version: claim and reclaim hold request rows and, when they update
		// a row twice in one transaction, take KEY SHARE locks on its alias
		// and version through the foreign-key checks; locking the request
		// last here deadlocked against them.
		req, dbNow, err := tx.GetTrainingRequestForUpdate(ctx, tenantID, cmd.TrainingRequestID)
		if err != nil {
			return err
		}
		// The lease fence: checked with the row locked until commit, by the
		// database clock read once the lock was granted.
		if err := leaseHeld(req, cmd.LeaseToken, dbNow); err != nil {
			return err
		}
		// The registry state lock serializes the tenant's submissions, so
		// this read sees every committed use of the id.
		existing, found, err := tx.GetModelBySubmission(ctx, tenantID, cmd.SubmissionID)
		if err != nil {
			return err
		}
		if found {
			if existing.Checksum != cmd.Checksum || existing.FeatureSetVersionID != cmd.FeatureSetVersionID ||
				existing.TrainingRequestID != cmd.TrainingRequestID {
				return submissionState(anomaly.CodeSubmissionConflict, existing,
					"submission_id %s is already stored for a different artifact, version or training request", cmd.SubmissionID)
			}
			result = SubmitModelResult{Model: existing, Created: false} // identical replay
			return nil
		}
		accepted, found, err := tx.GetAcceptedModelOfTrainingRequest(ctx, tenantID, req.ID)
		if err != nil {
			return err
		}
		if found {
			return submissionState(anomaly.CodeTrainingRequestHasModel, accepted,
				"training request %s already has an accepted model (submission %s); complete succeeded with that submission", req.ID, accepted.SubmissionID)
		}
		if req.Approximate && !artifact.Training.Approximate {
			return anomaly.Invalid("the training request is approximate (backfilled vectors in its window); the artifact must declare training.approximate = true")
		}
		record.Approximate = artifact.Training.Approximate || req.Approximate
		shadowAlias, err := s.enterShadow(ctx, tx, &record, version, p.Subject, now)
		if err != nil {
			return err
		}
		if err := tx.InsertModel(ctx, record); err != nil {
			return err
		}
		result.Model = record
		if shadowAlias == "" {
			return nil
		}
		return tx.InsertCandidateEvaluation(ctx, anomaly.CandidateEvaluation{TenantID: tenantID, ModelID: record.ID, AliasID: shadowAlias,
			FeatureSetVersionID: version.ID, Status: anomaly.CandidateShadowing, ShadowStartedAt: now, UpdatedAt: now})
	})
	if err != nil {
		return SubmitModelResult{}, err
	}
	if result.Created && result.Model.Status == anomaly.ModelStatusShadow {
		s.refresh(ctx, tenantID)
	}
	result.Model.Artifact = nil
	if result.Created && !parity.Passed && s.Runtime != nil {
		s.Runtime.countTraining("parity", "submission", 1)
		s.Runtime.Raise(anomaly.SignalEvent{TenantID: tenantID, Kind: anomaly.SignalArtifactParityFailed, SubjectType: anomaly.SubjectModel,
			SubjectID: record.ID, Detail: map[string]any{"stage": "submission", "failure": parity.Failure}})
	}
	if result.Created && result.Model.ShadowSkipReason != "" && s.Runtime != nil {
		// The request will complete succeeded, but no gate will judge this
		// model: say so to operators (the API reports shadow_state
		// not_shadowing on the model and its training request).
		s.Runtime.countTraining("not_shadowing", result.Model.ShadowSkipReason, 1)
		s.Runtime.Raise(anomaly.SignalEvent{TenantID: tenantID, Kind: anomaly.SignalModelNotShadowing, SubjectType: anomaly.SubjectModel,
			SubjectID: result.Model.ID, At: now, Detail: map[string]any{"reason": result.Model.ShadowSkipReason,
				"training_request_id": result.Model.TrainingRequestID, "feature_set_version_id": result.Model.FeatureSetVersionID}})
		slog.Default().Warn("anomaly model accepted without entering shadow", "tenant_id", tenantID, "model_id", result.Model.ID,
			"reason", result.Model.ShadowSkipReason)
	}
	return result, nil
}

// GetSubmission is the trainer's status read of a submission id (service
// principal with anomaly-models:submit, path tenant = token tenant). It
// answers whether the engine accepted it, its current status and checksum,
// and the training request it was submitted for.
func (s AnomalyRegistryService) GetSubmission(ctx context.Context, tenantID, submissionID string) (anomaly.ModelRecord, error) {
	if _, err := s.service(ctx, tenantID); err != nil {
		return anomaly.ModelRecord{}, err
	}
	if err := requireUUID(submissionID, "submission_id"); err != nil {
		return anomaly.ModelRecord{}, err
	}
	m, found, err := s.Queries.GetModelBySubmission(ctx, tenantID, submissionID)
	if err != nil {
		return anomaly.ModelRecord{}, err
	}
	if !found {
		return anomaly.ModelRecord{}, anomaly.NotFound("submission not found")
	}
	return m, nil
}

// --- reads and signals ------------------------------------------------------

func (s AnomalyRegistryService) reader(ctx context.Context, tenantID string) error {
	_, err := s.human(ctx, tenantID, pick(s.ReadCapability, CapabilityAnomalyModelsRead))
	return err
}

func (s AnomalyRegistryService) ListFeatureSets(ctx context.Context, tenantID string, page ports.AnomalyPage) ([]anomaly.FeatureSet, string, error) {
	if err := s.reader(ctx, tenantID); err != nil {
		return nil, "", err
	}
	return s.Queries.ListFeatureSets(ctx, tenantID, page)
}

func (s AnomalyRegistryService) GetFeatureSet(ctx context.Context, tenantID, id string) (anomaly.FeatureSet, error) {
	if err := s.reader(ctx, tenantID); err != nil {
		return anomaly.FeatureSet{}, err
	}
	if err := requireUUID(id, "feature set id"); err != nil {
		return anomaly.FeatureSet{}, err
	}
	return s.Queries.GetFeatureSet(ctx, tenantID, id)
}

func (s AnomalyRegistryService) ListFeatureSetVersions(ctx context.Context, tenantID, featureSetID string, page ports.AnomalyPage) ([]anomaly.FeatureSetVersion, string, error) {
	if err := s.reader(ctx, tenantID); err != nil {
		return nil, "", err
	}
	if err := requireUUID(featureSetID, "feature set id"); err != nil {
		return nil, "", err
	}
	return s.Queries.ListFeatureSetVersions(ctx, tenantID, featureSetID, page)
}

func (s AnomalyRegistryService) GetFeatureSetVersion(ctx context.Context, tenantID, id string) (anomaly.FeatureSetVersion, error) {
	if err := s.reader(ctx, tenantID); err != nil {
		return anomaly.FeatureSetVersion{}, err
	}
	if err := requireUUID(id, "version id"); err != nil {
		return anomaly.FeatureSetVersion{}, err
	}
	return s.Queries.GetFeatureSetVersion(ctx, tenantID, id)
}

func (s AnomalyRegistryService) ListAliases(ctx context.Context, tenantID string, page ports.AnomalyPage) ([]anomaly.Alias, string, error) {
	if err := s.reader(ctx, tenantID); err != nil {
		return nil, "", err
	}
	return s.Queries.ListAliases(ctx, tenantID, page)
}

func (s AnomalyRegistryService) GetAlias(ctx context.Context, tenantID, name string) (anomaly.Alias, error) {
	if err := s.reader(ctx, tenantID); err != nil {
		return anomaly.Alias{}, err
	}
	a, found, err := s.Queries.GetAliasByName(ctx, tenantID, name)
	if err != nil {
		return anomaly.Alias{}, err
	}
	if !found {
		return anomaly.Alias{}, anomaly.NotFound("alias not found")
	}
	return a, nil
}

func (s AnomalyRegistryService) ListAliasEvents(ctx context.Context, tenantID, name string, page ports.AnomalyPage) ([]anomaly.AliasEvent, string, error) {
	a, err := s.GetAlias(ctx, tenantID, name)
	if err != nil {
		return nil, "", err
	}
	return s.Queries.ListAliasEvents(ctx, tenantID, a.ID, page)
}

func (s AnomalyRegistryService) ListModels(ctx context.Context, tenantID, versionID string, page ports.AnomalyPage) ([]anomaly.ModelRecord, string, error) {
	if err := s.reader(ctx, tenantID); err != nil {
		return nil, "", err
	}
	if err := requireUUID(versionID, "feature_set_version_id"); err != nil {
		return nil, "", err
	}
	return s.Queries.ListModels(ctx, tenantID, versionID, page)
}

func (s AnomalyRegistryService) GetModel(ctx context.Context, tenantID, id string) (anomaly.ModelRecord, error) {
	if err := s.reader(ctx, tenantID); err != nil {
		return anomaly.ModelRecord{}, err
	}
	if err := requireUUID(id, "model id"); err != nil {
		return anomaly.ModelRecord{}, err
	}
	return s.Queries.GetModel(ctx, tenantID, id)
}

func (s AnomalyRegistryService) ListSignals(ctx context.Context, tenantID string, openOnly bool, page ports.AnomalyPage) ([]anomaly.Signal, string, error) {
	if err := s.reader(ctx, tenantID); err != nil {
		return nil, "", err
	}
	return s.Queries.ListSignals(ctx, tenantID, openOnly, page)
}

// ResolveSignal closes an open signal; the next occurrence opens a new one.
func (s AnomalyRegistryService) ResolveSignal(ctx context.Context, tenantID, id string) error {
	p, err := s.human(ctx, tenantID, pick(s.WriteCapability, CapabilityAnomalyModelsWrite))
	if err != nil {
		return err
	}
	if err := requireUUID(id, "signal id"); err != nil {
		return err
	}
	now := s.Clock.Now().UTC()
	return s.Tx.Run(ctx, func(store ports.MutationStore) error {
		ok, err := s.Store.InTx(store.RawTx()).ResolveSignal(ctx, tenantID, id, p.Subject, now)
		if err != nil {
			return err
		}
		if !ok {
			return anomaly.NotFound("open signal not found")
		}
		return nil
	})
}
