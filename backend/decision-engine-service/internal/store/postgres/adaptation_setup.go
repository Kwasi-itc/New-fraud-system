package postgres

import (
	"context"
	"encoding/json"
	"time"

	a "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/adaptation"
)

// addSetupItems adds the item review state of a tenant_setup proposal: one
// entry per content item (bounded by the content limits) joined with the
// stored decision, in one indexed read of the proposal's item rows.
func (r AdaptationRepository) addSetupItems(ctx context.Context, tenant string, detail json.RawMessage) (json.RawMessage, error) {
	var head struct {
		ID       string          `json:"id"`
		Kind     string          `json:"kind"`
		Revision int             `json:"revision"`
		Content  json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(detail, &head); err != nil {
		return nil, err
	}
	if head.Kind != a.KindTenantSetup {
		return detail, nil
	}
	content, err := a.ParseSetupContent(head.Content)
	if err != nil {
		return nil, err
	}
	type state struct {
		Status    string          `json:"status"`
		ActorID   string          `json:"actor_id"`
		Reason    *string         `json:"reason"`
		Applied   json.RawMessage `json:"applied"`
		Version   int             `json:"version"`
		UpdatedAt time.Time       `json:"updated_at"`
	}
	states := map[string]state{}
	rows, err := r.q.Query(ctx, `SELECT item_id,status,actor_id,reason,applied,version,updated_at FROM core.adaptation_setup_items
		WHERE tenant_id=$1 AND proposal_id=$2::uuid AND revision=$3`, tenant, head.ID, head.Revision)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id string
		var st state
		if err = rows.Scan(&id, &st.Status, &st.ActorID, &st.Reason, &st.Applied, &st.Version, &st.UpdatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		states[id] = st
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	items := make([]json.RawMessage, 0)
	for _, item := range content.Items() {
		entry := map[string]any{"item_id": item.ItemID, "section": item.Section, "status": a.ItemPending, "version": 0,
			"depends_on": item.DependsOn, "actor_id": nil, "reason": nil, "applied": nil, "updated_at": nil}
		if item.DependsOn == nil {
			entry["depends_on"] = []a.SetupDependency{}
		}
		if st, ok := states[item.ItemID]; ok {
			entry["status"], entry["actor_id"], entry["reason"], entry["version"], entry["updated_at"] = st.Status, st.ActorID, st.Reason, st.Version, st.UpdatedAt
			if len(st.Applied) > 0 {
				entry["applied"] = st.Applied
			}
		}
		raw, err := json.Marshal(entry)
		if err != nil {
			return nil, err
		}
		items = append(items, raw)
	}
	if err := r.addAdaptationActors(ctx, tenant, items); err != nil {
		return nil, err
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(detail, &object); err != nil {
		return nil, err
	}
	setup, err := json.Marshal(map[string]any{"items": items, "scenario_draft": object["draft"]})
	if err != nil {
		return nil, err
	}
	object["setup"] = setup
	return json.Marshal(object)
}
