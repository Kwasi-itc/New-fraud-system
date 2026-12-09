package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	asteval "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/runtime/ast_eval"
)

// Phase 5 candidate life cycle: shadow entry on submission, the
// material-difference gate, approval, rejection and the reviewer reads.
//
// Shadow policy (bounded at anomaly.MaxShadowsPerAlias per alias):
//
//   - an accepted artifact whose feature set version is active and whose
//     feature set is an alias's training source enters shadow on that alias;
//   - a newer candidate supersedes every older candidate still in shadow
//     that is not awaiting approval (its evaluation becomes superseded, the
//     model retired), so at most the newest candidate and one candidate
//     awaiting approval score in shadow;
//   - when the gate requests approval for a newer candidate while an older
//     approval is open, the older approval is superseded and its model
//     retired: reviewers always see the latest evidence.

// Bounds of the gate job and the reviewer reads.
const (
	gateCandidateBatch     = 200
	liveRuleScanLimit      = 2000
	provisionalSampleLimit = 5000
	maxDisagreementPage    = 100
)

// enterShadow decides, inside the submission transaction, whether the new
// model enters shadow and supersedes older candidates. It locks the alias,
// then its shadow models (id order), then their evaluations (the registry
// lock order). It returns the alias the model shadows ("" when it stays
// trained, with record.ShadowSkipReason saying why).
func (s AnomalyRegistryService) enterShadow(ctx context.Context, tx ports.AnomalyRegistryTx, record *anomaly.ModelRecord, version anomaly.FeatureSetVersion, actor string, now time.Time) (string, error) {
	if record.Status != anomaly.ModelStatusTrained {
		return "", nil
	}
	alias, found, err := tx.GetAliasByFeatureSetForUpdate(ctx, record.TenantID, version.FeatureSetID)
	switch {
	case err != nil:
		return "", err
	case !found:
		record.ShadowSkipReason = anomaly.ShadowSkipNoAlias
		return "", nil
	case alias.ObjectType != version.ObjectType:
		record.ShadowSkipReason = anomaly.ShadowSkipAliasObjectType
		return "", nil
	}
	shadowIDs, err := tx.ShadowModelIDs(ctx, record.TenantID, alias.ID)
	if err != nil {
		return "", err
	}
	if _, err := tx.GetModelsForUpdate(ctx, record.TenantID, shadowIDs); err != nil {
		return "", err
	}
	// The version's status decides (locked, so a concurrent disable cannot
	// interleave): only an evaluated (collecting or serving) version has
	// vectors to score in shadow.
	current, err := tx.GetFeatureSetVersionForUpdate(ctx, record.TenantID, version.ID)
	if err != nil {
		return "", err
	}
	if !anomaly.FeatureSetStatusActive(current.Status) {
		record.ShadowSkipReason = anomaly.ShadowSkipVersionNotActive
		return "", nil
	}
	for _, id := range shadowIDs {
		e, found, err := tx.GetCandidateEvaluationForUpdate(ctx, record.TenantID, id)
		if err != nil {
			return "", err
		}
		if found && e.Status == anomaly.CandidateApprovalRequested {
			continue // awaiting a reviewer: keeps scoring
		}
		if err := tx.SetModelStatus(ctx, record.TenantID, id, anomaly.ModelStatusRetired, "superseded in shadow by model "+record.ID, actor, now); err != nil {
			return "", err
		}
		if found {
			e.Status, e.EvaluatedAt, e.OutcomeReason, e.UpdatedAt = anomaly.CandidateSuperseded, &now, "superseded by model "+record.ID, now
			if err := tx.UpdateCandidateEvaluation(ctx, e); err != nil {
				return "", err
			}
		}
	}
	record.Status, record.ShadowAliasID = anomaly.ModelStatusShadow, alias.ID
	return alias.ID, nil
}

// settleCandidate moves a candidate's evaluation out of shadowing or
// approval_requested (no-op for a model without one, or already settled).
func settleCandidate(ctx context.Context, tx ports.AnomalyRegistryTx, tenantID, modelID, status, reason, approvalID string, now time.Time) error {
	e, found, err := tx.GetCandidateEvaluationForUpdate(ctx, tenantID, modelID)
	if err != nil || !found {
		return err
	}
	if e.Status != anomaly.CandidateShadowing && e.Status != anomaly.CandidateApprovalRequested {
		return nil
	}
	e.Status, e.OutcomeReason, e.UpdatedAt = status, reason, now
	if e.EvaluatedAt == nil {
		e.EvaluatedAt = &now
	}
	if approvalID != "" {
		e.ApprovalID = approvalID
	}
	return tx.UpdateCandidateEvaluation(ctx, e)
}

// --- gate ---------------------------------------------------------------------------

// GateReport summarises one gate run.
type GateReport struct {
	Candidates int            `json:"candidates"`
	Outcomes   map[string]int `json:"outcomes"`
}

// RunCandidateGate evaluates every candidate in shadow whose shadow period
// is complete (River job anomaly_candidate_gate, off the decision path).
// The sample and rules are read without a transaction; the outcome is
// applied in one short transaction that re-checks the alias's active model
// and the candidate's state.
func (s AnomalyRegistryService) RunCandidateGate(ctx context.Context) (GateReport, error) {
	report := GateReport{Outcomes: map[string]int{}}
	if s.Promotion == nil {
		return report, errors.New("anomaly promotion reads are not configured")
	}
	candidates, err := s.Promotion.ListShadowingCandidates(ctx, gateCandidateBatch)
	if err != nil {
		return report, err
	}
	var firstErr error
	for _, e := range candidates {
		report.Candidates++
		outcome, err := s.gateCandidate(ctx, e)
		if err != nil {
			// One candidate's failure must not starve the others; River
			// retries the job.
			slog.Default().Error("anomaly gate failed for candidate", "tenant_id", e.TenantID, "model_id", e.ModelID, "error", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		report.Outcomes[outcome]++
		s.Runtime.countTraining("gate", outcome, 1)
	}
	return report, firstErr
}

// gateInputs reads everything one gate evaluation needs.
type gateInputs struct {
	alias    anomaly.Alias
	settings anomaly.TrainingSettings
	input    anomaly.GateInput
}

func (s AnomalyRegistryService) readGateInputs(ctx context.Context, e anomaly.CandidateEvaluation, sampleLimit int, now time.Time) (gateInputs, error) {
	var out gateInputs
	alias, err := s.Queries.GetAliasByID(ctx, e.TenantID, e.AliasID)
	if err != nil {
		return out, err
	}
	version, err := s.Queries.GetFeatureSetVersion(ctx, e.TenantID, e.FeatureSetVersionID)
	if err != nil {
		return out, err
	}
	settings, err := s.effectiveSettings(ctx, e.TenantID, version.FeatureSetID)
	if err != nil {
		return out, err
	}
	candidate, err := s.Queries.GetModel(ctx, e.TenantID, e.ModelID)
	if err != nil {
		return out, err
	}
	in := anomaly.GateInput{Now: now, AliasID: alias.ID, CandidateModelID: e.ModelID, ActiveModelID: alias.ActiveModelID,
		CandidateApproximate: candidate.Approximate, ShadowStartedAt: e.ShadowStartedAt, Settings: settings}
	if alias.ActiveModelID != "" {
		active, err := s.Queries.GetModel(ctx, e.TenantID, alias.ActiveModelID)
		if err != nil {
			return out, err
		}
		in.ActiveApproximate, in.ActiveSubmittedAt = active.Approximate, active.SubmittedAt
	}
	limit := min(settings.Shadow.MaxGateSample, sampleLimit)
	if in.Samples, err = s.Promotion.ReadGateSample(ctx, e.TenantID, e.ModelID, e.ShadowStartedAt, now, limit); err != nil {
		return out, err
	}
	in.SampleTruncated = len(in.Samples) >= limit
	rules, truncated, err := s.Promotion.LiveRulesMentioning(ctx, e.TenantID, alias.ObjectType, alias.Name, liveRuleScanLimit)
	if err != nil {
		return out, err
	}
	in.RuleScanTruncated = truncated
	unextracted := 0
	for _, rule := range rules {
		var node domainast.Node
		if err := json.Unmarshal(rule.Formula, &node); err != nil {
			continue
		}
		found, skipped := asteval.ExtractAnomalyThresholds(node, alias.Name)
		unextracted += skipped
		for _, t := range found {
			in.RuleThresholds = append(in.RuleThresholds, anomaly.Threshold{Source: anomaly.ThresholdSourceLiveRule, RuleID: rule.RuleID,
				RuleName: rule.RuleName, ScenarioID: rule.ScenarioID, Operator: t.Operator, Value: t.Value})
		}
	}
	if unextracted > 0 {
		in.RuleThresholdNote = fmt.Sprintf("%d use(s) of the alias in live rules are not comparisons with a constant and were not tested", unextracted)
	}
	return gateInputs{alias: alias, settings: settings, input: in}, nil
}

// gateCandidate returns the outcome it applied, or "waiting".
func (s AnomalyRegistryService) gateCandidate(ctx context.Context, e anomaly.CandidateEvaluation) (string, error) {
	now := s.Clock.Now().UTC()
	in, err := s.readGateInputs(ctx, e, in64Max, now)
	var domainErr *anomaly.Error
	if errors.As(err, &domainErr) && domainErr.Code == "invalid_request" {
		s.raise(anomaly.SignalEvent{TenantID: e.TenantID, Kind: anomaly.SignalTrainingSettings, SubjectType: anomaly.SubjectAlias,
			SubjectID: e.AliasID, Detail: map[string]any{"error": domainErr.Message, "stage": "gate"}})
		return "settings_invalid", nil
	}
	if err != nil {
		return "", err
	}
	elapsed := now.Sub(e.ShadowStartedAt)
	if elapsed < time.Duration(in.settings.Shadow.MinHours)*time.Hour {
		return "waiting", nil
	}
	result := anomaly.EvaluateGate(in.input)
	if !result.Comparison.SufficientSample && elapsed < time.Duration(in.settings.Shadow.MaxHours)*time.Hour {
		return "waiting", nil
	}
	applied, err := s.applyGate(ctx, e, in.alias.ActiveModelID, result, now)
	if err != nil {
		return "", err
	}
	if !applied {
		return "stale", nil
	}
	slog.Default().Info("anomaly candidate gate decided", "tenant_id", e.TenantID, "alias", in.alias.Name, "model_id", e.ModelID,
		"outcome", result.Comparison.Outcome, "approval_reason", result.Comparison.ApprovalReason, "sample", result.Comparison.Sample.Used)
	return result.Comparison.Outcome, nil
}

// in64Max lets the settings' max_gate_sample bound the gate read.
const in64Max = int(^uint(0) >> 1)

// applyGate records the outcome. It returns false (and changes nothing) when
// the alias's active model or the candidate changed since the sample was
// read; the next run re-evaluates.
func (s AnomalyRegistryService) applyGate(ctx context.Context, e anomaly.CandidateEvaluation, activeID string, result anomaly.GateResult, now time.Time) (bool, error) {
	comparison, err := json.Marshal(result.Comparison)
	if err != nil {
		return false, err
	}
	disagreements := result.Disagreements
	if disagreements == nil {
		disagreements = []anomaly.Disagreement{}
	}
	disagreementsJSON, err := json.Marshal(disagreements)
	if err != nil {
		return false, err
	}
	applied := false
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := s.Store.InTx(store.RawTx())
		if _, err := tx.BumpGeneration(ctx, e.TenantID, now); err != nil {
			return err
		}
		alias, err := tx.GetAliasByIDForUpdate(ctx, e.TenantID, e.AliasID)
		if err != nil {
			return err
		}
		if alias.ActiveModelID != activeID {
			return nil
		}
		shadowIDs, err := tx.ShadowModelIDs(ctx, e.TenantID, alias.ID)
		if err != nil {
			return err
		}
		models, err := tx.GetModelsForUpdate(ctx, e.TenantID, shadowIDs)
		if err != nil {
			return err
		}
		if m, ok := models[e.ModelID]; !ok || m.Status != anomaly.ModelStatusShadow {
			return nil
		}
		open, hasOpen, err := tx.GetOpenApprovalForUpdate(ctx, e.TenantID, alias.ID)
		if err != nil {
			return err
		}
		current, found, err := tx.GetCandidateEvaluationForUpdate(ctx, e.TenantID, e.ModelID)
		if err != nil {
			return err
		}
		if !found || current.Status != anomaly.CandidateShadowing {
			return nil
		}
		c := result.Comparison
		size := c.Sample.Used
		current.EvaluatedAt, current.OutcomeReason, current.ComparedModelID = &now, c.ApprovalReason, activeID
		current.SampleSize, current.Comparison, current.Disagreements, current.UpdatedAt = &size, comparison, disagreementsJSON, now
		current.Status = c.Outcome
		if c.Outcome == anomaly.CandidateApprovalRequested {
			if hasOpen {
				// The newer candidate carries the latest evidence.
				reason := "superseded by the approval request for newer model " + e.ModelID
				if err := tx.DecideApprovalWithReason(ctx, e.TenantID, open.ID, anomaly.ApprovalStatusSuperseded, anomaly.GateActor, "superseded", reason, now); err != nil {
					return err
				}
				if m, ok := models[open.ModelID]; ok && m.Status == anomaly.ModelStatusShadow {
					if err := tx.SetModelStatus(ctx, e.TenantID, open.ModelID, anomaly.ModelStatusRetired, reason, anomaly.GateActor, now); err != nil {
						return err
					}
				}
				if err := settleCandidate(ctx, tx, e.TenantID, open.ModelID, anomaly.CandidateSuperseded, reason, "", now); err != nil {
					return err
				}
			}
			approval := anomaly.Approval{TenantID: e.TenantID, ID: s.IDs.New().String(), AliasID: alias.ID, ModelID: e.ModelID,
				PreviousModelID: activeID, Reason: c.ApprovalReason, Status: anomaly.ApprovalStatusRequested, Comparison: comparison,
				RequestedAt: now, RequestedBy: anomaly.GateActor}
			if err := tx.InsertApproval(ctx, approval); err != nil {
				return err
			}
			current.ApprovalID = approval.ID
			if err := tx.UpsertSignal(ctx, anomaly.SignalEvent{TenantID: e.TenantID, Kind: anomaly.SignalApprovalPending,
				SubjectType: anomaly.SubjectAlias, SubjectID: alias.ID, At: now,
				Detail: map[string]any{"alias": alias.Name, "approval_id": approval.ID, "model_id": e.ModelID, "reason": c.ApprovalReason,
					"first_model": c.FirstModel, "sufficient_sample": c.SufficientSample}}); err != nil {
				return err
			}
		} else {
			reason := "gate: " + c.Outcome
			if len(c.Reasons) > 0 {
				reason = "gate: " + strings.Join(c.Reasons, "; ")
			}
			if len(reason) > 2000 {
				reason = reason[:2000]
			}
			current.OutcomeReason = c.Outcome
			if err := tx.SetModelStatus(ctx, e.TenantID, e.ModelID, anomaly.ModelStatusRetired, reason, anomaly.GateActor, now); err != nil {
				return err
			}
		}
		if err := tx.UpdateCandidateEvaluation(ctx, current); err != nil {
			return err
		}
		applied = true
		return nil
	})
	if err == nil && applied {
		s.refresh(ctx, e.TenantID)
	}
	return applied, err
}

// --- approve / reject --------------------------------------------------------------

// ApproveCandidateCommand approves an open approval request: the alias moves
// to the candidate and the previous model is retired, atomically.
type ApproveCandidateCommand struct {
	Note             string `json:"note"`
	ExpectedRevision *int64 `json:"expected_revision,omitempty"`
}

// ApproveCandidate approves the open request approvalID. The candidate's
// feature set version must be serving. Rollback afterwards is the alias
// rollback (it re-activates the model this approval replaced).
func (s AnomalyRegistryService) ApproveCandidate(ctx context.Context, tenantID, approvalID string, cmd ApproveCandidateCommand) (AliasChangeResult, error) {
	if _, err := s.human(ctx, tenantID, pick(s.ApproveCapability, CapabilityAnomalyModelsApprove)); err != nil {
		return AliasChangeResult{}, err
	}
	if err := requireUUID(approvalID, "approval id"); err != nil {
		return AliasChangeResult{}, err
	}
	approval, err := s.Queries.GetApproval(ctx, tenantID, approvalID)
	if err != nil {
		return AliasChangeResult{}, err
	}
	if approval.Status != anomaly.ApprovalStatusRequested {
		return AliasChangeResult{}, anomaly.Conflict("approval is %s, not requested", approval.Status)
	}
	alias, err := s.Queries.GetAliasByID(ctx, tenantID, approval.AliasID)
	if err != nil {
		return AliasChangeResult{}, err
	}
	return s.changeAlias(ctx, tenantID, alias.Name, anomaly.AliasActionActivate, AliasChangeCommand{ModelID: approval.ModelID,
		ExpectedRevision: cmd.ExpectedRevision, Note: cmd.Note, approvalID: approvalID})
}

// RejectCandidateCommand rejects an open approval request.
type RejectCandidateCommand struct {
	ReasonCode       string `json:"reason_code"`
	Note             string `json:"note"`
	ExpectedRevision *int64 `json:"expected_revision,omitempty"`
}

// RejectCandidate rejects the request: the candidate model is rejected
// (never loaded again), its evaluation recorded as rejected, the alias left
// unchanged.
func (s AnomalyRegistryService) RejectCandidate(ctx context.Context, tenantID, approvalID string, cmd RejectCandidateCommand) (anomaly.Approval, error) {
	p, err := s.human(ctx, tenantID, pick(s.ApproveCapability, CapabilityAnomalyModelsApprove))
	if err != nil {
		return anomaly.Approval{}, err
	}
	if err := requireUUID(approvalID, "approval id"); err != nil {
		return anomaly.Approval{}, err
	}
	if !anomaly.RejectionReasons[cmd.ReasonCode] {
		return anomaly.Approval{}, anomaly.Invalid("reason_code must be one of scores_implausible, alert_rate_unacceptable, insufficient_evidence, data_quality, other")
	}
	cmd.Note = strings.TrimSpace(cmd.Note)
	if cmd.Note == "" || len(cmd.Note) > 2000 {
		return anomaly.Approval{}, anomaly.Invalid("note is required (at most 2000 bytes): it is the rejection record")
	}
	pre, err := s.Queries.GetApproval(ctx, tenantID, approvalID)
	if err != nil {
		return anomaly.Approval{}, err
	}
	now := s.Clock.Now().UTC()
	var out anomaly.Approval
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := s.Store.InTx(store.RawTx())
		if _, err := tx.BumpGeneration(ctx, tenantID, now); err != nil {
			return err
		}
		alias, err := tx.GetAliasByIDForUpdate(ctx, tenantID, pre.AliasID)
		if err != nil {
			return err
		}
		if cmd.ExpectedRevision != nil && *cmd.ExpectedRevision != alias.Revision {
			return anomaly.Conflict("alias revision is %d, not %d", alias.Revision, *cmd.ExpectedRevision)
		}
		models, err := tx.GetModelsForUpdate(ctx, tenantID, []string{pre.ModelID})
		if err != nil {
			return err
		}
		approval, err := tx.GetApprovalForUpdate(ctx, tenantID, approvalID)
		if err != nil {
			return err
		}
		if approval.Status != anomaly.ApprovalStatusRequested {
			return anomaly.Conflict("approval is %s, not requested", approval.Status)
		}
		if err := tx.DecideApprovalWithReason(ctx, tenantID, approvalID, anomaly.ApprovalStatusRejected, p.Subject, cmd.ReasonCode, cmd.Note, now); err != nil {
			return err
		}
		if m, ok := models[approval.ModelID]; ok && anomaly.CanTransitionModel(m.Status, anomaly.ModelStatusRejected) {
			if err := tx.SetModelStatus(ctx, tenantID, approval.ModelID, anomaly.ModelStatusRejected, "rejected ("+cmd.ReasonCode+"): "+cmd.Note, p.Subject, now); err != nil {
				return err
			}
		}
		if err := settleCandidate(ctx, tx, tenantID, approval.ModelID, anomaly.CandidateRejected, cmd.ReasonCode, approvalID, now); err != nil {
			return err
		}
		if err := tx.ResolveSignals(ctx, tenantID, anomaly.SignalApprovalPending, alias.ID, p.Subject, now); err != nil {
			return err
		}
		approval.Status, approval.DecidedAt, approval.DecidedBy, approval.DecisionNote, approval.DecisionReason =
			anomaly.ApprovalStatusRejected, &now, p.Subject, cmd.Note, cmd.ReasonCode
		out = approval
		return nil
	})
	if err != nil {
		return anomaly.Approval{}, err
	}
	s.refresh(ctx, tenantID)
	return out, nil
}

// --- reviewer reads ---------------------------------------------------------------

func (s AnomalyRegistryService) GetApproval(ctx context.Context, tenantID, id string) (anomaly.Approval, error) {
	if err := s.reader(ctx, tenantID); err != nil {
		return anomaly.Approval{}, err
	}
	if err := requireUUID(id, "approval id"); err != nil {
		return anomaly.Approval{}, err
	}
	return s.Queries.GetApproval(ctx, tenantID, id)
}

// ListOpenApprovals is the tenant's review inbox (at most one open request
// per alias).
func (s AnomalyRegistryService) ListOpenApprovals(ctx context.Context, tenantID string) ([]anomaly.Approval, error) {
	if err := s.reader(ctx, tenantID); err != nil {
		return nil, err
	}
	return s.Queries.ListOpenApprovals(ctx, tenantID)
}

func (s AnomalyRegistryService) aliasByName(ctx context.Context, tenantID, name string) (anomaly.Alias, error) {
	alias, found, err := s.Queries.GetAliasByName(ctx, tenantID, name)
	if err != nil {
		return alias, err
	}
	if !found {
		return alias, anomaly.NotFound("alias not found")
	}
	return alias, nil
}

func (s AnomalyRegistryService) ListAliasApprovals(ctx context.Context, tenantID, aliasName string, page ports.AnomalyPage) ([]anomaly.Approval, string, error) {
	if err := s.reader(ctx, tenantID); err != nil {
		return nil, "", err
	}
	alias, err := s.aliasByName(ctx, tenantID, aliasName)
	if err != nil {
		return nil, "", err
	}
	return s.Queries.ListAliasApprovals(ctx, tenantID, alias.ID, page)
}

func (s AnomalyRegistryService) ListAliasCandidates(ctx context.Context, tenantID, aliasName string, page ports.AnomalyPage) ([]anomaly.CandidateEvaluation, string, error) {
	if err := s.reader(ctx, tenantID); err != nil {
		return nil, "", err
	}
	alias, err := s.aliasByName(ctx, tenantID, aliasName)
	if err != nil {
		return nil, "", err
	}
	items, next, err := s.Queries.ListCandidateEvaluations(ctx, tenantID, alias.ID, page)
	for i := range items {
		items[i].Disagreements = nil // listed through the guarded endpoint
	}
	return items, next, err
}

// CandidateComparison is a candidate's evaluation and its comparison with
// the active model. For a candidate still in shadow the comparison is
// provisional: computed now from at most provisionalSampleLimit scores, not
// stored, and not a gate decision.
type CandidateComparison struct {
	Evaluation  anomaly.CandidateEvaluation
	Comparison  json.RawMessage
	Provisional bool
}

func (s AnomalyRegistryService) GetCandidateComparison(ctx context.Context, tenantID, modelID string) (CandidateComparison, error) {
	if err := s.reader(ctx, tenantID); err != nil {
		return CandidateComparison{}, err
	}
	if err := requireUUID(modelID, "model id"); err != nil {
		return CandidateComparison{}, err
	}
	e, err := s.Queries.GetCandidateEvaluation(ctx, tenantID, modelID)
	if err != nil {
		return CandidateComparison{}, err
	}
	e.Disagreements = nil
	if e.Status != anomaly.CandidateShadowing || s.Promotion == nil {
		return CandidateComparison{Evaluation: e, Comparison: e.Comparison}, nil
	}
	in, err := s.readGateInputs(ctx, e, provisionalSampleLimit, s.Clock.Now().UTC())
	if err != nil {
		return CandidateComparison{}, err
	}
	result := anomaly.EvaluateGate(in.input)
	raw, err := json.Marshal(result.Comparison)
	if err != nil {
		return CandidateComparison{}, err
	}
	return CandidateComparison{Evaluation: e, Comparison: raw, Provisional: true}, nil
}

// ListComparisonDisagreements pages through the stored disagreement sample
// (the decisions where the models' scores differ most, at most
// anomaly.MaxDisagreements, tenant-scoped). It names decisions and records,
// so it also requires decisions:read.
func (s AnomalyRegistryService) ListComparisonDisagreements(ctx context.Context, tenantID, modelID string, page ports.AnomalyPage) ([]anomaly.Disagreement, string, error) {
	if err := s.reader(ctx, tenantID); err != nil {
		return nil, "", err
	}
	if _, err := s.human(ctx, tenantID, pick(s.DecisionReadCapability, CapabilityDecisionsRead)); err != nil {
		return nil, "", err
	}
	if err := requireUUID(modelID, "model id"); err != nil {
		return nil, "", err
	}
	e, err := s.Queries.GetCandidateEvaluation(ctx, tenantID, modelID)
	if err != nil {
		return nil, "", err
	}
	var all []anomaly.Disagreement
	if len(e.Disagreements) > 0 {
		if err := json.Unmarshal(e.Disagreements, &all); err != nil {
			return nil, "", fmt.Errorf("decode disagreements of model %s: %w", modelID, err)
		}
	}
	offset := 0
	if page.After != "" {
		raw, err := base64.RawURLEncoding.DecodeString(page.After)
		if err == nil {
			offset, err = strconv.Atoi(string(raw))
		}
		if err != nil || offset < 0 {
			return nil, "", anomaly.Invalid("cursor is malformed")
		}
	}
	limit := page.Limit
	switch {
	case limit <= 0:
		limit = 50
	case limit > maxDisagreementPage:
		limit = maxDisagreementPage
	}
	if offset >= len(all) {
		return []anomaly.Disagreement{}, "", nil
	}
	end := min(offset+limit, len(all))
	next := ""
	if end < len(all) {
		next = base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(end)))
	}
	return all[offset:end], next, nil
}
