package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	a "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/adaptation"
	"github.com/google/uuid"
)

// Read-only identity contract: membership-scoped reviewer display names from
// identity.memberships + identity.users (auth schema v1+). No email, grants,
// sessions or cross-tenant identities are exposed. Each returned page performs
// one lookup over its distinct actor keys; no directory scans or per-row calls.
func (r AdaptationRepository) addAdaptationActors(ctx context.Context, tenant string, items []json.RawMessage) error {
	ids := []string{}
	seen := map[string]bool{}
	objects := make([]map[string]any, len(items))
	for index, item := range items {
		if err := json.Unmarshal(item, &objects[index]); err != nil {
			return err
		}
		for _, key := range []string{"requested_by", "actor_id"} {
			id, _ := objects[index][key].(string)
			if _, err := uuid.Parse(id); err == nil && !seen[id] {
				ids = append(ids, id)
				seen[id] = true
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := r.q.Query(ctx, `SELECT u.id::text,CASE WHEN m.active AND u.active THEN u.display_name ELSE 'Former member' END
 FROM identity.memberships m JOIN identity.users u ON u.id=m.user_id
 WHERE m.tenant_id=$1 AND m.user_id=ANY($2::uuid[])`, tenant, ids)
	if err != nil {
		return err
	}
	names := map[string]string{}
	for rows.Next() {
		var id, name string
		if err = rows.Scan(&id, &name); err != nil {
			rows.Close()
			return err
		}
		names[id] = name
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for index, object := range objects {
		for _, key := range []string{"requested_by", "actor_id"} {
			if id, ok := object[key].(string); ok {
				object[key+"_name"] = names[id]
			}
		}
		items[index], err = json.Marshal(object)
		if err != nil {
			return err
		}
	}
	return nil
}

type adaptationDisplayEvidence struct {
	ID     string         `json:"evidence_id"`
	Kind   string         `json:"kind"`
	Name   string         `json:"name"`
	Values map[string]any `json:"values"`
}

func adaptationPath(value any, path string) any {
	for _, key := range strings.Split(path, ".") {
		object, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		value = object[key]
	}
	return value
}

// Names come exclusively from evidence already attached to this observation,
// and only when its cited source field contains the exact entity identity.
func (r AdaptationRepository) addAdaptationEntityNames(ctx context.Context, tenant string, f a.Filter, raw json.RawMessage) (json.RawMessage, error) {
	var observation map[string]any
	if err := json.Unmarshal(raw, &observation); err != nil {
		return nil, err
	}
	entities, _ := observation["relevant_entities"].([]any)
	if len(entities) == 0 {
		return raw, nil
	}
	rows, err := r.q.Query(ctx, `SELECT jsonb_build_object('evidence_id',evidence_id,'kind',record->>'source_type','name',record#>>'{details,name}',
 'values',coalesce(record->'details','{}')||jsonb_build_object('object_id',record->'transaction_id','fields',coalesce(record#>'{request_body,fields}',record->'request_body','{}')))
 FROM core.adaptation_observation_evidence WHERE tenant_id=$1 AND run_id=$2::uuid AND observation_id=$3 ORDER BY evidence_id LIMIT 101`, tenant, f.RunID, f.ObservationID)
	if err != nil {
		return nil, err
	}
	evidence := map[string]adaptationDisplayEvidence{}
	for rows.Next() {
		var encoded []byte
		if err = rows.Scan(&encoded); err != nil {
			rows.Close()
			return nil, err
		}
		var item adaptationDisplayEvidence
		if err = json.Unmarshal(encoded, &item); err != nil {
			rows.Close()
			return nil, err
		}
		evidence[item.ID] = item
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	if len(evidence) > 100 {
		return nil, fmt.Errorf("observation exceeds the evidence display budget")
	}
	for _, value := range entities {
		entity, ok := value.(map[string]any)
		if !ok {
			continue
		}
		id, _ := entity["id"].(string)
		source, _ := entity["source_field"].(string)
		citations, _ := entity["evidence_ids"].([]any)
		names := map[string]bool{}
		for _, citation := range citations {
			key, _ := citation.(string)
			item, exists := evidence[key]
			if !exists || source == "" || fmt.Sprint(adaptationPath(item.Values, source)) != id {
				continue
			}
			name := ""
			if item.Kind == "rule" || item.Kind == "historical_rule" || item.Kind == "scenario" {
				name = item.Name
			}
			if strings.HasPrefix(source, "fields.") {
				field := strings.TrimPrefix(source, "fields.")
				if strings.HasSuffix(field, "_id") {
					name, _ = adaptationPath(item.Values, "fields."+strings.TrimSuffix(field, "_id")+"_name").(string)
				}
			}
			if strings.TrimSpace(name) != "" {
				names[name] = true
			}
		}
		// Conflicting captured captions are not resolved by guessing.
		if len(names) == 1 {
			for name := range names {
				entity["display_name"] = name
			}
		}
	}
	return json.Marshal(observation)
}

// Options are keyset-paged independently of the result table. Entity captions
// retain the associated finding when a historical human name was not captured.
func (r AdaptationRepository) adaptationReferenceOptions(ctx context.Context, tenant string, f a.Filter) (json.RawMessage, error) {
	kind := f.Values.Get("kind")
	after := f.Values.Get("after_id")
	afterType := f.Values.Get("after_type")
	if len(after) > 512 || len(afterType) > 100 {
		return nil, a.Invalid("Invalid option page.")
	}
	var statement string
	args := []any{tenant}
	if kind == "scenario" {
		if after != "" {
			if _, err := uuid.Parse(after); err != nil {
				return nil, a.Invalid("Invalid option page.")
			}
		}
		statement = `WITH page AS (
 SELECT DISTINCT scenario_id FROM core.adaptation_proposals
 WHERE tenant_id=$1 AND scenario_id IS NOT NULL AND scenario_id>coalesce(NULLIF($2,'')::uuid,'00000000-0000-0000-0000-000000000000'::uuid)
 ORDER BY scenario_id LIMIT 26)
 SELECT p.scenario_id::text,coalesce(s.name,'Archived scenario'),'scenario' FROM page p
 LEFT JOIN core.scenarios s ON s.tenant_id=$1 AND s.id=p.scenario_id ORDER BY p.scenario_id`
		args = append(args, after)
	} else if kind == "entity" {
		run := f.Values.Get("run_id")
		if run != "" {
			if _, err := uuid.Parse(run); err != nil {
				return nil, a.Invalid("Invalid review run.")
			}
		}
		statement = `WITH page AS (
   SELECT DISTINCT e.entity_type,e.entity_id FROM core.adaptation_observation_entities e
   WHERE e.tenant_id=$1 AND ($2='' OR e.run_id=NULLIF($2,'')::uuid)
    AND (e.entity_type,e.entity_id)>($3,$4)
   ORDER BY e.entity_type,e.entity_id LIMIT 26)
   SELECT p.entity_id,p.entity_type||' · '||coalesce((
    SELECT o.title FROM core.adaptation_observation_entities e JOIN core.adaptation_observations o
      ON o.tenant_id=e.tenant_id AND o.run_id=e.run_id AND o.observation_id=e.observation_id
    WHERE e.tenant_id=$1 AND e.entity_type=p.entity_type AND e.entity_id=p.entity_id AND ($2='' OR e.run_id=NULLIF($2,'')::uuid)
    ORDER BY e.run_id,e.observation_id LIMIT 1),'Saved finding'),p.entity_type FROM page p ORDER BY p.entity_type,p.entity_id`
		args = append(args, run, afterType, after)
	} else {
		return nil, a.Invalid("Unsupported reference kind.")
	}
	rows, err := r.q.Query(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	type option struct {
		ID    string `json:"id"`
		Label string `json:"label"`
		Type  string `json:"type"`
	}
	options := []option{}
	for rows.Next() {
		var item option
		if err = rows.Scan(&item.ID, &item.Label, &item.Type); err != nil {
			rows.Close()
			return nil, err
		}
		options = append(options, item)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	more := len(options) > 25
	if more {
		options = options[:25]
	}
	if kind == "entity" && len(options) > 0 {
		keys := make([]map[string]string, 0, len(options))
		for _, item := range options {
			keys = append(keys, map[string]string{"id": item.ID, "type": item.Type})
		}
		names, err := r.adaptationOptionCaptions(ctx, tenant, f.Values.Get("run_id"), keys)
		if err != nil {
			return nil, err
		}
		for index, item := range options {
			if name := names[item.Type+":"+item.ID]; name != "" {
				options[index].Label = item.Type + " · " + name
			}
		}
	}
	result := map[string]any{"options": options, "has_more": more}
	if more {
		result["after_id"] = options[24].ID
		result["after_type"] = options[24].Type
	}
	return json.Marshal(result)
}

// Resolve at most one indexed observation per option, then use only its cited
// captions. The query projects names, never complete transaction payloads.
func (r AdaptationRepository) adaptationOptionCaptions(ctx context.Context, tenant, run string, keys []map[string]string) (map[string]string, error) {
	encoded, err := json.Marshal(keys)
	if err != nil {
		return nil, err
	}
	rows, err := r.q.Query(ctx, `WITH captions AS (
 SELECT k.type,k.id,CASE
  WHEN n->>'source_field'='id' AND ev.record#>>'{details,id}'=k.id THEN ev.record#>>'{details,name}'
  WHEN n->>'source_field' LIKE 'fields.%' AND coalesce(ev.record#>'{request_body,fields}',ev.record->'request_body')->>substr(n->>'source_field',8)=k.id
   AND right(n->>'source_field',3)='_id'
  THEN coalesce(ev.record#>'{request_body,fields}',ev.record->'request_body')->>(left(substr(n->>'source_field',8),length(substr(n->>'source_field',8))-3)||'_name')
 END AS caption
 FROM jsonb_to_recordset($2::jsonb) AS k(id text,type text)
 JOIN LATERAL (
  SELECT e.run_id,e.observation_id FROM core.adaptation_observation_entities e
  WHERE e.tenant_id=$1 AND e.entity_type=k.type AND e.entity_id=k.id AND ($3='' OR e.run_id=NULLIF($3,'')::uuid)
  ORDER BY e.run_id,e.observation_id LIMIT 1
 ) selected ON true
 JOIN core.adaptation_observations o ON o.tenant_id=$1 AND o.run_id=selected.run_id AND o.observation_id=selected.observation_id
 CROSS JOIN LATERAL jsonb_array_elements(coalesce(o.content->'relevant_entities','[]')) n
 JOIN core.adaptation_observation_evidence ev ON ev.tenant_id=o.tenant_id AND ev.run_id=o.run_id AND ev.observation_id=o.observation_id
  AND n->'evidence_ids' ? ev.evidence_id
 WHERE n->>'entity_type'=k.type AND n->>'id'=k.id
 ) SELECT type,id,min(caption) FROM captions WHERE nullif(btrim(caption),'') IS NOT NULL GROUP BY type,id HAVING count(DISTINCT caption)=1`, tenant, encoded, run)
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for rows.Next() {
		var kind, id, name string
		if err = rows.Scan(&kind, &id, &name); err != nil {
			rows.Close()
			return nil, err
		}
		names[kind+":"+id] = name
	}
	err = rows.Err()
	rows.Close()
	return names, err
}
