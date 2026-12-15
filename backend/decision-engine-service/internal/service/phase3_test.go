package service

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/scenario"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	"github.com/google/uuid"
)

type spyRollupClient struct {
	mu       sync.Mutex
	requests []ports.RollupDefinitionRequest
	errFor   string
	onEnsure func()
}

func (s *spyRollupClient) EnsureRollupDefinition(_ context.Context, _ string, req ports.RollupDefinitionRequest) error {
	if s.onEnsure != nil {
		s.onEnsure()
	}
	s.mu.Lock()
	s.requests = append(s.requests, req)
	s.mu.Unlock()
	if req.ValueField == s.errFor {
		return errors.New("owner rejected registration")
	}
	return nil
}

func TestPublicationServiceStartPreparationDefersCapToOwner(t *testing.T) {
	t.Parallel()

	makeAggRule := func(id, valueField, agg, timeOperator string) scenario.Rule {
		raw, _ := json.Marshal(domainast.Node{
			Function: "gt",
			Children: []domainast.Node{
				{
					Function: "Aggregator",
					NamedChildren: map[string]domainast.Node{
						"tableName":  {Constant: "transactions"},
						"fieldName":  {Constant: valueField},
						"aggregator": {Constant: agg},
						"filters": {
							Function: "List",
							Children: []domainast.Node{
								{
									Function: "filter",
									NamedChildren: map[string]domainast.Node{
										"fieldName": {Constant: "merchant_id"},
										"operator":  {Constant: "eq"},
										"value":     {Constant: "m1"},
									},
								},
								{
									Function: "filter",
									NamedChildren: map[string]domainast.Node{
										"fieldName": {Constant: "created_at"},
										"operator":  {Constant: timeOperator},
										"value":     {Constant: "2026-11-01T00:00:00Z"},
									},
								},
							},
						},
					},
				},
				{Constant: 100.0},
			},
		})
		return scenario.Rule{
			ID:          id,
			TenantID:    "t1",
			IterationID: "i1",
			Name:        "rule-" + id,
			Formula:     raw,
		}
	}

	trueFormula, _ := json.Marshal(domainast.Node{Constant: true})
	review, block, decline := 10, 20, 30
	dmReader := &publicationDataModelReader{
		model: ports.TenantModel{
			RevisionID:        "rev-1",
			RecordLookupField: "object_id",
			Tables: map[string]ports.TenantModelTable{
				"transactions": {
					ID:   "tbl-1",
					Name: "transactions",
					Fields: map[string]ports.TenantModelField{
						"object_id":   {Name: "object_id", Type: "string"},
						"merchant_id": {Name: "merchant_id", Type: "string"},
						"created_at":  {Name: "created_at", Type: "timestamptz"},
						"amount1":     {Name: "amount1", Type: "float"},
						"amount2":     {Name: "amount2", Type: "float"},
						"amount3":     {Name: "amount3", Type: "float"},
						"amount4":     {Name: "amount4", Type: "float"},
						"amount5":     {Name: "amount5", Type: "float"},
					},
				},
			},
		},
		jobs: []ports.ManagedIndexJob{
			{
				ID:             "idx-1",
				TableName:      "transactions",
				IndexType:      "search",
				Status:         "applied",
				Columns:        []string{"merchant_id", "created_at"},
				IncludeColumns: []string{"amount1", "amount2", "amount3", "amount4", "amount5", "object_id"},
			},
		},
	}

	pubRepo := nilPublicationRepository(nil)
	scnRepo := multiScenarioRepoStub{scenarios: []scenario.Scenario{{ID: "s1", TenantID: "t1", TriggerObjectType: "transactions"}}}
	iterRepo := multiIterationRepoStub{iterations: map[string]scenario.Iteration{
		"i1": {
			ID:                           "i1",
			ScenarioID:                   "s1",
			TenantID:                     "t1",
			Status:                       scenario.IterationStatusCommitted,
			TriggerFormula:               trueFormula,
			ScoreReviewThreshold:         &review,
			ScoreBlockAndReviewThreshold: &block,
			ScoreDeclineThreshold:        &decline,
		},
	}}
	ruleRepo := ruleListMapStub{byIter: map[string][]scenario.Rule{
		"i1": {
			makeAggRule("r1", "amount1", "SUM", "gte"),
			makeAggRule("r2", "amount2", "SUM", "gte"),
			makeAggRule("r3", "amount3", "AVG", "gte"),
			makeAggRule("r4", "amount4", "SUM", "gte"),
			makeAggRule("r5", "object_id", "COUNT", "gte"),
			makeAggRule("duplicate", "amount1", "SUM", "gte"),
			makeAggRule("not-numeric", "merchant_id", "SUM", "gte"),
			makeAggRule("unbounded-lower", "amount5", "SUM", "lt"),
			makeAggRule("unsupported-operation", "amount5", "MIN", "gte"),
		},
	}}

	svc := NewPublicationService(
		rollbackTxManagerStub{},
		fixedIDGenerator{id: uuid.MustParse("11111111-1111-1111-1111-111111111111")},
		fixedClock{now: time.Date(2026, 11, 25, 21, 0, 0, 0, time.UTC)},
		pubRepo,
		scnRepo,
		iterRepo,
		ruleRepo,
		dmReader,
	)
	rollupClient := &spyRollupClient{errFor: "amount2"}
	svc.SetRollupClient(rollupClient)

	status, err := svc.StartPreparation(context.Background(), "t1", "s1", "i1")
	if err != nil {
		t.Fatalf("StartPreparation() error = %v", err)
	}
	if !status.PreparationFinished || status.PreparationRequired {
		t.Fatalf("expected index preparation finished (rollups must not block Publish), got %+v", status)
	}
	if len(rollupClient.requests) != 5 {
		t.Fatalf("requested %+v, want all 5 unique eligible definitions checked by owner", rollupClient.requests)
	}
	if got := rollupClient.requests[4]; got != (ports.RollupDefinitionRequest{TableName: "transactions", GroupField: "merchant_id", TimeField: "created_at", ValueField: "object_id"}) {
		t.Fatalf("merchant count registration = %+v", got)
	}
	if len(status.Warnings) != 1 {
		t.Fatalf("expected 1 owner rejection warning, got %v", status.Warnings)
	}

	t.Run("publish registers only after a successful commit", func(t *testing.T) {
		store := rollupPublicationStore{scenarios: scnRepo, iterations: iterRepo}
		commitFailure := errors.New("commit failed")
		for _, txErr := range []error{commitFailure, nil} {
			committed := false
			svc.txManager = rollupPublicationTx{store: store, onCommit: func() error {
				committed = txErr == nil
				return txErr
			}}
			rollupClient.requests = nil
			rollupClient.onEnsure = func() {
				if !committed {
					t.Error("owner registration ran before commit")
				}
			}
			_, err := svc.Publish(context.Background(), "t1", "s1", "i1")
			if !errors.Is(err, txErr) {
				t.Fatalf("publish error = %v, want %v", err, txErr)
			}
			if !committed && len(rollupClient.requests) != 0 {
				t.Fatal("failed publish registered rollups")
			}
			if committed && len(rollupClient.requests) != 5 {
				t.Fatalf("successful publish sent %d registrations", len(rollupClient.requests))
			}
		}
	})
}

type rollupPublicationStore struct {
	ports.MutationStore
	scenarios  ports.ScenarioRepository
	iterations ports.ScenarioIterationRepository
}

func (s rollupPublicationStore) Scenarios() ports.ScenarioRepository           { return s.scenarios }
func (s rollupPublicationStore) Iterations() ports.ScenarioIterationRepository { return s.iterations }
func (s rollupPublicationStore) Publications() ports.ScenarioPublicationRepository {
	return rollupPublicationRepo{}
}

type rollupPublicationRepo struct {
	ports.ScenarioPublicationRepository
}

func (rollupPublicationRepo) Create(_ context.Context, pub scenario.Publication) (scenario.Publication, error) {
	return pub, nil
}

type rollupPublicationTx struct {
	store    ports.MutationStore
	onCommit func() error
}

func (tx rollupPublicationTx) Run(_ context.Context, fn func(ports.MutationStore) error) error {
	if err := fn(tx.store); err != nil {
		return err
	}
	return tx.onCommit()
}
