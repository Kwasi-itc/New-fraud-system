package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/scenario"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

type commitAliasReaderStub struct{ aliases map[string]anomaly.Alias }

func (s commitAliasReaderStub) GetAliasByName(_ context.Context, _ string, name string) (anomaly.Alias, bool, error) {
	alias, ok := s.aliases[name]
	return alias, ok, nil
}

type commitIterationStore struct {
	ports.MutationStore
	iterations ports.ScenarioIterationRepository
}

func (s commitIterationStore) Iterations() ports.ScenarioIterationRepository { return s.iterations }

type commitClock struct{}

func (commitClock) Now() time.Time { return time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC) }

// TestIterationCommitValidatesWithAliasReaderConfiguredAfterConstruction pins the wiring contract the
// router relies on: the HTTP router builds IterationService before it configures the anomaly alias
// reader on the shared ValidationService, so commit must see configuration applied later (the
// validator is shared by pointer). Before the fix, commit used a copy without the alias reader and
// rejected every iteration using anomaly_score, while /validate accepted it.
func TestIterationCommitValidatesWithAliasReaderConfiguredAfterConstruction(t *testing.T) {
	t.Parallel()
	review, block, decline := 30, 60, 100
	iteration := scenario.Iteration{ID: "iteration-1", ScenarioID: "scenario-1", TenantID: "tenant-1", Status: scenario.IterationStatusDraft,
		TriggerFormula:       json.RawMessage(`{"function":"eq","children":[{"constant":1},{"constant":1}]}`),
		ScoreReviewThreshold: &review, ScoreBlockAndReviewThreshold: &block, ScoreDeclineThreshold: &decline}
	rule := scenario.Rule{ID: "rule-1", Name: "Anomalous", Formula: json.RawMessage(
		`{"function":"gte","children":[{"function":"anomaly_score","named_children":{"alias":{"constant":"payments_anomaly"}}},{"constant":97}]}`)}
	iterations := scenarioIterationRepoStub{iteration: iteration}

	validation := NewValidationService(validationDataModelStub{model: referenceModel()},
		validationScenarioRepoStub{scenario: scenario.Scenario{ID: "scenario-1", TenantID: "tenant-1", TriggerObjectType: "transactions"}},
		iterations, ruleRepoStub{rules: []scenario.Rule{rule}})
	stub := referenceStub()
	validation.SetStatisticsReaders(stub, stub)
	commits := NewIterationService(txManagerStub{store: commitIterationStore{iterations: iterations}}, nil, commitClock{}, iterations,
		ruleRepoStub{rules: []scenario.Rule{rule}}, &validation)

	// Without an alias reader, anomaly_score cannot be resolved and commit refuses the iteration.
	if _, err := commits.Commit(context.Background(), "tenant-1", "scenario-1", "iteration-1"); err == nil || err.Error() != "iteration validation failed" {
		t.Fatalf("commit without alias reader = %v, want iteration validation failed", err)
	}

	// Configured after construction, as the router does: commit and /validate must now agree.
	validation.SetAnomalyAliasReader(commitAliasReaderStub{aliases: map[string]anomaly.Alias{
		"payments_anomaly": {Name: "payments_anomaly", ObjectType: "transactions"}}})
	result, err := validation.ValidateIteration(context.Background(), "tenant-1", "scenario-1", "iteration-1")
	if err != nil || !result.Valid {
		t.Fatalf("validate = %#v, %v", result, err)
	}
	if _, err := commits.Commit(context.Background(), "tenant-1", "scenario-1", "iteration-1"); err != nil {
		t.Fatalf("commit after alias reader configured = %v, want success", err)
	}
}
