package httpapi

import (
	"context"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/training"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/service"
	store "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/store/postgres"
	identity "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	platformauth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func registerInvestigator(router *platformauth.Router, db *pgxpool.Pool, verifier *identity.Verifier) {
	handler := func(c *gin.Context) {
		identity.Serve(c.Writer, c.Request, verifier, func(p identity.Principal, resource string, cmd *identity.Command) (identity.State, error) {
			tenant, e := uuid.Parse(c.Param("tenantId"))
			if e != nil {
				return identity.State{}, identity.Invalid("Invalid tenant.")
			}
			caseID, e := uuid.Parse(c.Param("caseId"))
			if e != nil {
				return identity.State{}, identity.Invalid("Invalid case.")
			}
			return identity.Run(c.Request.Context(), db, p, tenant, caseID, resource, "core", cmd, investigatorDecisionApply(p, tenant, resource))
		})
	}
	router.GET("/v1/investigator/tenants/:tenantId/cases/:caseId/review", platformauth.Policy{Capability: "cases:review", PrincipalType: platformauth.PrincipalUser}, handler)
	router.POST("/v1/investigator/tenants/:tenantId/cases/:caseId/review", platformauth.Policy{Capability: "cases:review", PrincipalType: platformauth.PrincipalUser}, handler)
}

// investigatorDecisionApply is the decision owner's callback for the shared
// case-review pipeline. It runs inside the pipeline's authorized transaction.
// When the command is an excluding review (training.InvestigatorExcludingAction)
// it also records the training exclusion for the reviewed decision's trigger
// record in that same transaction, keyed by the review operation id, so the
// review receipt and the exclusion commit or roll back together and a receipt
// replay writes nothing new.
func investigatorDecisionApply(p identity.Principal, tenant uuid.UUID, resource string) identity.Apply {
	return func(ctx context.Context, tx pgx.Tx, command *identity.Command) (identity.State, error) {
		outcome, status, err := store.InvestigatorState(ctx, tx, tenant, resource)
		if err != nil {
			return identity.State{}, err
		}
		state := service.DecisionReview(outcome, status, command)
		if command != nil && command.Action == training.InvestigatorExcludingAction {
			if _, err := store.RecordInvestigatorReviewExclusion(ctx, tx, tenant.String(), resource, command.OperationID.String(), p.Subject, uuid.NewString(), time.Now().UTC()); err != nil {
				return identity.State{}, err
			}
		}
		return state, nil
	}
}
