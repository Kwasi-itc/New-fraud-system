package service

import (
	"context"
	"errors"
	"fmt"
	"runtime"

	domainast "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/ast"
	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/domain/scenario"
	asteval "github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/runtime/ast_eval"
	"golang.org/x/sync/errgroup"
)

const defaultRuleEvaluationConcurrency = 8

type evaluatedRule struct {
	Rule       scenario.Rule
	Matched    bool
	Snoozed    bool
	Skipped    bool
	SkipReason string
	Evaluation *domainast.EvaluationNode
}

func evaluateRules(
	ctx context.Context,
	rules []scenario.Rule,
	runtimeCtx asteval.Runtime,
	activeSnoozeGroups map[string]struct{},
	concurrency int,
) ([]evaluatedRule, error) {
	if len(rules) == 0 {
		return nil, nil
	}

	results := make([]evaluatedRule, len(rules))
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(resolveRuleEvaluationConcurrency(concurrency, len(rules)))

	for i, rule := range rules {
		i := i
		rule := rule
		group.Go(func() error {
			result := evaluatedRule{Rule: rule}
			if rule.SnoozeGroupID != nil {
				if _, ok := activeSnoozeGroups[*rule.SnoozeGroupID]; ok {
					result.Snoozed = true
					results[i] = result
					return nil
				}
			}

			ruleCtx := asteval.WithRuleName(groupCtx, rule.Name)
			matched, evaluation, err := asteval.EvaluateFormulaWithEvidence(ruleCtx, rule.Formula, runtimeCtx)
			if err != nil {
				if shouldSuppressRuleCancellation(groupCtx, err) {
					return nil
				}
				var nullErr *asteval.NullOperandError
				if errors.As(err, &nullErr) {
					// A null formula skips the rule. The evaluated part of the
					// tree is kept so the null_reason evidence is persisted.
					result.Skipped = true
					result.SkipReason = nullErr.Error()
					result.Evaluation = evaluation
					results[i] = result
					return nil
				}
				return fmt.Errorf("evaluate rule %q: %w", rule.Name, err)
			}

			result.Matched = matched
			result.Evaluation = evaluation
			results[i] = result
			return nil
		})
	}

	if err := group.Wait(); err != nil {
		return nil, err
	}
	return results, nil
}

func shouldSuppressRuleCancellation(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	cause := context.Cause(ctx)
	if cause == nil {
		return false
	}
	if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return false
	}
	return true
}

func resolveRuleEvaluationConcurrency(configured, ruleCount int) int {
	if ruleCount <= 0 {
		return 1
	}
	if configured > 0 {
		if configured > ruleCount {
			return ruleCount
		}
		return configured
	}
	limit := defaultRuleEvaluationConcurrency
	if cpuCount := runtime.GOMAXPROCS(0); cpuCount > 0 && cpuCount < limit {
		limit = cpuCount
	}
	if limit > ruleCount {
		limit = ruleCount
	}
	if limit < 1 {
		return 1
	}
	return limit
}
