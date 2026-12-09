package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
)

func profileInput(model ingestion.PublishedDataModel, name, entity string, segment string, idem *DefinitionIdempotency) CreateProfileInput {
	return CreateProfileInput{
		Settings: ingestion.ProfileDefinition{Name: name, SegmentField: segment,
			ValueWindowDays: 90, HourlyWindowDays: 30, CapQuantile: 0.99, MinSamples: 5},
		Entity: ingestion.RollupDefinition{TenantID: model.TenantID.String(), ID: uuid.NewString(), TableName: "transactions",
			GroupField: entity, TimeField: "created_at", ValueField: "amount", ValueType: ingestion.RollupValueTypeInt,
			ModelVersion: model.RevisionID},
		MaxPerTable: 50, Now: time.Now().UTC(), Idempotency: idem,
	}
}

func seenInput(model ingestion.PublishedDataModel, name string) ingestion.SeenValueDefinition {
	return ingestion.SeenValueDefinition{TenantID: model.TenantID.String(), ID: uuid.NewString(), Name: name, TableName: "transactions",
		EntityField: "merchant_id", ValueField: "card_id", CardinalityCap: 100, RetentionDays: 30, ModelVersion: model.RevisionID}
}

func countIdempotencyRows(t *testing.T, pool *pgxpool.Pool, where string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM core_ingestion.definition_create_idempotency WHERE `+where, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestDefinitionCreateIdempotency: an identical retry replays the stored
// created value; a different request under the key is rejected; keys are
// scoped per tenant and endpoint; concurrent identical creates produce one
// definition and replays (never a name conflict); a failed create stores no
// key; expired keys are ignored, replaced and pruned in bounded batches.
func TestDefinitionCreateIdempotency(t *testing.T) {
	pool, model := setupStatisticalDB(t)
	_, other := setupStatisticalDB(t)
	ctx := context.Background()
	tenant := model.TenantID.String()
	profiles := NewProfileRepository(pool)
	seen := NewSeenValueRepository(pool)
	claim := func(scope, key string, request any) *DefinitionIdempotency {
		h, err := DefinitionRequestHash(scope, request)
		if err != nil {
			t.Fatal(err)
		}
		return &DefinitionIdempotency{Scope: scope, Key: key, RequestHash: h}
	}

	t.Run("replay and reuse", func(t *testing.T) {
		c := claim(DefinitionIdempotencyScopeProfile, "create-merchant-profile", map[string]any{"name": "merchant_amount"})
		created, err := profiles.CreateProfile(ctx, profileInput(model, "merchant_amount", "merchant_id", "kind", c))
		if err != nil || len(created) != 2 {
			t.Fatalf("create = %+v, %v", created, err)
		}
		want, _ := json.Marshal(created)
		var replay *DefinitionIdempotentReplay
		_, err = profiles.CreateProfile(ctx, profileInput(model, "merchant_amount", "merchant_id", "kind", c))
		if !errors.As(err, &replay) {
			t.Fatalf("identical retry = %v", err)
		}
		var got, wantV any
		_ = json.Unmarshal(replay.Response, &got)
		_ = json.Unmarshal(want, &wantV)
		gotRaw, _ := json.Marshal(got)
		wantRaw, _ := json.Marshal(wantV)
		if !bytes.Equal(gotRaw, wantRaw) {
			t.Fatalf("replayed value differs:\n%s\n%s", gotRaw, wantRaw)
		}
		if err := profiles.LookupIdempotency(ctx, tenant, *c); !errors.As(err, &replay) {
			t.Fatalf("lookup = %v", err)
		}
		changed := claim(DefinitionIdempotencyScopeProfile, "create-merchant-profile", map[string]any{"name": "other"})
		if _, err := profiles.CreateProfile(ctx, profileInput(model, "other", "card_id", "", changed)); !errors.Is(err, ErrDefinitionIdempotencyKeyReused) {
			t.Fatalf("different request under the key = %v", err)
		}
		if err := profiles.LookupIdempotency(ctx, tenant, *changed); !errors.Is(err, ErrDefinitionIdempotencyKeyReused) {
			t.Fatalf("lookup of a different request = %v", err)
		}
		// The rejected request created nothing.
		list, _, err := profiles.ListByTenantPage(ctx, tenant, nil, 100)
		if err != nil || len(list) != 2 {
			t.Fatalf("profiles after reuse = %d, %v", len(list), err)
		}
	})

	t.Run("scoped per tenant and endpoint", func(t *testing.T) {
		key := "shared-key"
		if _, err := seen.CreateDefinition(ctx, seenInput(model, "set_a"), claim(DefinitionIdempotencyScopeSeenValueSet, key, "a")); err != nil {
			t.Fatal(err)
		}
		// The same key in another tenant is a different claim.
		if _, err := seen.CreateDefinition(ctx, seenInput(other, "set_b"), claim(DefinitionIdempotencyScopeSeenValueSet, key, "b")); err != nil {
			t.Fatalf("other tenant, same key: %v", err)
		}
		// ... and in another endpoint scope of the same tenant.
		if _, err := profiles.CreateProfile(ctx, profileInput(model, "card_amount", "card_id", "", claim(DefinitionIdempotencyScopeProfile, key, "c"))); err != nil {
			t.Fatalf("other scope, same key: %v", err)
		}
		if n := countIdempotencyRows(t, pool, "key = $1 AND tenant_id IN ($2, $3)", key, tenant, other.TenantID.String()); n != 3 {
			t.Fatalf("rows for the shared key = %d", n)
		}
		// A third tenant sees no claim under the key.
		if err := seen.LookupIdempotency(ctx, uuid.NewString(), *claim(DefinitionIdempotencyScopeSeenValueSet, key, "a")); err != nil {
			t.Fatalf("third tenant lookup = %v", err)
		}
	})

	t.Run("concurrent identical creates", func(t *testing.T) {
		c := claim(DefinitionIdempotencyScopeSeenValueSet, "concurrent", "same")
		const n = 8
		var wg sync.WaitGroup
		results := make([]error, n)
		start := make(chan struct{})
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				_, results[i] = seen.CreateDefinition(ctx, seenInput(model, "concurrent_set"), c)
			}(i)
		}
		close(start)
		wg.Wait()
		created, replays := 0, 0
		for _, err := range results {
			var r *DefinitionIdempotentReplay
			switch {
			case err == nil:
				created++
			case errors.As(err, &r):
				replays++
			default:
				t.Fatalf("concurrent create: %v", err)
			}
		}
		if created != 1 || replays != n-1 {
			t.Fatalf("created=%d replays=%d", created, replays)
		}
	})

	t.Run("failed create stores no key", func(t *testing.T) {
		if _, err := seen.CreateDefinition(ctx, seenInput(model, "taken_name"), nil); err != nil {
			t.Fatal(err)
		}
		c := claim(DefinitionIdempotencyScopeSeenValueSet, "rolled-back", "x")
		if _, err := seen.CreateDefinition(ctx, seenInput(model, "taken_name"), c); !errors.Is(err, ErrDefinitionNameTaken) {
			t.Fatalf("create with a taken name = %v", err)
		}
		if n := countIdempotencyRows(t, pool, "tenant_id = $1 AND key = 'rolled-back'", tenant); n != 0 {
			t.Fatalf("failed create stored its key (%d rows)", n)
		}
		// A corrected retry with the same key (and its new request) works.
		c2 := claim(DefinitionIdempotencyScopeSeenValueSet, "rolled-back", "y")
		if _, err := seen.CreateDefinition(ctx, seenInput(model, "free_name"), c2); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("expiry and pruning", func(t *testing.T) {
		old := time.Now().UTC().Add(-DefinitionIdempotencyRetention - time.Hour)
		execOrFatalPool(t, pool, `INSERT INTO core_ingestion.definition_create_idempotency (tenant_id, scope, key, request_hash, response, created_at)
			SELECT $1, 'seen_value_set', 'expired-' || g, 'h', '{}'::jsonb, $2::timestamptz - make_interval(secs => g) FROM generate_series(1, 150) g`, tenant, old)
		execOrFatalPool(t, pool, `INSERT INTO core_ingestion.definition_create_idempotency (tenant_id, scope, key, request_hash, response, created_at)
			VALUES ($1, 'seen_value_set', 'reused-after-expiry', 'old-hash', '{}'::jsonb, $2)`, tenant, old)
		c := claim(DefinitionIdempotencyScopeSeenValueSet, "reused-after-expiry", "new")
		if err := seen.LookupIdempotency(ctx, tenant, *c); err != nil {
			t.Fatalf("expired key lookup = %v", err)
		}
		if _, err := seen.CreateDefinition(ctx, seenInput(model, "after_expiry"), c); err != nil {
			t.Fatalf("create under an expired key: %v", err)
		}
		var replay *DefinitionIdempotentReplay
		if _, err := seen.CreateDefinition(ctx, seenInput(model, "after_expiry"), c); !errors.As(err, &replay) {
			t.Fatalf("retry after re-claim = %v", err)
		}
		// The re-claimed row was replaced (no longer expired) and the claim
		// pruned exactly min(100, expired) other expired rows, oldest first
		// (the shared test database may hold other tests' expired keys).
		cutoff := func() time.Time { return time.Now().UTC().Add(-DefinitionIdempotencyRetention) }
		if n := countIdempotencyRows(t, pool, "tenant_id = $1 AND key = 'reused-after-expiry' AND created_at >= $2", tenant, cutoff()); n != 1 {
			t.Fatalf("re-claimed row not replaced (%d)", n)
		}
		before := countIdempotencyRows(t, pool, "created_at < $1", cutoff())
		if _, err := seen.CreateDefinition(ctx, seenInput(model, "prune_more"), claim(DefinitionIdempotencyScopeSeenValueSet, "prune-more", "p")); err != nil {
			t.Fatal(err)
		}
		after := countIdempotencyRows(t, pool, "created_at < $1", cutoff())
		if want := before - min(before, definitionIdempotencyPruneBatch); after != want {
			t.Fatalf("expired rows %d -> %d after one claim, want %d", before, after, want)
		}
		if before < 50 {
			t.Fatalf("first claim pruned nothing? %d expired left", before)
		}
	})
}

// TestDefinitionListKeysetPages: pages are disjoint, ordered and complete,
// the last page has no cursor, and another tenant's definitions never appear.
func TestDefinitionListKeysetPages(t *testing.T) {
	pool, model := setupStatisticalDB(t)
	_, other := setupStatisticalDB(t)
	ctx := context.Background()
	profiles := NewProfileRepository(pool)
	seen := NewSeenValueRepository(pool)
	for i := 0; i < 7; i++ {
		if _, err := seen.CreateDefinition(ctx, seenInput(model, fmt.Sprintf("set_%02d", i)), nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := seen.CreateDefinition(ctx, seenInput(other, "set_00_other"), nil); err != nil {
		t.Fatal(err)
	}
	for _, p := range []struct{ name, entity, segment string }{{"p_a", "merchant_id", "kind"}, {"p_b", "card_id", "category"}, {"p_c", "float_amount", ""}} {
		if _, err := profiles.CreateProfile(ctx, profileInput(model, p.name, p.entity, p.segment, nil)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := profiles.CreateProfile(ctx, profileInput(other, "p_a", "merchant_id", "", nil)); err != nil {
		t.Fatal(err)
	}

	var names []string
	var after *string
	for pages := 0; ; pages++ {
		page, last, err := seen.ListDefinitionsByTenantPage(ctx, model.TenantID.String(), after, 3)
		if err != nil || pages > 5 {
			t.Fatalf("seen page: %v (pages %d)", err, pages)
		}
		for _, d := range page {
			names = append(names, d.Name)
		}
		if last == "" {
			if len(page) != 1 {
				t.Fatalf("last seen page has %d entries", len(page))
			}
			break
		}
		after = &last
	}
	if strings.Join(names, ",") != "set_00,set_01,set_02,set_03,set_04,set_05,set_06" {
		t.Fatalf("seen pages = %v", names)
	}

	var keys []string
	var cursor *ProfileListCursor
	for pages := 0; ; pages++ {
		page, next, err := profiles.ListByTenantPage(ctx, model.TenantID.String(), cursor, 2)
		if err != nil || pages > 5 {
			t.Fatalf("profile page: %v", err)
		}
		for _, p := range page {
			keys = append(keys, p.Profile.Name+"/"+string(p.Profile.Scope))
			if p.Rollup.TenantID != model.TenantID.String() {
				t.Fatalf("other tenant's profile listed: %+v", p)
			}
		}
		if next == nil {
			break
		}
		cursor = next
	}
	if strings.Join(keys, ",") != "p_a/entity,p_a/peer_group,p_b/entity,p_b/peer_group,p_c/entity" {
		t.Fatalf("profile pages = %v", keys)
	}
	// An exact multiple of the page size ends with an empty-cursor page.
	page, next, err := profiles.ListByTenantPage(ctx, model.TenantID.String(), nil, 5)
	if err != nil || len(page) != 5 || next != nil {
		t.Fatalf("exact page = %d %v %v", len(page), next, err)
	}
}

// TestStatisticalDefinitionQueryPlans pins the plans of the reads added for
// keyset pagination, create idempotency and the chunked backfill, on
// representative row counts. Set INGESTION_PLANS_OUT to write
// documentation/statistical-definition-query-plans.txt.
func TestStatisticalDefinitionQueryPlans(t *testing.T) {
	pool, model := setupStatisticalDB(t)
	ctx := context.Background()
	tenant := model.TenantID.String()
	now := time.Now().UTC().Truncate(time.Minute)
	// 400 tenants x 40 seen-value sets and profiles, 20,000 idempotency keys
	// (half expired), a 200,000-record tenant table, a backfilling definition
	// with 400 chunks and 20,000 pending deltas, and deltas of 50 other
	// definitions. The fixture's other tenants are generated here so that
	// the cleanup can remove every row the test added: the integration
	// database is shared, and other tests pin plans (for example
	// TestRollupApplyPassQueryPlans) that 16,000 leftover ready definitions
	// and their deltas would change.
	fixtureTenants := make([]string, 400)
	for i := range fixtureTenants {
		fixtureTenants[i] = uuid.NewString()
	}
	t.Cleanup(func() {
		all := append([]string{tenant}, fixtureTenants...)
		for _, stmt := range []string{
			`DELETE FROM core_ingestion.rollup_deltas WHERE tenant_id = ANY($1::uuid[])`,
			`DELETE FROM core_ingestion.rollup_buckets WHERE tenant_id = ANY($1::uuid[])`,
			`DELETE FROM core_ingestion.training_exclusion_state WHERE tenant_id = ANY($1::uuid[])`,
			`DELETE FROM core_ingestion.profile_definitions WHERE tenant_id = ANY($1::uuid[])`,
			`DELETE FROM core_ingestion.rollup_definitions WHERE tenant_id = ANY($1::uuid[])`,
			`DELETE FROM core_ingestion.seen_value_definitions WHERE tenant_id = ANY($1::uuid[])`,
			`DELETE FROM core_ingestion.definition_create_idempotency WHERE tenant_id = ANY($1::uuid[])`,
		} {
			if _, err := pool.Exec(context.Background(), stmt, all); err != nil {
				t.Errorf("cleanup: %v", err)
			}
		}
		if _, err := pool.Exec(context.Background(), `ANALYZE core_ingestion.rollup_deltas, core_ingestion.rollup_definitions,
			core_ingestion.profile_definitions, core_ingestion.seen_value_definitions, core_ingestion.definition_create_idempotency`); err != nil {
			t.Errorf("cleanup analyze: %v", err)
		}
	})
	execOrFatalPool(t, pool, `
		INSERT INTO core_ingestion.seen_value_definitions (tenant_id, id, name, table_name, entity_field, value_field,
			cardinality_cap, retention_days, model_version, status, coverage_start_at, created_at, updated_at)
		SELECT t, gen_random_uuid(), 'set_' || lpad(g::text, 3, '0'), 'transactions', 'merchant_id', 'card_id', 100, 30, 'rev', 'active', now(), now(), now()
		FROM unnest($1::uuid[]) t, generate_series(1, 40) g`, fixtureTenants)
	execOrFatalPool(t, pool, `
		WITH d AS (
			INSERT INTO core_ingestion.rollup_definitions (tenant_id, id, table_name, group_field, time_field, value_field, value_type, purpose,
				partition_field, model_version, status)
			SELECT t, gen_random_uuid(), 'transactions', 'f' || g, 'created_at', 'amount', 'int', 'profile', '', 'rev', 'ready'
			FROM unnest($1::uuid[]) t, generate_series(1, 40) g
			RETURNING tenant_id, id, group_field)
		INSERT INTO core_ingestion.profile_definitions (tenant_id, definition_id, name, scope, segment_field, value_window_days,
			hourly_window_days, cap_quantile, min_samples, created_at, updated_at)
		SELECT tenant_id, id, 'p_' || group_field, 'entity', '', 90, 30, 0.99, 5, now(), now() FROM d`, fixtureTenants)
	for i := 0; i < 20; i++ {
		if _, err := NewSeenValueRepository(pool).CreateDefinition(ctx, seenInput(model, fmt.Sprintf("mine_%02d", i)), nil); err != nil {
			t.Fatal(err)
		}
		if _, err := NewProfileRepository(pool).CreateProfile(ctx, profileInput(model, fmt.Sprintf("mine_%02d", i), "merchant_id", "", nil)); err != nil &&
			!errors.Is(err, ErrEquivalentDefinitionExists) {
			t.Fatal(err)
		}
	}
	execOrFatalPool(t, pool, `INSERT INTO core_ingestion.definition_create_idempotency (tenant_id, scope, key, request_hash, response, created_at)
		SELECT ($1::uuid[])[1 + g % 400], 'profile', 'k-' || g, 'h', '{}'::jsonb, now() - make_interval(hours => g % 336) FROM generate_series(1, 20000) g`, fixtureTenants)
	seedChunkedTable(t, pool, model, 200000, now)
	def := newChunkedDefinition(t, pool, model, ingestion.RollupPurposeAggregate)
	runID := uuid.New()
	execOrFatalPool(t, pool, `UPDATE core_ingestion.rollup_definitions SET status = 'backfilling', backfill_run_id = $3, backfill_as_of = now(),
		backfill_snapshot = pg_current_snapshot(), backfill_started_at = now() WHERE tenant_id = $1 AND id = $2`, tenant, def.ID, runID)
	execOrFatalPool(t, pool, `INSERT INTO core_ingestion.rollup_backfill_chunks (tenant_id, definition_id, run_id, hi_key, snapshot, rows_read)
		SELECT $1, $2, $3, 'rec-' || lpad((g * 500)::text, 6, '0'), pg_current_snapshot(), 500 FROM generate_series(1, 400) g`, tenant, def.ID, runID)
	execOrFatalPool(t, pool, `INSERT INTO core_ingestion.rollup_deltas (tenant_id, definition_id, group_value, partition_value, event_time,
			d_rows, d_value_count, d_value_sum, d_value_sum_sq, source_object_id)
		SELECT $1, $2, 'm' || (g % 23), 'card', now(), 1, 1, 1, 1, 'rec-' || lpad(((g * 7) % 200000)::text, 6, '0') FROM generate_series(1, 20000) g`, tenant, def.ID)
	execOrFatalPool(t, pool, `INSERT INTO core_ingestion.rollup_deltas (tenant_id, definition_id, group_value, partition_value, event_time,
			d_rows, d_value_count, d_value_sum, d_value_sum_sq, source_object_id)
		SELECT r.tenant_id, r.id, 'g', '', now(), 1, 1, 1, 1, 'x-' || g
		FROM (SELECT tenant_id, id FROM core_ingestion.rollup_definitions WHERE tenant_id = ANY($1::uuid[]) LIMIT 50) r, generate_series(1, 400) g`, fixtureTenants)
	// A profile-purpose definition of the same table, every 7th record
	// covered by a training exclusion (28,572 covers), and 2,500 of its
	// buckets (for the applier upsert below).
	profileDef := newChunkedDefinition(t, pool, model, ingestion.RollupPurposeProfile)
	var coveredIDs []string
	for g := 7; g <= 200000; g += 7 {
		coveredIDs = append(coveredIDs, fmt.Sprintf("rec-%06d", g))
	}
	seedTrainingCovers(t, pool, tenant, coveredIDs)
	execOrFatalPool(t, pool, `INSERT INTO core_ingestion.rollup_buckets (tenant_id, definition_id, resolution, group_value, bucket_start, partition_value,
			rows, value_count, value_sum, value_sum_sq)
		SELECT $1, $2, 3600, 'm' || (g % 23), $3::timestamptz - make_interval(hours => g / 23), 'card', 1, 1, 1, 1
		FROM generate_series(0, 2499) g`, tenant, profileDef.ID, now.Truncate(time.Hour))
	execOrFatalPool(t, pool, `VACUUM (ANALYZE) core_ingestion.seen_value_definitions, core_ingestion.profile_definitions, core_ingestion.rollup_definitions,
		core_ingestion.definition_create_idempotency, core_ingestion.rollup_backfill_chunks, core_ingestion.rollup_deltas,
		core_ingestion.training_excluded_records, core_ingestion.rollup_buckets`)
	execOrFatalPool(t, pool, `VACUUM (ANALYZE) `+sanitizeIdentifier(model.SchemaName, "transactions"))

	var report strings.Builder
	var version string
	_ = pool.QueryRow(ctx, `SELECT version()`).Scan(&version)
	fmt.Fprintf(&report, "# Statistical definition query plans (README \"Statistical definitions\", \"Backfill\" and \"Training exclusions\"; migrations 000013, 000014, 000016, 000017)\n#\n")
	fmt.Fprintf(&report, "# Captured by TestStatisticalDefinitionQueryPlans (internal/store/postgres/definition_create_idempotency_integration_test.go)\n")
	fmt.Fprintf(&report, "# on %s,\n# disposable database, VACUUM ANALYZEd, EXPLAIN (ANALYZE, BUFFERS, COSTS OFF); writes run in a rolled-back transaction.\n", version)
	fmt.Fprintf(&report, "# Reproduce with:\n#   INGESTION_INTEGRATION_DATABASE_URL=... INGESTION_PLANS_OUT=$PWD/documentation/statistical-definition-query-plans.txt \\\n")
	fmt.Fprintf(&report, "#     go test -count=1 -run TestStatisticalDefinitionQueryPlans ./internal/store/postgres/\n")
	fmt.Fprintf(&report, "# Laptop container: timings are indicative only; the evidence is the access path.\n")
	fmt.Fprintf(&report, "# Fixture: 16,020 seen-value sets and 16,020 profiles over 401 tenants; 20,000 idempotency keys (about half expired);\n")
	fmt.Fprintf(&report, "# a 200,000-record tenant table; a backfilling definition with 400 chunks and 20,000 pending deltas; 20,000 deltas of 50 other definitions;\n")
	fmt.Fprintf(&report, "# a profile-purpose definition of the same table with 28,572 training exclusion covers (every 7th record) and 2,500 buckets (000016);\n")
	fmt.Fprintf(&report, "# 22,050 training exclusion state rows (50 active periods on the table, 20,000 record exclusions and 2,000 reversed periods of other tenants; 000017).\n")

	explain := func(label, sql string, mustUse []string, args ...any) {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		plan := explainLines(t, tx, "EXPLAIN (ANALYZE, BUFFERS, COSTS OFF) "+sql, args...)
		fmt.Fprintf(&report, "\n%s plan:\n%s\n", label, plan)
		for _, rel := range []string{"seen_value_definitions", "profile_definitions", "rollup_definitions", "definition_create_idempotency",
			"rollup_backfill_chunks", "rollup_deltas", "transactions", "rollup_buckets"} {
			if strings.Contains(plan, "Seq Scan on "+rel+" ") || strings.HasSuffix(plan, "Seq Scan on "+rel) {
				t.Errorf("%s scans %s sequentially:\n%s", label, rel, plan)
			}
		}
		for _, index := range mustUse {
			used := false
			for _, alt := range strings.Split(index, "|") {
				used = used || strings.Contains(plan, alt)
			}
			if !used {
				t.Errorf("%s does not use %s:\n%s", label, index, plan)
			}
		}
	}

	explain("seen-value sets, first page of 500", SeenValueSetListPageSQL, []string{"seen_value_definitions_tenant_id_name_key|seen_value_definitions_table_idx"}, tenant, nil, 501)
	explain("seen-value sets, page after a cursor", SeenValueSetListPageSQL, []string{"seen_value_definitions_tenant_id_name_key"}, tenant, "mine_05", 3)
	explain("profiles, first page of 500", ProfileListPageSQL, []string{"profile_definitions_tenant_id_name_scope_key"}, tenant, nil, nil, 501)
	explain("profiles, page after a cursor", ProfileListPageSQL, []string{"profile_definitions_tenant_id_name_scope_key"}, tenant, "mine_05", "entity", 3)
	explain("idempotency key lookup", definitionIdempotencyLookupSQL, []string{"definition_create_idempotency_pkey"},
		tenant, DefinitionIdempotencyScopeProfile, "k-1", now.Add(-DefinitionIdempotencyRetention))
	explain("idempotency prune of 100 expired keys", definitionIdempotencyPruneSQL, []string{"definition_create_idempotency_created_idx", "Tid Scan"},
		now.Add(-DefinitionIdempotencyRetention), definitionIdempotencyPruneBatch)

	q, err := newRollupChunkQueries(model, def)
	if err != nil {
		t.Fatal(err)
	}
	keyIndex := "transactions_object_id_key"
	explain("backfill chunk bounds, first chunk of 5,000", q.boundsFirst, []string{keyIndex}, DefaultRollupBackfillChunkRows)
	explain("backfill chunk bounds, chunk after a cursor", q.boundsNext, []string{keyIndex}, "rec-100000", DefaultRollupBackfillChunkRows)
	explain("backfill chunk buckets (15m resolution), 5,000 records", q.buckets[1][0], []string{keyIndex},
		int(ingestion.RollupResolutions[0]), now.Add(-ingestion.RollupRetentionForResolution(ingestion.RollupResolutions[0])), "rec-100000", "rec-105000")
	pq, err := newRollupChunkQueries(model, profileDef)
	if err != nil {
		t.Fatal(err)
	}
	// The cover lookup of a chunk is cost-based: per-record primary-key
	// probes, or (as here, 5,000 records against 28,572 covers) one hash of
	// the (tenant, table) covers per chunk statement. The histogram's
	// anti-join (unchanged by 000016, and the form the bucket statement used
	// before it) is planned the same way.
	explain("backfill chunk buckets, profile definition split by cover (15m resolution), 5,000 records (000016)", pq.buckets[1][0],
		[]string{keyIndex, "training_excluded_records"},
		int(ingestion.RollupResolutions[0]), now.Add(-ingestion.RollupRetentionForResolution(ingestion.RollupResolutions[0])), "rec-100000", "rec-105000",
		tenant, "transactions")
	explain("backfill chunk histogram, profile definition (anti-join), 5,000 records", pq.histogram[1],
		[]string{keyIndex, "training_excluded_records"},
		now.Add(-ingestion.RollupHistogramRetention), "rec-100000", "rec-105000", tenant, "transactions")
	explain("applier drain of 5,000 deltas (RETURNING excluded, 000016)", rollupDeltaDrainSQL, []string{"Tid Scan"}, tenant, def.ID, 5000, nil, int64(0))
	upsertKeys := make([]rollupBucketKey, 0, 5000)
	upsertFolded := map[rollupBucketKey]*rollupBucketAccum{}
	for g := 0; g < 5000; g++ {
		// The first 2,500 keys exist (conflict path), the rest are new;
		// every other key carries an excluded change.
		k := rollupBucketKey{resolution: 3600, groupValue: fmt.Sprintf("m%d", g%23), partitionValue: "card",
			bucketStart: now.Truncate(time.Hour).Add(-time.Duration(g/23) * time.Hour)}
		if g >= 2500 {
			k.partitionValue = "wire"
		}
		acc := newRollupBucketAccum()
		acc.add(g%2 == 0, 1, 1, big.NewRat(int64(g), 1), big.NewRat(int64(g*g), 1))
		upsertKeys = append(upsertKeys, k)
		upsertFolded[k] = acc
	}
	sort.Slice(upsertKeys, func(i, j int) bool {
		a, b := upsertKeys[i], upsertKeys[j]
		if a.groupValue != b.groupValue {
			return a.groupValue < b.groupValue
		}
		if !a.bucketStart.Equal(b.bucketStart) {
			return a.bucketStart.Before(b.bucketStart)
		}
		return a.partitionValue < b.partitionValue
	})
	explain("applier bucket upsert, 5,000 buckets (2,500 existing; excluded columns, 000016)", rollupBucketUpsertSQL,
		[]string{"rollup_buckets_pkey"}, rollupBucketUpsertArgs(tenant, profileDef.ID, upsertKeys, upsertFolded)...)
	var ingestDeltas []ingestion.RollupDelta
	for _, id := range []string{"rec-000013", "rec-000014"} {
		ingestDeltas = append(ingestDeltas, ingestion.RollupDelta{TenantID: tenant, DefinitionID: profileDef.ID, GroupValue: "m1", PartitionValue: "card",
			EventTime: now, DRows: 1, DValueCount: 1, DValueSum: "5", DValueSumSq: "25",
			SourceTable: "transactions", SourceObjectID: id, ExclusionScoped: true})
	}
	explain("ingest profile delta insert with cover probe, one covered and one uncovered record (000016)", capturedRollupDeltasInsertSQL,
		[]string{"training_excluded_records_pkey"}, capturedRollupDeltaArgs(ingestDeltas)...)
	// Ingest-time training exclusion check of created records (000017): one
	// function call per table; its nested statements are captured with
	// auto_explain because EXPLAIN shows only the call.
	execOrFatalPool(t, pool, `INSERT INTO core_ingestion.training_exclusion_state
		(tenant_id, exclusion_id, scope, object_type, entity_field, entity_value, time_field, period_start, period_end,
		 state, applied_change_seq, last_change_seq)
		SELECT $1, gen_random_uuid(), 'entity_period', 'transactions', 'merchant_id', 'm' || g, 'created_at',
			$2::timestamptz - interval '7 days', $2::timestamptz + interval '1 day', 'applied', 0, 0
		FROM generate_series(0, 49) g`, tenant, now)
	// Other exclusions of the fixture tenants: 20,000 record exclusions and
	// 2,000 reversed periods, none active for the tables below.
	execOrFatalPool(t, pool, `INSERT INTO core_ingestion.training_exclusion_state
		(tenant_id, exclusion_id, scope, object_type, object_id, state, applied_change_seq, last_change_seq)
		SELECT ($1::uuid[])[1 + g % 400], gen_random_uuid(), 'record', 'transactions', 'r-' || g, 'applied', 0, 0
		FROM generate_series(1, 20000) g`, fixtureTenants)
	execOrFatalPool(t, pool, `INSERT INTO core_ingestion.training_exclusion_state
		(tenant_id, exclusion_id, scope, object_type, entity_field, entity_value, time_field, period_start, period_end,
		 state, applied_change_seq, last_change_seq)
		SELECT ($1::uuid[])[1 + g % 400], gen_random_uuid(), 'entity_period', 'transactions', 'merchant_id', 'm' || g, 'created_at',
			now() - interval '30 days', now() - interval '20 days', 'reversed', 0, 0
		FROM generate_series(1, 2000) g`, fixtureTenants)
	execOrFatalPool(t, pool, `VACUUM (ANALYZE) core_ingestion.training_exclusion_state`)
	coverIDs := []string{"rec-000013", "rec-000014"}
	fmt.Fprintf(&report, "\ningest cover of 2 created records, table with 50 active period exclusions (000017; nested statements via auto_explain) plan:\n%s\n",
		autoExplainNested(t, pool, coverCreatedRecordsSQL, []string{"training_exclusion_state_capture_idx", "transactions_object_id_key"},
			tenant, "transactions", model.SchemaName, "object_id", coverIDs))
	fmt.Fprintf(&report, "\ningest cover of 2 created records, table without active period exclusions (000017; nested statements via auto_explain) plan:\n%s\n",
		autoExplainNested(t, pool, coverCreatedRecordsSQL, []string{"training_exclusion_state_capture_idx"},
			tenant, "accounts", model.SchemaName, "object_id", coverIDs))
	explain("backfill pending deltas without a source record", rollupBackfillUnattributedDeltasSQL, []string{"rollup_deltas_unattributed_idx"}, tenant, def.ID)
	explain("backfill delta reconciliation (20,000 pending deltas, 400 chunks)", rollupBackfillReconcileDeltasSQL,
		[]string{"rollup_backfill_chunks_pkey", "idx_rollup_deltas_drain|idx_rollup_deltas_query_covering"}, tenant, def.ID, runID)

	if out := os.Getenv("INGESTION_PLANS_OUT"); out != "" {
		if err := os.WriteFile(out, []byte(report.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// autoExplainNested runs stmt in a rolled-back transaction on a dedicated
// connection with auto_explain logging every nested statement (ANALYZE,
// BUFFERS) to the client, and returns the plans. Each plan must use one of
// the given indexes (alternatives separated by |) and scan no table
// sequentially.
func autoExplainNested(t *testing.T, pool *pgxpool.Pool, stmt string, mustUse []string, args ...any) string {
	t.Helper()
	ctx := context.Background()
	cfg := pool.Config().ConnConfig.Copy()
	var mu sync.Mutex
	var plans []string
	cfg.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) {
		if strings.Contains(n.Message, "plan:") {
			mu.Lock()
			plans = append(plans, n.Message)
			mu.Unlock()
		}
	}
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	for _, set := range []string{"LOAD 'auto_explain'", "SET auto_explain.log_min_duration = 0", "SET auto_explain.log_analyze = on",
		"SET auto_explain.log_buffers = on", "SET auto_explain.log_timing = off", "SET auto_explain.log_nested_statements = on",
		"SET client_min_messages = log"} {
		if _, err := conn.Exec(ctx, set); err != nil {
			t.Fatalf("%s: %v", set, err)
		}
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, stmt, args...); err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback(ctx)
	mu.Lock()
	defer mu.Unlock()
	var nested []string
	for _, p := range plans {
		// The outermost statement (the function call itself) is the last
		// plan logged; keep the nested ones.
		if strings.Contains(p, "training_exclusion_cover_created") {
			continue
		}
		nested = append(nested, p)
	}
	out := strings.Join(nested, "\n")
	if strings.Contains(out, "Seq Scan") {
		t.Errorf("nested statements scan sequentially:\n%s", out)
	}
	for _, index := range mustUse {
		used := false
		for _, alt := range strings.Split(index, "|") {
			used = used || strings.Contains(out, alt)
		}
		if !used {
			t.Errorf("nested statements do not use %s:\n%s", index, out)
		}
	}
	return out
}
