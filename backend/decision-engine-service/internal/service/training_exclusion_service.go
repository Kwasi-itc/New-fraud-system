package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/training"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

// Dedicated capabilities for the analyst training-exclusion API. They must be
// registered in the shared platform-auth catalog (and the identity seed)
// before the routes are served; see TrainingExclusionCapabilitiesRegistered.
const (
	CapabilityTrainingExclusionsRead  = "training-exclusions:read"
	CapabilityTrainingExclusionsWrite = "training-exclusions:write"
)

// TrainingExclusionCapabilitiesRegistered reports whether the shared catalog
// knows both dedicated capabilities. Routes declared with an unregistered
// capability would panic at startup and tokens could never carry it, so the
// router serves the API only when this is true.
func TrainingExclusionCapabilitiesRegistered() bool {
	_, read := auth.LookupCapability(CapabilityTrainingExclusionsRead)
	_, write := auth.LookupCapability(CapabilityTrainingExclusionsWrite)
	return read && write
}

// TrainingExclusionService implements the analyst API: manual record
// exclusions, account-period exclusions, reversal and listing. System sources
// (decision outcome, investigator review, screening) write through their own
// transactions and never through this service.
type TrainingExclusionService struct {
	Tx     ports.TransactionManager
	Reader ports.TrainingExclusionRepository
	// Model validates object types and fields before any transaction opens.
	Model ports.DataModelReader
	IDs   ports.IDGenerator
	Clock ports.Clock
	// ReadCapability and WriteCapability default to the dedicated
	// capabilities. Tests may substitute registered capabilities to exercise
	// the in-transaction authority check.
	ReadCapability  string
	WriteCapability string
}

func (s TrainingExclusionService) readCapability() string {
	if s.ReadCapability != "" {
		return s.ReadCapability
	}
	return CapabilityTrainingExclusionsRead
}

func (s TrainingExclusionService) writeCapability() string {
	if s.WriteCapability != "" {
		return s.WriteCapability
	}
	return CapabilityTrainingExclusionsWrite
}

// ErrTrainingExclusionModelUnavailable is returned when the tenant model
// cannot be read to validate a command.
var ErrTrainingExclusionModelUnavailable = errors.New("tenant data model is unavailable")

func (s TrainingExclusionService) principal(ctx context.Context, tenantID, capability string) (auth.Principal, error) {
	p, ok := auth.FromContext(ctx)
	if !ok || !p.IsHuman() || p.TenantID.String() != tenantID || !p.Can(capability) {
		return auth.Principal{}, auth.Forbidden()
	}
	return p, nil
}

func parseOperationID(value string) error {
	id, err := uuid.Parse(value)
	if err != nil || id == uuid.Nil || id.String() != value {
		return training.Invalid("operation_id must be a nonzero lowercase UUID.")
	}
	return nil
}

func parseOptionalCaseID(value string) error {
	if value == "" {
		return nil
	}
	id, err := uuid.Parse(value)
	if err != nil || id == uuid.Nil {
		return training.Invalid("case_id must be a nonzero UUID.")
	}
	return nil
}

// ExcludeRecord records a manual exclusion of one tenant record. It returns
// created=false for an identical replay of the same operation id.
func (s TrainingExclusionService) ExcludeRecord(ctx context.Context, tenantID string, cmd training.RecordCommand) (training.Exclusion, bool, error) {
	p, err := s.principal(ctx, tenantID, s.writeCapability())
	if err != nil {
		return training.Exclusion{}, false, err
	}
	cmd = cmd.Normalize()
	if err := parseOperationID(cmd.OperationID); err != nil {
		return training.Exclusion{}, false, err
	}
	if err := parseOptionalCaseID(cmd.CaseID); err != nil {
		return training.Exclusion{}, false, err
	}
	if err := training.CheckReasonCode(cmd.ReasonCode, training.ManualReasonCodes); err != nil {
		return training.Exclusion{}, false, err
	}
	hash, err := training.HashCommand(training.SourceManual, cmd)
	if err != nil {
		return training.Exclusion{}, false, err
	}
	item := training.Exclusion{
		ID: s.IDs.New().String(), TenantID: tenantID, Scope: training.ScopeRecord,
		ObjectType: cmd.ObjectType, ObjectID: cmd.ObjectID,
		Source: training.SourceManual, SourceRef: cmd.OperationID, ReasonCode: cmd.ReasonCode, Note: cmd.Note,
		CaseID: cmd.CaseID, ActorID: p.Subject, RequestHash: hash, ExcludedAt: s.Clock.Now(),
	}
	if err := item.Validate(); err != nil {
		return training.Exclusion{}, false, err
	}
	// Network read before the transaction: no lock is held across it.
	if err := s.checkObjectType(ctx, tenantID, cmd.ObjectType, "", ""); err != nil {
		return training.Exclusion{}, false, err
	}
	return s.create(ctx, p, item)
}

// ExcludeAccountPeriod records an entity-period exclusion: every record of
// object_type whose entity_field equals entity_value and whose time_field lies
// in [period_start, period_end). The engine cannot enumerate tenant records,
// so consumers expand the row (see core.training_exclusions_v1).
func (s TrainingExclusionService) ExcludeAccountPeriod(ctx context.Context, tenantID string, cmd training.AccountPeriodCommand) (training.Exclusion, bool, error) {
	p, err := s.principal(ctx, tenantID, s.writeCapability())
	if err != nil {
		return training.Exclusion{}, false, err
	}
	cmd = cmd.Normalize()
	if err := parseOperationID(cmd.OperationID); err != nil {
		return training.Exclusion{}, false, err
	}
	if err := parseOptionalCaseID(cmd.CaseID); err != nil {
		return training.Exclusion{}, false, err
	}
	if err := training.CheckReasonCode(cmd.ReasonCode, training.AccountPeriodReasonCodes); err != nil {
		return training.Exclusion{}, false, err
	}
	if cmd.PeriodStart.IsZero() || cmd.PeriodEnd.IsZero() {
		return training.Exclusion{}, false, training.Invalid("period_start and period_end are required RFC 3339 timestamps.")
	}
	hash, err := training.HashCommand(training.SourceAccountPeriod, cmd)
	if err != nil {
		return training.Exclusion{}, false, err
	}
	start, end := cmd.PeriodStart, cmd.PeriodEnd
	item := training.Exclusion{
		ID: s.IDs.New().String(), TenantID: tenantID, Scope: training.ScopeEntityPeriod,
		ObjectType: cmd.ObjectType, EntityField: cmd.EntityField, EntityValue: cmd.EntityValue, TimeField: cmd.TimeField,
		PeriodStart: &start, PeriodEnd: &end,
		Source: training.SourceAccountPeriod, SourceRef: cmd.OperationID, ReasonCode: cmd.ReasonCode, Note: cmd.Note,
		CaseID: cmd.CaseID, ActorID: p.Subject, RequestHash: hash, ExcludedAt: s.Clock.Now(),
	}
	if err := item.Validate(); err != nil {
		return training.Exclusion{}, false, err
	}
	if err := s.checkObjectType(ctx, tenantID, cmd.ObjectType, cmd.EntityField, cmd.TimeField); err != nil {
		return training.Exclusion{}, false, err
	}
	return s.create(ctx, p, item)
}

func (s TrainingExclusionService) create(ctx context.Context, p auth.Principal, item training.Exclusion) (training.Exclusion, bool, error) {
	if s.Tx == nil {
		return training.Exclusion{}, false, fmt.Errorf("training exclusion storage is not configured")
	}
	var stored training.Exclusion
	var created bool
	err := s.Tx.Run(ctx, func(store ports.MutationStore) error {
		// Current authority is re-checked in the mutation transaction, so a
		// revoked role or session cannot write after its token was issued.
		if err := auth.CheckCapability(ctx, store.RawTx(), p, s.writeCapability(), true); err != nil {
			return err
		}
		var err error
		stored, created, err = store.TrainingExclusions().Create(ctx, item)
		if err != nil {
			return err
		}
		if !created && (stored.RequestHash != item.RequestHash || stored.ActorID != item.ActorID) {
			return training.Conflict("operation_id was already used for a different exclusion.")
		}
		return nil
	})
	if err != nil {
		return training.Exclusion{}, false, err
	}
	if created {
		slog.Default().Info("training_exclusion_created",
			"tenant_id", stored.TenantID, "exclusion_id", stored.ID, "source", stored.Source,
			"scope", stored.Scope, "object_type", stored.ObjectType, "actor_id", stored.ActorID)
	}
	return stored, created, nil
}

// Reverse reverses an analyst exclusion. System-source exclusions are final.
// An identical replay (same operation id and actor) returns the reversed row
// with replayed=true.
func (s TrainingExclusionService) Reverse(ctx context.Context, tenantID, exclusionID string, cmd training.ReverseCommand) (training.Exclusion, bool, error) {
	p, err := s.principal(ctx, tenantID, s.writeCapability())
	if err != nil {
		return training.Exclusion{}, false, err
	}
	if id, err := uuid.Parse(exclusionID); err != nil || id == uuid.Nil {
		return training.Exclusion{}, false, training.Invalid("Invalid exclusion id.")
	}
	cmd = cmd.Normalize()
	if err := parseOperationID(cmd.OperationID); err != nil {
		return training.Exclusion{}, false, err
	}
	if cmd.Note == "" || len(cmd.Note) > training.MaxNoteBytes {
		return training.Exclusion{}, false, training.Invalid(fmt.Sprintf("note is required and must be at most %d bytes.", training.MaxNoteBytes))
	}
	if s.Tx == nil {
		return training.Exclusion{}, false, fmt.Errorf("training exclusion storage is not configured")
	}
	var out training.Exclusion
	replayed := false
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		if err := auth.CheckCapability(ctx, store.RawTx(), p, s.writeCapability(), true); err != nil {
			return err
		}
		repo := store.TrainingExclusions()
		current, err := repo.GetForUpdate(ctx, tenantID, exclusionID)
		if err != nil {
			return err
		}
		if !training.Reversible(current.Source) {
			return training.Conflict("Exclusions from " + current.Source + " are final and cannot be reversed.")
		}
		if current.ReversedAt != nil {
			if current.ReversalOperationID == cmd.OperationID && current.ReversedBy == p.Subject && current.ReversalNote == cmd.Note {
				out, replayed = current, true
				return nil
			}
			return training.Conflict("The exclusion is already reversed.")
		}
		out, err = repo.Reverse(ctx, tenantID, exclusionID, p.Subject, cmd.Note, cmd.OperationID, s.Clock.Now())
		return err
	})
	if err != nil {
		return training.Exclusion{}, false, err
	}
	if !replayed {
		slog.Default().Info("training_exclusion_reversed",
			"tenant_id", out.TenantID, "exclusion_id", out.ID, "source", out.Source, "actor_id", out.ReversedBy)
	}
	return out, replayed, nil
}

func (s TrainingExclusionService) List(ctx context.Context, tenantID string, filter training.ListFilter) (training.Page, error) {
	if _, err := s.principal(ctx, tenantID, s.readCapability()); err != nil {
		return training.Page{}, err
	}
	if filter.Limit < 0 || filter.Limit > training.MaxListLimit {
		return training.Page{}, training.Invalid(fmt.Sprintf("limit must be between 1 and %d.", training.MaxListLimit))
	}
	if filter.ObjectID != "" && filter.ObjectType == "" {
		return training.Page{}, training.Invalid("object_id requires object_type.")
	}
	switch filter.Source {
	case "", training.SourceDecisionOutcome, training.SourceInvestigatorReview, training.SourceScreening, training.SourceManual, training.SourceAccountPeriod, training.SourceOpenCase:
	default:
		return training.Page{}, training.Invalid("Unknown source.")
	}
	if s.Reader == nil {
		return training.Page{}, fmt.Errorf("training exclusion storage is not configured")
	}
	return s.Reader.List(ctx, tenantID, filter)
}

func (s TrainingExclusionService) Get(ctx context.Context, tenantID, exclusionID string) (training.Exclusion, error) {
	if _, err := s.principal(ctx, tenantID, s.readCapability()); err != nil {
		return training.Exclusion{}, err
	}
	if id, err := uuid.Parse(exclusionID); err != nil || id == uuid.Nil {
		return training.Exclusion{}, training.Invalid("Invalid exclusion id.")
	}
	if s.Reader == nil {
		return training.Exclusion{}, fmt.Errorf("training exclusion storage is not configured")
	}
	return s.Reader.Get(ctx, tenantID, exclusionID)
}

// checkObjectType verifies the object type and, for account periods, the
// entity and time fields against the tenant's current data model.
func (s TrainingExclusionService) checkObjectType(ctx context.Context, tenantID, objectType, entityField, timeField string) error {
	if s.Model == nil {
		return ErrTrainingExclusionModelUnavailable
	}
	model, err := s.Model.GetTenantModel(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrTrainingExclusionModelUnavailable, err)
	}
	table, ok := model.Tables[objectType]
	if !ok || table.Archived {
		return training.Invalid("object_type is not an active table in the tenant data model.")
	}
	if entityField != "" {
		field, ok := table.Fields[entityField]
		if !ok || field.Archived {
			return training.Invalid("entity_field is not an active field of object_type.")
		}
	}
	if timeField != "" {
		field, ok := table.Fields[timeField]
		if !ok || field.Archived {
			return training.Invalid("time_field is not an active field of object_type.")
		}
		if kind := strings.ToLower(field.Type); kind != "timestamp" && kind != "datetime" {
			return training.Invalid("time_field must be a timestamp field.")
		}
	}
	return nil
}

// TrainingExclusionSequenceResult reports one sequencer run.
type TrainingExclusionSequenceResult struct {
	Assigned int
	Batches  int
	// Contended is true when another sequencer held the lock.
	Contended bool
	// Truncated is true when the run stopped at the batch limit with pending
	// rows possibly remaining; the next run continues.
	Truncated bool
}

// TrainingExclusionSequenceService drains pending exclusions into the change
// feed. Each batch is one short autocommit statement; no lock is held between
// batches or across network calls.
type TrainingExclusionSequenceService struct {
	sequencer  ports.TrainingExclusionSequencer
	batchSize  int
	maxBatches int
}

func NewTrainingExclusionSequenceService(sequencer ports.TrainingExclusionSequencer, batchSize, maxBatches int) TrainingExclusionSequenceService {
	return TrainingExclusionSequenceService{sequencer: sequencer, batchSize: batchSize, maxBatches: maxBatches}
}

func (s TrainingExclusionSequenceService) SequencePending(ctx context.Context) (TrainingExclusionSequenceResult, error) {
	if s.sequencer == nil {
		return TrainingExclusionSequenceResult{}, fmt.Errorf("training exclusion sequencer is not configured")
	}
	if s.batchSize < 1 || s.batchSize > 10000 || s.maxBatches < 1 {
		return TrainingExclusionSequenceResult{}, fmt.Errorf("training exclusion sequencer requires a batch size of 1-10000 and a positive batch limit")
	}
	var result TrainingExclusionSequenceResult
	done := false
	for result.Batches < s.maxBatches && !done {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		assigned, acquired, err := s.sequencer.AssignChangeSequence(ctx, s.batchSize)
		if err != nil {
			return result, fmt.Errorf("assign training exclusion change sequence: %w", err)
		}
		result.Batches++
		if !acquired {
			result.Contended = true
			done = true
			break
		}
		result.Assigned += assigned
		done = assigned < s.batchSize
	}
	result.Truncated = !done
	if result.Assigned > 0 || result.Truncated {
		slog.Default().Info("training_exclusion_sequence_completed",
			"assigned", result.Assigned, "batches", result.Batches, "contended", result.Contended, "truncated", result.Truncated)
	}
	return result, nil
}

// RunTrainingExclusionSequencer adapts the service to the River worker.
func (s TrainingExclusionSequenceService) RunTrainingExclusionSequencer(ctx context.Context) error {
	_, err := s.SequencePending(ctx)
	return err
}
