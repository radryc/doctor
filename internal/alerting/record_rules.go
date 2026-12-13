package alerting

import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/radryc/doctor/internal/segment"
)

// ErrNoData reports that the count backend has no data for the selector (as
// opposed to a zero count). Rules surface it as the no_data alert state.
var ErrNoData = errors.New("alerting: no data")

// MetricWriter persists derived samples from log recording rules.
type MetricWriter interface {
	WriteMetrics(ctx context.Context, records []segment.MetricPointRecord) error
}

// evaluateRecordRule evaluates a log/trace rule and applies the same alert
// lifecycle (For/KeepFiringFor) as a PromQL rule. v1 creates one alert per
// rule; per-label grouping is a later phase.
func (s *Service) evaluateRecordRule(ctx context.Context, group RuleGroup, rule AlertRule) RuleEvalResult {
	result := RuleEvalResult{Tenant: group.Tenant, Partition: group.Partition, Group: group.Name, Rule: rule.Alert}
	if s.CountQuerier == nil {
		result.Error = "count backend is not configured"
		return result
	}
	now := s.now()
	var (
		fire  bool
		value float64
		err   error
	)
	switch rule.KindOrDefault() {
	case KindLog:
		if rule.Log == nil {
			result.Error = "log spec is missing"
			return result
		}
		fire, value, err = EvaluateLogRule(ctx, s.CountQuerier, group.Tenant, group.Partition, *rule.Log, now)
	case KindTrace:
		if rule.Trace == nil {
			result.Error = "trace spec is missing"
			return result
		}
		fire, value, err = EvaluateTraceRule(ctx, s.CountQuerier, group.Tenant, group.Partition, *rule.Trace, now)
	default:
		result.Error = "unsupported record rule kind"
		return result
	}
	if err != nil {
		if errors.Is(err, ErrNoData) {
			return s.applyRecordNoData(ctx, group, rule, now)
		}
		result.Error = err.Error()
		return result
	}
	if rule.KindOrDefault() == KindLog && rule.Log != nil && strings.TrimSpace(rule.Log.Record) != "" {
		return s.writeRecordMetric(ctx, group, rule, value, now)
	}
	if !fire {
		s.resolveRuleAlerts(ctx, group, rule, now)
		return result
	}

	result.Samples = 1
	labels := make(map[string]string, len(rule.Labels)+7)
	for key, val := range rule.Labels {
		labels[key] = val
	}
	labels["alertname"] = rule.Alert
	labels["rule"] = rule.Alert
	labels["rule_group"] = group.Name
	labels["partition"] = group.Partition
	labels["source"] = "sentinel"
	severity := labels["severity"]
	if severity == "" {
		severity = "warning"
	}
	annotations := make(map[string]string, len(rule.Annotations)+1)
	for key, val := range rule.Annotations {
		annotations[key] = renderRecordTemplate(val, value, labels, group)
	}
	switch rule.KindOrDefault() {
	case KindLog:
		if _, ok := annotations["log_view"]; !ok {
			annotations["log_view"] = recordLogURL(group, rule)
		}
	case KindTrace:
		if _, ok := annotations["trace_view"]; !ok {
			annotations["trace_view"] = recordTraceURL(group, rule)
		}
	}

	status := StatusFiring
	startsAt := now
	if rule.For > 0 {
		existing, _ := s.Store.GetAlert(ctx, group.Tenant, group.Partition, Fingerprint("sentinel", group.Tenant, group.Partition, labels))
		if existing != nil && (existing.Status == StatusPending || existing.Status == StatusFiring) {
			startsAt = existing.StartsAt
			if now.Sub(startsAt) < time.Duration(rule.For) {
				status = StatusPending
			}
		} else {
			status = StatusPending
		}
	}
	lastSeen := now
	alert := Alert{
		Fingerprint: Fingerprint("sentinel", group.Tenant, group.Partition, labels),
		Source:      "sentinel",
		Tenant:      group.Tenant,
		Partition:   group.Partition,
		Status:      status,
		Severity:    severity,
		Labels:      labels,
		Annotations: annotations,
		StartsAt:    startsAt,
		Value:       strconv.FormatFloat(value, 'g', -1, 64),
		Delivery:    DeliverySentinel,
		Notify:      append([]string(nil), rule.Notify...),
		LastSeenAt:  &lastSeen,
	}
	alert.ID = alert.Fingerprint
	if _, err := s.Apply(ctx, alert); err != nil {
		result.Error = err.Error()
		return result
	}
	result.State = status
	return result
}

func (s *Service) writeRecordMetric(ctx context.Context, group RuleGroup, rule AlertRule, value float64, now time.Time) RuleEvalResult {
	result := RuleEvalResult{Tenant: group.Tenant, Partition: group.Partition, Group: group.Name, Rule: rule.Alert}
	if s.RecordWriter == nil {
		result.Error = "recording metric writer is not configured"
		return result
	}
	attributes := map[string]string{
		"rule": rule.Alert, "rule_group": group.Name, "partition": group.Partition, "source": "sentinel",
	}
	for key, val := range rule.Labels {
		attributes[key] = val
	}
	record := segment.MetricPointRecord{
		Tenant: group.Tenant, Partition: group.Partition,
		MetricName: rule.Log.Record, Type: "gauge", MetricType: "gauge",
		Timestamp: now, HasValue: true, Value: value, Attributes: attributes,
	}
	if err := s.RecordWriter.WriteMetrics(ctx, []segment.MetricPointRecord{record}); err != nil {
		result.Error = err.Error()
		return result
	}
	result.State = "recorded"
	result.Samples = 1
	return result
}

// applyRecordNoData records a no_data alert so operators can distinguish a
// broken collector from a healthy quiet rule.
func (s *Service) applyRecordNoData(ctx context.Context, group RuleGroup, rule AlertRule, now time.Time) RuleEvalResult {
	result := RuleEvalResult{Tenant: group.Tenant, Partition: group.Partition, Group: group.Name, Rule: rule.Alert}
	labels := make(map[string]string, len(rule.Labels)+6)
	for key, val := range rule.Labels {
		labels[key] = val
	}
	labels["alertname"] = rule.Alert
	labels["rule"] = rule.Alert
	labels["rule_group"] = group.Name
	labels["partition"] = group.Partition
	labels["source"] = "sentinel"
	labels["reason"] = "no_data"
	annotations := make(map[string]string, len(rule.Annotations)+2)
	for key, val := range rule.Annotations {
		annotations[key] = renderRecordTemplate(val, 0, labels, group)
	}
	annotations["reason"] = "No data for the rule selector"
	switch rule.KindOrDefault() {
	case KindLog:
		if rule.Log != nil {
			annotations["log_view"] = recordLogURL(group, rule)
		}
	case KindTrace:
		if rule.Trace != nil {
			annotations["trace_view"] = recordTraceURL(group, rule)
		}
	}
	alert := Alert{
		Fingerprint: Fingerprint("sentinel", group.Tenant, group.Partition, labels),
		Source:      "sentinel", Tenant: group.Tenant, Partition: group.Partition,
		Status: StatusNoData, Severity: "info", Labels: labels, Annotations: annotations,
		StartsAt: now, Delivery: DeliverySentinel,
		Notify:     append([]string(nil), rule.Notify...),
		LastSeenAt: &now,
	}
	alert.ID = alert.Fingerprint
	if _, err := s.Apply(ctx, alert); err != nil {
		result.Error = err.Error()
		return result
	}
	result.State = StatusNoData
	return result
}

// renderRecordTemplate expands the small annotation template set supported by
// log/trace rules: {{ $value }}, {{ $labels.KEY }}, and {{ $partition }}.
func renderRecordTemplate(template string, value float64, labels map[string]string, group RuleGroup) string {
	if !strings.Contains(template, "{{") {
		return template
	}
	out := strings.ReplaceAll(template, "{{ $value }}", strconv.FormatFloat(value, 'g', -1, 64))
	out = strings.ReplaceAll(out, "{{ $partition }}", group.Partition)
	for {
		start := strings.Index(out, "{{ $labels.")
		if start < 0 {
			break
		}
		end := strings.Index(out[start:], " }}")
		if end < 0 {
			break
		}
		token := out[start : start+end+3]
		key := strings.TrimSuffix(strings.TrimPrefix(token, "{{ $labels."), " }}")
		out = strings.ReplaceAll(out, token, labels[strings.TrimSpace(key)])
	}
	return out
}

func recordLogURL(group RuleGroup, rule AlertRule) string {
	selector := ""
	if rule.Log != nil {
		selector = rule.Log.Selector
	}
	query := url.Values{}
	query.Set("partition", group.Partition)
	if strings.TrimSpace(selector) != "" {
		query.Set("q", selector)
	}
	return "/logs?" + query.Encode()
}

func recordTraceURL(group RuleGroup, rule AlertRule) string {
	queryText := ""
	if rule.Trace != nil {
		queryText = rule.Trace.Query
	}
	query := url.Values{}
	query.Set("partition", group.Partition)
	if strings.TrimSpace(queryText) != "" {
		query.Set("q", queryText)
	}
	return "/traces?" + query.Encode()
}
