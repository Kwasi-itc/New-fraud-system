// Package telemetry exposes bounded, per-process counters for the optional
// Compose scaling controller. Never attach URLs, request data or tenant labels.
package telemetry

import (
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	auth "github.com/Kwasi-itc/New-fraud-system/backend/platform-auth"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
)

var upperMS = [...]int64{5, 10, 25, 50, 75, 100, 150, 200, 250, 300, 400, 500, 750, 1000, 1500, 2000, 3000, 5000, 10000, 30000, 60000}

// Register runs before recovery middleware so recovered 5xxs count as failures.
// Counters are cumulative. The collector computes deltas across matching process
// lifetimes and merges bins before computing a service percentile.
func Register(router *auth.Router, pool *pgxpool.Pool) {
	if os.Getenv("FRAUD_SCALING_METRICS") != "1" {
		return
	}
	var active atomic.Int64
	var failures atomic.Uint64
	var bins [len(upperMS) + 1]atomic.Uint64
	started := time.Now().UnixNano()
	router.Use(func(c *gin.Context) {
		path := c.Request.URL.Path
		if !strings.HasPrefix(path, "/v1/") || strings.HasPrefix(path, "/v1/admin/") || c.Request.Method == http.MethodOptions {
			c.Next()
			return
		}
		start := time.Now()
		active.Add(1)
		defer func() {
			elapsed := time.Since(start)
			i := 0
			for i < len(upperMS) && elapsed > time.Duration(upperMS[i])*time.Millisecond {
				i++
			}
			bins[i].Add(1)
			if c.Writer.Status() >= 500 {
				failures.Add(1)
			}
			active.Add(-1)
		}()
		c.Next()
	})
	router.GET("/internal/scaling-metrics", auth.Policy{Public: true}, func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if pool == nil {
			c.Status(http.StatusServiceUnavailable)
			return
		}
		counters := make([]uint64, len(bins))
		for i := range bins {
			counters[i] = bins[i].Load()
		}
		snapshot := pool.Stat()
		c.JSON(200, gin.H{
			"started": time.Unix(0, started).UTC().Format(time.RFC3339Nano), "parallelism": runtime.GOMAXPROCS(0),
			"active": active.Load(), "errors": failures.Load(), "bounds": upperMS, "bins": counters,
			"acquired": snapshot.AcquiredConns(), "capacity": snapshot.MaxConns(),
			"checkouts": snapshot.AcquireCount(), "checkoutMicros": snapshot.AcquireDuration().Microseconds(),
			"emptyCheckouts": snapshot.EmptyAcquireCount(),
		})
	})
}
