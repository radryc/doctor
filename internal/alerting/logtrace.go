package alerting

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// RuleKind identifies the evaluator for an alert rule.
type RuleKind string

const (
	KindPromQL RuleKind = "promql"
	KindGuided RuleKind = "guided"
	KindLog    RuleKind = "log"
	KindTrace  RuleKind = "trace"
)

// ConditionType is the log/trace condition discriminator.
type ConditionType string

const (
	// CondCount fires on the number of matching records.
	CondCount ConditionType = "count"
	// CondRate fires on records per second.
	CondRate ConditionType = "rate"
	// CondAbsent fires when no records match.
	CondAbsent ConditionType = "absent"
	// CondRatio is reserved for phase 2/3 and rejected in v1.
	CondRatio ConditionType = "ratio"
)

// RecordCondition is a log/trace condition.
type RecordCondition struct {
	Type      ConditionType `json:"type" yaml:"type"`
	Operator  string        `json:"operator" yaml:"operator"`
	Threshold float64       `json:"threshold" yaml:"threshold"`
}

var recordOperators = map[string]string{
	"gt": ">", ">": ">",
	"gte": ">=", ">=": ">=",
	"lt": "<", "<": "<",
	"lte": "<=", "<=": "<=",
	"eq": "==", "==": "==",
	"neq": "!=", "!=": "!=",
}

// LogRuleSpec is one log-based alert rule.
type LogRuleSpec struct {
	Selector       string          `json:"selector" yaml:"selector"`
	Window         Duration        `json:"window,omitempty" yaml:"window,omitempty"`
	Condition      RecordCondition `json:"condition" yaml:"condition"`
	LabelAllowlist []string        `json:"labelAllowlist,omitempty" yaml:"labelAllowlist,omitempty"`
}

// TraceRuleSpec is one trace-based alert rule.
type TraceRuleSpec struct {
	Query          string          `json:"query" yaml:"query"`
	Window         Duration        `json:"window,omitempty" yaml:"window,omitempty"`
	Condition      RecordCondition `json:"condition" yaml:"condition"`
	LabelAllowlist []string        `json:"labelAllowlist,omitempty" yaml:"labelAllowlist,omitempty"`
}

// WindowOrDefault returns the look-back window (default 5m).
func (s LogRuleSpec) WindowOrDefault() time.Duration {
	if s.Window > 0 {
		return time.Duration(s.Window)
	}
	return 5 * time.Minute
}

// WindowOrDefault returns the look-back window (default 5m).
func (s TraceRuleSpec) WindowOrDefault() time.Duration {
	if s.Window > 0 {
		return time.Duration(s.Window)
	}
	return 5 * time.Minute
}

// Validate checks a log rule. v1 supports count/rate/absent; ratio is rejected.
func (s LogRuleSpec) Validate() error {
	return validateRecordRule(s.Selector, s.Window, s.Condition, "log")
}

// Validate checks a trace rule.
func (s TraceRuleSpec) Validate() error {
	return validateRecordRule(s.Query, s.Window, s.Condition, "trace")
}

func validateRecordRule(selector string, window Duration, cond RecordCondition, kind string) error {
	if strings.TrimSpace(selector) == "" {
		return fmt.Errorf("alerting: %s rule requires a selector", kind)
	}
	if window < 0 {
		return fmt.Errorf("alerting: %s rule window must not be negative", kind)
	}
	if window > 0 && time.Duration(window) < 10*time.Second {
		return fmt.Errorf("alerting: %s rule window must be at least 10s", kind)
	}
	if window > 0 && time.Duration(window) > 24*time.Hour {
		return fmt.Errorf("alerting: %s rule window must be at most 24h", kind)
	}
	switch cond.Type {
	case CondCount, CondRate, CondAbsent:
	case CondRatio:
		return fmt.Errorf("alerting: %s ratio condition is phase 2/3, not v1", kind)
	default:
		return fmt.Errorf("alerting: unsupported %s condition type %q (count|rate|absent)", kind, cond.Type)
	}
	if cond.Type != CondAbsent {
		if _, ok := recordOperators[strings.TrimSpace(cond.Operator)]; !ok {
			return fmt.Errorf("alerting: unsupported %s operator %q", kind, cond.Operator)
		}
		if cond.Threshold < 0 {
			return fmt.Errorf("alerting: %s threshold must not be negative", kind)
		}
	}
	return nil
}

// CountQuerier counts matching log or trace records in a window.
type CountQuerier interface {
	CountLogs(ctx context.Context, tenant, partition, selector string, from, to time.Time) (int64, error)
	CountTraces(ctx context.Context, tenant, partition, query string, from, to time.Time) (int64, error)
}

// EvaluateLogRule counts matching logs and reports whether the rule fires.
func EvaluateLogRule(ctx context.Context, q CountQuerier, tenant, partition string, rule LogRuleSpec, at time.Time) (bool, float64, error) {
	if err := rule.Validate(); err != nil {
		return false, 0, err
	}
	window := rule.WindowOrDefault()
	count, err := q.CountLogs(ctx, tenant, partition, rule.Selector, at.Add(-window), at)
	if err != nil {
		return false, 0, err
	}
	value := recordValue(rule.Condition, count, window)
	return compareRecordCondition(rule.Condition, value), value, nil
}

// EvaluateTraceRule counts matching traces and reports whether the rule fires.
func EvaluateTraceRule(ctx context.Context, q CountQuerier, tenant, partition string, rule TraceRuleSpec, at time.Time) (bool, float64, error) {
	if err := rule.Validate(); err != nil {
		return false, 0, err
	}
	window := rule.WindowOrDefault()
	count, err := q.CountTraces(ctx, tenant, partition, rule.Query, at.Add(-window), at)
	if err != nil {
		return false, 0, err
	}
	value := recordValue(rule.Condition, count, window)
	return compareRecordCondition(rule.Condition, value), value, nil
}

func recordValue(cond RecordCondition, count int64, window time.Duration) float64 {
	if cond.Type == CondRate {
		if window <= 0 {
			return 0
		}
		return float64(count) / window.Seconds()
	}
	return float64(count)
}

func compareRecordCondition(cond RecordCondition, value float64) bool {
	if cond.Type == CondAbsent {
		return value == 0
	}
	op, ok := recordOperators[strings.TrimSpace(cond.Operator)]
	if !ok {
		return false
	}
	switch op {
	case ">":
		return value > cond.Threshold
	case ">=":
		return value >= cond.Threshold
	case "<":
		return value < cond.Threshold
	case "<=":
		return value <= cond.Threshold
	case "==":
		return value == cond.Threshold
	case "!=":
		return value != cond.Threshold
	}
	return false
}
