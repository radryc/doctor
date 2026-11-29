package alerting

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math"
	"sort"
	"strings"
	"time"

	doctorstore "github.com/radryc/doctor/internal/store"
)

// SLOService evaluates SLOs, generates suggestions, and coordinates persistence.
type SLOService struct {
	Store         *SLOStore
	Alerts        *Service
	Querier       Querier
	Logger        *log.Logger
	Now           func() time.Time
	DefaultTenant string
	AutoCreate    bool
	MaxAutoCreate int
	ShardIndex    int
	ShardCount    int

	lastAuto time.Time
}

func (s *SLOService) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *SLOService) logf(format string, args ...any) {
	if s != nil && s.Logger != nil {
		s.Logger.Printf("sentinel slo: "+format, args...)
	}
}

func (s *SLOService) tenantOrDefault(tenant string) string {
	tenant = strings.TrimSpace(tenant)
	if tenant != "" {
		return tenant
	}
	if s != nil && strings.TrimSpace(s.DefaultTenant) != "" {
		return strings.TrimSpace(s.DefaultTenant)
	}
	return "default"
}

// List returns SLO views with the latest status and chart expressions.
func (s *SLOService) List(ctx context.Context, tenant, partition string) ([]SLOView, error) {
	tenant = s.tenantOrDefault(tenant)
	slos, err := s.Store.List(ctx, tenant, partition)
	if err != nil {
		return nil, err
	}
	out := make([]SLOView, 0, len(slos))
	for _, slo := range slos {
		out = append(out, s.view(ctx, slo))
	}
	return out, nil
}

// Get returns one SLO view.
func (s *SLOService) Get(ctx context.Context, tenant, partition, id string) (*SLOView, error) {
	tenant = s.tenantOrDefault(tenant)
	slo, err := s.Store.Get(ctx, tenant, partition, id)
	if err != nil {
		return nil, err
	}
	view := s.view(ctx, *slo)
	return &view, nil
}

// Put validates and stores an SLO.
func (s *SLOService) Put(ctx context.Context, slo SLO) (*SLO, error) {
	slo.Tenant = s.tenantOrDefault(slo.Tenant)
	if slo.Discovery == nil || strings.TrimSpace(slo.Discovery.Source) == "" {
		slo.Discovery = &SLODiscovery{Source: SLOSourceUser}
	}
	return s.Store.Put(ctx, slo)
}

// Delete removes an SLO. Deleting an auto-created SLO also records a dismissal
// so discovery does not recreate it immediately.
func (s *SLOService) Delete(ctx context.Context, tenant, partition, id string) error {
	tenant = s.tenantOrDefault(tenant)
	if slo, err := s.Store.Get(ctx, tenant, partition, id); err == nil && slo.Discovery != nil &&
		slo.Discovery.Source == SLOSourceAuto && strings.TrimSpace(slo.Discovery.Key) != "" {
		_ = s.Store.DismissSuggestion(ctx, tenant, partition, slo.Discovery.Key)
	}
	return s.Store.Delete(ctx, tenant, partition, id)
}

func (s *SLOService) view(ctx context.Context, slo SLO) SLOView {
	view := SLOView{SLO: slo, Expressions: s.expressions(slo)}
	if status, err := s.Store.GetStatus(ctx, slo.Tenant, slo.Partition, slo.ID); err == nil {
		view.Status = status
	}
	return view
}

func (s *SLOService) expressions(slo SLO) map[string]string {
	out := map[string]string{}
	if good, valid, err := CompileSLI(slo, time.Duration(slo.Window)); err == nil {
		out["sli"] = SLOExpression(good, valid)
	}
	if slo.Burn.Fast != nil {
		if good, valid, err := CompileSLI(slo, time.Duration(slo.Burn.Fast.Window)); err == nil {
			out["fast_burn"] = BurnExpression(good, valid, slo.Objective, slo.Burn.Fast.Threshold)
		}
	}
	if slo.Burn.Slow != nil {
		if good, valid, err := CompileSLI(slo, time.Duration(slo.Burn.Slow.Window)); err == nil {
			out["slow_burn"] = BurnExpression(good, valid, slo.Objective, slo.Burn.Slow.Threshold)
		}
	}
	return out
}

// Series evaluates one SLO in step-sized buckets over [from, to]. Unlike the
// rolling SLOExpression used for status, each point covers one bucket, which is
// what the detail charts need to show the day or hour that failed.
func (s *SLOService) Series(ctx context.Context, tenant, partition, id string, from, to time.Time, step time.Duration) (*SLOSeries, error) {
	tenant = s.tenantOrDefault(tenant)
	slo, err := s.Store.Get(ctx, tenant, partition, id)
	if err != nil {
		return nil, err
	}
	if s.Querier == nil {
		return nil, fmt.Errorf("alerting: query backend is not configured")
	}
	rq, ok := s.Querier.(RangeQuerier)
	if !ok {
		return nil, fmt.Errorf("alerting: query backend does not support range queries")
	}
	if step <= 0 {
		step = time.Hour
	}
	if !to.After(from) {
		return nil, fmt.Errorf("alerting: slo range end must be after start")
	}
	goodExpr, validExpr, err := CompileSLI(*slo, step)
	if err != nil {
		return nil, err
	}
	goodData, _, err := rq.PromRange(ctx, goodExpr, from, to, step)
	if err != nil {
		return nil, err
	}
	validData, _, err := rq.PromRange(ctx, validExpr, from, to, step)
	if err != nil {
		return nil, err
	}
	goodByTS := rangeValueSeries(goodData)
	validByTS := rangeValueSeries(validData)
	timestamps := make([]float64, 0, len(validByTS)+len(goodByTS))
	seen := map[float64]struct{}{}
	for ts := range goodByTS {
		if _, ok := seen[ts]; !ok {
			seen[ts] = struct{}{}
			timestamps = append(timestamps, ts)
		}
	}
	for ts := range validByTS {
		if _, ok := seen[ts]; !ok {
			seen[ts] = struct{}{}
			timestamps = append(timestamps, ts)
		}
	}
	sort.Float64s(timestamps)
	budget := (100 - slo.Objective) / 100
	points := make([]SLOSeriesPoint, 0, len(timestamps))
	for _, ts := range timestamps {
		valid := validByTS[ts]
		good := goodByTS[ts]
		if good > valid {
			good = valid
		}
		if good < 0 {
			good = 0
		}
		bad := valid - good
		if bad < 0 {
			bad = 0
		}
		point := SLOSeriesPoint{
			T:     time.UnixMilli(int64(math.Round(ts * 1000))).UTC(),
			Good:  good,
			Valid: valid,
			Bad:   bad,
		}
		if valid > 0 {
			ratio := good / valid
			point.SLI = &ratio
			if budget > 0 {
				point.Burn = (bad / valid) / budget
			}
		}
		points = append(points, point)
	}
	return &SLOSeries{
		Tenant:    tenant,
		Partition: slo.Partition,
		ID:        slo.ID,
		Objective: slo.Objective,
		Window:    time.Duration(slo.Window).String(),
		From:      from.UTC(),
		To:        to.UTC(),
		Step:      step.String(),
		Points:    points,
	}, nil
}

// rangeValueSeries flattens a Prometheus range result into timestamp->value,
// summing across series (the SLO expressions are already aggregated, but an
// "or" fallback can produce more than one).
func rangeValueSeries(data map[string]any) map[float64]float64 {
	out := map[float64]float64{}
	result, _ := data["result"].([]any)
	for _, item := range result {
		mapItem, _ := item.(map[string]any)
		values, _ := mapItem["values"].([]any)
		for _, raw := range values {
			pair, _ := raw.([]any)
			if len(pair) != 2 {
				continue
			}
			ts, err := numericValue(pair[0])
			if err != nil {
				continue
			}
			value, err := numericValue(pair[1])
			if err != nil {
				continue
			}
			out[ts] += value
		}
	}
	return out
}

// EvaluateAll evaluates every enabled SLO assigned to this shard.
func (s *SLOService) EvaluateAll(ctx context.Context) {
	s.ReconcileAuto(ctx)
	slos, err := s.Store.List(ctx, "", "")
	if err != nil {
		s.logf("list: %v", err)
		return
	}
	for _, slo := range slos {
		if s.ShardCount > 1 && ShardFor(slo.Tenant, slo.Partition, slo.ID, s.ShardCount) != s.ShardIndex {
			continue
		}
		if _, err := s.Evaluate(ctx, slo); err != nil {
			s.logf("evaluate %s/%s/%s: %v", slo.Tenant, slo.Partition, slo.ID, err)
		}
	}
}

// Evaluate computes one SLO's status and applies its burn-rate alerts.
func (s *SLOService) Evaluate(ctx context.Context, slo SLO) (*SLOStatus, error) {
	now := s.now()
	status := SLOStatus{
		ID:        slo.ID,
		Tenant:    slo.Tenant,
		Partition: slo.Partition,
		Objective: slo.Objective,
		State:     SLOStateHealthy,
	}
	if !slo.IsEnabled() {
		status.State = SLOStatePaused
		status.EvaluatedAt = now
		_ = s.Store.PutStatus(ctx, status)
		return &status, nil
	}
	if s.Querier == nil {
		status.State = SLOStateError
		status.Error = "query backend is not configured"
		status.EvaluatedAt = now
		_ = s.Store.PutStatus(ctx, status)
		return &status, errors.New(status.Error)
	}

	sli, ok, partial, err := s.evaluateWindow(ctx, slo, time.Duration(slo.Window), now)
	if err != nil {
		status.State = SLOStateError
		status.Error = err.Error()
		status.EvaluatedAt = now
		_ = s.Store.PutStatus(ctx, status)
		return &status, err
	}
	status.Partial = partial
	if !ok {
		status.State = SLOStateNoData
		status.EvaluatedAt = now
		_ = s.Store.PutStatus(ctx, status)
		return &status, nil
	}
	status.SLI = sli
	status.BudgetRemaining = SLOBudgetRemaining(sli, slo.Objective)

	if slo.Burn.Fast != nil {
		status.FastThreshold = slo.Burn.Fast.Threshold
		if fast, found, _, ferr := s.evaluateWindow(ctx, slo, time.Duration(slo.Burn.Fast.Window), now); ferr == nil && found {
			status.BurnFast = SLOBurnRate(fast, slo.Objective)
		}
	}
	if slo.Burn.Slow != nil {
		status.SlowThreshold = slo.Burn.Slow.Threshold
		if slow, found, _, serr := s.evaluateWindow(ctx, slo, time.Duration(slo.Burn.Slow.Window), now); serr == nil && found {
			status.BurnSlow = SLOBurnRate(slow, slo.Objective)
		}
	}
	status.State = SLOState(status)
	status.EvaluatedAt = now

	if s.Alerts != nil {
		group := s.ruleGroup(slo)
		for _, result := range s.Alerts.EvaluateRuleGroup(ctx, group) {
			if result.Error != "" {
				status.Partial = true
				s.logf("rule %s/%s/%s: %s", slo.Partition, slo.ID, result.Rule, result.Error)
			}
		}
	}
	if err := s.Store.PutStatus(ctx, status); err != nil {
		s.logf("status %s/%s/%s: %v", slo.Tenant, slo.Partition, slo.ID, err)
	}
	return &status, nil
}

func (s *SLOService) evaluateWindow(ctx context.Context, slo SLO, window time.Duration, now time.Time) (float64, bool, bool, error) {
	good, valid, err := CompileSLI(slo, window)
	if err != nil {
		return 0, false, false, err
	}
	data, partial, err := s.Querier.PromInstant(ctx, SLOExpression(good, valid), now)
	if err != nil {
		return 0, false, partial, err
	}
	items := prometheusResultSlice(data)
	if len(items) == 0 {
		return 0, false, partial, nil
	}
	item, ok := items[0].(map[string]any)
	if !ok {
		return 0, false, partial, fmt.Errorf("alerting: malformed slo sample")
	}
	value, _, err := promSampleValue(item)
	if err != nil {
		return 0, false, partial, err
	}
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, false, partial, nil
	}
	return value, true, partial, nil
}

func (s *SLOService) ruleGroup(slo SLO) RuleGroup {
	group := RuleGroup{
		Name:      "slo-" + slo.ID,
		Tenant:    slo.Tenant,
		Partition: slo.Partition,
		Interval:  Duration(time.Minute),
	}
	add := func(alert string, window *BurnWindow) {
		if window == nil {
			return
		}
		good, valid, err := CompileSLI(slo, time.Duration(window.Window))
		if err != nil {
			return
		}
		labels := map[string]string{
			"severity":    window.Severity,
			"slo_id":      slo.ID,
			"slo_name":    slo.Name,
			"slo_window":  formatDuration(time.Duration(slo.Window)),
			"burn_window": formatDuration(time.Duration(window.Window)),
			"service":     firstNonEmpty(slo.SLI.Service, slo.Service),
		}
		for key, value := range slo.Labels {
			if _, exists := labels[key]; !exists {
				labels[key] = value
			}
		}
		annotations := map[string]string{
			"summary": fmt.Sprintf("%s is burning %s budget faster than %.1fx", slo.Name, formatDuration(time.Duration(window.Window)), window.Threshold),
			"slo_id":  slo.ID,
			"slo_sli": slo.SLI.Kind,
		}
		if slo.RunbookURL != "" {
			annotations["runbook_url"] = slo.RunbookURL
		}
		group.Rules = append(group.Rules, AlertRule{
			Alert:         alert,
			Expr:          BurnExpression(good, valid, slo.Objective, window.Threshold),
			For:           window.For,
			KeepFiringFor: window.KeepFiringFor,
			Labels:        labels,
			Annotations:   annotations,
			Notify:        append([]string(nil), slo.Notify...),
		})
	}
	add("SLOFastBurn", slo.Burn.Fast)
	add("SLOSlowBurn", slo.Burn.Slow)
	return group
}

// Suggestions discovers probe and RED metric candidates for a partition.
func (s *SLOService) Suggestions(ctx context.Context, tenant, partition string) ([]SLOSuggestion, error) {
	tenant = s.tenantOrDefault(tenant)
	if s.Querier == nil {
		return nil, fmt.Errorf("alerting: query backend is not configured")
	}
	now := s.now()
	probeExpr := `count by (guardian_partition, service, guardian_probe_mode) (guardian_probe_info)`
	if partition != "" {
		probeExpr = fmt.Sprintf(`count by (service, guardian_probe_mode) (guardian_probe_info{guardian_partition=%q})`, partition)
	}
	probes, _, err := s.Querier.PromInstant(ctx, probeExpr, now)
	if err != nil {
		return nil, err
	}
	type candidate struct {
		partition string
		service   string
		mode      string
		count     int
		hasProbe  bool
	}
	byService := map[string]*candidate{}
	redServices := map[string]bool{}
	for _, item := range prometheusResultSlice(probes) {
		mapItem, _ := item.(map[string]any)
		labels, _ := mapItem["metric"].(map[string]any)
		value, _, _ := promSampleValue(mapItem)
		p := strings.TrimSpace(labelString(labels, "guardian_partition"))
		if p == "" {
			p = partition
		}
		service := strings.TrimSpace(labelString(labels, "service"))
		if service == "" {
			continue
		}
		mode := strings.TrimSpace(labelString(labels, "guardian_probe_mode"))
		key := p + "|" + service
		c := byService[key]
		if c == nil {
			c = &candidate{partition: p, service: service}
			byService[key] = c
		}
		c.hasProbe = true
		if mode == "explicit" || c.mode == "" {
			c.mode = mode
		}
		c.count += int(value)
	}

	redImmediate, _, _ := s.Querier.PromInstant(ctx, redSuggestionExpr("http_server_request_duration_count", partition), now)
	redBuckets, _, _ := s.Querier.PromInstant(ctx, redSuggestionExpr("http_server_request_duration_bucket", partition), now)
	for _, data := range []map[string]any{redImmediate, redBuckets} {
		for _, item := range prometheusResultSlice(data) {
			mapItem, _ := item.(map[string]any)
			labels, _ := mapItem["metric"].(map[string]any)
			p := strings.TrimSpace(labelString(labels, "guardian_partition"))
			if p == "" {
				p = partition
			}
			service := strings.TrimSpace(labelString(labels, "service"))
			if service == "" {
				continue
			}
			key := p + "|" + service
			redServices[key] = true
			if _, ok := byService[key]; !ok {
				byService[key] = &candidate{partition: p, service: service}
			}
		}
	}

	existing := map[string]bool{}
	if slos, err := s.Store.List(ctx, tenant, partition); err == nil {
		for _, slo := range slos {
			if slo.Discovery != nil && strings.TrimSpace(slo.Discovery.Key) != "" {
				existing[slo.Discovery.Key] = true
			}
		}
	}
	out := make([]SLOSuggestion, 0, len(byService))
	for _, c := range byService {
		if c.partition == "" {
			continue
		}
		probeKey := "probe:" + c.service
		if c.hasProbe && !existing[probeKey] && !s.Store.IsDismissed(ctx, tenant, c.partition, probeKey) {
			auto := c.mode == "explicit"
			out = append(out, s.probeSuggestion(c.partition, c.service, c.mode, c.count, auto))
		}
		if !redServices[c.partition+"|"+c.service] {
			continue
		}
		errorKey := "http-errors:" + c.service
		if !existing[errorKey] && !s.Store.IsDismissed(ctx, tenant, c.partition, errorKey) {
			out = append(out, s.httpSuggestion(c.partition, c.service, SLIKindHTTPErrors))
		}
		latencyKey := "http-latency:" + c.service
		if !existing[latencyKey] && !s.Store.IsDismissed(ctx, tenant, c.partition, latencyKey) {
			out = append(out, s.httpSuggestion(c.partition, c.service, SLIKindHTTPLatency))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Partition != out[j].Partition {
			return out[i].Partition < out[j].Partition
		}
		if out[i].Service != out[j].Service {
			return out[i].Service < out[j].Service
		}
		return out[i].Kind < out[j].Kind
	})
	return out, nil
}

func (s *SLOService) probeSuggestion(partition, service, mode string, count int, auto bool) SLOSuggestion {
	key := "probe:" + service
	name := service + " availability"
	slo := SLO{
		Tenant:    s.tenantOrDefault(""),
		Partition: partition,
		Name:      name,
		Service:   service,
		Objective: defaultSLOObjective,
		Window:    Duration(defaultSLOWindow),
		SLI:       SLISpec{Kind: SLIKindProbeAvailability, Service: service},
		Enabled:   boolPtr(true),
		Discovery: &SLODiscovery{Source: SLOSourceAuto, Key: key},
	}
	if auto {
		slo.ID = autoSLOID(partition, key)
	}
	reason := fmt.Sprintf("%d %s probe(s) report for %s", count, mode, service)
	if mode == "explicit" {
		reason = fmt.Sprintf("%d explicit probe(s) report for %s", count, service)
	}
	return SLOSuggestion{
		Key:        key,
		Kind:       SLIKindProbeAvailability,
		Partition:  partition,
		Service:    service,
		ProbeMode:  mode,
		ProbeCount: count,
		Reason:     reason,
		AutoCreate: auto,
		SLO:        slo,
	}
}

func (s *SLOService) httpSuggestion(partition, service, kind string) SLOSuggestion {
	key := "http-errors:" + service
	name := service + " error ratio"
	if kind == SLIKindHTTPLatency {
		key = "http-latency:" + service
		name = service + " latency"
	}
	slo := SLO{
		Tenant:    s.tenantOrDefault(""),
		Partition: partition,
		Name:      name,
		Service:   service,
		Objective: defaultSLOObjective,
		Window:    Duration(defaultSLOWindow),
		SLI:       SLISpec{Kind: kind, Service: service},
		Enabled:   boolPtr(true),
		Discovery: &SLODiscovery{Source: SLOSourceUser, Key: key},
	}
	if kind == SLIKindHTTPLatency {
		slo.SLI.Threshold = "500ms"
	}
	return SLOSuggestion{
		Key:       key,
		Kind:      kind,
		Partition: partition,
		Service:   service,
		Reason:    fmt.Sprintf("HTTP telemetry exists for %s", service),
		SLO:       slo,
	}
}

// ReconcileAuto creates SLOs for explicit probes that do not have one yet.
func (s *SLOService) ReconcileAuto(ctx context.Context) {
	if !s.AutoCreate || s.Querier == nil {
		return
	}
	now := s.now()
	if !s.lastAuto.IsZero() && now.Sub(s.lastAuto) < 5*time.Minute {
		return
	}
	s.lastAuto = now
	if s.MaxAutoCreate <= 0 {
		s.MaxAutoCreate = 100
	}
	suggestions, err := s.Suggestions(ctx, "", "")
	if err != nil {
		s.logf("auto discovery: %v", err)
		return
	}
	created := 0
	for _, suggestion := range suggestions {
		if !suggestion.AutoCreate || created >= s.MaxAutoCreate {
			continue
		}
		slo := suggestion.SLO
		slo.ID = autoSLOID(slo.Partition, suggestion.Key)
		if _, err := s.Store.Get(ctx, slo.Tenant, slo.Partition, slo.ID); err == nil {
			continue
		}
		if _, err := s.Store.Put(ctx, slo); err != nil {
			if !errors.Is(err, doctorstore.ErrConflict) {
				s.logf("auto create %s/%s: %v", slo.Partition, slo.ID, err)
			}
			continue
		}
		created++
		s.logf("auto-created SLO %s/%s", slo.Partition, slo.ID)
	}
}

func redSuggestionExpr(metric, partition string) string {
	selector := metric
	if partition != "" {
		selector = fmt.Sprintf(`%s{guardian_partition=%q}`, metric, partition)
	}
	return fmt.Sprintf("count by (guardian_partition, service) (%s)", selector)
}

func labelString(labels map[string]any, name string) string {
	value, _ := labels[name].(string)
	return value
}

func autoSLOID(partition, key string) string {
	sum := sha256.Sum256([]byte(partition + "|" + key))
	return "auto-" + hex.EncodeToString(sum[:8])
}

func boolPtr(value bool) *bool { return &value }
