package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/domain/ingestion"
	storepostgres "github.com/Kwasi-itc/New-fraud-system/backend/ingestion-service/internal/store/postgres"
)

type fixedModelReader struct{ model ingestion.PublishedDataModel }

func (r fixedModelReader) GetPublishedDataModel(context.Context, uuid.UUID) (ingestion.PublishedDataModel, error) {
	return r.model, nil
}

type recordingProfileStore struct {
	created   []storepostgres.CreateProfileInput
	err       error
	lookupErr error
	page      []storepostgres.ProfileWithRollup
	next      *storepostgres.ProfileListCursor
	gotAfter  *storepostgres.ProfileListCursor
	gotLimit  int
}

func (s *recordingProfileStore) CreateProfile(_ context.Context, in storepostgres.CreateProfileInput) ([]storepostgres.ProfileWithRollup, error) {
	if s.err != nil {
		return nil, s.err
	}
	s.created = append(s.created, in)
	return []storepostgres.ProfileWithRollup{{Rollup: in.Entity}}, nil
}
func (s *recordingProfileStore) ListByTenantPage(_ context.Context, _ string, after *storepostgres.ProfileListCursor, limit int) ([]storepostgres.ProfileWithRollup, *storepostgres.ProfileListCursor, error) {
	s.gotAfter, s.gotLimit = after, limit
	return s.page, s.next, nil
}
func (s *recordingProfileStore) LookupIdempotency(context.Context, string, storepostgres.DefinitionIdempotency) error {
	return s.lookupErr
}
func (s *recordingProfileStore) DisableByName(context.Context, string, string) (string, error) {
	return "", pgx.ErrNoRows
}

type recordingSeenStore struct {
	created   []ingestion.SeenValueDefinition
	idem      []*storepostgres.DefinitionIdempotency
	err       error
	lookupErr error
	gotAfter  *string
	gotLimit  int
}

func (s *recordingSeenStore) CreateDefinition(_ context.Context, d ingestion.SeenValueDefinition, idem *storepostgres.DefinitionIdempotency) (ingestion.SeenValueDefinition, error) {
	if s.err != nil {
		return ingestion.SeenValueDefinition{}, s.err
	}
	s.created = append(s.created, d)
	s.idem = append(s.idem, idem)
	return d, nil
}
func (s *recordingSeenStore) ListDefinitionsByTenantPage(_ context.Context, _ string, after *string, limit int) ([]ingestion.SeenValueDefinition, string, error) {
	s.gotAfter, s.gotLimit = after, limit
	return nil, "", nil
}
func (s *recordingSeenStore) LookupIdempotency(context.Context, string, storepostgres.DefinitionIdempotency) error {
	return s.lookupErr
}
func (s *recordingSeenStore) GetDefinition(context.Context, string, string) (ingestion.SeenValueDefinition, error) {
	return ingestion.SeenValueDefinition{}, pgx.ErrNoRows
}
func (s *recordingSeenStore) DisableDefinition(context.Context, string, string) error { return nil }

func statisticalTestModel(tenantID uuid.UUID) ingestion.PublishedDataModel {
	return ingestion.PublishedDataModel{
		TenantID: tenantID, RevisionID: "rev-7", RecordLookupField: "object_id",
		Tables: map[string]ingestion.ObjectSchema{"transactions": {Name: "transactions", Fields: map[string]ingestion.FieldSchema{
			"object_id":   {Name: "object_id", DataType: "string"},
			"merchant_id": {Name: "merchant_id", DataType: "string"},
			"card_id":     {Name: "card_id", DataType: "string"},
			"kind":        {Name: "kind", DataType: "string"},
			"old_field":   {Name: "old_field", DataType: "string", Archived: true},
			"amount":      {Name: "amount", DataType: "float"},
			"label":       {Name: "label", DataType: "string"},
			"created_at":  {Name: "created_at", DataType: "timestamptz"},
		}}},
	}
}

func serveStatistical(t *testing.T, h StatisticalDefinitionsHandler, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	return serveStatisticalWithHeaders(t, h, method, path, body, nil)
}

func serveStatisticalWithHeaders(t *testing.T, h StatisticalDefinitionsHandler, method, path string, body any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/v1/tenants/:tenantId/profiles", h.CreateProfile)
	r.GET("/v1/tenants/:tenantId/profiles", h.ListProfiles)
	r.POST("/v1/tenants/:tenantId/profiles/:profileName/disable", h.DisableProfile)
	r.POST("/v1/tenants/:tenantId/seen-value-sets", h.CreateSeenValueSet)
	r.GET("/v1/tenants/:tenantId/seen-value-sets", h.ListSeenValueSets)
	r.POST("/v1/tenants/:tenantId/seen-value-sets/:definitionId/disable", h.DisableSeenValueSet)
	raw, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	r.ServeHTTP(w, req)
	return w
}

func TestCreateProfileValidatesAgainstPublishedModel(t *testing.T) {
	tenant := uuid.New()
	base := map[string]any{
		"name": "merchant_amount", "table_name": "transactions", "entity_field": "merchant_id",
		"time_field": "created_at", "value_field": "amount",
	}
	with := func(k string, v any) map[string]any {
		out := map[string]any{}
		for key, val := range base {
			out[key] = val
		}
		out[k] = v
		return out
	}
	cases := []struct {
		name string
		body map[string]any
		want int
	}{
		{"valid", with("partition_field", "kind"), http.StatusCreated},
		{"bad name", with("name", "Merchant-Amount"), http.StatusBadRequest},
		{"unknown table", with("table_name", "nope"), http.StatusBadRequest},
		{"non-timestamp time field", with("time_field", "label"), http.StatusBadRequest},
		{"non-numeric value", with("value_field", "label"), http.StatusBadRequest},
		{"archived partition", with("partition_field", "old_field"), http.StatusBadRequest},
		{"segment equals entity", with("segment_field", "merchant_id"), http.StatusBadRequest},
		{"cap quantile out of range", with("cap_quantile", 0.2), http.StatusBadRequest},
		{"stale model revision", with("expected_model_revision", "rev-6"), http.StatusConflict},
		{"matching model revision", with("expected_model_revision", "rev-7"), http.StatusCreated},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &recordingProfileStore{}
			h := NewStatisticalDefinitionsHandler(store, &recordingSeenStore{}, nil, nil, fixedModelReader{statisticalTestModel(tenant)}, 4)
			w := serveStatistical(t, h, http.MethodPost, "/v1/tenants/"+tenant.String()+"/profiles", tc.body)
			if w.Code != tc.want {
				t.Fatalf("status %d want %d: %s", w.Code, tc.want, w.Body.String())
			}
			if tc.want != http.StatusCreated {
				if len(store.created) != 0 {
					t.Fatal("store called for rejected request")
				}
				return
			}
			got := store.created[0]
			if got.Entity.TenantID != tenant.String() || got.Entity.ModelVersion != "rev-7" ||
				got.Entity.ValueType != ingestion.RollupValueTypeFloat || got.MaxPerTable != 4 {
				t.Fatalf("unexpected store input: %+v", got)
			}
		})
	}
}

func TestCreateProfileMapsStoreConflicts(t *testing.T) {
	tenant := uuid.New()
	for _, err := range []error{storepostgres.ErrDefinitionNameTaken, storepostgres.ErrEquivalentDefinitionExists, storepostgres.ErrRollupTableCapExceeded} {
		h := NewStatisticalDefinitionsHandler(&recordingProfileStore{err: err}, &recordingSeenStore{}, nil, nil, fixedModelReader{statisticalTestModel(tenant)}, 4)
		w := serveStatistical(t, h, http.MethodPost, "/v1/tenants/"+tenant.String()+"/profiles", map[string]any{
			"name": "p", "table_name": "transactions", "entity_field": "merchant_id", "time_field": "created_at", "value_field": "amount",
		})
		if w.Code != http.StatusConflict {
			t.Fatalf("%v: status %d", err, w.Code)
		}
	}
}

func TestCreateProfileRejectsModelForAnotherTenant(t *testing.T) {
	h := NewStatisticalDefinitionsHandler(&recordingProfileStore{}, &recordingSeenStore{}, nil, nil, fixedModelReader{statisticalTestModel(uuid.New())}, 4)
	w := serveStatistical(t, h, http.MethodPost, "/v1/tenants/"+uuid.NewString()+"/profiles", map[string]any{
		"name": "p", "table_name": "transactions", "entity_field": "merchant_id", "time_field": "created_at", "value_field": "amount",
	})
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status %d", w.Code)
	}
}

func TestCreateSeenValueSetValidation(t *testing.T) {
	tenant := uuid.New()
	base := func() map[string]any {
		return map[string]any{"name": "merchant_cards", "table_name": "transactions", "entity_field": "merchant_id", "value_field": "card_id"}
	}
	cases := []struct {
		name   string
		mutate func(map[string]any)
		want   int
	}{
		{"valid", func(map[string]any) {}, http.StatusCreated},
		{"archived value field", func(m map[string]any) { m["value_field"] = "old_field" }, http.StatusBadRequest},
		{"cap too large", func(m map[string]any) { m["cardinality_cap"] = 1_000_000 }, http.StatusBadRequest},
		{"retention zero", func(m map[string]any) { m["retention_days"] = 0 }, http.StatusBadRequest},
		{"stale revision", func(m map[string]any) { m["expected_model_revision"] = "old" }, http.StatusConflict},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &recordingSeenStore{}
			h := NewStatisticalDefinitionsHandler(&recordingProfileStore{}, store, nil, nil, fixedModelReader{statisticalTestModel(tenant)}, 4)
			body := base()
			tc.mutate(body)
			w := serveStatistical(t, h, http.MethodPost, "/v1/tenants/"+tenant.String()+"/seen-value-sets", body)
			if w.Code != tc.want {
				t.Fatalf("status %d want %d: %s", w.Code, tc.want, w.Body.String())
			}
			if tc.want == http.StatusCreated {
				d := store.created[0]
				if d.CardinalityCap != ingestion.DefaultSeenValueCardinalityCap || d.RetentionDays != ingestion.DefaultSeenValueRetentionDays || d.ModelVersion != "rev-7" {
					t.Fatalf("defaults not applied: %+v", d)
				}
			}
		})
	}
	h := NewStatisticalDefinitionsHandler(&recordingProfileStore{}, &recordingSeenStore{err: storepostgres.ErrDefinitionNameTaken}, nil, nil, fixedModelReader{statisticalTestModel(tenant)}, 4)
	if w := serveStatistical(t, h, http.MethodPost, "/v1/tenants/"+tenant.String()+"/seen-value-sets", base()); w.Code != http.StatusConflict {
		t.Fatalf("duplicate name status %d", w.Code)
	}
}

func TestDisableStatisticalDefinitionsNotFound(t *testing.T) {
	tenant := uuid.New()
	h := NewStatisticalDefinitionsHandler(&recordingProfileStore{}, &recordingSeenStore{}, nil, nil, fixedModelReader{statisticalTestModel(tenant)}, 4)
	if w := serveStatistical(t, h, http.MethodPost, "/v1/tenants/"+tenant.String()+"/profiles/missing/disable", nil); w.Code != http.StatusNotFound {
		t.Fatalf("profile disable status %d", w.Code)
	}
	if w := serveStatistical(t, h, http.MethodPost, "/v1/tenants/"+tenant.String()+"/seen-value-sets/not-a-uuid/disable", nil); w.Code != http.StatusBadRequest {
		t.Fatalf("seen disable bad id status %d", w.Code)
	}
	if w := serveStatistical(t, h, http.MethodPost, "/v1/tenants/"+tenant.String()+"/seen-value-sets/"+uuid.NewString()+"/disable", nil); w.Code != http.StatusNotFound {
		t.Fatalf("seen disable status %d", w.Code)
	}
}

// TestDefinitionCreateIdempotencyHTTP: the key is validated and hashed with
// the parsed request; a stored replay is answered 200 with the stored body
// and the replay header before validation; a different request under the
// same key is 409 idempotency_key_reused, distinct from the other 409s. The
// storage behaviour is covered against PostgreSQL by
// TestDefinitionCreateIdempotency.
func TestDefinitionCreateIdempotencyHTTP(t *testing.T) {
	tenant := uuid.New()
	path := "/v1/tenants/" + tenant.String() + "/seen-value-sets"
	body := map[string]any{"name": "merchant_cards", "table_name": "transactions", "entity_field": "merchant_id", "value_field": "card_id"}

	t.Run("invalid key", func(t *testing.T) {
		for _, key := range []string{strings.Repeat("k", 256), "tab\tkey", "caf\u00e9"} {
			store := &recordingSeenStore{}
			h := NewStatisticalDefinitionsHandler(&recordingProfileStore{}, store, nil, nil, fixedModelReader{statisticalTestModel(tenant)}, 4)
			w := serveStatisticalWithHeaders(t, h, http.MethodPost, path, body, map[string]string{"Idempotency-Key": key})
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "invalid_idempotency_key") || len(store.created) != 0 {
				t.Fatalf("key %q: %d %s", key, w.Code, w.Body.String())
			}
		}
	})
	t.Run("claim passed to the store with a stable hash", func(t *testing.T) {
		store := &recordingSeenStore{}
		h := NewStatisticalDefinitionsHandler(&recordingProfileStore{}, store, nil, nil, fixedModelReader{statisticalTestModel(tenant)}, 4)
		for i := 0; i < 2; i++ {
			if w := serveStatisticalWithHeaders(t, h, http.MethodPost, path, body, map[string]string{"Idempotency-Key": "k-1"}); w.Code != http.StatusCreated {
				t.Fatalf("status %d", w.Code)
			}
		}
		if store.idem[0] == nil || store.idem[0].Key != "k-1" || store.idem[0].Scope != storepostgres.DefinitionIdempotencyScopeSeenValueSet ||
			store.idem[0].RequestHash == "" || store.idem[0].RequestHash != store.idem[1].RequestHash {
			t.Fatalf("claims = %+v %+v", store.idem[0], store.idem[1])
		}
		other := map[string]any{"name": "merchant_cards", "table_name": "transactions", "entity_field": "merchant_id", "value_field": "card_id", "retention_days": 30}
		serveStatisticalWithHeaders(t, h, http.MethodPost, path, other, map[string]string{"Idempotency-Key": "k-1"})
		if store.idem[2].RequestHash == store.idem[0].RequestHash {
			t.Fatal("a different request hashed the same")
		}
		// Without a key there is no claim.
		serveStatistical(t, h, http.MethodPost, path, body)
		if store.idem[3] != nil {
			t.Fatal("claim without Idempotency-Key")
		}
	})
	t.Run("replay before validation", func(t *testing.T) {
		stored, _ := json.Marshal(ingestion.SeenValueDefinition{TenantID: tenant.String(), ID: "set-1", Name: "merchant_cards"})
		store := &recordingSeenStore{lookupErr: &storepostgres.DefinitionIdempotentReplay{Response: stored}}
		// The published model no longer has the table: a replay still succeeds.
		model := statisticalTestModel(tenant)
		model.Tables = map[string]ingestion.ObjectSchema{}
		h := NewStatisticalDefinitionsHandler(&recordingProfileStore{}, store, nil, nil, fixedModelReader{model}, 4)
		w := serveStatisticalWithHeaders(t, h, http.MethodPost, path, body, map[string]string{"Idempotency-Key": "k-1"})
		if w.Code != http.StatusOK || w.Header().Get(IdempotentReplayHeader) != "true" || !strings.Contains(w.Body.String(), `"id":"set-1"`) || len(store.created) != 0 {
			t.Fatalf("replay: %d %v %s", w.Code, w.Header(), w.Body.String())
		}
	})
	t.Run("reused key", func(t *testing.T) {
		profiles := &recordingProfileStore{lookupErr: storepostgres.ErrDefinitionIdempotencyKeyReused}
		h := NewStatisticalDefinitionsHandler(profiles, &recordingSeenStore{}, nil, nil, fixedModelReader{statisticalTestModel(tenant)}, 4)
		w := serveStatisticalWithHeaders(t, h, http.MethodPost, "/v1/tenants/"+tenant.String()+"/profiles", map[string]any{
			"name": "p", "table_name": "transactions", "entity_field": "merchant_id", "time_field": "created_at", "value_field": "amount",
		}, map[string]string{"Idempotency-Key": "k-2"})
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"code":"idempotency_key_reused"`) || len(profiles.created) != 0 {
			t.Fatalf("reused: %d %s", w.Code, w.Body.String())
		}
		// The store's in-transaction check maps the same way.
		profiles = &recordingProfileStore{err: storepostgres.ErrDefinitionIdempotencyKeyReused}
		h = NewStatisticalDefinitionsHandler(profiles, &recordingSeenStore{}, nil, nil, fixedModelReader{statisticalTestModel(tenant)}, 4)
		w = serveStatisticalWithHeaders(t, h, http.MethodPost, "/v1/tenants/"+tenant.String()+"/profiles", map[string]any{
			"name": "p", "table_name": "transactions", "entity_field": "merchant_id", "time_field": "created_at", "value_field": "amount",
		}, map[string]string{"Idempotency-Key": "k-2"})
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"code":"idempotency_key_reused"`) {
			t.Fatalf("reused in tx: %d %s", w.Code, w.Body.String())
		}
	})
}

// TestDefinitionListPagination: limit and cursor are validated and passed to
// the store; next_cursor round-trips; next_cursor is null on the last page.
func TestDefinitionListPagination(t *testing.T) {
	tenant := uuid.New()
	base := "/v1/tenants/" + tenant.String()
	profiles := &recordingProfileStore{next: &storepostgres.ProfileListCursor{Name: "b", Scope: "peer_group"}}
	seen := &recordingSeenStore{}
	h := NewStatisticalDefinitionsHandler(profiles, seen, nil, nil, fixedModelReader{statisticalTestModel(tenant)}, 4)

	w := serveStatistical(t, h, http.MethodGet, base+"/profiles", nil)
	if w.Code != http.StatusOK || profiles.gotLimit != DefaultDefinitionListLimit || profiles.gotAfter != nil {
		t.Fatalf("default page: %d limit=%d after=%v", w.Code, profiles.gotLimit, profiles.gotAfter)
	}
	var page struct {
		Definitions []any   `json:"definitions"`
		NextCursor  *string `json:"next_cursor"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || page.NextCursor == nil || page.Definitions == nil {
		t.Fatalf("page = %s, %v", w.Body.String(), err)
	}
	w = serveStatistical(t, h, http.MethodGet, base+"/profiles?limit=2&cursor="+*page.NextCursor, nil)
	if w.Code != http.StatusOK || profiles.gotLimit != 2 || profiles.gotAfter == nil || *profiles.gotAfter != *profiles.next {
		t.Fatalf("next page: %d limit=%d after=%v", w.Code, profiles.gotLimit, profiles.gotAfter)
	}
	for _, q := range []string{"limit=0", "limit=1001", "limit=x", "cursor=not-base64!", "cursor=bm90LWpzb24"} {
		for _, list := range []string{"/profiles", "/seen-value-sets"} {
			w := serveStatistical(t, h, http.MethodGet, base+list+"?"+q, nil)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("%s?%s: %d", list, q, w.Code)
			}
		}
	}
	w = serveStatistical(t, h, http.MethodGet, base+"/seen-value-sets?limit=10", nil)
	if w.Code != http.StatusOK || seen.gotLimit != 10 || !strings.Contains(w.Body.String(), `"next_cursor":null`) || !strings.Contains(w.Body.String(), `"definitions":[]`) {
		t.Fatalf("seen last page: %d %s", w.Code, w.Body.String())
	}
}
