package alerting

import (
	"context"
	"strconv"
	"time"
)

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
		result.Error = err.Error()
		return result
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
	annotations := make(map[string]string, len(rule.Annotations))
	for key, val := range rule.Annotations {
		annotations[key] = val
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
