package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// ValidateFeatureSetDraft validates a feature set that has not been authored:
// the same shape checks as CreateFeatureSetVersion and the same model and
// statistical-reference checks (validateFeatures), using the given definition
// readers. Unlike authoring, every shape finding is reported (not only the
// first), so a generator can correct all of them at once. It has no effects
// and holds no locks. Infrastructure errors are returned as errors.
//
// The read-only adaptation contract uses it with in-memory readers that
// overlay proposed statistical definitions on the existing ones.
func ValidateFeatureSetDraft(ctx context.Context, tenantID string, model ports.TenantModel, objectType string, features []anomaly.Feature, profiles ports.ProfileReader, seenValues ports.SeenValueReader) ([]anomaly.Detail, error) {
	normalized, err := anomaly.NormalizeFeatures(features)
	if err != nil {
		return []anomaly.Detail{{Code: anomaly.DetailCodeInvalidExpression, Message: fmt.Sprintf("features cannot be encoded: %v", err)}}, nil
	}
	if len(normalized) == 0 || len(normalized) > anomaly.MaxFeatures {
		return []anomaly.Detail{{Code: anomaly.DetailCodeFeatureCount, Message: fmt.Sprintf("a feature set needs 1 to %d features", anomaly.MaxFeatures)}}, nil
	}
	var details []anomaly.Detail
	names := map[string]bool{}
	for _, f := range normalized {
		if err := anomaly.ValidateFeatureShape(f); err != nil {
			details = append(details, shapeDetails(f.Name, err)...)
		}
		if names[f.Name] {
			details = append(details, anomaly.Detail{Feature: f.Name, Code: anomaly.DetailCodeDuplicateName, Message: "name is used twice"})
		}
		names[f.Name] = true
	}
	if len(details) == 0 {
		// The list check adds the derived input-name collisions.
		if err := anomaly.ValidateFeatureList(normalized); err != nil {
			details = append(details, shapeDetails("", err)...)
		}
	}
	if len(details) > 0 {
		return details, nil
	}
	s := AnomalyRegistryService{Statistics: statisticalReferenceChecker{profiles: profiles, seenValues: seenValues}}
	return s.validateFeatures(ctx, tenantID, model, objectType, normalized)
}

func shapeDetails(feature string, err error) []anomaly.Detail {
	var invalid *anomaly.Error
	if errors.As(err, &invalid) && len(invalid.Details) > 0 {
		return invalid.Details
	}
	return []anomaly.Detail{{Feature: feature, Code: anomaly.DetailCodeInvalidExpression, Message: err.Error()}}
}
