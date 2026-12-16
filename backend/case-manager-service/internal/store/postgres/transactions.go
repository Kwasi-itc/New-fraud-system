package postgres

import (
	"context"
	"github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/access"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/ports"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type UnitOfWork struct{ db *pgxpool.Pool }

func NewUnitOfWork(db *pgxpool.Pool) UnitOfWork { return UnitOfWork{db: db} }

func NewRepositories(db queryable) ports.Repositories {
	return ports.Repositories{
		Selections: DecisionSelectionRepository{db: db},
		Explorer:   ExplorationRepository{db: db},
		Analytics:  AnalyticsRepository{db: db},
		Reports:    ReportRepository{db: db},
		Uploads:    UploadRepository{db: db},
		Workspace:  WorkspaceRepository{db: db},
		Intake:     IntakeRepository{db: db},
		Inboxes:    NewInboxRepository(db), Cases: NewCaseRepository(db),
		Decisions: NewDecisionLinkRepository(db), Screenings: NewScreeningLinkRepository(db),
		Tags: NewTagRepository(db), Events: NewEventRepository(db), Files: NewFileRepository(db),
		Memberships: MembershipRepository{db: db}, Contributors: ContributorRepository{db: db}, References: ReferenceRepository{db: db},
		Monitors: MonitorSignalRepository{db: db},
	}
}

func (u UnitOfWork) WithinTransaction(ctx context.Context, fn func(ports.Repositories) error) error {
	tx, err := u.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() {
		// Request cancellation must not prevent releasing a transaction's connection/locks.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()
	// Insert metadata in the same transaction as the action. Failed actions
	// leave no orphaned profiles and concurrent submissions are idempotent.
	if p, ok := access.FromContext(ctx); ok && p.Profile != nil {
		_, err = tx.Exec(ctx, `INSERT INTO case_manager.profiles
   (tenant_id,user_id,display_name,email,profile_picture_url)
   VALUES($1,$2,$3,$4,$5) ON CONFLICT(tenant_id,user_id) DO NOTHING`,
			p.TenantID, p.Subject, p.Profile.Name, p.Profile.Email, p.Profile.PictureURL)
		if err != nil {
			return err
		}
	}
	repos := NewRepositories(tx)
	if err := fn(repos); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
