package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	a "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/adaptation"
	"github.com/jackc/pgx/v5"
	"strings"
	"time"
)

type AdaptationRepository struct{ q queryable }

func NewAdaptationRepository(q queryable) AdaptationRepository { return AdaptationRepository{q} }

const runProjection = `jsonb_build_object('id',x.id,'created_at',x.created_at,'updated_at',x.updated_at,'window_start',x.window_start,'window_end',x.window_end,'status',x.status,'trigger_source',x.trigger_source,'request_id',x.request_id,'requested_by',(SELECT q.requested_by FROM core.adaptation_run_requests q WHERE q.tenant_id=x.tenant_id AND q.id=x.request_id),'observation_count',x.observation_count,'proposal_count',x.proposal_count,'projection_version',x.projection_version,'stage',x.stage,'stage_updated_at',x.stage_updated_at,'failure_code',x.safe_failure_code,'events_compacted',x.events_compacted,'mode',x.mode)`
const requestProjection = `jsonb_build_object('id',x.id,'status',x.status,'requested_by',x.requested_by,'created_at',x.created_at,'started_at',x.started_at,'finished_at',x.finished_at,'run_id',x.run_id,'failure_code',x.failure_code,'window_start',x.window_start,'window_end',x.window_end,'mode',x.mode,'has_description',x.setup_description IS NOT NULL)`
const proposalProjection = `jsonb_build_object('id',x.id,'run_id',x.run_id,'created_at',x.created_at,'status',x.status,'title',x.title,'kind',x.kind,'object_type',x.object_type,'scenario_id',x.scenario_id,'baseline_iteration_id',x.baseline_iteration_id,'review_version',x.review_version,'source',x.source)`

// Navigation uses identifiers from the authoritative snapshot. Rules need the
// owning scenario for the existing editor route; resolve that relationship by
// its exact, tenant-scoped iteration key in the same read, without fetching
// transaction payloads or issuing a query for each evidence row.
const evidenceSourceProjection = `jsonb_strip_nulls(jsonb_build_object(
 'name',e.record#>>'{details,name}',
 'decision_id',e.record->>'decision_id',
 'scenario_id',coalesce(e.record#>>'{evaluation,scenario_id}',e.record#>>'{details,scenario_id}',CASE WHEN e.record->>'source_type'='scenario' THEN e.record#>>'{details,id}' END,i.scenario_id::text),
 'iteration_id',coalesce(e.record#>>'{evaluation,scenario_iteration_id}',e.record#>>'{details,iteration_id}',CASE WHEN e.record->>'source_type'='scenario' THEN e.record#>>'{details,live_iteration_id}' WHEN e.record->>'source_type'='historical_iteration' THEN e.record#>>'{details,id}' END),
 'rule_id',CASE WHEN e.record->>'source_type' IN ('rule','historical_rule') THEN e.record#>>'{details,id}' END))`
const evidenceSourceJoin = ` LEFT JOIN core.scenario_iterations i ON i.tenant_id=e.tenant_id AND i.id=CASE WHEN e.record->>'source_type' IN ('rule','historical_rule') AND (e.record#>>'{details,iteration_id}') ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' THEN (e.record#>>'{details,iteration_id}')::uuid END `

// Fixed, allowlisted display metadata; list views never load complete payloads.
const evidenceDisplayProjection = `jsonb_strip_nulls(jsonb_build_object(
 'kind',e.record->>'source_type','name',e.record#>>'{details,name}',
 'period',e.record#>>'{details,period}','source',e.record#>>'{details,source}',
 'outcome',coalesce(e.record#>>'{details,outcome}',e.record#>>'{evaluation,outcome}'),
 'count',e.record#>'{details,count}','field',e.record#>>'{details,field}',
 'object_type',coalesce(e.record->>'object_type',e.record#>>'{details,object_type}'),
 'amount',coalesce(e.record#>'{request_body,fields,amount}',e.record#>'{request_body,amount}'),
 'currency',coalesce(e.record#>>'{request_body,fields,currency}',e.record#>>'{request_body,currency}'),
 'occurred_at',coalesce(e.record#>>'{evaluation,evaluated_at}',e.record->>'ingested_at',e.record#>>'{details,created_at}'),
 'version',e.record#>'{details,version}'))`

// Keep this expression aligned with the confidence-order indexes and cursor rank.
const observationConfidenceRank = `(CASE x.confidence WHEN 'high' THEN 3 WHEN 'medium' THEN 2 WHEN 'low' THEN 1 ELSE 0 END)`

func (r AdaptationRepository) List(ctx context.Context, tenant string, f a.Filter) (a.Page, error) {
	out := a.Page{Items: []json.RawMessage{}}
	args := []any{tenant}
	where := []string{"x.tenant_id=$1"}
	table, projection, key := "", "", "x.id"
	obs := false
	switch f.Kind {
	case "run_requests":
		table = "core.adaptation_run_requests"
		projection = requestProjection
	case "runs":
		table = "core.adaptation_runs"
		projection = runProjection
	case "proposals":
		table = "core.adaptation_proposals"
		projection = proposalProjection
	case "observations":
		table = "core.adaptation_observations"
		obs = true
		key = "x.run_id"
		projection = `jsonb_build_object('run_id',x.run_id,'observation_id',x.observation_id,'created_at',x.created_at,'title',x.title,'category',x.category,'confidence',x.confidence,'analysis_preview',left(x.content->>'analysis',350),'relevant_entities',x.content->'relevant_entities','evidence_count',(SELECT count(*) FROM core.adaptation_observation_evidence e WHERE e.tenant_id=x.tenant_id AND e.run_id=x.run_id AND e.observation_id=x.observation_id))`
	case "feedback":
		table = "core.adaptation_feedback"
		projection = `to_jsonb(x)-'tenant_id'||jsonb_build_object('revision_outcome',(SELECT outcome FROM core.adaptation_revision_outcomes o WHERE o.tenant_id=x.tenant_id AND o.feedback_id=x.id),'revision_explanation',(SELECT explanation FROM core.adaptation_revision_outcomes o WHERE o.tenant_id=x.tenant_id AND o.feedback_id=x.id),'updated_proposal_id',(SELECT proposal_id FROM core.adaptation_revision_outcomes o WHERE o.tenant_id=x.tenant_id AND o.feedback_id=x.id))`
	default:
		return out, a.Invalid("Unsupported list.")
	}
	add := func(expr string, value any) {
		args = append(args, value)
		where = append(where, fmt.Sprintf(expr, len(args)))
	}
	for _, k := range []string{"from", "to"} {
		if value := f.Values.Get(k); value != "" {
			op := ">="
			if k == "to" {
				op = "<"
			}
			add("x.created_at"+op+"$%d::timestamptz", value)
		}
	}
	switch f.Kind {
	case "run_requests", "runs":
		if v := f.Values.Get("trigger_source"); v != "" && f.Kind == "runs" {
			if v != "manual" && v != "scheduled" && v != "cli" && v != "legacy" {
				return out, a.Invalid("Invalid trigger source.")
			}
			add("x.trigger_source=$%d", v)
		}
		if v := f.Values.Get("status"); v != "" {
			add("x.status=$%d", v)
		}
		if v := f.Values.Get("mode"); v != "" {
			if v != a.ModeReview && v != a.ModeSetup {
				return out, a.Invalid("Invalid mode.")
			}
			add("x.mode=$%d", v)
		}
	case "proposals":
		// Rule-pack imports (source rule_pack) are not AI Assist proposals and
		// have no run; they are listed by the rule-pack import service.
		where = append(where, "x.source='model'")
		for _, k := range []string{"status", "kind", "object_type"} {
			if v := f.Values.Get(k); v != "" {
				add("x."+k+"=$%d", v)
			}
		}
		if v := f.Values.Get("scenario_id"); v != "" {
			add("x.scenario_id=$%d::uuid", v)
		}
		if v := f.Values.Get("run_id"); v != "" {
			add("EXISTS(SELECT 1 FROM core.adaptation_run_proposals p WHERE p.tenant_id=x.tenant_id AND p.proposal_id=x.id AND p.run_id=$%d::uuid)", v)
		}
	case "observations":
		for _, k := range []string{"category", "confidence"} {
			if v := f.Values.Get(k); v != "" {
				add("x."+k+"=$%d", v)
			}
		}
		if v := f.Values.Get("run_id"); v != "" {
			add("x.run_id=$%d::uuid", v)
		}
		if v := f.Values.Get("object_type"); v != "" {
			add("EXISTS(SELECT 1 FROM core.adaptation_observation_evidence e WHERE e.tenant_id=x.tenant_id AND e.run_id=x.run_id AND e.observation_id=x.observation_id AND e.object_type=$%d)", v)
		}
		if v := f.Values.Get("entity_id"); v != "" {
			args = append(args, f.Values.Get("entity_type"), v)
			where = append(where, fmt.Sprintf("EXISTS(SELECT 1 FROM core.adaptation_observation_entities e WHERE e.tenant_id=x.tenant_id AND e.run_id=x.run_id AND e.observation_id=x.observation_id AND e.entity_type=$%d AND e.entity_id=$%d)", len(args)-1, len(args)))
		}
	case "feedback":
		add("x.proposal_id=$%d::uuid", f.ProposalID)
	}
	confidenceOrder := obs && f.Values.Get("order") == "confidence_desc"
	if f.Cursor != nil && confidenceOrder {
		if f.Cursor.ConfidenceRank == nil {
			return out, a.Invalid("Invalid observation confidence cursor.")
		}
		args = append(args, *f.Cursor.ConfidenceRank, f.Cursor.At, f.Cursor.ID, f.Cursor.Observation)
		where = append(where, fmt.Sprintf("("+observationConfidenceRank+",x.created_at,x.run_id,x.observation_id)<($%d,$%d,$%d::uuid,$%d)", len(args)-3, len(args)-2, len(args)-1, len(args)))
	} else if f.Cursor != nil {
		args = append(args, f.Cursor.At, f.Cursor.ID)
		if obs {
			args = append(args, f.Cursor.Observation)
			where = append(where, fmt.Sprintf("(x.created_at,x.run_id,x.observation_id)<($%d,$%d::uuid,$%d)", len(args)-2, len(args)-1, len(args)))
		} else {
			where = append(where, fmt.Sprintf("(x.created_at,x.id)<($%d,$%d::uuid)", len(args)-1, len(args)))
		}
	}
	args = append(args, f.Limit+1)
	order := "x.created_at DESC," + key + " DESC"
	if obs {
		order += ",x.observation_id DESC"
	}
	if confidenceOrder {
		order = observationConfidenceRank + " DESC," + order
	}
	rows, err := r.q.Query(ctx, "SELECT "+projection+" FROM "+table+" x WHERE "+strings.Join(where, " AND ")+" ORDER BY "+order+fmt.Sprintf(" LIMIT $%d", len(args)), args...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var b json.RawMessage
		if err = rows.Scan(&b); err != nil {
			return out, err
		}
		out.Items = append(out.Items, b)
	}
	if err = rows.Err(); err != nil {
		return out, err
	}
	if len(out.Items) > f.Limit {
		out.Items = out.Items[:f.Limit]
		out.Pagination.HasMore = true
		var item struct {
			ID          string    `json:"id"`
			RunID       string    `json:"run_id"`
			Observation string    `json:"observation_id"`
			At          time.Time `json:"created_at"`
			Confidence  string    `json:"confidence"`
		}
		if err = json.Unmarshal(out.Items[len(out.Items)-1], &item); err != nil {
			return out, err
		}
		if obs {
			item.ID = item.RunID
		}
		cursor := a.Cursor{At: item.At, ID: item.ID, Observation: item.Observation, Scope: a.Scope(tenant, f.Kind, f.Values)}
		if confidenceOrder {
			rank := a.ConfidenceRank(item.Confidence)
			cursor.ConfidenceRank = &rank
		}
		out.Pagination.NextCursor = a.EncodeCursor(cursor)
	}
	if err := r.addAdaptationActors(ctx, tenant, out.Items); err != nil {
		return out, err
	}
	return out, nil
}
func (r AdaptationRepository) Detail(ctx context.Context, tenant string, f a.Filter) (json.RawMessage, error) {
	if f.Kind == "reference_options" {
		return r.adaptationReferenceOptions(ctx, tenant, f)
	}
	var stmt string
	args := []any{tenant}
	switch f.Kind {
	case "run_request":
		args = append(args, f.RunID)
		stmt = `SELECT ` + requestProjection + ` FROM core.adaptation_run_requests x WHERE x.tenant_id=$1 AND x.id=$2::uuid`
	case "receipt":
		args = append(args, f.Values.Get("actor"), f.Values.Get("key"))
		stmt = `SELECT jsonb_build_object('request_hash',request_hash,'response',response) FROM core.adaptation_command_receipts WHERE tenant_id=$1 AND actor_id=$2 AND operation_id=$3::uuid`
	case "summary":
		from, to := f.Values.Get("from"), f.Values.Get("to")
		if to == "" {
			to = time.Now().UTC().Format(time.RFC3339)
		}
		if from == "" {
			from = time.Now().UTC().AddDate(0, 0, -7).Format(time.RFC3339)
		}
		args = append(args, from, to)
		stmt = `SELECT jsonb_build_object('from',$2::text,'to',$3::text,'pending_proposals',(SELECT count(*) FROM core.adaptation_proposals WHERE tenant_id=$1 AND status='pending' AND source='model'),'observation_count',(SELECT count(*) FROM core.adaptation_observations WHERE tenant_id=$1 AND created_at>=$2::timestamptz AND created_at<$3::timestamptz),'unprojected_runs',(SELECT count(*) FROM core.adaptation_runs WHERE tenant_id=$1 AND status='completed' AND projection_version=0),'checkpoint',(SELECT last_completed_end FROM core.adaptation_state WHERE tenant_id=$1),'latest_run',(SELECT ` + runProjection + ` FROM core.adaptation_runs x WHERE x.tenant_id=$1 ORDER BY x.created_at DESC,x.id DESC LIMIT 1),'latest_completed',(SELECT ` + runProjection + ` FROM core.adaptation_runs x WHERE x.tenant_id=$1 AND x.status='completed' AND x.trigger_source<>'manual' ORDER BY x.created_at DESC,x.id DESC LIMIT 1))`
	case "run":
		args = append(args, f.RunID)
		stmt = `SELECT ` + runProjection + `||jsonb_build_object('coverage',x.evidence->'coverage','window',x.evidence->'window','summary',x.result->'summary','limitations',x.result->'limitations','schema_version',x.result->'schema_version','response_schema_version',x.result->'response_schema_version','dropped_items',x.result->'dropped_items','sample_counts',jsonb_build_object('decisions',jsonb_array_length(coalesce(x.evidence->'decisions','[]')),'ingestions',jsonb_array_length(coalesce(x.evidence->'ingestion_examples','[]'))),'statistics',x.evidence->'statistics') FROM core.adaptation_runs x WHERE x.tenant_id=$1 AND x.id=$2::uuid`
	case "attempts":
		args = append(args, f.RunID)
		stmt = `SELECT coalesce(jsonb_agg(jsonb_build_object('attempt',attempt,'created_at',created_at,'validation',validation,'generator',generator) ORDER BY attempt), '[]') FROM core.adaptation_attempts WHERE tenant_id=$1 AND run_id=$2::uuid`
	case "events":
		args = append(args, f.RunID, f.After, f.Limit)
		stmt = `SELECT coalesce(jsonb_agg(to_jsonb(e)-'tenant_id'-'run_id' ORDER BY e.sequence),'[]') FROM (SELECT * FROM core.adaptation_run_events WHERE tenant_id=$1 AND run_id=$2::uuid AND sequence>$3 ORDER BY sequence LIMIT $4) e`
	case "run_proposals":
		args = append(args, f.RunID)
		stmt = `SELECT coalesce(jsonb_agg(jsonb_build_object('proposal_id',p.proposal_id,'revision',p.revision,'duplicate',p.duplicate,'observation_ids',p.observation_ids,'title',q.title,'status',q.status) ORDER BY p.position),'[]') FROM core.adaptation_run_proposals p JOIN core.adaptation_proposals q ON q.tenant_id=p.tenant_id AND q.id=p.proposal_id WHERE p.tenant_id=$1 AND p.run_id=$2::uuid`
	case "observation":
		args = append(args, f.RunID, f.ObservationID)
		stmt = `SELECT content||jsonb_build_object('run_id',run_id,'created_at',created_at,'related_proposals',coalesce((SELECT jsonb_agg(jsonb_build_object('proposal_id',p.proposal_id,'duplicate',p.duplicate)) FROM core.adaptation_run_proposals p WHERE p.tenant_id=x.tenant_id AND p.run_id=x.run_id AND p.observation_ids ? x.observation_id),'[]')) FROM core.adaptation_observations x WHERE tenant_id=$1 AND run_id=$2::uuid AND observation_id=$3`
	case "evidence":
		args = append(args, f.RunID, f.ObservationID)
		stmt = `SELECT coalesce(jsonb_agg(jsonb_build_object('evidence_id',e.evidence_id,'explanation',e.explanation,'source_type',e.record->'source_type','transaction_id',e.record->'transaction_id','object_type',e.record->'object_type','display',` + evidenceDisplayProjection + `,'source',` + evidenceSourceProjection + `) ORDER BY e.evidence_id),'[]') FROM core.adaptation_observation_evidence e ` + evidenceSourceJoin + ` WHERE e.tenant_id=$1 AND e.run_id=$2::uuid AND e.observation_id=$3`
	case "evidence_record":
		args = append(args, f.RunID, f.ObservationID, f.EvidenceID)
		stmt = `SELECT jsonb_build_object('evidence_id',e.evidence_id,'explanation',e.explanation,'display',` + evidenceDisplayProjection + `,'source',` + evidenceSourceProjection + `,'record',e.record) FROM core.adaptation_observation_evidence e ` + evidenceSourceJoin + ` WHERE e.tenant_id=$1 AND e.run_id=$2::uuid AND e.observation_id=$3 AND e.evidence_id=$4`
	case "proposal":
		args = append(args, f.ProposalID)
		stmt = `SELECT ` + proposalProjection + `||jsonb_build_object('source_run_created_at',(SELECT created_at FROM core.adaptation_runs WHERE tenant_id=x.tenant_id AND id=x.run_id),
 'baseline_version',(SELECT version FROM core.scenario_iterations WHERE tenant_id=x.tenant_id AND id=x.baseline_iteration_id),
 'supporting_observations',coalesce((SELECT jsonb_agg(jsonb_build_object('id',o.observation_id,'title',o.title)) FROM core.adaptation_observations o WHERE o.tenant_id=x.tenant_id AND o.run_id=x.run_id AND p.content->'observation_ids' ? o.observation_id),'[]'),
 'revision',p.revision,'content',p.content,'validation',p.validation,'generator',CASE WHEN p.generator_provider IS NULL THEN NULL ELSE jsonb_build_object('provider',p.generator_provider,'model',p.generator_model) END,'baseline',(SELECT jsonb_build_object('scenario',(SELECT v FROM jsonb_array_elements(coalesce(r.evidence->'active_scenarios','[]')) v WHERE v->>'id'=x.scenario_id::text LIMIT 1),'rules',coalesce((SELECT jsonb_agg(v) FROM jsonb_array_elements(coalesce(r.evidence->'active_rules','[]')) v WHERE v->>'iteration_id'=x.baseline_iteration_id::text),'[]')) FROM core.adaptation_runs r WHERE r.tenant_id=x.tenant_id AND r.id=x.run_id),'draft',(SELECT jsonb_build_object('scenario_id',scenario_id,'iteration_id',iteration_id,'status',coalesce((SELECT i.status::text FROM core.scenario_iterations i WHERE i.tenant_id=d.tenant_id AND i.id=d.iteration_id),'unavailable'),'available',EXISTS(SELECT 1 FROM core.scenario_iterations i WHERE i.tenant_id=d.tenant_id AND i.id=d.iteration_id),'editor_path','/detection/'||scenario_id::text||'/edit?iterationId='||iteration_id::text) FROM core.adaptation_draft_materializations d WHERE d.tenant_id=x.tenant_id AND d.proposal_id=x.id AND d.revision=p.revision),'lineage',coalesce((SELECT jsonb_agg(to_jsonb(l)-'tenant_id') FROM core.adaptation_proposal_lineage l WHERE l.tenant_id=x.tenant_id AND (l.proposal_id=x.id OR l.parent_proposal_id=x.id)),'[]'),'baseline_current',x.scenario_id IS NULL OR EXISTS(SELECT 1 FROM core.scenarios s WHERE s.tenant_id=x.tenant_id AND s.id=x.scenario_id AND s.live_iteration_id=x.baseline_iteration_id)) FROM core.adaptation_proposals x JOIN LATERAL(SELECT * FROM core.adaptation_proposal_revisions WHERE tenant_id=x.tenant_id AND proposal_id=x.id ORDER BY revision DESC LIMIT 1)p ON true WHERE x.tenant_id=$1 AND x.id=$2::uuid`
	default:
		return nil, a.Invalid("Unsupported resource.")
	}
	var out json.RawMessage
	if f.Kind == "attempts" || f.Kind == "events" || f.Kind == "run_proposals" {
		stmt = "SELECT (" + stmt + ") FROM core.adaptation_runs parent WHERE parent.tenant_id=$1 AND parent.id=$2::uuid"
	}
	if f.Kind == "evidence" {
		stmt = "SELECT (" + stmt + ") FROM core.adaptation_observations parent WHERE parent.tenant_id=$1 AND parent.run_id=$2::uuid AND parent.observation_id=$3"
	}
	err := r.q.QueryRow(ctx, stmt, args...).Scan(&out)
	if err == pgx.ErrNoRows {
		return nil, a.NotFound()
	}
	if err != nil {
		return out, err
	}
	if f.Kind == "proposal" {
		out, err = enrichAdaptationComparison(out)
		if err != nil {
			return nil, err
		}
		out, err = r.addSetupItems(ctx, tenant, out)
		if err != nil {
			return nil, err
		}
	}
	if f.Kind == "observation" {
		out, err = r.addAdaptationEntityNames(ctx, tenant, f, out)
		if err != nil {
			return nil, err
		}
	}
	if f.Kind == "run" || f.Kind == "run_request" {
		items := []json.RawMessage{out}
		if err := r.addAdaptationActors(ctx, tenant, items); err != nil {
			return nil, err
		}
		out = items[0]
	}
	return out, nil
}
