package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	a "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/adaptation"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/anomaly"
	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// FeatureSetCreator is the anomaly registry's authoring command. It enforces
// anomaly-models:write, validates against the current tenant model and the
// statistical definitions, runs its own short transaction and returns the
// existing version for identical content.
type FeatureSetCreator interface {
	CreateFeatureSetVersion(ctx context.Context, tenantID string, cmd CreateFeatureSetVersionCommand) (anomaly.FeatureSetVersion, bool, error)
}

// SetupFeatureSetStatusReason is recorded on feature set versions created from
// a setup suggestion. The version starts disabled: not evaluated, not logged.
const SetupFeatureSetStatusReason = "Proposed by AI Assist tenant setup; a person must start collecting."

// AdaptationSetupService reviews and applies tenant setup suggestions. Item
// decisions and applications are recorded in decision-engine tables; owner
// objects are created only through their owners' rules: ingestion definitions
// by the browser through ingestion's API (verified here through its read
// views), feature sets through the anomaly registry service, and scenarios
// as unpublished drafts. Nothing is published, aliased, activated or trained.
type AdaptationSetupService struct {
	Tx          ports.TransactionManager
	Validator   ValidationService
	FeatureSets FeatureSetCreator
	Cache       DecisionMetadataCacheInvalidator
	Clock       func() time.Time
}

func (s AdaptationSetupService) now() time.Time {
	if s.Clock != nil {
		return s.Clock().UTC()
	}
	return time.Now().UTC()
}

type setupSnapshot struct {
	Status   string
	Revision int
	Content  a.SetupContent
	States   map[string]setupItemState
}

type setupItemState struct {
	Status  string
	Version int
	Applied json.RawMessage
}

func (s setupSnapshot) stateMap() map[string]string {
	out := map[string]string{}
	for id, st := range s.States {
		out[id] = st.Status
	}
	return out
}

func (s setupSnapshot) state(id string) string {
	if st, ok := s.States[id]; ok {
		return st.Status
	}
	return a.ItemPending
}

func setupPrincipal(ctx context.Context, tenant string, capabilities ...string) (auth.Principal, error) {
	p, ok := auth.FromContext(ctx)
	if !ok || !p.IsHuman() || p.TenantID.String() != tenant {
		return p, auth.Forbidden()
	}
	for _, c := range capabilities {
		if !p.Can(c) {
			return p, auth.Forbidden()
		}
	}
	return p, nil
}

func checkAuthority(ctx context.Context, tx pgx.Tx, p auth.Principal, capabilities ...string) error {
	for _, c := range capabilities {
		if err := auth.CheckCapability(ctx, tx, p, c, true); err != nil {
			return err
		}
	}
	return nil
}

// receipt serializes the operation ID and returns a committed response for
// an identical retry; a different command under the key is a conflict.
func receipt(ctx context.Context, tx pgx.Tx, tenant, actor, key, hash string) (json.RawMessage, bool, error) {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, tenant+":"+actor+":"+key); err != nil {
		return nil, false, err
	}
	var old string
	var out json.RawMessage
	err := tx.QueryRow(ctx, `SELECT request_hash,response FROM core.adaptation_command_receipts WHERE tenant_id=$1 AND actor_id=$2 AND operation_id=$3`, tenant, actor, key).Scan(&old, &out)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if old != hash {
		return nil, false, a.Conflict("Idempotency key was already used for another command.")
	}
	return out, true, nil
}

func saveReceipt(ctx context.Context, tx pgx.Tx, tenant, proposal, actor, key, hash string, response json.RawMessage) error {
	_, err := tx.Exec(ctx, `INSERT INTO core.adaptation_command_receipts(tenant_id,proposal_id,actor_id,operation_id,request_hash,response) VALUES($1,$2,$3,$4,$5,$6)`, tenant, proposal, actor, key, hash, response)
	return err
}

// loadSetup reads the proposal's latest revision and item states. With lock,
// the proposal row and then its item rows are locked, in that order (the
// lock order of every setup command).
func loadSetup(ctx context.Context, tx pgx.Tx, tenant, id string, lock bool) (setupSnapshot, error) {
	var snap setupSnapshot
	var kind string
	var raw json.RawMessage
	suffix := ""
	if lock {
		suffix = " FOR UPDATE OF p"
	}
	err := tx.QueryRow(ctx, `SELECT p.status,p.kind,r.revision,r.content FROM core.adaptation_proposals p
		JOIN LATERAL (SELECT revision,content FROM core.adaptation_proposal_revisions WHERE tenant_id=p.tenant_id AND proposal_id=p.id ORDER BY revision DESC LIMIT 1) r ON true
		WHERE p.tenant_id=$1 AND p.id=$2`+suffix, tenant, id).Scan(&snap.Status, &kind, &snap.Revision, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return snap, a.NotFound()
	}
	if err != nil {
		return snap, err
	}
	if kind != a.KindTenantSetup {
		return snap, &a.Error{Status: 409, Code: "unsupported_proposal_kind", Message: "Only setup suggestions have item reviews."}
	}
	if snap.Content, err = a.ParseSetupContent(raw); err != nil {
		return snap, err
	}
	stmt := `SELECT item_id,status,version,applied FROM core.adaptation_setup_items WHERE tenant_id=$1 AND proposal_id=$2 AND revision=$3 ORDER BY item_id`
	if lock {
		stmt += " FOR UPDATE"
	}
	rows, err := tx.Query(ctx, stmt, tenant, id, snap.Revision)
	if err != nil {
		return snap, err
	}
	defer rows.Close()
	snap.States = map[string]setupItemState{}
	for rows.Next() {
		var item string
		var st setupItemState
		if err = rows.Scan(&item, &st.Status, &st.Version, &st.Applied); err != nil {
			return snap, err
		}
		snap.States[item] = st
	}
	return snap, rows.Err()
}

func requirePending(snap setupSnapshot, revision int) error {
	if snap.Revision != revision {
		return a.Conflict("Proposal revision changed.")
	}
	if snap.Status != "pending" {
		return a.Conflict("This setup suggestion is no longer open for review.")
	}
	return nil
}

// setItem writes the item state (insert or version increment) and appends
// its audit event inside the caller's transaction.
func setItem(ctx context.Context, tx pgx.Tx, tenant, proposal string, revision int, item a.SetupItem, status, actor, reason string, applied any) (int, error) {
	var appliedJSON []byte
	if applied != nil {
		var err error
		if appliedJSON, err = json.Marshal(applied); err != nil {
			return 0, err
		}
	}
	var reasonValue *string
	if strings.TrimSpace(reason) != "" {
		reasonValue = &reason
	}
	var version int
	err := tx.QueryRow(ctx, `INSERT INTO core.adaptation_setup_items(tenant_id,proposal_id,revision,item_id,section,status,actor_id,reason,applied)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)
		ON CONFLICT(tenant_id,proposal_id,revision,item_id) DO UPDATE SET status=excluded.status,actor_id=excluded.actor_id,reason=excluded.reason,
		 applied=excluded.applied,version=core.adaptation_setup_items.version+1,updated_at=clock_timestamp()
		RETURNING version`, tenant, proposal, revision, item.ItemID, item.Section, status, actor, reasonValue, appliedJSON).Scan(&version)
	if err != nil {
		return 0, err
	}
	action := map[string]string{a.ItemAccepted: "accept", a.ItemRejected: "reject", a.ItemApplied: "apply"}[status]
	_, err = tx.Exec(ctx, `INSERT INTO core.adaptation_setup_item_events(tenant_id,proposal_id,revision,item_id,action,actor_id,reason,applied) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`,
		tenant, proposal, revision, item.ItemID, action, actor, reasonValue, appliedJSON)
	return version, err
}

// finalize closes the suggestion once every item is rejected or applied:
// approved when anything was applied, otherwise rejected.
func finalize(ctx context.Context, tx pgx.Tx, tenant, proposal string, content a.SetupContent) (string, error) {
	states := map[string]string{}
	rows, err := tx.Query(ctx, `SELECT item_id,status FROM core.adaptation_setup_items s WHERE tenant_id=$1 AND proposal_id=$2
		AND revision=(SELECT max(revision) FROM core.adaptation_proposal_revisions r WHERE r.tenant_id=s.tenant_id AND r.proposal_id=s.proposal_id)`, tenant, proposal)
	if err != nil {
		return "", err
	}
	for rows.Next() {
		var id, st string
		if err = rows.Scan(&id, &st); err != nil {
			rows.Close()
			return "", err
		}
		states[id] = st
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return "", err
	}
	anyApplied := false
	for _, item := range content.Items() {
		if item.Section == a.SectionFeatureSet && states[item.ItemID] != a.ItemApplied {
			// An unapplied container is settled once none of its features
			// can still be applied (every feature rejected).
			settled := true
			for _, f := range content.FeatureSet.Features {
				if states[f.ItemID] != a.ItemRejected {
					settled = false
				}
			}
			if !settled {
				return "pending", nil
			}
			continue
		}
		switch states[item.ItemID] {
		case a.ItemApplied:
			anyApplied = true
		case a.ItemRejected:
		default:
			return "pending", nil
		}
	}
	status := "rejected"
	if anyApplied {
		status = "approved"
	}
	_, err = tx.Exec(ctx, `UPDATE core.adaptation_proposals SET status=$3,review_version=review_version+1 WHERE tenant_id=$1 AND id=$2 AND status='pending'`, tenant, proposal, status)
	return status, err
}

func validUUIDKey(key string) error {
	if parsed, e := uuid.Parse(key); e != nil || parsed == uuid.Nil {
		return a.Invalid("Idempotency-Key must be a nonzero UUID.")
	}
	return nil
}

// Decide accepts or rejects one item. Applied items are final.
func (s AdaptationSetupService) Decide(ctx context.Context, tenant, proposal, itemID, key string, cmd a.SetupDecision) (json.RawMessage, error) {
	if err := cmd.Validate(); err != nil {
		return nil, err
	}
	if !a.ValidItemID(itemID) {
		return nil, a.Invalid("Invalid setup item identifier.")
	}
	if err := validUUIDKey(key); err != nil {
		return nil, err
	}
	p, err := setupPrincipal(ctx, tenant, "adaptation:read", "adaptation:review")
	if err != nil {
		return nil, err
	}
	hash := a.HashSetupCommand("setup_decision", proposal, itemID, cmd)
	var out json.RawMessage
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := store.RawTx()
		if e := checkAuthority(ctx, tx, p, "adaptation:read", "adaptation:review"); e != nil {
			return e
		}
		saved, ok, e := receipt(ctx, tx, tenant, p.Subject, key, hash)
		if e != nil || ok {
			out = saved
			return e
		}
		snap, e := loadSetup(ctx, tx, tenant, proposal, true)
		if e != nil {
			return e
		}
		if e = requirePending(snap, cmd.Revision); e != nil {
			return e
		}
		item, found := snap.Content.Item(itemID)
		if !found {
			return a.NotFound()
		}
		if item.Section == a.SectionFeatureSet {
			// The feature set is a container: reviewers decide its features, and
			// it is applied with the accepted ones.
			return a.Invalid("Decide the individual features; the feature set is applied with the accepted ones.")
		}
		current := snap.States[itemID]
		if current.Status == a.ItemApplied {
			return &a.Error{Status: 409, Code: "item_applied", Message: "This item was already applied; its decision is final."}
		}
		if current.Version != cmd.ExpectedVersion {
			return a.Conflict("This item was changed by another reviewer. Refresh to see the current state.")
		}
		status := a.ItemAccepted
		if cmd.Decision == "reject" {
			status = a.ItemRejected
		}
		version, e := setItem(ctx, tx, tenant, proposal, snap.Revision, item, status, p.Subject, cmd.Reason, nil)
		if e != nil {
			return e
		}
		proposalStatus, e := finalize(ctx, tx, tenant, proposal, snap.Content)
		if e != nil {
			return e
		}
		out, e = json.Marshal(map[string]any{"proposal_id": proposal, "revision": snap.Revision, "proposal_status": proposalStatus,
			"item": map[string]any{"item_id": itemID, "section": item.Section, "status": status, "version": version}})
		if e != nil {
			return e
		}
		return saveReceipt(ctx, tx, tenant, proposal, p.Subject, key, hash, out)
	})
	return out, err
}

// Apply applies the accepted items of one section. See the README for the
// order: definitions (created through ingestion, verified here), then the
// feature set, then the scenario draft.
func (s AdaptationSetupService) Apply(ctx context.Context, tenant, proposal, key string, cmd a.SetupApply) (json.RawMessage, bool, error) {
	if err := cmd.Validate(); err != nil {
		return nil, false, err
	}
	if err := validUUIDKey(key); err != nil {
		return nil, false, err
	}
	capabilities := []string{"adaptation:read", "adaptation:approve"}
	if cmd.Section == a.ApplyScenario {
		capabilities = append(capabilities, "scenarios:write")
	}
	p, err := setupPrincipal(ctx, tenant, capabilities...)
	if err != nil {
		return nil, false, err
	}
	hash := a.HashSetupCommand("setup_apply", proposal, "", cmd)
	// A short read: replay, current authority and the snapshot the network
	// work below is based on. No lock is held across validation calls.
	var snap setupSnapshot
	var replay json.RawMessage
	err = s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := store.RawTx()
		if e := checkAuthority(ctx, tx, p, capabilities...); e != nil {
			return e
		}
		saved, ok, e := receipt(ctx, tx, tenant, p.Subject, key, hash)
		if e != nil || ok {
			replay = saved
			return e
		}
		snap, e = loadSetup(ctx, tx, tenant, proposal, false)
		if e != nil {
			return e
		}
		return requirePending(snap, cmd.Revision)
	})
	if err != nil || replay != nil {
		return replay, false, err
	}
	switch cmd.Section {
	case a.ApplyDefinitions:
		return s.applyDefinitions(ctx, p, tenant, proposal, key, hash, cmd)
	case a.ApplyFeatureSet:
		return s.applyFeatureSet(ctx, p, tenant, proposal, key, hash, cmd, snap)
	default:
		return s.applyScenario(ctx, p, tenant, proposal, key, hash, cmd, snap, capabilities)
	}
}

// commit runs the final short transaction of an apply: authority, receipt,
// proposal and item locks, then body.
func (s AdaptationSetupService) commit(ctx context.Context, p auth.Principal, tenant, proposal, key, hash string, revision int, capabilities []string,
	body func(tx pgx.Tx, store ports.MutationStore, snap setupSnapshot) (map[string]any, error)) (json.RawMessage, bool, error) {
	var out json.RawMessage
	created := false
	err := s.Tx.Run(ctx, func(store ports.MutationStore) error {
		tx := store.RawTx()
		if e := checkAuthority(ctx, tx, p, capabilities...); e != nil {
			return e
		}
		saved, ok, e := receipt(ctx, tx, tenant, p.Subject, key, hash)
		if e != nil || ok {
			out = saved
			return e
		}
		snap, e := loadSetup(ctx, tx, tenant, proposal, true)
		if e != nil {
			return e
		}
		if e = requirePending(snap, revision); e != nil {
			return e
		}
		result, e := body(tx, store, snap)
		if e != nil {
			return e
		}
		status, e := finalize(ctx, tx, tenant, proposal, snap.Content)
		if e != nil {
			return e
		}
		result["proposal_id"], result["revision"], result["proposal_status"] = proposal, revision, status
		if out, e = json.Marshal(result); e != nil {
			return e
		}
		created = true
		return saveReceipt(ctx, tx, tenant, proposal, p.Subject, key, hash, out)
	})
	return out, created, err
}

func nothingToApply(message string) error {
	return &a.Error{Status: 409, Code: "nothing_to_apply", Message: message}
}

// applyDefinitions records accepted definitions that the reviewer created
// through ingestion's API. It reads ingestion's versioned definition views
// (read-only contract) and never writes ingestion data.
func (s AdaptationSetupService) applyDefinitions(ctx context.Context, p auth.Principal, tenant, proposal, key, hash string, cmd a.SetupApply) (json.RawMessage, bool, error) {
	return s.commit(ctx, p, tenant, proposal, key, hash, cmd.Revision, []string{"adaptation:read", "adaptation:approve"},
		func(tx pgx.Tx, _ ports.MutationStore, snap setupSnapshot) (map[string]any, error) {
			results := []map[string]any{}
			for _, d := range snap.Content.Definitions {
				if snap.state(d.ItemID) != a.ItemAccepted {
					continue
				}
				outcome, applied, err := verifyDefinition(ctx, tx, tenant, d)
				if err != nil {
					return nil, err
				}
				result := map[string]any{"item_id": d.ItemID, "name": d.Name, "kind": d.Kind, "outcome": outcome}
				if outcome == "applied" {
					if _, err = setItem(ctx, tx, tenant, proposal, snap.Revision, a.SetupItem{ItemID: d.ItemID, Section: a.SectionDefinition}, a.ItemApplied, p.Subject, "", applied); err != nil {
						return nil, err
					}
					result["applied"] = applied
				}
				results = append(results, result)
			}
			if len(results) == 0 {
				return nil, nothingToApply("No accepted definitions are waiting to be applied.")
			}
			return map[string]any{"section": a.ApplyDefinitions, "results": results}, nil
		})
}

// verifyDefinition compares an accepted definition with ingestion's entity
// profile or seen-value set of the same name. Outcomes: applied, missing,
// mismatch (another definition owns the name) or disabled.
func verifyDefinition(ctx context.Context, tx pgx.Tx, tenant string, d a.SetupDefinition) (string, map[string]any, error) {
	var id, status, table, entity, value string
	match := false
	switch d.Kind {
	case "profile":
		var timeField, partition, segment string
		err := tx.QueryRow(ctx, `SELECT definition_id::text,definition_status,table_name,entity_field,coalesce(time_field,''),coalesce(value_field,''),coalesce(partition_field,''),coalesce(segment_field,'')
			FROM core_ingestion.profile_definitions_v1 WHERE tenant_id=$1 AND profile_name=$2 AND profile_scope='entity'`, tenant, d.Name).
			Scan(&id, &status, &table, &entity, &timeField, &value, &partition, &segment)
		if errors.Is(err, pgx.ErrNoRows) {
			return "missing", nil, nil
		}
		if err != nil {
			return "", nil, err
		}
		match = table == d.TableName && entity == d.EntityField && value == d.ValueField && a.SameOptional(d.TimeField, timeField) &&
			a.SameOptional(d.PartitionField, partition) && a.SameOptional(d.SegmentField, segment)
	case "seen_value_set":
		err := tx.QueryRow(ctx, `SELECT definition_id::text,definition_status,table_name,entity_field,value_field
			FROM core_ingestion.seen_value_definitions_v1 WHERE tenant_id=$1 AND set_name=$2`, tenant, d.Name).Scan(&id, &status, &table, &entity, &value)
		if errors.Is(err, pgx.ErrNoRows) {
			return "missing", nil, nil
		}
		if err != nil {
			return "", nil, err
		}
		match = table == d.TableName && entity == d.EntityField && value == d.ValueField
	default:
		return "mismatch", nil, nil
	}
	if !match {
		return "mismatch", nil, nil
	}
	if status == "disabled" {
		return "disabled", nil, nil
	}
	return "applied", map[string]any{"kind": d.Kind, "name": d.Name, "definition_id": id, "status": status}, nil
}

func dependencyError(problems []a.DependencyProblem) error {
	return &a.Error{Status: 409, Code: "dependencies_not_applied", Message: "Apply the statistical definitions these items read first (or reject the items that need them).", Details: problems}
}

func notReadyMessage(message string) bool {
	return strings.Contains(message, "not ready") || strings.Contains(message, "not defined for this tenant") || strings.Contains(message, "not active (status")
}

func (s AdaptationSetupService) applyFeatureSet(ctx context.Context, p auth.Principal, tenant, proposal, key, hash string, cmd a.SetupApply, snap setupSnapshot) (json.RawMessage, bool, error) {
	set := snap.Content.FeatureSet
	if set == nil {
		return nil, false, nothingToApply("This suggestion has no feature set.")
	}
	// The feature set is a container without its own decision: applying it
	// creates a version from the accepted features.
	if snap.state(set.ItemID) == a.ItemApplied {
		return nil, false, &a.Error{Status: 409, Code: "item_applied", Message: "The feature set was already applied."}
	}
	var items []a.SetupItem
	var features []anomaly.Feature
	for _, f := range set.Features {
		if snap.state(f.ItemID) != a.ItemAccepted {
			continue
		}
		var expression domainast.Node
		if err := json.Unmarshal([]byte(f.ExpressionJSON), &expression); err != nil {
			return nil, false, &a.Error{Status: 422, Code: "feature_set_invalid", Message: "A stored feature expression is unreadable.", Details: []anomaly.Detail{{Feature: f.Name, Code: anomaly.DetailCodeInvalidExpression, Message: "expression is not valid JSON"}}}
		}
		items = append(items, a.SetupItem{ItemID: f.ItemID, Section: a.SectionFeature, DependsOn: f.DependsOn})
		features = append(features, anomaly.Feature{Name: f.Name, Kind: f.Kind, Expression: expression, Categories: f.Categories,
			NullPolicy: anomaly.NullPolicy{Impute: f.Impute, MissingIndicator: f.MissingIndicator}})
	}
	if len(features) == 0 {
		return nil, false, nothingToApply("Accept at least one feature before applying the feature set.")
	}
	if problems := a.UnappliedDependencies(items, snap.stateMap()); len(problems) > 0 {
		return nil, false, dependencyError(problems)
	}
	if s.FeatureSets == nil {
		return nil, false, &a.Error{Status: 503, Code: "anomaly_unavailable", Message: "The anomaly model registry is not available in this deployment."}
	}
	// The registry validates against the current model and definitions and
	// commits in its own short transaction; identical content is returned
	// as the existing version, so a retry after a failure below is safe.
	version, _, err := s.FeatureSets.CreateFeatureSetVersion(ctx, tenant, CreateFeatureSetVersionCommand{Name: set.Name, ObjectType: set.ObjectType,
		Description: set.Description, Features: features, Status: anomaly.FeatureSetStatusDisabled, StatusReason: SetupFeatureSetStatusReason})
	if err != nil {
		var ae *anomaly.Error
		if errors.As(err, &ae) {
			switch {
			case len(ae.Details) > 0:
				notReady := false
				for _, d := range ae.Details {
					if d.Code == anomaly.DetailCodeInvalidReference && notReadyMessage(d.Message) {
						notReady = true
					}
				}
				if notReady {
					return nil, false, &a.Error{Status: 409, Code: "dependencies_not_ready", Message: "Ingestion has not finished building a definition these features read. Try again once it is ready.", Details: ae.Details}
				}
				return nil, false, &a.Error{Status: 422, Code: "feature_set_invalid", Message: "The feature set no longer validates against the current model.", Details: ae.Details}
			case ae.Code == "conflict":
				return nil, false, &a.Error{Status: 409, Code: "feature_set_conflict", Message: ae.Message}
			case ae.Code == "invalid_request":
				return nil, false, &a.Error{Status: 422, Code: "feature_set_invalid", Message: ae.Message}
			}
		}
		if errors.Is(err, ErrAnomalyModelUnavailable) {
			return nil, false, &a.Error{Status: 503, Code: "model_unavailable", Message: "Current model validation is unavailable."}
		}
		return nil, false, err
	}
	applied := map[string]any{"feature_set_id": version.FeatureSetID, "feature_set_name": version.FeatureSetName, "version_id": version.ID,
		"version": version.Version, "status": version.Status}
	return s.commit(ctx, p, tenant, proposal, key, hash, cmd.Revision, []string{"adaptation:read", "adaptation:approve"},
		func(tx pgx.Tx, _ ports.MutationStore, current setupSnapshot) (map[string]any, error) {
			if current.state(set.ItemID) == a.ItemApplied {
				return nil, &a.Error{Status: 409, Code: "item_applied", Message: "The feature set was already applied."}
			}
			for _, item := range items {
				if current.state(item.ItemID) != a.ItemAccepted {
					return nil, a.Conflict("A feature decision changed. Refresh and apply again.")
				}
			}
			for _, item := range append([]a.SetupItem{{ItemID: set.ItemID, Section: a.SectionFeatureSet}}, items...) {
				if _, err := setItem(ctx, tx, tenant, proposal, current.Revision, item, a.ItemApplied, p.Subject, "", applied); err != nil {
					return nil, err
				}
			}
			return map[string]any{"section": a.ApplyFeatureSet, "feature_set_version": applied, "features_applied": len(items)}, nil
		})
}

func (s AdaptationSetupService) applyScenario(ctx context.Context, p auth.Principal, tenant, proposal, key, hash string, cmd a.SetupApply, snap setupSnapshot, capabilities []string) (json.RawMessage, bool, error) {
	sc := snap.Content.Scenario
	if sc == nil {
		return nil, false, nothingToApply("This suggestion has no scenario.")
	}
	switch snap.state(sc.ItemID) {
	case a.ItemApplied:
		return nil, false, &a.Error{Status: 409, Code: "item_applied", Message: "The scenario was already applied."}
	case a.ItemAccepted:
	default:
		return nil, false, &a.Error{Status: 409, Code: "not_accepted", Message: "Accept the scenario trigger and thresholds before applying it."}
	}
	items := []a.SetupItem{{ItemID: sc.ItemID, Section: a.SectionScenario, DependsOn: sc.DependsOn}}
	spec := scenarioDraftSpec{Title: sc.Title, Description: sc.Description, ObjectType: sc.ObjectType, Trigger: json.RawMessage(sc.TriggerFormulaJSON),
		Review: sc.ScoreReviewThreshold, Block: sc.ScoreBlockAndReviewThreshold, Decline: sc.ScoreDeclineThreshold}
	candidate := CandidateDefinition{ObjectType: sc.ObjectType, TriggerFormula: spec.Trigger, ScoreReviewThreshold: spec.Review,
		ScoreBlockAndReviewThreshold: spec.Block, ScoreDeclineThreshold: spec.Decline}
	for _, r := range sc.Rules {
		if snap.state(r.ItemID) != a.ItemAccepted {
			continue
		}
		if !json.Valid([]byte(r.FormulaJSON)) || len(r.FormulaJSON) > 32768 {
			return nil, false, &a.Error{Status: 422, Code: "scenario_invalid", Message: "A stored rule formula is unreadable."}
		}
		items = append(items, a.SetupItem{ItemID: r.ItemID, Section: a.SectionRule, DependsOn: r.DependsOn})
		spec.Rules = append(spec.Rules, scenarioDraftRule{Name: r.Name, Description: r.Description, Formula: json.RawMessage(r.FormulaJSON), Score: r.ScoreModifier})
		candidate.Rules = append(candidate.Rules, CandidateRule{Name: r.Name, Formula: json.RawMessage(r.FormulaJSON), ScoreModifier: r.ScoreModifier})
	}
	if len(spec.Rules) == 0 {
		return nil, false, nothingToApply("Accept at least one rule before applying the scenario.")
	}
	if !json.Valid(spec.Trigger) {
		return nil, false, &a.Error{Status: 422, Code: "scenario_invalid", Message: "The stored trigger formula is unreadable."}
	}
	if problems := a.UnappliedDependencies(items, snap.stateMap()); len(problems) > 0 {
		return nil, false, dependencyError(problems)
	}
	// Rule-pack imports name tenant custom lists; the accepted rules' lists
	// are created empty with the draft, which needs lists:write.
	lists := scenarioLists(snap.Content, func(id string) bool { return snap.state(id) == a.ItemAccepted })
	if len(lists) > 0 {
		capabilities = append(append([]string{}, capabilities...), "lists:write")
		if !p.Can("lists:write") {
			return nil, false, &a.Error{Status: 403, Code: "authorization_denied", Message: "Creating the empty lists these rules read requires the lists:write permission."}
		}
	}
	validation, err := s.Validator.ValidateCandidate(ctx, tenant, candidate)
	if err != nil {
		return nil, false, &a.Error{Status: 503, Code: "model_unavailable", Message: "Current model validation is unavailable."}
	}
	if !validation.Valid {
		notReady := false
		messages := append(append([]string{}, validation.Errors...), validation.TriggerErrors...)
		for _, r := range validation.RuleResults {
			messages = append(messages, r.Errors...)
		}
		for _, m := range messages {
			if notReadyMessage(m) {
				notReady = true
			}
		}
		if notReady {
			return nil, false, &a.Error{Status: 409, Code: "dependencies_not_ready", Message: "Ingestion has not finished building a definition these rules read. Try again once it is ready.", Details: validation}
		}
		return nil, false, &a.Error{Status: 422, Code: "scenario_invalid", Message: "The accepted rules no longer validate against the current model.", Details: validation}
	}
	var scenarioID, iterationID string
	out, created, err := s.commit(ctx, p, tenant, proposal, key, hash, cmd.Revision, capabilities,
		func(tx pgx.Tx, store ports.MutationStore, current setupSnapshot) (map[string]any, error) {
			for _, item := range items {
				if current.state(item.ItemID) != a.ItemAccepted {
					return nil, a.Conflict("A scenario or rule decision changed. Refresh and apply again.")
				}
			}
			var e error
			var createdLists []map[string]any
			if len(lists) > 0 {
				if createdLists, e = ensureRulePackLists(ctx, tx, tenant, current.Content, lists, s.now()); e != nil {
					return nil, e
				}
			}
			scenarioID, iterationID, e = writeScenarioDraft(ctx, store, tenant, spec, s.now())
			if e != nil {
				return nil, e
			}
			validationJSON, e := json.Marshal(validation)
			if e != nil {
				return nil, e
			}
			if _, e = tx.Exec(ctx, `INSERT INTO core.adaptation_draft_materializations(tenant_id,proposal_id,revision,scenario_id,iteration_id,actor_id,model_revision,validation) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`,
				tenant, proposal, current.Revision, scenarioID, iterationID, p.Subject, validation.ModelRevision, validationJSON); e != nil {
				return nil, e
			}
			draft := map[string]any{"scenario_id": scenarioID, "iteration_id": iterationID, "status": "draft",
				"editor_path": "/detection/" + scenarioID + "/edit?iterationId=" + iterationID}
			if createdLists != nil {
				draft["lists"] = createdLists
			}
			for _, item := range items {
				if _, e = setItem(ctx, tx, tenant, proposal, current.Revision, item, a.ItemApplied, p.Subject, "", draft); e != nil {
					return nil, e
				}
			}
			return map[string]any{"section": a.ApplyScenario, "draft": draft, "rules_applied": len(spec.Rules)}, nil
		})
	if err == nil && created && s.Cache != nil {
		s.Cache.InvalidateIteration(ctx, tenant, scenarioID, iterationID)
		s.Cache.InvalidateRules(ctx, tenant, scenarioID, iterationID)
	}
	return out, created, err
}

// scenarioLists returns the distinct custom lists read by the accepted rules
// of a rule-pack import, in rule order. Model suggestions name none.
func scenarioLists(content a.SetupContent, accepted func(string) bool) []string {
	if content.RulePack == nil || content.Scenario == nil {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, r := range content.Scenario.Rules {
		if !accepted(r.ItemID) {
			continue
		}
		for _, name := range r.Lists {
			if _, ok := content.List(name); ok && !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
	}
	return out
}
