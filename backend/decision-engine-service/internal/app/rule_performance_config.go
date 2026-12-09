package app

import (
	"fmt"
	"strings"
	"time"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ruleperf"
)

// RulePerformanceConfig configures the rule performance rollup job (README
// "Rule performance"). Every setting is a RULE_PERFORMANCE_* variable.
type RulePerformanceConfig struct {
	Interval          time.Duration
	Lag               time.Duration
	BackfillDays      int
	MaxFoldsPerTenant int
	RetentionDays     int
	PruneBatch        int
	QueueName         string
}

func loadRulePerformanceConfig() (RulePerformanceConfig, error) {
	var cfg RulePerformanceConfig
	var err error
	if cfg.Interval, err = getEnvDuration("RULE_PERFORMANCE_ROLLUP_INTERVAL", time.Minute); err != nil {
		return cfg, err
	}
	if cfg.Lag, err = getEnvDuration("RULE_PERFORMANCE_ROLLUP_LAG", 10*time.Minute); err != nil {
		return cfg, err
	}
	if cfg.BackfillDays, err = getEnvInt("RULE_PERFORMANCE_BACKFILL_DAYS", ruleperf.MaxWindowDays); err != nil {
		return cfg, err
	}
	if cfg.MaxFoldsPerTenant, err = getEnvInt("RULE_PERFORMANCE_MAX_FOLDS_PER_TENANT", 200); err != nil {
		return cfg, err
	}
	if cfg.RetentionDays, err = getEnvInt("RULE_PERFORMANCE_RETENTION_DAYS", 100); err != nil {
		return cfg, err
	}
	if cfg.PruneBatch, err = getEnvInt("RULE_PERFORMANCE_PRUNE_BATCH", 5000); err != nil {
		return cfg, err
	}
	cfg.QueueName = getEnv("RULE_PERFORMANCE_QUEUE_NAME", "rule_performance_rollup")
	switch {
	case cfg.Interval < 10*time.Second || cfg.Interval > time.Hour:
		return cfg, fmt.Errorf("RULE_PERFORMANCE_ROLLUP_INTERVAL must be between 10s and 1h")
	case cfg.Lag < time.Minute || cfg.Lag > time.Hour:
		return cfg, fmt.Errorf("RULE_PERFORMANCE_ROLLUP_LAG must be between 1m and 1h")
	case cfg.BackfillDays < 0 || cfg.BackfillDays > ruleperf.MaxWindowDays:
		return cfg, fmt.Errorf("RULE_PERFORMANCE_BACKFILL_DAYS must be between 0 and %d", ruleperf.MaxWindowDays)
	case cfg.MaxFoldsPerTenant < 1 || cfg.MaxFoldsPerTenant > 5000:
		return cfg, fmt.Errorf("RULE_PERFORMANCE_MAX_FOLDS_PER_TENANT must be between 1 and 5000")
	case cfg.RetentionDays < ruleperf.MaxWindowDays || cfg.RetentionDays > 400:
		return cfg, fmt.Errorf("RULE_PERFORMANCE_RETENTION_DAYS must be between %d and 400", ruleperf.MaxWindowDays)
	case cfg.PruneBatch < 1 || cfg.PruneBatch > 100000:
		return cfg, fmt.Errorf("RULE_PERFORMANCE_PRUNE_BATCH must be between 1 and 100000")
	case strings.TrimSpace(cfg.QueueName) == "":
		return cfg, fmt.Errorf("RULE_PERFORMANCE_QUEUE_NAME must not be empty")
	}
	return cfg, nil
}
