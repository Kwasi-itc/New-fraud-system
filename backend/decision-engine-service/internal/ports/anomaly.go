package ports

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
)

// AnomalyRegistryLoad is everything one tenant's in-memory registry snapshot
// is built from, read in one repeatable-read transaction.
type AnomalyRegistryLoad struct {
	Generation int64
	// Versions are the collecting/serving versions plus every version an
	// alias's active model is bound to (any status), with their bindings.
	Versions []anomaly.FeatureSetVersion
	Aliases  []anomaly.Alias
	// Models are the active models of the aliases, with artifact bytes.
	Models []anomaly.ModelRecord
	// Shadows are the shadow (candidate) models of the aliases, with artifact
	// bytes unless cached; at most two per alias by construction.
	Shadows []anomaly.ModelRecord
}

// AnomalyRegistryReader is the engine's read side of the registry. None of
// it runs on the decision path: snapshots are loaded on first use and on
// generation change, and decisions read only memory.
type AnomalyRegistryReader interface {
	// LoadTenantRegistry reads the snapshot inputs. Artifact bytes are not
	// read for models in cachedModels (models are immutable, so a model
	// compiled earlier is reused).
	LoadTenantRegistry(ctx context.Context, tenantID string, cachedModels map[string]bool) (AnomalyRegistryLoad, error)
	// RegistryGenerations returns the current generation of each given
	// tenant (tenants without a registry row are absent).
	RegistryGenerations(ctx context.Context, tenantIDs []string) (map[string]int64, error)
	// FeatureLogHorizon is the exclusive end of the newest feature-log
	// partition (zero when none exists).
	FeatureLogHorizon(ctx context.Context) (time.Time, error)
	// ShadowScoreHorizon is the exclusive end of the newest shadow-score
	// partition (zero when none exists).
	ShadowScoreHorizon(ctx context.Context) (time.Time, error)
}

// AnomalyShadowScoreWriter stores shadow scores. It runs outside every
// decision transaction (the runtime's asynchronous writer calls it after
// the decisions committed).
type AnomalyShadowScoreWriter interface {
	WriteShadowScores(ctx context.Context, rows []anomaly.ShadowScore) error
}

// AnomalyFeatureLogWriter writes the decision's feature vectors inside the
// decision transaction.
//
// WriteFeatureLog runs the insert under a savepoint of tx, so a failed
// insert never aborts the decision transaction. It returns nil when the
// rows are written; a *FeatureLogWriteError when the insert failed and only
// the feature-log rows were rolled back (tx stays usable, the decision
// proceeds without its vectors); any other error when tx itself can no
// longer be used (for example a broken connection), which fails the
// decision as any other write in it would.
type AnomalyFeatureLogWriter interface {
	WriteFeatureLog(ctx context.Context, tx pgx.Tx, rows []anomaly.LogRow) error
}

// FeatureLogWriteError reports a feature-log insert that failed and was
// rolled back to its savepoint: the decision transaction is intact.
type FeatureLogWriteError struct {
	Err error
}

func (e *FeatureLogWriteError) Error() string {
	return "feature log insert rolled back to its savepoint: " + e.Err.Error()
}

func (e *FeatureLogWriteError) Unwrap() error { return e.Err }

// AnomalyApprovalCounter reads the open-approval gauge for the runtime
// metrics (all tenants; an index-only count over the partial open-approval
// index, read at most once a minute per process).
type AnomalyApprovalCounter interface {
	CountOpenApprovals(ctx context.Context) (int64, error)
}

// AnomalyAliasReader resolves an alias for validation and publication.
type AnomalyAliasReader interface {
	GetAliasByName(ctx context.Context, tenantID, name string) (anomaly.Alias, bool, error)
}

// AnomalySignalWriter records operator signals (outside any decision
// transaction).
type AnomalySignalWriter interface {
	UpsertSignals(ctx context.Context, events []anomaly.SignalEvent) error
}

// AnomalyPage is a keyset page request.
type AnomalyPage struct {
	Limit int
	// After is the opaque keyset position returned as NextCursor.
	After string
}

// AnomalyQueries are the read-only registry queries of the authoring API.
type AnomalyQueries interface {
	ListFeatureSets(ctx context.Context, tenantID string, page AnomalyPage) ([]anomaly.FeatureSet, string, error)
	GetFeatureSet(ctx context.Context, tenantID, id string) (anomaly.FeatureSet, error)
	// ListFeatureSetEvents pages a feature set's metadata history (newest
	// first).
	ListFeatureSetEvents(ctx context.Context, tenantID, featureSetID string, page AnomalyPage) ([]anomaly.FeatureSetEvent, string, error)
	ListFeatureSetVersions(ctx context.Context, tenantID, featureSetID string, page AnomalyPage) ([]anomaly.FeatureSetVersion, string, error)
	GetFeatureSetVersion(ctx context.Context, tenantID, id string) (anomaly.FeatureSetVersion, error)
	ListAliases(ctx context.Context, tenantID string, page AnomalyPage) ([]anomaly.Alias, string, error)
	GetAliasByName(ctx context.Context, tenantID, name string) (anomaly.Alias, bool, error)
	ListAliasEvents(ctx context.Context, tenantID, aliasID string, page AnomalyPage) ([]anomaly.AliasEvent, string, error)
	ListModels(ctx context.Context, tenantID, featureSetVersionID string, page AnomalyPage) ([]anomaly.ModelRecord, string, error)
	GetModel(ctx context.Context, tenantID, id string) (anomaly.ModelRecord, error)
	// GetModelBySubmission is the trainer's status read of a submission.
	GetModelBySubmission(ctx context.Context, tenantID, submissionID string) (anomaly.ModelRecord, bool, error)
	ListSignals(ctx context.Context, tenantID string, openOnly bool, page AnomalyPage) ([]anomaly.Signal, string, error)

	// Phase 5 reads.
	GetAliasByID(ctx context.Context, tenantID, id string) (anomaly.Alias, error)
	GetAliasByFeatureSet(ctx context.Context, tenantID, featureSetID string) (anomaly.Alias, bool, error)
	GetSettings(ctx context.Context, tenantID, featureSetID string) (anomaly.SettingsRecord, bool, error)
	GetTrainingRequest(ctx context.Context, tenantID, id string) (anomaly.TrainingRequest, error)
	// GetTrainingRequestLease reads a request (no lock) with the database
	// clock at the read: the trainer protocol's fail-fast lease check uses
	// the same clock as the authoritative, locked check.
	GetTrainingRequestLease(ctx context.Context, tenantID, id string) (anomaly.TrainingRequest, time.Time, error)
	ListTrainingRequests(ctx context.Context, tenantID, featureSetVersionID string, page AnomalyPage) ([]anomaly.TrainingRequest, string, error)
	GetCandidateEvaluation(ctx context.Context, tenantID, modelID string) (anomaly.CandidateEvaluation, error)
	ListCandidateEvaluations(ctx context.Context, tenantID, aliasID string, page AnomalyPage) ([]anomaly.CandidateEvaluation, string, error)
	GetApproval(ctx context.Context, tenantID, id string) (anomaly.Approval, error)
	ListOpenApprovals(ctx context.Context, tenantID string) ([]anomaly.Approval, error)
	ListAliasApprovals(ctx context.Context, tenantID, aliasID string, page AnomalyPage) ([]anomaly.Approval, string, error)
	GetBackfill(ctx context.Context, tenantID, id string) (anomaly.Backfill, error)
	ListBackfills(ctx context.Context, tenantID, featureSetVersionID string, page AnomalyPage) ([]anomaly.Backfill, string, error)
}

// AnomalyLiveRule is one rule of a live scenario iteration that mentions an
// alias.
type AnomalyLiveRule struct {
	RuleID     string
	RuleName   string
	ScenarioID string
	Formula    []byte
}

// AnomalyBackfillDecision is one historical decision the backfill replays.
type AnomalyBackfillDecision struct {
	ID            string
	CreatedAt     time.Time
	ObjectType    string
	ObjectID      string
	ModelRevision string
	Fields        map[string]any
	HasFields     bool
}

// AnomalyPromotionReads are the bounded, indexed reads of the training
// scheduler, the gate and the backfill runner (worker side, outside any
// transaction).
type AnomalyPromotionReads interface {
	ListScheduleAliases(ctx context.Context, afterTenant, afterFeatureSet string, limit int) ([]anomaly.Alias, error)
	ActiveVersionsOfSet(ctx context.Context, tenantID, featureSetID string) ([]anomaly.FeatureSetVersion, error)
	LatestTrainingRequest(ctx context.Context, tenantID, featureSetVersionID string) (anomaly.TrainingRequest, bool, error)
	// CountLoggedRows counts feature-log rows of the version in [from, to),
	// stopping at limit.
	CountLoggedRows(ctx context.Context, tenantID, featureSetVersionID string, from, to time.Time, limit int64) (int64, error)
	HasShadowingCandidate(ctx context.Context, tenantID, aliasID string) (bool, error)
	BackfillCovers(ctx context.Context, tenantID, featureSetVersionID string, from, to time.Time) (bool, error)
	ListShadowingCandidates(ctx context.Context, limit int) ([]anomaly.CandidateEvaluation, error)
	// CountShadowSamples counts shadow rows of a model since from, stopping
	// at limit.
	CountShadowSamples(ctx context.Context, tenantID, modelID string, from time.Time, limit int) (int, error)
	// ReadGateSample reads the newest shadow rows of a model in [from, to)
	// with their training-exclusion status, at most limit rows.
	ReadGateSample(ctx context.Context, tenantID, modelID string, from, to time.Time, limit int) ([]anomaly.GateSample, error)
	LiveRulesMentioning(ctx context.Context, tenantID, objectType, alias string, limit int) ([]AnomalyLiveRule, bool, error)
	NextBackfill(ctx context.Context) (anomaly.Backfill, bool, error)
	BackfillDecisions(ctx context.Context, tenantID string, afterCreatedAt time.Time, afterID string, windowEnd time.Time, limit int) ([]AnomalyBackfillDecision, error)
}

// AnomalyRegistryTx is the mutation side, bound to one transaction. Every
// mutation transaction calls BumpGeneration first: it is the tenant's first
// lock, so registry mutations of a tenant serialize in a fixed order.
type AnomalyRegistryTx interface {
	BumpGeneration(ctx context.Context, tenantID string, at time.Time) (int64, error)

	GetFeatureSetByNameForUpdate(ctx context.Context, tenantID, name string) (anomaly.FeatureSet, bool, error)
	GetFeatureSetForUpdate(ctx context.Context, tenantID, id string) (anomaly.FeatureSet, error)
	FeatureSetNameTaken(ctx context.Context, tenantID, name, exceptID string) (bool, error)
	// UpdateFeatureSetMetadata stores name/description at set.Revision and
	// appends the audit event; a revision that moved is a conflict.
	UpdateFeatureSetMetadata(ctx context.Context, set anomaly.FeatureSet, event anomaly.FeatureSetEvent) error
	InsertFeatureSet(ctx context.Context, set anomaly.FeatureSet) error
	SetFeatureSetLatestVersion(ctx context.Context, tenantID, id string, version int) error
	FindVersionByHash(ctx context.Context, tenantID, featureSetID, hash string) (anomaly.FeatureSetVersion, bool, error)
	CountActiveVersions(ctx context.Context, tenantID, objectType string) (int, error)
	InsertFeatureSetVersion(ctx context.Context, v anomaly.FeatureSetVersion) error
	InsertBinding(ctx context.Context, b anomaly.Binding) (bool, error)
	GetFeatureSetVersionForUpdate(ctx context.Context, tenantID, id string) (anomaly.FeatureSetVersion, error)
	SetFeatureSetVersionStatus(ctx context.Context, tenantID, id, status, reason, actor string, at time.Time) error

	InsertAlias(ctx context.Context, a anomaly.Alias) error
	GetAliasByNameForUpdate(ctx context.Context, tenantID, name string) (anomaly.Alias, bool, error)
	SetAliasPointer(ctx context.Context, tenantID, id string, activeModelID string, revision int64, at time.Time) error
	InsertAliasEvent(ctx context.Context, e anomaly.AliasEvent) error
	// LatestAliasEvents returns the newest events of an alias (newest first).
	LatestAliasEvents(ctx context.Context, tenantID, aliasID string, limit int) ([]anomaly.AliasEvent, error)

	// GetModelsForUpdate locks the given models in id order (without
	// artifact bytes).
	GetModelsForUpdate(ctx context.Context, tenantID string, ids []string) (map[string]anomaly.ModelRecord, error)
	GetModelBySubmission(ctx context.Context, tenantID, submissionID string) (anomaly.ModelRecord, bool, error)
	// GetAcceptedModelOfTrainingRequest returns the request's accepted
	// (parity-passed) model; call it with the request row locked.
	GetAcceptedModelOfTrainingRequest(ctx context.Context, tenantID, requestID string) (anomaly.ModelRecord, bool, error)
	InsertModel(ctx context.Context, m anomaly.ModelRecord) error
	SetModelStatus(ctx context.Context, tenantID, id, status, reason, actor string, at time.Time) error

	GetOpenApprovalForUpdate(ctx context.Context, tenantID, aliasID string) (anomaly.Approval, bool, error)
	InsertApproval(ctx context.Context, a anomaly.Approval) error
	DecideApproval(ctx context.Context, tenantID, id, status, decidedBy, note string, at time.Time) error

	ResolveSignal(ctx context.Context, tenantID, id, actor string, at time.Time) (bool, error)

	// Phase 5 mutations. Lock order inside a registry transaction:
	// registry state (BumpGeneration) -> training request -> alias ->
	// models (id order) -> feature set version -> approval -> candidate
	// evaluations -> settings. The training request precedes the alias and
	// version because the trainer's claim and reclaim (which take no
	// registry state lock) hold request rows and, when one transaction
	// updates a request row twice, the foreign-key checks take KEY SHARE
	// locks on that request's version and alias rows. Heartbeat and
	// complete lock only the request row (complete then upserts a signal).
	GetAliasByFeatureSetForUpdate(ctx context.Context, tenantID, featureSetID string) (anomaly.Alias, bool, error)
	GetAliasByIDForUpdate(ctx context.Context, tenantID, id string) (anomaly.Alias, error)
	SetAliasTrainingSource(ctx context.Context, tenantID, aliasID, featureSetID string, at time.Time) error
	// ShadowModelIDs lists the shadow models of an alias (no lock; lock them
	// with GetModelsForUpdate in id order).
	ShadowModelIDs(ctx context.Context, tenantID, aliasID string) ([]string, error)
	GetApprovalForUpdate(ctx context.Context, tenantID, id string) (anomaly.Approval, error)
	DecideApprovalWithReason(ctx context.Context, tenantID, id, status, decidedBy, reasonCode, note string, at time.Time) error
	InsertCandidateEvaluation(ctx context.Context, e anomaly.CandidateEvaluation) error
	GetCandidateEvaluationForUpdate(ctx context.Context, tenantID, modelID string) (anomaly.CandidateEvaluation, bool, error)
	UpdateCandidateEvaluation(ctx context.Context, e anomaly.CandidateEvaluation) error
	UpsertSignal(ctx context.Context, e anomaly.SignalEvent) error
	ResolveSignals(ctx context.Context, tenantID, kind, subjectID, actor string, at time.Time) error

	InsertTrainingRequest(ctx context.Context, r anomaly.TrainingRequest) (bool, error)
	// Lease times use one clock: the database's. Claim and reclaim compute
	// them in their statement (statement_timestamp(); both skip locked rows,
	// so the statement never waits); GetTrainingRequestForUpdate returns the
	// database clock read after the row lock was granted, and heartbeat,
	// submit and complete check and extend the lease with that value. Replica
	// clock skew therefore cannot move a lease cutoff.
	//
	// ReclaimExpiredLeases returns expired claims to pending, or fails them
	// when their attempts are used up (tenantID "" sweeps every tenant). It
	// returns the requests it changed.
	ReclaimExpiredLeases(ctx context.Context, tenantID string, limit int) ([]anomaly.TrainingRequest, error)
	// ClaimNextTrainingRequest claims the tenant's oldest pending request
	// (SKIP LOCKED) for leaseSeconds (0 = the request's
	// parameters.lease_seconds).
	ClaimNextTrainingRequest(ctx context.Context, tenantID, workerID, token string, leaseSeconds int) (anomaly.TrainingRequest, bool, error)
	// GetTrainingRequestForUpdate locks the request row and returns it with
	// the database clock read once the lock is held (dbNow).
	GetTrainingRequestForUpdate(ctx context.Context, tenantID, id string) (r anomaly.TrainingRequest, dbNow time.Time, err error)
	ExtendLease(ctx context.Context, tenantID, id string, until, now time.Time) error
	FinishTrainingRequest(ctx context.Context, tenantID string, r anomaly.TrainingRequest) error

	// LockTrainingSettings serializes the tenant's settings writes (a
	// transaction-scoped advisory lock): a write is validated against the
	// other scopes it combines with, so two writes to related scopes must
	// not interleave. Taken before any settings row lock.
	LockTrainingSettings(ctx context.Context, tenantID string) error
	// ListFeatureSetSettings is a keyset page (by feature set id, after
	// afterFeatureSetID; "" starts) of the tenant's feature-set overrides
	// with the feature set's name.
	ListFeatureSetSettings(ctx context.Context, tenantID, afterFeatureSetID string, limit int) ([]FeatureSetSettings, error)
	GetSettingsForUpdate(ctx context.Context, tenantID, featureSetID string) (anomaly.SettingsRecord, bool, error)
	UpsertSettings(ctx context.Context, rec anomaly.SettingsRecord) error

	InsertBackfill(ctx context.Context, b anomaly.Backfill) error
	GetBackfillForUpdate(ctx context.Context, tenantID, id string, skipLocked bool) (anomaly.Backfill, bool, error)
	UpdateBackfill(ctx context.Context, b anomaly.Backfill) error
	WriteBackfillRows(ctx context.Context, rows []anomaly.LogRow) (int64, error)
}

// AnomalyRegistryStore opens AnomalyRegistryTx on a transaction from the
// shared TransactionManager.
type AnomalyRegistryStore interface {
	InTx(tx pgx.Tx) AnomalyRegistryTx
}

// AnomalyPartitionMaintainer creates feature-log partitions ahead of time
// and drops expired ones.
type AnomalyPartitionMaintainer interface {
	EnsureFeatureLogPartitions(ctx context.Context, today time.Time, aheadDays, retentionDays int) (AnomalyPartitionReport, error)
	EnsureShadowScorePartitions(ctx context.Context, today time.Time, aheadDays, retentionDays int) (AnomalyPartitionReport, error)
	// EnsureFeatureLogPartitionRange creates the missing daily feature-log
	// partitions covering [from, to) (the approximate backfill writes past
	// days).
	EnsureFeatureLogPartitionRange(ctx context.Context, from, to time.Time) ([]string, error)
}

// AnomalyPartitionReport lists what one maintenance run changed.
type AnomalyPartitionReport struct {
	Created []string
	Dropped []string
	Horizon time.Time
}

// FeatureSetSettings is one feature-set override with the set's name.
type FeatureSetSettings struct {
	FeatureSetID   string
	FeatureSetName string
	Settings       json.RawMessage
}
