package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/workflow"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
	platformauth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
)

// Error codes of the workflow authoring API. Every error response is
// {"error": "<message>", "code": "<code>"} plus, where useful,
// "details": {...}. "error" keeps its earlier meaning (a message for people);
// "code" and "details" are additive. 409 codes are the workflow.Conflict*
// constants.
const (
	authoringCodeInvalidRequest     = "invalid_request"
	authoringCodeInvalidRule        = "workflow_rule_invalid"
	authoringCodeRuleIDMismatch     = "workflow_rule_id_mismatch"
	authoringCodeBodyTooLarge       = "workflow_body_too_large"
	authoringCodeHumanRequired      = "human_operator_required"
	authoringCodeMembershipRequired = "membership_required"
	authoringCodeAccessDenied       = "workflow_access_denied"
	authoringCodeAuthorization      = "authorization_denied"
	authoringCodeScenarioNotFound   = "scenario_not_found"
	authoringCodeRuleNotFound       = "workflow_rule_not_found"
	authoringCodeModelUnavailable   = "data_model_unavailable"
	authoringCodeUnavailable        = "workflow_service_unavailable"
)

type WorkflowAuthoringHandler struct {
	Service service.WorkflowAuthoringService
}

func authoringError(c *gin.Context, status int, code, message string, details map[string]any) {
	body := gin.H{"error": message, "code": code}
	if len(details) > 0 {
		body["details"] = details
	}
	c.JSON(status, body)
}

func (h WorkflowAuthoringHandler) Handle(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	p := platformauth.PrincipalFromContext(c)
	if p == nil || !p.IsHuman() {
		authoringError(c, 403, authoringCodeHumanRequired, "Human operator required.", nil)
		return
	}
	a := workflow.AuthoringActor{UserID: p.Subject, SessionID: p.SessionID.String(), Version: p.AuthzVersion}

	t, sc := c.Param("tenantId"), c.Param("scenarioId")
	for _, id := range []string{t, sc, a.UserID, a.SessionID} {
		if v, e := uuid.Parse(id); e != nil || v == uuid.Nil {
			authoringError(c, 400, authoringCodeInvalidRequest, "Invalid identity or resource ID.", nil)
			return
		}
	}
	if a.Version < 1 {
		authoringError(c, 403, authoringCodeMembershipRequired, "Current membership required.", nil)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	var result any
	var err error
	if c.Request.Method == "GET" {
		result, err = h.Service.List(ctx, t, sc, a)
	} else {
		var in workflow.CaseRule
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, workflow.MaxAuthoringRequestBytes)
		dec := json.NewDecoder(c.Request.Body)
		dec.DisallowUnknownFields()
		err = dec.Decode(&in)
		if err == nil {
			if extra := dec.Decode(new(any)); extra != io.EOF {
				err = extra
				if err == nil {
					err = errors.New("trailing data")
				}
			}
		}
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				authoringError(c, http.StatusRequestEntityTooLarge, authoringCodeBodyTooLarge,
					"Workflow configuration is too large.", map[string]any{"limit_bytes": tooLarge.Limit})
				return
			}
			authoringError(c, 400, authoringCodeInvalidRequest, "Invalid workflow configuration.", nil)
			return
		}
		if in.ID != c.Param("ruleId") {
			authoringError(c, 400, authoringCodeRuleIDMismatch, "Rule ID mismatch.", nil)
			return
		}
		if c.Request.Method == "DELETE" {
			if v, e := uuid.Parse(in.ID); e != nil || v == uuid.Nil || in.UpdatedAt == nil {
				authoringError(c, 400, authoringCodeInvalidRequest, "Rule ID and saved version are required.", nil)
				return
			}
			err = h.Service.Delete(ctx, t, sc, a, in.ID, *in.UpdatedAt)
			result = gin.H{"deleted": in.ID}
		} else {
			if err = in.ValidateInput(); err != nil {
				authoringError(c, 400, authoringCodeInvalidRule, err.Error(), nil)
				return
			}
			result, err = h.Service.Save(ctx, t, sc, a, in)
		}
	}
	if err != nil {
		writeAuthoringFailure(c, err)
		return
	}
	c.JSON(200, result)
}

func writeAuthoringFailure(c *gin.Context, err error) {
	var denied *platformauth.Error
	if errors.As(err, &denied) {
		status, message := platformauth.HTTPError(err)
		authoringError(c, status, authoringCodeAuthorization, message, nil)
		return
	}
	var conflict *workflow.AuthoringConflictError
	switch {
	case errors.As(err, &conflict):
		authoringError(c, 409, conflict.Code, conflict.Message, conflict.Details)
	case errors.Is(err, workflow.ErrAuthoringDenied):
		authoringError(c, 403, authoringCodeAccessDenied, "Workflow or destination inbox access denied.", nil)
	case errors.Is(err, workflow.ErrAuthoringConflict):
		// Defensive: every store conflict is coded; keep the 409 contract.
		authoringError(c, 409, "workflow_conflict", err.Error(), nil)
	case errors.Is(err, workflow.ErrAuthoringInvalid):
		authoringError(c, 400, authoringCodeInvalidRule, err.Error(), nil)
	case errors.Is(err, service.ErrWorkflowAuthoringModelUnavailable):
		authoringError(c, 503, authoringCodeModelUnavailable, "The tenant data model could not be read to validate risk signals. Retry later.", nil)
	case errors.Is(err, workflow.ErrAuthoringRuleNotFound):
		authoringError(c, 404, authoringCodeRuleNotFound, "Workflow rule not found.", nil)
	case errors.Is(err, pgx.ErrNoRows):
		authoringError(c, 404, authoringCodeScenarioNotFound, "Scenario not found.", nil)
	default:
		logHandlerFailure(c, "workflow authoring failed", err)
		authoringError(c, 500, authoringCodeUnavailable, "Workflow service is unavailable. Refresh before retrying.", nil)
	}
}
