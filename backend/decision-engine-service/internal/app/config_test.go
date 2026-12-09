package app

import (
	"testing"
	"time"
)

func setRequiredConfigEnv(t *testing.T) {
	t.Helper()
	t.Setenv("SERVICE_AUTH_MODE", "token")
	t.Setenv("SERVICE_AUTH_TOKEN", "test-service-token")
	t.Setenv("DATABASE_URL", "postgres://example")
	t.Setenv("DATA_MODEL_SERVICE_URL", "http://localhost:8080")
	t.Setenv("INGESTION_SERVICE_URL", "http://localhost:8081")
}

func TestLoadConfigDatabasePoolLimits(t *testing.T) {
	setRequiredConfigEnv(t)
	for _, tc := range []struct {
		max, min string
		valid    bool
	}{
		{"0", "0", true}, {"24", "4", true},
		{"-1", "0", false}, {"24", "-1", false},
		{"4", "24", false}, {"invalid", "0", false},
		{"2147483648", "0", false}, {"0", "2147483648", false},
	} {
		t.Run(tc.max+"/"+tc.min, func(t *testing.T) {
			t.Setenv("DATABASE_MAX_CONNS", tc.max)
			t.Setenv("DATABASE_MIN_CONNS", tc.min)
			cfg, err := LoadConfig()
			if (err == nil) != tc.valid {
				t.Fatalf("LoadConfig error = %v, valid = %v", err, tc.valid)
			}
			if tc.max == "24" && tc.valid && (cfg.DatabaseMaxConns != 24 || cfg.DatabaseMinConns != 4) {
				t.Fatalf("unexpected pool limits %d/%d", cfg.DatabaseMaxConns, cfg.DatabaseMinConns)
			}
		})
	}
}

func TestLoadConfigRejectsRuleEvaluationConcurrencyAboveGuardrail(t *testing.T) {
	setRequiredConfigEnv(t)
	t.Setenv("RULE_EVALUATION_CONCURRENCY", "65")

	if _, err := LoadConfig(); err == nil {
		t.Fatal("LoadConfig() error = nil, want guardrail validation error")
	}
}

func TestLoadConfigRejectsScenarioEvaluationConcurrencyAboveGuardrail(t *testing.T) {
	setRequiredConfigEnv(t)
	t.Setenv("SCENARIO_EVALUATION_CONCURRENCY", "33")

	if _, err := LoadConfig(); err == nil {
		t.Fatal("LoadConfig() error = nil, want scenario guardrail validation error")
	}
}

func TestLoadConfigRejectsAggregateRemoteConcurrencyAboveGuardrail(t *testing.T) {
	setRequiredConfigEnv(t)
	t.Setenv("AGGREGATE_REMOTE_CONCURRENCY_LIMIT", "129")

	if _, err := LoadConfig(); err == nil {
		t.Fatal("LoadConfig() error = nil, want aggregate remote concurrency validation error")
	}
}

func TestLoadConfigDefaultsAllSupportedPushdownAggregatesAndTimeouts(t *testing.T) {
	setRequiredConfigEnv(t)

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	wantAgg := []string{"count", "count_distinct", "sum", "avg", "min", "max"}
	if len(cfg.AggregatePushdownAggregates) != len(wantAgg) {
		t.Fatalf("AggregatePushdownAggregates = %v, want %v", cfg.AggregatePushdownAggregates, wantAgg)
	}
	for i := range wantAgg {
		if cfg.AggregatePushdownAggregates[i] != wantAgg[i] {
			t.Fatalf("AggregatePushdownAggregates[%d] = %q, want %q", i, cfg.AggregatePushdownAggregates[i], wantAgg[i])
		}
	}
	if cfg.AggregateRemoteMaxWait.Milliseconds() != 50 {
		t.Fatalf("AggregateRemoteMaxWait = %v, want 50ms", cfg.AggregateRemoteMaxWait)
	}
	if cfg.AggregateSQLStatementTimeout.Milliseconds() != 500 {
		t.Fatalf("AggregateSQLStatementTimeout = %v, want 500ms", cfg.AggregateSQLStatementTimeout)
	}
}

func TestLoadConfigUsesAllWorkerTasksByDefault(t *testing.T) {
	setRequiredConfigEnv(t)

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}

	want := []string{"scheduled", "async", "workflow_dispatch", "screening_dispatch", "scoring_dispatch", "outbox"}
	if len(cfg.WorkerTasks) != len(want) {
		t.Fatalf("len(cfg.WorkerTasks) = %d, want %d", len(cfg.WorkerTasks), len(want))
	}
	for i := range want {
		if cfg.WorkerTasks[i] != want[i] {
			t.Fatalf("cfg.WorkerTasks[%d] = %q, want %q", i, cfg.WorkerTasks[i], want[i])
		}
	}
}

func TestLoadConfigRejectsUnsupportedWorkerTasks(t *testing.T) {
	setRequiredConfigEnv(t)
	t.Setenv("WORKER_TASKS", "scheduled,invalid")

	if _, err := LoadConfig(); err == nil {
		t.Fatal("LoadConfig() error = nil, want worker task validation error")
	}
}

func TestLoadConfigDeduplicatesWorkerTasks(t *testing.T) {
	setRequiredConfigEnv(t)
	t.Setenv("WORKER_TASKS", "scheduled,async,scheduled,outbox")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}

	want := []string{"scheduled", "async", "outbox"}
	if len(cfg.WorkerTasks) != len(want) {
		t.Fatalf("len(cfg.WorkerTasks) = %d, want %d", len(cfg.WorkerTasks), len(want))
	}
	for i := range want {
		if cfg.WorkerTasks[i] != want[i] {
			t.Fatalf("cfg.WorkerTasks[%d] = %q, want %q", i, cfg.WorkerTasks[i], want[i])
		}
	}
}

func TestLoadConfigRejectsNonPositiveExecutionRetrySettings(t *testing.T) {
	setRequiredConfigEnv(t)
	t.Setenv("SCHEDULED_EXECUTION_MAX_ATTEMPTS", "0")

	if _, err := LoadConfig(); err == nil {
		t.Fatal("LoadConfig() error = nil, want retry setting validation error")
	}
}

func TestLoadConfigRejectsNegativeLiveDecisionConcurrencyLimit(t *testing.T) {
	setRequiredConfigEnv(t)
	t.Setenv("LIVE_DECISION_CONCURRENCY_LIMIT", "-1")

	if _, err := LoadConfig(); err == nil {
		t.Fatal("LoadConfig() error = nil, want live decision concurrency validation error")
	}
}

func TestLoadConfigParsesWorkerTaskPriorities(t *testing.T) {
	setRequiredConfigEnv(t)
	t.Setenv("WORKER_TASKS", "scheduled,async,outbox")
	t.Setenv("WORKER_TASK_PRIORITIES", "outbox:5,scheduled:20,async:10")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if cfg.WorkerTaskPriorities["outbox"] != 5 {
		t.Fatalf("outbox priority = %d, want 5", cfg.WorkerTaskPriorities["outbox"])
	}
	if cfg.WorkerTaskPriorities["async"] != 10 {
		t.Fatalf("async priority = %d, want 10", cfg.WorkerTaskPriorities["async"])
	}
}

func TestLoadConfigAllowsDirectDBTenantReadModeWithoutIngestionURL(t *testing.T) {
	t.Setenv("SERVICE_AUTH_MODE", "token")
	t.Setenv("SERVICE_AUTH_TOKEN", "test-service-token")
	t.Setenv("DATABASE_URL", "postgres://example")
	t.Setenv("DATA_MODEL_SERVICE_URL", "http://localhost:8080")
	t.Setenv("TENANT_DATA_READ_MODE", "direct_db")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if cfg.TenantDataReadMode != "direct_db" {
		t.Fatalf("cfg.TenantDataReadMode = %q, want direct_db", cfg.TenantDataReadMode)
	}
}

func TestLoadConfigReadsGeoIPSettings(t *testing.T) {
	setRequiredConfigEnv(t)
	t.Setenv("GEOIP_MMDB_PATH", " /data/geoip/city.mmdb ")
	t.Setenv("GEOIP_LOCALE", "fr")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if cfg.GeoIPMMDBPath != "/data/geoip/city.mmdb" || cfg.GeoIPLocale != "fr" {
		t.Fatalf("GeoIP settings = (%q, %q)", cfg.GeoIPMMDBPath, cfg.GeoIPLocale)
	}
}

func TestLoadConfigRejectsUnsupportedTenantReadMode(t *testing.T) {
	setRequiredConfigEnv(t)
	t.Setenv("TENANT_DATA_READ_MODE", "something_else")

	if _, err := LoadConfig(); err == nil {
		t.Fatal("LoadConfig() error = nil, want tenant read mode validation error")
	}
}

func TestSortedWorkerTasksUsesPriorityOrder(t *testing.T) {
	got := SortedWorkerTasks([]string{"scheduled", "async", "outbox"}, map[string]int{
		"scheduled": 20,
		"async":     10,
		"outbox":    30,
	})

	want := []string{"async", "scheduled", "outbox"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestLoadConfigReadsPhaseOneRiskStateAndASNSettings(t *testing.T) {
	setRequiredConfigEnv(t)
	t.Setenv("GEOIP_ASN_MMDB_PATH", " /data/geoip/asn.mmdb ")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if cfg.GeoIPASNMMDBPath != "/data/geoip/asn.mmdb" {
		t.Fatalf("GeoIPASNMMDBPath = %q", cfg.GeoIPASNMMDBPath)
	}
	if cfg.RiskStatePruneInterval != 15*time.Minute || cfg.RiskStatePruneBatchSize != 1000 || cfg.RiskStatePruneMaxBatches != 50 || cfg.RiskStateExpiredRetention != 24*time.Hour || cfg.RiskStatePruneQueueName != "risk_state_prune" ||
		cfg.TrainingExclusionSequenceInterval != 10*time.Second || cfg.TrainingExclusionSequenceBatchSize != 1000 || cfg.TrainingExclusionSequenceMaxBatches != 50 || cfg.TrainingExclusionSequenceQueueName != "training_exclusion_sequence" {
		t.Fatalf("risk state prune defaults = %+v", cfg)
	}
	if cfg.TestRunRetention != 90*24*time.Hour || cfg.TestRunPruneInterval != time.Hour || cfg.TestRunPruneBatchSize != 500 || cfg.TestRunPruneMaxBatches != 200 {
		t.Fatalf("test run retention defaults = %v %v %d %d", cfg.TestRunRetention, cfg.TestRunPruneInterval, cfg.TestRunPruneBatchSize, cfg.TestRunPruneMaxBatches)
	}
	for key, value := range map[string]string{
		"TEST_RUN_RETENTION":                      "1h",
		"TEST_RUN_PRUNE_INTERVAL":                 "10s",
		"TEST_RUN_PRUNE_BATCH_SIZE":               "0",
		"TEST_RUN_PRUNE_MAX_BATCHES":              "5000",
		"RISK_STATE_PRUNE_INTERVAL":               "10s",
		"RISK_STATE_PRUNE_BATCH_SIZE":             "0",
		"RISK_STATE_PRUNE_MAX_BATCHES":            "100000",
		"RISK_STATE_EXPIRED_RETENTION":            "-1h",
		"RISK_STATE_PRUNE_QUEUE_NAME":             " ",
		"TRAINING_EXCLUSION_SEQUENCE_INTERVAL":    "500ms",
		"TRAINING_EXCLUSION_SEQUENCE_BATCH_SIZE":  "10001",
		"TRAINING_EXCLUSION_SEQUENCE_MAX_BATCHES": "0",
		"TRAINING_EXCLUSION_SEQUENCE_QUEUE_NAME":  " ",
	} {
		t.Run(key, func(t *testing.T) {
			setRequiredConfigEnv(t)
			t.Setenv(key, value)
			if _, err := LoadConfig(); err == nil {
				t.Fatalf("%s=%q accepted", key, value)
			}
		})
	}
}
