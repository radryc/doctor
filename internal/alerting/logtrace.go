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
	// RatioBase is the total selector for a ratio condition; matching/base.
	RatioBase string `json:"ratioBase,omitempty" yaml:"ratioBase,omitempty"`
	// Record writes the evaluated value as a derived metric instead of
	// creating an alert.
	Record string `json:"record,omitempty" yaml:"record,omitempty"`
}

// TraceRuleSpec is one trace-based alert rule.
type TraceRuleSpec struct {
	Query          string          `json:"query" yaml:"query"`
	Window         Duration        `json:"window,omitempty" yaml:"window,omitempty"`
	Condition      RecordCondition `json:"condition" yaml:"condition"`
	LabelAllowlist []string        `json:"labelAllowlist,omitempty" yaml:"labelAllowlist,omitempty"`
	// RatioBase is the total query for a ratio condition; matching/base.
	RatioBase string `json:"ratioBase,omitempty" yaml:"ratioBase,omitempty"`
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
	if s.Condition.Type == CondRatio && strings.TrimSpace(s.RatioBase) == "" {
		return fmt.Errorf("alerting: log ratio rule requires ratioBase")
	}
	if record := strings.TrimSpace(s.Record); record != "" && !validMetricName(record) {
		return fmt.Errorf("alerting: invalid recording metric name %q", record)
	}
	return validateRecordRule(s.Selector, s.Window, s.Condition, s.LabelAllowlist, "log")
}

func validMetricName(name string) bool {
	if name == "" {
		return false
	}
	for _, char := range name {
		switch {
		case char >= 'a' && char <= 'z', char >= 'A' && char <= 'Z', char >= '0' && char <= '9':
		case char == '_' || char == ':' || char == '.':
		default:
			return false
		}
	}
	return true
}

// Validate checks a trace rule.
func (s TraceRuleSpec) Validate() error {
	if s.Condition.Type == CondRatio && strings.TrimSpace(s.RatioBase) == "" {
		return fmt.Errorf("alerting: trace ratio rule requires ratioBase")
	}
	return validateRecordRule(s.Query, s.Window, s.Condition, s.LabelAllowlist, "trace")
}

const maxRecordLabels = 12

var reservedRecordLabels = map[string]struct{}{
	"trace_id": {}, "span_id": {}, "user_id": {}, "message": {}, "body": {},
}

func validateRecordLabels(labels []string, kind string) error {
	if len(labels) > maxRecordLabels {
		return fmt.Errorf("alerting: %s rule allows at most %d labels, got %d", kind, maxRecordLabels, len(labels))
	}
	seen := map[string]struct{}{}
	for _, label := range labels {
		name := strings.TrimSpace(label)
		if name == "" {
			return fmt.Errorf("alerting: %s rule has an empty label name", kind)
		}
		if strings.ContainsAny(name, " \t\n") {
			return fmt.Errorf("alerting: %s label %q must be a single token", kind, name)
		}
		if _, reserved := reservedRecordLabels[strings.ToLower(name)]; reserved {
			return fmt.Errorf("alerting: %s label %q is reserved and cannot be promoted", kind, name)
		}
		if _, ok := seen[name]; ok {
			return fmt.Errorf("alerting: %s label %q is duplicated", kind, name)
		}
		seen[name] = struct{}{}
	}
	return nil
}

func validateRecordRule(selector string, window Duration, cond RecordCondition, labels []string, kind string) error {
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
	case CondCount, CondRate, CondAbsent, CondRatio:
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
	return validateRecordLabels(labels, kind)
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
	if rule.Condition.Type == CondRatio {
		total, err := q.CountLogs(ctx, tenant, partition, rule.RatioBase, at.Add(-window), at)
		if err != nil {
			return false, 0, err
		}
		value = ratioValue(count, total)
	}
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
	if rule.Condition.Type == CondRatio {
		total, err := q.CountTraces(ctx, tenant, partition, rule.RatioBase, at.Add(-window), at)
		if err != nil {
			return false, 0, err
		}
		value = ratioValue(count, total)
	}
	return compareRecordCondition(rule.Condition, value), value, nil
}

func ratioValue(matching, total int64) float64 {
	if total <= 0 {
		return 0
	}
	return float64(matching) / float64(total)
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
