package ports

import (
	"context"
	"time"

	"github.com/google/uuid"

	casepkg "github.com/Kwasi-itc/New-fraud-system/backend/case-manager-service/internal/domain/case"
)

type IDGenerator interface {
	New() uuid.UUID
}

type Clock interface {
	Now() time.Time
}

// Repositories is one consistent repository scope: either a pool or one transaction.
type Repositories struct {
	Selections   DecisionSelectionRepository
	Explorer     ExplorationRepository
	Analytics    AnalyticsRepository
	Reports      ReportRepository
	Uploads      UploadRepository
	Workspace    WorkspaceRepository
	Intake       IntakeRepository
	Inboxes      InboxRepository
	Cases        CaseRepository
	Decisions    DecisionLinkRepository
	Screenings   ScreeningLinkRepository
	Tags         TagRepository
	Events       EventRepository
	Files        FileRepository
	Memberships  MembershipRepository
	Contributors ContributorRepository
	References   ReferenceRepository
	Monitors     MonitorSignalRepository
}

// MonitorSignalRepository stores monitor-signal routes, the signals attached
// to cases and the monitor delivery receipts (migration 000017).
type MonitorSignalRepository interface {
	Receipt(ctx context.Context, tenantID, deliveryID uuid.UUID) (*MonitorReceipt, error)
	CreateReceipt(ctx context.Context, r MonitorReceipt) error
	Route(ctx context.Context, tenantID, monitorID uuid.UUID, groupKey string) (*uuid.UUID, error)
	SetRoute(ctx context.Context, tenantID, monitorID uuid.UUID, groupKey string, caseID uuid.UUID, at time.Time) error
	// Attachment returns the signal's row on the case, if attached.
	Attachment(ctx context.Context, tenantID, caseID, signalID uuid.UUID) (*casepkg.MonitorSignal, error)
	// LatestCase returns the case the signal was most recently attached to.
	LatestCase(ctx context.Context, tenantID, signalID uuid.UUID) (*uuid.UUID, error)
	Upsert(ctx context.Context, item casepkg.MonitorSignal) error
	ListByCase(ctx context.Context, tenantID, caseID uuid.UUID, limit int) ([]casepkg.MonitorSignal, error)
	// Page lists a case's attached signals newest attachment first, keyset on
	// (created_at, signal_id); before.ID is the signal id.
	Page(ctx context.Context, tenantID, caseID uuid.UUID, before *casepkg.Cursor, limit int) (casepkg.LinkPage, error)
	// Summaries returns the bounded monitor summary of each given case that
	// has an attached signal, in one query.
	Summaries(ctx context.Context, tenantID uuid.UUID, caseIDs []uuid.UUID) (map[uuid.UUID]casepkg.MonitorSummary, error)
}

// MonitorReceipt records one processed monitor delivery.
type MonitorReceipt struct {
	TenantID    uuid.UUID
	DeliveryID  uuid.UUID
	SignalID    uuid.UUID
	Sequence    int
	Event       string
	PayloadHash string
	CaseID      *uuid.UUID
	Created     bool
	ReceivedAt  time.Time
}

type DecisionSelectionRepository interface {
	Lookup(context.Context, uuid.UUID, []uuid.UUID, string, bool) ([]casepkg.DecisionSelection, error)
}

// ExplorationRepository reads model metadata and tenant records without mutating
// either owner. The service must authorize the case and root decision first.
type ExplorationRepository interface {
	Explore(context.Context, uuid.UUID, casepkg.DecisionReference, casepkg.ExplorationRequest) (casepkg.Exploration, error)
	Decisions(context.Context, uuid.UUID, string, string, string, bool, *casepkg.Cursor) ([]casepkg.ExplorationDecision, error)
}

type UploadRepository interface {
	Create(context.Context, casepkg.Upload) error
	Lock(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (casepkg.Upload, error)
	Save(context.Context, casepkg.Upload) error
}

type WorkspaceRepository interface {
	HasLink(context.Context, uuid.UUID, uuid.UUID, string, uuid.UUID) (bool, error)
	Queue(context.Context, uuid.UUID, casepkg.WorkspaceFilters, int) (casepkg.QueuePage, error)
	Links(context.Context, uuid.UUID, uuid.UUID, string, *casepkg.Cursor, int) (casepkg.LinkPage, error)
}

type IntakeReceipt struct {
	TenantID    uuid.UUID
	Source      string
	EventID     uuid.UUID
	PayloadHash string
	CaseID      uuid.UUID
	CreatedAt   time.Time
}

type IntakeRepository interface {
	Lock(context.Context, uuid.UUID, string, string) error
	Get(context.Context, uuid.UUID, string, uuid.UUID) (*IntakeReceipt, error)
	Create(context.Context, IntakeReceipt) error
}

type UnitOfWork interface {
	WithinTransaction(context.Context, func(Repositories) error) error
}

type InboxRepository interface {
	// LockShared permits concurrent validations while blocking archive/config edits.
	LockShared(ctx context.Context, tenantID, inboxID uuid.UUID) (casepkg.Inbox, error)
	LockUpdate(ctx context.Context, tenantID, inboxID uuid.UUID) (casepkg.Inbox, error)
	Create(ctx context.Context, inbox casepkg.Inbox) (casepkg.Inbox, error)
	Get(ctx context.Context, tenantID, inboxID uuid.UUID) (casepkg.Inbox, error)
	List(ctx context.Context, tenantID uuid.UUID, accessUserID string) ([]casepkg.Inbox, error)
	Update(ctx context.Context, inbox casepkg.Inbox) (casepkg.Inbox, error)
}

type CaseRepository interface {
	LockShared(ctx context.Context, tenantID, caseID uuid.UUID) (casepkg.Case, error)
	Lock(ctx context.Context, tenantID, caseID uuid.UUID) (casepkg.Case, error)
	Create(ctx context.Context, item casepkg.Case) (casepkg.Case, error)
	Get(ctx context.Context, tenantID, caseID uuid.UUID) (casepkg.Case, error)
	List(ctx context.Context, tenantID uuid.UUID, filters casepkg.CaseFilters, limit int) ([]casepkg.Case, error)
	Update(ctx context.Context, item casepkg.Case) (casepkg.Case, error)
	Assign(ctx context.Context, tenantID, caseID uuid.UUID, assignee *string, updatedAt time.Time) error
	Snooze(ctx context.Context, tenantID, caseID uuid.UUID, until *time.Time, updatedAt time.Time) error
}

type DecisionLinkRepository interface {
	Membership(context.Context, uuid.UUID, uuid.UUID) (*casepkg.DecisionLink, error)
	Transfer(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID) error
	FindCase(ctx context.Context, tenantID, decisionID uuid.UUID) (*casepkg.Case, error)
	Create(ctx context.Context, item casepkg.DecisionLink) (casepkg.DecisionLink, error)
	ListByCase(ctx context.Context, tenantID, caseID uuid.UUID) ([]casepkg.DecisionLink, error)
	FindOpenByPivot(ctx context.Context, tenantID uuid.UUID, inboxID *uuid.UUID, pivotValue string) (*casepkg.Case, error)
}

type ScreeningLinkRepository interface {
	CanonicalCase(context.Context, uuid.UUID, uuid.UUID) (*casepkg.Case, error)
	BindContinuous(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (bool, error)
	SyncContinuous(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, time.Time) error
	FindCase(ctx context.Context, tenantID, screeningID uuid.UUID) (*casepkg.Case, error)
	Create(ctx context.Context, item casepkg.ScreeningLink) (casepkg.ScreeningLink, error)
	ListByCase(ctx context.Context, tenantID, caseID uuid.UUID) ([]casepkg.ScreeningLink, error)
}

type TagRepository interface {
	Lock(context.Context, uuid.UUID, uuid.UUID) (casepkg.Tag, error)
	ListByCases(ctx context.Context, tenantID uuid.UUID, caseIDs []uuid.UUID) (map[uuid.UUID][]casepkg.Tag, error)
	Create(ctx context.Context, tag casepkg.Tag) (casepkg.Tag, error)
	Get(ctx context.Context, tenantID, tagID uuid.UUID) (casepkg.Tag, error)
	List(ctx context.Context, tenantID uuid.UUID, target string) ([]casepkg.Tag, error)
	Update(ctx context.Context, tag casepkg.Tag) (casepkg.Tag, error)
	SoftDelete(ctx context.Context, tenantID, tagID uuid.UUID, deletedAt time.Time) error
	AddToCase(ctx context.Context, tenantID, caseID, tagID, id uuid.UUID, createdAt time.Time) error
	RemoveFromCase(ctx context.Context, tenantID, caseID, tagID uuid.UUID, deletedAt time.Time) error
	ListByCase(ctx context.Context, tenantID, caseID uuid.UUID) ([]casepkg.Tag, error)
}

type EventRepository interface {
	Create(ctx context.Context, event casepkg.Event) (casepkg.Event, error)
	ListByCase(ctx context.Context, tenantID, caseID uuid.UUID, limit int) ([]casepkg.Event, error)
}

type FileRepository interface {
	Create(ctx context.Context, file casepkg.File) (casepkg.File, error)
	ListByCase(ctx context.Context, tenantID, caseID uuid.UUID) ([]casepkg.File, error)
}

type MembershipRepository interface {
	RecordChange(ctx context.Context, tenantID, inboxID uuid.UUID, actor *string, kind, userID string, autoAssign bool, at time.Time, capacity int) error
	Has(ctx context.Context, tenantID, inboxID uuid.UUID, userID string) (bool, error)
	List(ctx context.Context, tenantID, inboxID uuid.UUID) ([]casepkg.InboxUser, error)
	Put(ctx context.Context, member casepkg.InboxUser) (casepkg.InboxUser, error)
	Remove(ctx context.Context, tenantID, inboxID uuid.UUID, userID string) error
}

type ContributorRepository interface {
	Add(ctx context.Context, tenantID, caseID uuid.UUID, userID string, at time.Time) error
	List(ctx context.Context, tenantID, caseID uuid.UUID) ([]casepkg.Contributor, error)
	ResolveNames(ctx context.Context, tenantID uuid.UUID, userIDs []string) (map[string]string, error)
}

// ReferenceRepository is a read-only contract over service-owned shared schemas.
type ReferenceRepository interface {
	ManualScreening(context.Context, uuid.UUID, uuid.UUID, string, string, bool) (bool, error)
	DecisionScreening(context.Context, uuid.UUID, uuid.UUID) (*DecisionScreeningReference, error)
	ContinuousScreening(context.Context, uuid.UUID, uuid.UUID) (*ContinuousScreeningReference, error)
	Decisions(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]casepkg.DecisionReference, error)
	Screening(ctx context.Context, tenantID, screeningID uuid.UUID, matchID string) (casepkg.ScreeningReference, error)
	ScreeningFile(ctx context.Context, tenantID, caseID, fileID uuid.UUID) (casepkg.File, error)
}

type ContinuousScreeningReference struct {
	ReviewInboxID *string
	Enabled       bool
	Published     bool
}

type DecisionScreeningReference struct {
	DecisionID    uuid.UUID
	ReviewInboxID *uuid.UUID
	Published     bool
}
