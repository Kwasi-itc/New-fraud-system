package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/workflow"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

type WorkflowAuthoringStore interface {
	List(context.Context, string, string, workflow.AuthoringActor) (workflow.AuthoringPage, error)
	// ScenarioTrigger reads the scenario's trigger object type (authorized).
	ScenarioTrigger(context.Context, string, string, workflow.AuthoringActor) (string, error)
	// Save writes the rule; expectedTrigger is re-checked under the scenario
	// lock when not empty.
	Save(context.Context, string, string, workflow.AuthoringActor, workflow.CaseRule, string) (workflow.CaseRule, error)
	Delete(context.Context, string, string, workflow.AuthoringActor, string, time.Time) error
}

// ErrWorkflowAuthoringModelUnavailable is returned when risk-signal subjects
// cannot be validated because the tenant data model cannot be read.
var ErrWorkflowAuthoringModelUnavailable = errors.New("tenant data model is unavailable to validate risk signals")

func (s WorkflowAuthoringService) Delete(ctx context.Context, t, sc string, a workflow.AuthoringActor, id string, expected time.Time) error {
	err := s.Store.Delete(ctx, t, sc, a, id, expected)
	if err == nil && s.Cache != nil {
		s.Cache.InvalidateWorkflowRules(ctx, t, sc)
	}
	return err
}

type WorkflowAuthoringService struct {
	Store WorkflowAuthoringStore
	Cache DecisionMetadataCacheInvalidator
	// Model validates set_risk_signal subjects against the scenario's trigger
	// object, exactly as the v1 workflow-rules API does.
	Model ports.DataModelReader
}

func (s WorkflowAuthoringService) List(ctx context.Context, t, sc string, a workflow.AuthoringActor) (workflow.AuthoringPage, error) {
	return s.Store.List(ctx, t, sc, a)
}

// Save validates and stores one authored rule. Risk-signal subjects submitted
// in the request are checked against the tenant model before the write
// transaction opens (a network read; no lock is held across it). Signals that
// the request omits are kept unchanged and are not re-validated.
func (s WorkflowAuthoringService) Save(ctx context.Context, t, sc string, a workflow.AuthoringActor, r workflow.CaseRule) (workflow.CaseRule, error) {
	if err := r.Validate(); err != nil {
		return workflow.CaseRule{}, err
	}
	trigger := ""
	if signals := r.Signals(); len(signals) > 0 {
		var err error
		if trigger, err = s.Store.ScenarioTrigger(ctx, t, sc, a); err != nil {
			return workflow.CaseRule{}, err
		}
		if s.Model == nil {
			return workflow.CaseRule{}, ErrWorkflowAuthoringModelUnavailable
		}
		model, err := s.Model.GetTenantModel(ctx, t)
		if err != nil {
			return workflow.CaseRule{}, fmt.Errorf("%w: %v", ErrWorkflowAuthoringModelUnavailable, err)
		}
		for _, signal := range signals {
			if err := validateRiskSignalSubject(signal.RiskSignalActionConfig, model, trigger); err != nil {
				return workflow.CaseRule{}, fmt.Errorf("%w: risk signal %s: %v", workflow.ErrAuthoringInvalid, signal.ID, err)
			}
		}
	}
	result, err := s.Store.Save(ctx, t, sc, a, r, trigger)
	if err == nil && s.Cache != nil {
		s.Cache.InvalidateWorkflowRules(ctx, t, sc)
	}
	return result, err
}
