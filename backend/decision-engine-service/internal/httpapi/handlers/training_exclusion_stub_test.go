package handlers

import (
	"context"
	"errors"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/training"
)

// discardTrainingExclusions accepts the decision-transaction write used by
// stubbed mutation stores and refuses every other operation, so a test that
// unexpectedly reaches analyst paths fails instead of passing silently.
type discardTrainingExclusions struct{}

var errTrainingExclusionStub = errors.New("training exclusion stub: operation not supported")

func (discardTrainingExclusions) CreateMany(_ context.Context, items []training.Exclusion) (int, error) {
	for _, item := range items {
		if err := item.Validate(); err != nil {
			return 0, err
		}
	}
	return len(items), nil
}
func (discardTrainingExclusions) Create(context.Context, training.Exclusion) (training.Exclusion, bool, error) {
	return training.Exclusion{}, false, errTrainingExclusionStub
}
func (discardTrainingExclusions) GetForUpdate(context.Context, string, string) (training.Exclusion, error) {
	return training.Exclusion{}, errTrainingExclusionStub
}
func (discardTrainingExclusions) Reverse(context.Context, string, string, string, string, string, time.Time) (training.Exclusion, error) {
	return training.Exclusion{}, errTrainingExclusionStub
}
func (discardTrainingExclusions) Get(context.Context, string, string) (training.Exclusion, error) {
	return training.Exclusion{}, errTrainingExclusionStub
}
func (discardTrainingExclusions) List(context.Context, string, training.ListFilter) (training.Page, error) {
	return training.Page{}, errTrainingExclusionStub
}
