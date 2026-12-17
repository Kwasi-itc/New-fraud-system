package telemetry

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestMetrics(t *testing.T) {
	t.Setenv("FRAUD_SCALING_METRICS", "")
	off := gin.New()
	Register(auth.NewWorkspaceRouter(off), nil)
	if len(off.Routes()) != 0 {
		t.Fatal("unexpected route without opt-in")
	}
	t.Setenv("FRAUD_SCALING_METRICS", "1")
	pool, err := pgxpool.New(context.Background(), "postgres://localhost/unused?pool_min_conns=0&pool_max_conns=3")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	e := gin.New()
	router := auth.NewWorkspaceRouter(e)
	Register(router, pool)
	if err := router.ValidateCoverage(); err != nil {
		t.Fatal(err)
	}
	e.GET("/v1/work/:tenant", func(c *gin.Context) { c.Status(http.StatusServiceUnavailable) })
	e.GET("/v1/admin/probe", func(c *gin.Context) { c.Status(200) })
	get := func(path string) string {
		w := httptest.NewRecorder()
		e.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w.Body.String()
	}
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); get("/v1/work/private-name") }()
	}
	wg.Wait()
	get("/v1/admin/probe")
	get("/readyz")
	body := get("/internal/scaling-metrics")
	var data struct {
		Errors, Active, Capacity int
		Bins                     []int
	}
	if err := json.Unmarshal([]byte(body), &data); err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, v := range data.Bins {
		total += v
	}
	if total != 32 || data.Errors != 32 || data.Active != 0 || data.Capacity != 3 || strings.Contains(body, "private-name") {
		t.Fatal(body)
	}
}
