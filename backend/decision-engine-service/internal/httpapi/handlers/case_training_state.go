package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/training"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

// CaseTrainingStateHandler serves POST /internal/case-training-state, the
// receiver of case-manager's training-state callback
// (case-manager-service TRAINING_STATE_CONTRACT.md).
type CaseTrainingStateHandler struct {
	Service service.CaseTrainingStateService
}

const (
	caseTrainingStateMaxBody = 8 << 10
	caseTrainingStateTimeout = 5 * time.Second
)

type caseTrainingStateResponse struct {
	Status        string `json:"status"`
	Applied       bool   `json:"applied"`
	Effect        string `json:"effect,omitempty"`
	Change        string `json:"change,omitempty"`
	DecisionFound *bool  `json:"decision_found,omitempty"`
	ExclusionID   string `json:"exclusion_id,omitempty"`
}

// Receive applies one event. Responses follow the contract's retry classes:
// 200 for applied, stale and duplicate events alike (also for an unknown
// decision, which is recorded); 400 only for malformed bodies; 422 for a
// schema_version this service does not implement; 503 when the event cannot
// be applied right now. Unknown body fields are ignored.
func (h CaseTrainingStateHandler) Receive(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var event training.CaseTrainingEvent
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, caseTrainingStateMaxBody))
	if err := decoder.Decode(&event); err != nil {
		writeBadRequestError(c, "invalid_request", "Request body must be one case training-state event object.", err)
		return
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		writeBadRequestError(c, "invalid_request", "Request body must contain exactly one JSON object.", nil)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), caseTrainingStateTimeout)
	defer cancel()
	result, err := h.Service.Apply(ctx, event, c.GetHeader("Idempotency-Key"))
	if err != nil {
		var invalid *training.Error
		var unsupported training.ErrUnsupportedCaseSchema
		switch {
		case errors.As(err, &invalid):
			writeBadRequestError(c, invalid.Code, invalid.Message, nil)
		case errors.As(err, &unsupported):
			writeAPIError(c, apiErrorSpec{Status: http.StatusUnprocessableEntity, Category: "case_training_state"}, "unsupported_schema_version", unsupported.Error(), nil)
		case errors.Is(err, service.ErrCaseTrainingStateUnavailable):
			writeAPIError(c, apiErrorSpec{Status: http.StatusServiceUnavailable, Category: "case_training_state"}, "case_training_state_unavailable", "The event could not be applied now; retry later.", err)
		default:
			var denied *auth.Error
			if errors.As(err, &denied) {
				writeAPIError(c, apiErrorSpec{}, "", "", err)
				return
			}
			writeAPIError(c, apiErrorSpec{Status: http.StatusInternalServerError, Category: "case_training_state"}, "case_training_state_failed", "The event could not be applied.", err)
		}
		return
	}
	response := caseTrainingStateResponse{Status: "stale", Applied: result.Applied}
	if result.Applied {
		found := result.DecisionFound
		response = caseTrainingStateResponse{Status: "applied", Applied: true, Effect: string(result.Effect), Change: result.Change, DecisionFound: &found, ExclusionID: result.ExclusionID}
		if !found {
			response.Status = "decision_not_found"
		}
	}
	c.JSON(http.StatusOK, response)
}
