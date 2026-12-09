package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/decision"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/scenario"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/training"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

type recordingTrainingExclusions struct {
	discardTrainingExclusions
	created []training.Exclusion
	err     error
}

func (r *recordingTrainingExclusions) CreateMany(_ context.Context, items []training.Exclusion) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	for _, item := range items {
		if err := item.Validate(); err != nil {
			return 0, err
		}
	}
	r.created = append(r.created, items...)
	return len(items), nil
}

type trainingExclusionMutationStore struct {
	decisionMutationStoreStub
	exclusions ports.TrainingExclusionRepository
}

func (s trainingExclusionMutationStore) TrainingExclusions() ports.TrainingExclusionRepository {
	return s.exclusions
}

func newTrainingExclusionDecisionService(repo ports.TrainingExclusionRepository, score int) DecisionService {
	store := trainingExclusionMutationStore{
		decisionMutationStoreStub: decisionMutationStoreStub{
			decisionRepo:           decisionCreateRepoStub{},
			ruleExecutionRepo:      nilRuleExecutionRepository(nil),
			workflowExecutionRepo:  workflowExecutionRepoStub{},
			screeningExecutionRepo: nilScreeningExecutionRepository(nil),
			scoringRequestRepo:     nilScoringRequestRepository(nil),
			outboxRepo:             nilOutboxEventRepository(nil),
		},
		exclusions: repo,
	}
	svc := newFailureTestDecisionService(txManagerStub{store: store}, nilScoringConfigRepository(nil), nilScoringRequestRepository(nil), nilScreeningConfigRepository(nil))
	svc.ruleRepo = ruleRepoStub{rules: []scenario.Rule{{
		ID: "rule-1", IterationID: "iter-1", TenantID: "tenant-1", Name: "always-hit",
		ScoreModifier: score, Formula: []byte(`{"constant":true}`),
	}}}
	return svc
}

// Thresholds in newFailureTestDecisionService: review 10, block 20, decline 30.
func TestDecisionPersistWritesTrainingExclusionForDeclineAndBlockAndReview(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		score   int
		outcome decision.Outcome
		reason  string
	}{
		{35, decision.OutcomeDecline, training.ReasonDecisionDecline},
		{25, decision.OutcomeBlockAndReview, training.ReasonDecisionBlockAndReview},
		{15, decision.OutcomeReview, ""},
		{0, decision.OutcomeApprove, ""},
	} {
		repo := &recordingTrainingExclusions{}
		svc := newTrainingExclusionDecisionService(repo, tc.score)
		result, err := svc.EvaluateScenario(context.Background(), "tenant-1", "scenario-1", failureTestEvaluationRequest())
		if err != nil {
			t.Fatalf("score %d: %v", tc.score, err)
		}
		if result.Decision.Outcome != tc.outcome {
			t.Fatalf("score %d: outcome %s, want %s", tc.score, result.Decision.Outcome, tc.outcome)
		}
		if tc.reason == "" {
			if len(repo.created) != 0 {
				t.Fatalf("%s wrote exclusions: %#v", tc.outcome, repo.created)
			}
			continue
		}
		if len(repo.created) != 1 {
			t.Fatalf("%s exclusions = %#v", tc.outcome, repo.created)
		}
		got := repo.created[0]
		if got.Source != training.SourceDecisionOutcome || got.SourceRef != result.Decision.ID || got.DecisionID != result.Decision.ID ||
			got.ReasonCode != tc.reason || got.ObjectType != "transactions" || got.ObjectID != "txn-1" || got.TenantID != "tenant-1" ||
			got.Scope != training.ScopeRecord || !got.ExcludedAt.Equal(result.Decision.CreatedAt) {
			t.Fatalf("%s exclusion = %#v", tc.outcome, got)
		}
	}
}

func TestDecisionFailsWhenTrainingExclusionInsertFails(t *testing.T) {
	t.Parallel()
	insertErr := errors.New("training exclusion insert failed")
	svc := newTrainingExclusionDecisionService(&recordingTrainingExclusions{err: insertErr}, 35)
	if _, err := svc.EvaluateScenario(context.Background(), "tenant-1", "scenario-1", failureTestEvaluationRequest()); !errors.Is(err, insertErr) {
		t.Fatalf("error = %v, want %v (decision transaction must fail and roll back)", err, insertErr)
	}
}

type fakeExclusionSequencer struct {
	pending   int
	contended bool
	calls     int
	err       error
}

func (f *fakeExclusionSequencer) AssignChangeSequence(_ context.Context, limit int) (int, bool, error) {
	f.calls++
	if f.err != nil {
		return 0, false, f.err
	}
	if f.contended {
		return 0, false, nil
	}
	n := min(f.pending, limit)
	f.pending -= n
	return n, true, nil
}

func TestTrainingExclusionSequenceServiceBatches(t *testing.T) {
	t.Parallel()
	seq := &fakeExclusionSequencer{pending: 25}
	result, err := NewTrainingExclusionSequenceService(seq, 10, 10).SequencePending(context.Background())
	if err != nil || result.Assigned != 25 || result.Batches != 3 || result.Truncated || result.Contended {
		t.Fatalf("result = %#v, %v", result, err)
	}
	capped := &fakeExclusionSequencer{pending: 100}
	result, err = NewTrainingExclusionSequenceService(capped, 10, 2).SequencePending(context.Background())
	if err != nil || result.Assigned != 20 || !result.Truncated {
		t.Fatalf("capped = %#v, %v", result, err)
	}
	contended := &fakeExclusionSequencer{contended: true}
	result, err = NewTrainingExclusionSequenceService(contended, 10, 5).SequencePending(context.Background())
	if err != nil || !result.Contended || contended.calls != 1 || result.Truncated {
		t.Fatalf("contended = %#v, %v (calls %d)", result, err, contended.calls)
	}
	if _, err := NewTrainingExclusionSequenceService(&fakeExclusionSequencer{err: errors.New("boom")}, 10, 2).SequencePending(context.Background()); err == nil {
		t.Fatal("sequencer failure was swallowed")
	}
	if _, err := NewTrainingExclusionSequenceService(seq, 0, 2).SequencePending(context.Background()); err == nil {
		t.Fatal("invalid batch size accepted")
	}
}

func TestTrainingExclusionServiceRejectsWithoutPrincipalOrCapability(t *testing.T) {
	t.Parallel()
	svc := TrainingExclusionService{IDs: fixedIDGenerator{}, Clock: fixedClock{now: time.Now()}}
	cmd := training.RecordCommand{OperationID: "8b0f8c71-6a5e-4c55-9d64-1f1b8f4f3a11", ObjectType: "transactions", ObjectID: "t1", ReasonCode: "confirmed_fraud", Note: "n"}
	if _, _, err := svc.ExcludeRecord(context.Background(), "tenant-1", cmd); err == nil {
		t.Fatal("anonymous exclusion accepted")
	}
}
