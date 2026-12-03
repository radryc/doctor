package proxy

import (
	"context"
	"errors"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/access"
	"github.com/radryc/doctor/internal/segment"
)

type refreshedRegistry struct {
	backends []Backend
	at       time.Time
}

func (r *refreshedRegistry) Snapshot() []Backend    { return r.backends }
func (r *refreshedRegistry) LastRefresh() time.Time { return r.at }
func (r *refreshedRegistry) set(b []Backend)        { r.backends = b }

func fakeMetrics(name string) *fakeMetricsUpstream {
	return &fakeMetricsUpstream{name: name, instant: emptyVector(), rangeData: emptyVector()}
}

func newCoreRouter(t *testing.T, backends []Backend, upstreams []Upstreams, cfg RouterConfig) *Router {
	t.Helper()
	router := NewRouter(cfg, nil)
	for i, backend := range backends {
		if err := router.Register(backend, upstreams[i]); err != nil {
			t.Fatalf("register %s: %v", backend.Name, err)
		}
	}
	return router
}

func TestQueryErrorAndUnsupported(t *testing.T) {
	inner := errors.New("bad query")
	queryErr := &QueryError{Err: inner, Parse: true}
	if !errors.Is(queryErr, inner) {
		t.Fatal("Unwrap did not expose the inner error")
	}
	if queryErr.Error() != "bad query" {
		t.Fatalf("Error = %q", queryErr.Error())
	}
	if !IsParseError(queryErr) || IsParseError(inner) {
		t.Fatal("IsParseError misclassified")
	}
	if err := unsupported("x %d", 1); !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "x 1") {
		t.Fatalf("unsupported = %v", err)
	}
}

func TestRouterNilSetters(t *testing.T) {
	var router *Router
	router.SetLocalPolicyScoped(true)
	router.SetTracePolicyScoped(true)
	router.ReportBackendHealth("", nil)
	if router != nil {
		t.Fatal("unreachable")
	}
}

func TestRegisterRejectsInvalidBackend(t *testing.T) {
	router := NewRouter(RouterConfig{}, nil)
	if err := router.Register(Backend{Name: "Bad Name"}, Upstreams{}); err == nil {
		t.Fatal("expected an invalid backend error")
	}
}

func TestSummarizeAndEndpointPages(t *testing.T) {
	heartbeat := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	backends := []Backend{
		{Name: "a-prom", Kind: KindPrometheus, BaseURL: "http://a", Signals: []Signal{SignalMetrics}, Status: "error", Region: "us-east-1", Account: "1", Cluster: "c1", Version: "v1", LastHeartbeat: heartbeat},
		{Name: "b-prom", Kind: KindPrometheus, BaseURL: "http://b", Signals: []Signal{SignalMetrics}, Status: "active", Region: "eu", Account: "2", Cluster: "c2", Version: "v2"},
		{Name: "monofs", Kind: KindMonoFS, Origin: "local", Signals: []Signal{SignalMetrics, SignalLogs, SignalTraces}},
	}
	upstreams := []Upstreams{
		{Metrics: fakeMetrics("a-prom")},
		{Metrics: fakeMetrics("b-prom")},
		{Metrics: fakeMetrics("monofs")},
	}
	router := newCoreRouter(t, backends, upstreams, RouterConfig{})

	summary := router.SummarizeEndpoints()
	if summary.Total != 3 || summary.ByKind[KindPrometheus] != 2 || summary.ByCluster["c1"] != 1 || summary.ByVersion["v2"] != 1 {
		t.Fatalf("summary = %#v", summary)
	}
	if summary.ByStatus["active"] != 2 {
		t.Fatalf("status summary = %#v", summary.ByStatus)
	}
	if summary.ByAccount["1"] != 1 || summary.ByRegion["eu"] != 1 {
		t.Fatalf("dimension summary = %#v", summary)
	}

	router.ReportBackendHealth("a-prom", errors.New("unhealthy"))
	if summary := router.SummarizeEndpoints(); summary.Unhealthy != 1 {
		t.Fatalf("unhealthy summary = %#v", summary)
	}

	page := router.EndpointsPage(context.Background(), EndpointPageFilter{})
	if page.TotalMatch != 3 || len(page.Endpoints) != 3 {
		t.Fatalf("page = %#v", page)
	}

	// Individual filters.
	for name, filter := range map[string]EndpointPageFilter{
		"unhealthy": {Unhealthy: true},
		"kind":      {Kind: "prometheus"},
		"status":    {Status: "active"},
		"region":    {Region: "eu"},
		"account":   {Account: "2"},
		"cluster":   {Cluster: "c2"},
		"version":   {Version: "v2"},
		"query":     {Query: "c2"},
	} {
		page := router.EndpointsPage(context.Background(), filter)
		if page.TotalMatch == 0 {
			t.Fatalf("filter %s matched nothing", name)
		}
	}
	if page := router.EndpointsPage(context.Background(), EndpointPageFilter{Query: "missing"}); page.TotalMatch != 0 {
		t.Fatalf("missing query matched = %d", page.TotalMatch)
	}

	// Outlier ordering must not panic and must put the unhealthy backend first.
	outliers := router.EndpointsPage(context.Background(), EndpointPageFilter{Outliers: true})
	if len(outliers.Endpoints) != 3 || outliers.Endpoints[0].Name != "a-prom" {
		t.Fatalf("outlier page = %#v", outliers.Endpoints)
	}

	// Cursor paging.
	paged := router.EndpointsPage(context.Background(), EndpointPageFilter{Cursor: "1", Limit: 1})
	if paged.NextCursor != "2" || len(paged.Endpoints) != 1 {
		t.Fatalf("paged = %#v", paged)
	}
	if page := router.EndpointsPage(context.Background(), EndpointPageFilter{Cursor: "bad"}); page.TotalMatch != 3 {
		t.Fatalf("bad cursor page = %#v", page)
	}
	if page := router.EndpointsPage(context.Background(), EndpointPageFilter{Cursor: "100"}); len(page.Endpoints) != 0 {
		t.Fatalf("oversized cursor page = %#v", page)
	}
	if page := router.EndpointsPage(context.Background(), EndpointPageFilter{Limit: 5000}); len(page.Endpoints) != 3 {
		t.Fatalf("clamped limit page = %#v", page)
	}

	if got := len(router.Endpoints(context.Background())); got != 3 {
		t.Fatalf("Endpoints = %d", got)
	}
}

func TestSummarizeEndpointsForUsesAccess(t *testing.T) {
	deny := access.NewGate(access.NewStatic("", "", ""), map[access.Signal]bool{access.SignalLogs: true}, nil, nil)
	router := newCoreRouter(t,
		[]Backend{{Name: "loki", Kind: KindLoki, BaseURL: "http://loki", Signals: []Signal{SignalLogs}}},
		[]Upstreams{{Logs: &fakeLogsUpstream{name: "loki"}}},
		RouterConfig{Access: deny},
	)
	if summary := router.SummarizeEndpointsFor(context.Background()); summary.Total != 0 {
		t.Fatalf("denied summary = %#v", summary)
	}
	info := router.Endpoints(context.Background())[0]
	if info.Allowed || info.Resolver != "static" {
		t.Fatalf("endpoint info = %#v", info)
	}
}

func TestEndpointHelpers(t *testing.T) {
	cases := map[string]int{"error": 0, "failed": 0, "stale": 1, "warning": 1, "active": 2, "healthy": 2, "": 2, "custom": 1}
	for status, want := range cases {
		if got := endpointStatusRank(status); got != want {
			t.Fatalf("endpointStatusRank(%q) = %d, want %d", status, got, want)
		}
	}
	if got := endpointHealthLabel(false, "active"); got != "offline" {
		t.Fatalf("unhealthy label = %q", got)
	}
	if got := endpointHealthLabel(true, "degraded"); got != "degraded" {
		t.Fatalf("degraded label = %q", got)
	}
	if got := endpointHealthLabel(true, "down"); got != "offline" {
		t.Fatalf("down label = %q", got)
	}
	if got := endpointHealthLabel(true, "active"); got != "healthy" {
		t.Fatalf("healthy label = %q", got)
	}
	if got := gatedSignal(Backend{Signals: []Signal{SignalLogs}}); got != access.SignalLogs {
		t.Fatalf("logs signal = %q", got)
	}
	if got := gatedSignal(Backend{Signals: []Signal{SignalTraces}}); got != access.SignalTraces {
		t.Fatalf("traces signal = %q", got)
	}
	if got := gatedSignal(Backend{Signals: []Signal{SignalMetrics}}); got != access.SignalMetrics {
		t.Fatalf("metrics signal = %q", got)
	}
}

func TestAccessDecisionLocalPolicy(t *testing.T) {
	router := newCoreRouter(t,
		[]Backend{{Name: "monofs", Kind: KindMonoFS, Origin: "local", Signals: []Signal{SignalLogs}}},
		[]Upstreams{{Logs: &fakeLogsUpstream{name: "monofs"}}},
		RouterConfig{},
	)
	allowed, decision, enforced := router.accessDecision(context.Background(), router.snapshot()[0], access.SignalLogs)
	if !allowed || enforced || decision.Resolver != "none" {
		t.Fatalf("decision = %v %#v %v", allowed, decision, enforced)
	}
	router.SetLocalPolicyScoped(true)
	allowed, decision, enforced = router.accessDecision(context.Background(), router.snapshot()[0], access.SignalLogs)
	if !allowed || enforced || decision.Resolver != "local-policy" {
		t.Fatalf("local policy decision = %v %#v %v", allowed, decision, enforced)
	}
	if warning := accessWarning(access.Decision{Endpoint: "x", Reason: "no", Observed: true}); !strings.Contains(warning.Message, "observed") {
		t.Fatalf("observe warning = %#v", warning)
	}
	if warning := accessWarning(access.Decision{Endpoint: "x", Reason: "no", Observed: false}); !strings.Contains(warning.Message, "enforced") {
		t.Fatalf("enforce warning = %#v", warning)
	}
}

func TestMetricsWrapperFunctions(t *testing.T) {
	local := fakeMetrics("monofs")
	router := newCoreRouter(t,
		[]Backend{{Name: "monofs", Kind: KindMonoFS, Origin: "local", Signals: []Signal{SignalMetrics}}},
		[]Upstreams{{Metrics: local}},
		RouterConfig{},
	)
	now := time.Now()
	if _, _, err := router.MetricsRange(context.Background(), "t", "up", now, now.Add(time.Minute), time.Second); err != nil {
		t.Fatalf("MetricsRange: %v", err)
	}
	if _, _, err := router.MetricsRangeForPartition(context.Background(), "t", "up", now, now.Add(time.Minute), time.Second, "p"); err != nil {
		t.Fatalf("MetricsRangeForPartition: %v", err)
	}
	if _, _, _, err := router.MetricsRangeWithMeta(context.Background(), "t", "up", now, now.Add(time.Minute), time.Second); err != nil {
		t.Fatalf("MetricsRangeWithMeta: %v", err)
	}
	if _, _, _, err := router.MetricsRangeForPartitionWithMeta(context.Background(), "t", "up", now, now.Add(time.Minute), time.Second, "p"); err != nil {
		t.Fatalf("MetricsRangeForPartitionWithMeta: %v", err)
	}
	if _, _, err := router.MetricsInstantForPartition(context.Background(), "t", "up", now, "p"); err != nil {
		t.Fatalf("MetricsInstantForPartition: %v", err)
	}
}

func TestLogsProviderFilterAndCaps(t *testing.T) {
	gcpLogs := &fakeLogsUpstream{name: "gcp", records: []segment.LogRecord{{Body: "gcp"}}}
	promLogs := &fakeLogsUpstream{name: "loki", records: []segment.LogRecord{{Body: "loki"}}}
	router := newCoreRouter(t,
		[]Backend{
			{Name: "gcp", Kind: KindGCP, Signals: []Signal{SignalLogs}},
			{Name: "loki", Kind: KindLoki, BaseURL: "http://loki", Signals: []Signal{SignalLogs}},
		},
		[]Upstreams{{Logs: gcpLogs}, {Logs: promLogs}},
		RouterConfig{MaxFanoutBackends: 1},
	)
	records, warnings, err := router.Logs(context.Background(), "t", LogPushdown{Selector: `{source="gcp", gcp_log_name="app"}`}, time.Time{}, time.Time{}, 10)
	if err != nil {
		t.Fatalf("Logs: %v", err)
	}
	if len(records) != 1 || records[0].Body != "gcp" || gcpLogs.calls != 1 || promLogs.calls != 0 {
		t.Fatalf("records = %#v gcp=%d loki=%d", records, gcpLogs.calls, promLogs.calls)
	}
	_ = warnings

	// No matching targets returns an empty result.
	if records, _, err := router.Logs(context.Background(), "t", LogPushdown{Selector: `{source="aws"}`}, time.Time{}, time.Time{}, 10); err != nil || len(records) != 0 {
		t.Fatalf("unmatched logs = %#v %v", records, err)
	}

	// The fan-out cap applies when there are more remotes than the limit.
	capRouter := newCoreRouter(t,
		[]Backend{
			{Name: "loki-a", Kind: KindLoki, BaseURL: "http://a", Signals: []Signal{SignalLogs}},
			{Name: "loki-b", Kind: KindLoki, BaseURL: "http://b", Signals: []Signal{SignalLogs}},
		},
		[]Upstreams{{Logs: &fakeLogsUpstream{name: "a"}}, {Logs: &fakeLogsUpstream{name: "b"}}},
		RouterConfig{MaxFanoutBackends: 1},
	)
	_, warnings, err = capRouter.Logs(context.Background(), "t", LogPushdown{}, time.Time{}, time.Time{}, 10)
	if err != nil || len(warnings) == 0 {
		t.Fatalf("cap warnings = %#v err=%v", warnings, err)
	}
}

func TestLogsAccessAndFailures(t *testing.T) {
	deny := access.NewGate(access.NewStatic("", "", ""), map[access.Signal]bool{access.SignalLogs: true}, nil, nil)
	backend := Backend{Name: "loki", Kind: KindLoki, BaseURL: "http://loki", Signals: []Signal{SignalLogs}}
	router := newCoreRouter(t, []Backend{backend}, []Upstreams{{Logs: &fakeLogsUpstream{name: "loki"}}}, RouterConfig{Access: deny})
	if _, _, err := router.Logs(context.Background(), "t", LogPushdown{}, time.Time{}, time.Time{}, 10); !errors.Is(err, access.ErrAccessDenied) {
		t.Fatalf("denied logs err = %v", err)
	}

	// Observe mode keeps the backend and records a warning.
	observe := access.NewGate(access.NewStatic("", "", ""), nil, nil, nil)
	router = newCoreRouter(t, []Backend{backend}, []Upstreams{{Logs: &fakeLogsUpstream{name: "loki"}}}, RouterConfig{Access: observe})
	_, warnings, err := router.Logs(context.Background(), "t", LogPushdown{}, time.Time{}, time.Time{}, 10)
	if err != nil || len(warnings) == 0 {
		t.Fatalf("observe warnings = %#v err=%v", warnings, err)
	}

	// Remote failures become warnings.
	router = newCoreRouter(t,
		[]Backend{{Name: "loki", Kind: KindLoki, BaseURL: "http://loki", Signals: []Signal{SignalLogs}}},
		[]Upstreams{{Logs: &fakeLogsUpstream{name: "loki", err: errors.New("boom")}}},
		RouterConfig{},
	)
	_, warnings, err = router.Logs(context.Background(), "t", LogPushdown{}, time.Time{}, time.Time{}, 10)
	if err != nil || len(warnings) != 1 {
		t.Fatalf("remote failure = %#v %v", warnings, err)
	}

	// A local failure is fatal.
	router = newCoreRouter(t,
		[]Backend{{Name: "monofs", Kind: KindMonoFS, Origin: "local", Signals: []Signal{SignalLogs}}},
		[]Upstreams{{Logs: &fakeLogsUpstream{name: "monofs", err: errors.New("local boom")}}},
		RouterConfig{},
	)
	if _, _, err := router.Logs(context.Background(), "t", LogPushdown{}, time.Time{}, time.Time{}, 10); err == nil {
		t.Fatal("local failure should be fatal")
	}

	// An open breaker skips the backend.
	router = newCoreRouter(t,
		[]Backend{{Name: "loki", Kind: KindLoki, BaseURL: "http://loki", Signals: []Signal{SignalLogs}}},
		[]Upstreams{{Logs: &fakeLogsUpstream{name: "loki"}}},
		RouterConfig{},
	)
	router.ReportBackendHealth("loki", errors.New("dead"))
	_, warnings, err = router.Logs(context.Background(), "t", LogPushdown{}, time.Time{}, time.Time{}, 10)
	if err != nil || len(warnings) != 1 || !strings.Contains(warnings[0].Message, "circuit breaker") {
		t.Fatalf("breaker warnings = %#v err=%v", warnings, err)
	}
}

func TestMetricsCapFallbackAndAWSFailure(t *testing.T) {
	// Primary fan-out cap.
	router := newCoreRouter(t,
		[]Backend{
			{Name: "prom-a", Kind: KindPrometheus, BaseURL: "http://a", Signals: []Signal{SignalMetrics}},
			{Name: "prom-b", Kind: KindPrometheus, BaseURL: "http://b", Signals: []Signal{SignalMetrics}},
		},
		[]Upstreams{{Metrics: fakeMetrics("a")}, {Metrics: fakeMetrics("b")}},
		RouterConfig{MaxFanoutBackends: 1},
	)
	if _, warnings, _, err := router.MetricsInstantWithMeta(context.Background(), "t", "up", time.Now()); err != nil || len(warnings) == 0 {
		t.Fatalf("cap warnings = %#v err=%v", warnings, err)
	}

	// Fallback failure warning and fallback fan-out cap.
	fallbackRouter := newCoreRouter(t,
		[]Backend{
			{Name: "aws-a", Kind: KindAWS, Signals: []Signal{SignalMetrics}, Policy: PolicyFallback},
			{Name: "aws-b", Kind: KindAWS, Signals: []Signal{SignalMetrics}, Policy: PolicyFallback},
		},
		[]Upstreams{{Metrics: &fakeMetricsUpstream{name: "a", err: errors.New("boom")}}, {Metrics: &fakeMetricsUpstream{name: "b", err: errors.New("boom")}}},
		RouterConfig{MaxFanoutBackends: 1},
	)
	if _, warnings, _, err := fallbackRouter.MetricsInstantWithMeta(context.Background(), "t", "up", time.Now()); err != nil || len(warnings) == 0 {
		t.Fatalf("fallback warnings = %#v err=%v", warnings, err)
	}

	// A single AWS-only backend propagates its error.
	awsRouter := newCoreRouter(t,
		[]Backend{{Name: "aws", Kind: KindAWS, Signals: []Signal{SignalMetrics}}},
		[]Upstreams{{Metrics: &fakeMetricsUpstream{name: "aws", err: errors.New("scope")}}},
		RouterConfig{},
	)
	if _, _, _, err := awsRouter.MetricsInstantWithMeta(context.Background(), "t", `up{source="aws"}`, time.Now()); err == nil {
		t.Fatal("expected the AWS-only query error")
	}
}

func TestSelectorCriteriaParsing(t *testing.T) {
	criteria := parseSelectorCriteria(`up{region="us-east-1",account=~"1|2",cluster="c1",partition="p",shard="s"}`)
	if _, ok := criteria.region["us-east-1"]; !ok {
		t.Fatalf("criteria region = %#v", criteria)
	}
	for name, values := range map[string]map[string]struct{}{"account": criteria.account, "cluster": criteria.cluster, "partition": criteria.partition, "backend": criteria.backend} {
		if len(values) == 0 {
			t.Fatalf("criteria %s = %#v", name, criteria)
		}
	}
	if _, ok := criteria.account["2"]; !ok {
		t.Fatalf("criteria account = %#v", criteria)
	}
	if criteria.isEmpty() {
		t.Fatal("criteria should not be empty")
	}
	// Regex values with alternation metacharacters are ignored.
	if got := parseSelectorCriteria(`up{region=~"us-.*"}`); len(got.region) != 0 {
		t.Fatalf("complex regex parsed = %#v", got.region)
	}
	// Guardian log-group scopes feed account/region/partition.
	scoped := parseSelectorCriteria(`{aws_log_group="guardian/123/us-east-1/payments/api"}`)
	for name, values := range map[string]map[string]struct{}{"account": scoped.account, "region": scoped.region, "partition": scoped.partition} {
		if len(values) == 0 {
			t.Fatalf("log group %s = %#v", name, scoped)
		}
	}
	if empty := parseSelectorCriteria("   "); !empty.isEmpty() {
		t.Fatalf("blank criteria = %#v", empty)
	}

	if account, region, partition := parseGuardianLogGroupScope("prefix/guardian/123/us-east-1/payments/api"); account != "123" || region != "us-east-1" || partition != "payments" {
		t.Fatalf("scope = %q %q %q", account, region, partition)
	}
	if account, region, partition := parseGuardianLogGroupScope("guardian/short"); account != "" || region != "" || partition != "" {
		t.Fatalf("short scope = %q %q %q", account, region, partition)
	}
}

func TestBackendMatchingCriteria(t *testing.T) {
	criteria := selectorCriteria{region: map[string]struct{}{"us-east-1": {}}}
	backend := Backend{Name: "prom", Kind: KindPrometheus, BaseURL: "http://prom", Region: "us-east-1", Signals: []Signal{SignalMetrics}}
	if !backendMatchesCriteria(backend, criteria) {
		t.Fatal("region match failed")
	}
	backend.Region = "eu"
	if backendMatchesCriteria(backend, criteria) {
		t.Fatal("region mismatch accepted")
	}
	backend.Labels = map[string]string{"region": "us-east-1"}
	if !backendMatchesCriteria(backend, criteria) {
		t.Fatal("label region match failed")
	}
	if !backendMatchesCriteria(Backend{Kind: KindMonoFS}, criteria) {
		t.Fatal("local backend should always match")
	}
	if !backendMatchesCriteria(Backend{Federated: true}, criteria) {
		t.Fatal("federated backend should always match")
	}

	// Guardian pushers with no candidate labels do not match a scope.
	if backendMatchesField(Backend{Name: "p", Origin: "guardian-pusher"}, "region", map[string]struct{}{"x": {}}) {
		t.Fatal("guardian pusher matched without a region")
	}
	if backendMatchesField(Backend{Name: "p", Kind: KindAWS}, "account", map[string]struct{}{"x": {}}) {
		t.Fatal("aws backend matched without an account")
	}
	if !backendMatchesField(Backend{Name: "p", Origin: "config"}, "region", map[string]struct{}{"x": {}}) {
		t.Fatal("unscoped config backend should match")
	}
	if !backendMatchesField(Backend{Name: "p", Cluster: "c", Region: "r"}, "partition", map[string]struct{}{"c": {}}) {
		t.Fatal("partition should fall back to cluster")
	}
	if !backendMatchesField(backend, "region", nil) {
		t.Fatal("empty allow list should match")
	}
}

func TestSnapshotCachingAndPruning(t *testing.T) {
	now := time.Now()
	registry := &refreshedRegistry{
		backends: []Backend{{Name: "prom", Kind: KindPrometheus, BaseURL: "http://prom", Signals: []Signal{SignalMetrics}}},
		at:       now,
	}
	router := NewRouter(RouterConfig{}, registry)
	if err := router.Register(Backend{Name: "monofs", Kind: KindMonoFS, Origin: "local", Signals: []Signal{SignalMetrics}}, Upstreams{Metrics: fakeMetrics("monofs")}); err != nil {
		t.Fatal(err)
	}
	first := router.snapshot()
	if len(first) != 2 {
		t.Fatalf("first snapshot = %#v", first)
	}
	second := router.snapshot()
	if len(second) != 2 {
		t.Fatalf("cached snapshot = %#v", second)
	}

	// Mutating the registry timestamp invalidates the cache.
	registry.at = now.Add(time.Minute)
	registry.backends = append(registry.backends, Backend{Name: "loki", Kind: KindLoki, BaseURL: "http://loki", Signals: []Signal{SignalLogs}})
	if got := len(router.snapshot()); got != 3 {
		t.Fatalf("refreshed snapshot = %d", got)
	}

	// Pruning drops state for backends that disappeared.
	router.mu.Lock()
	router.built["stale"] = upstreamEntry{}
	router.breakers["stale"] = &breaker{}
	router.lastPrune = time.Time{}
	router.mu.Unlock()
	router.pruneBackendState(router.snapshot())
	router.mu.RLock()
	if _, ok := router.built["stale"]; ok {
		t.Fatal("stale upstream was not pruned")
	}
	if _, ok := router.breakers["stale"]; ok {
		t.Fatal("stale breaker was not pruned")
	}
	router.mu.RUnlock()

	// The prune is time-gated.
	router.mu.Lock()
	router.built["stale2"] = upstreamEntry{}
	router.lastPrune = time.Now()
	router.mu.Unlock()
	router.pruneBackendState(router.snapshot())
	router.mu.RLock()
	if _, ok := router.built["stale2"]; !ok {
		t.Fatal("time-gated prune should skip")
	}
	router.mu.RUnlock()
}

func TestEntryForBuildsUpstreams(t *testing.T) {
	router := NewRouter(RouterConfig{}, nil)
	kinds := []Backend{
		{Name: "prom", Kind: KindPrometheus, BaseURL: "http://prom", Signals: []Signal{SignalMetrics}},
		{Name: "loki", Kind: KindLoki, BaseURL: "http://loki", Signals: []Signal{SignalLogs}},
		{Name: "tempo", Kind: KindTempo, BaseURL: "http://tempo", Signals: []Signal{SignalTraces}},
		{Name: "es", Kind: KindElasticsearch, BaseURL: "http://es", Signals: []Signal{SignalLogs}},
		{Name: "bq", Kind: KindBigQuery, Signals: []Signal{SignalLogs}},
		{Name: "gcp", Kind: KindGCP, Signals: []Signal{SignalMetrics}},
		{Name: "unknown", Kind: "unknown", BaseURL: "http://x", Signals: []Signal{SignalMetrics}},
	}
	for _, backend := range kinds {
		entry := router.entryFor(backend)
		if entry.backend.Name != backend.Name {
			t.Fatalf("entry backend = %#v", entry.backend)
		}
		switch backend.Kind {
		case KindPrometheus:
			if entry.upstreams.Metrics == nil {
				t.Fatal("prometheus metrics upstream missing")
			}
		case KindLoki, KindElasticsearch, KindBigQuery:
			if entry.upstreams.Logs == nil {
				t.Fatal("logs upstream missing for " + backend.Kind)
			}
		case KindTempo:
			if entry.upstreams.Traces == nil {
				t.Fatal("tempo traces upstream missing")
			}
		case KindGCP:
			if entry.upstreams.Metrics == nil || entry.upstreams.Logs == nil || entry.upstreams.Traces == nil {
				t.Fatal("gcp upstreams missing")
			}
		}
	}
	// The built entry is cached and reused.
	if got := router.entryFor(kinds[0]); got.fingerprint == "" {
		t.Fatal("expected a fingerprint")
	}
}

func TestBreakersAndHealth(t *testing.T) {
	now := time.Now()
	var b breaker
	if !b.allow(now) {
		t.Fatal("new breaker should allow")
	}
	b.recordFailure(now)
	if !b.allow(now) {
		t.Fatal("one failure should not open")
	}
	b.recordFailure(now)
	if b.allow(now) {
		t.Fatal("two failures should open")
	}
	if !b.allow(now.Add(breakerCooldown + time.Second)) {
		t.Fatal("breaker should close after cooldown")
	}
	b.forceOpen(now)
	if b.allow(now) {
		t.Fatal("forceOpen should open")
	}
	b.recordSuccess()
	if !b.allow(now) {
		t.Fatal("recordSuccess should close")
	}
}

func TestNoteBackendFailureBranches(t *testing.T) {
	router := NewRouter(RouterConfig{}, nil)
	remote := Backend{Name: "prom", Kind: KindPrometheus, BaseURL: "http://prom", Signals: []Signal{SignalMetrics}}
	local := Backend{Name: "monofs", Kind: KindMonoFS, Signals: []Signal{SignalMetrics}}

	router.noteBackendFailure(remote, nil)
	router.noteBackendFailure(local, errors.New("x"))
	router.noteBackendFailure(remote, &QueryError{Err: errors.New("parse"), Parse: true})
	router.noteBackendFailure(remote, ErrScopeRequired)
	router.noteBackendFailure(remote, ErrTooBroad)
	router.noteBackendFailure(remote, ErrNoTargets)
	router.noteBackendFailure(remote, context.Canceled)
	router.noteBackendFailure(remote, context.DeadlineExceeded)
	router.noteBackendFailure(remote, errors.New("connection refused"))
	router.noteBackendFailure(remote, errors.New("generic failure"))
	if router.backendHealthy(remote, time.Now()) {
		t.Fatal("generic failures should eventually open the breaker")
	}
	if !router.backendHealthy(local, time.Now()) {
		t.Fatal("local backend should stay healthy")
	}
	if fastFailBackendError(nil) {
		t.Fatal("nil should not fast-fail")
	}
	if !fastFailBackendError(errors.New("HTTP 503 unavailable")) {
		t.Fatal("503 should fast-fail")
	}
	if fastFailBackendError(errors.New("weird")) {
		t.Fatal("unrelated errors should not fast-fail")
	}
	if router.backendAllowed(local, time.Now()) != true {
		t.Fatal("local backend should be allowed")
	}

	// ReportBackendHealth with a nil error closes an open breaker.
	router.ReportBackendHealth("prom", nil)
	if !router.backendHealthy(remote, time.Now()) {
		t.Fatal("report health should close the breaker")
	}
}

func TestBackendTimeoutAndHelpers(t *testing.T) {
	router := NewRouter(RouterConfig{BackendTimeout: 5 * time.Second}, nil)
	if got := router.backendTimeout(Backend{Timeout: time.Second}); got != time.Second {
		t.Fatalf("explicit timeout = %v", got)
	}
	if got := router.backendTimeout(Backend{}); got != 5*time.Second {
		t.Fatalf("default timeout = %v", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if got := router.backendCallTimeout(ctx, Backend{}); got < 5*time.Second {
		t.Fatalf("call timeout = %v", got)
	}
	if got := router.backendCallTimeout(context.Background(), Backend{}); got != 5*time.Second {
		t.Fatalf("call timeout without deadline = %v", got)
	}

	if got := providerForBackend(Backend{Kind: KindMonoFS}); got == "" {
		t.Fatal("local provider")
	}
	if got := providerForBackend(Backend{Kind: KindAWS}); got == "" {
		t.Fatal("aws provider")
	}
	if got := providerForBackend(Backend{Kind: KindGCP}); got == "" {
		t.Fatal("gcp provider")
	}
	if got := providerForBackend(Backend{Kind: KindPrometheus}); got != "" {
		t.Fatalf("prometheus provider = %q", got)
	}
	if !isAWSBackend(Backend{Kind: KindAWS}) || isAWSBackend(Backend{Kind: KindGCP}) {
		t.Fatal("isAWSBackend")
	}
	if targetRank(Backend{Kind: KindMonoFS}) != 0 || targetRank(Backend{Kind: KindAWS}) != 1 {
		t.Fatal("targetRank")
	}
	if !strings.Contains(backendFingerprint(Backend{Name: "n", Kind: "k"}), "n|k") {
		t.Fatal("fingerprint")
	}

	logs := []logTarget{
		{backend: Backend{Kind: KindAWS}},
		{backend: Backend{Kind: KindLoki}},
	}
	if got := filterLogTargetsByKind(logs, KindAWS); len(got) != 1 {
		t.Fatalf("filterLogTargetsByKind = %#v", got)
	}
	traces := []traceTarget{
		{upstreamEntry: upstreamEntry{backend: Backend{Kind: KindAWS}}},
		{upstreamEntry: upstreamEntry{backend: Backend{Kind: KindTempo}}},
	}
	if got := filterTraceTargetsByKind(traces, KindTempo); len(got) != 1 {
		t.Fatalf("filterTraceTargetsByKind = %#v", got)
	}
}

func TestWarningCollector(t *testing.T) {
	if WarningCollectorFromContext(nil) != nil {
		t.Fatal("nil context should have no collector")
	}
	if got := WarningsFromContext(context.Background()); got != nil {
		t.Fatalf("warnings without a collector = %#v", got)
	}
	if got := WarningTotalFromContext(context.Background()); got != 0 {
		t.Fatalf("total without a collector = %d", got)
	}
	AddWarning(context.Background(), Warning{Message: "ignored"})

	var nilCollector *WarningCollector
	nilCollector.Add(Warning{Message: "ignored"})
	if nilCollector.Warnings() != nil || nilCollector.Total() != 0 {
		t.Fatal("nil collector should be inert")
	}

	ctx, collector := WithWarningCollector(context.Background())
	AddWarning(ctx, Warning{Backend: "a", Message: "one"})
	AddWarning(ctx, Warning{Backend: "a", Message: "one"})
	AddWarning(ctx, Warning{Backend: "b", Message: "two"})
	if got := len(WarningsFromContext(ctx)); got != 2 {
		t.Fatalf("warnings = %d", got)
	}
	if got := WarningTotalFromContext(ctx); got != 3 {
		t.Fatalf("total = %d", got)
	}
	for i := 0; i < maxCollectedWarnings+5; i++ {
		collector.Add(Warning{Backend: "many", Message: string(rune('a'+i%26)) + string(rune('0'+i/26))})
	}
	if got := len(collector.Warnings()); got > maxCollectedWarnings {
		t.Fatalf("capped warnings = %d", got)
	}
}

func TestBackendValidateBranches(t *testing.T) {
	cases := []Backend{
		{Name: "ok", Kind: "", Signals: []Signal{SignalMetrics}},
		{Name: "ok", Kind: KindPrometheus, Signals: nil},
		{Name: "ok", Kind: KindPrometheus, Signals: []Signal{Signal("bad")}},
		{Name: "ok", Kind: KindPrometheus, Signals: []Signal{SignalMetrics}, Modes: map[Signal]Mode{SignalMetrics: Mode("bad")}},
		{Name: "ok", Kind: KindPrometheus, Signals: []Signal{SignalMetrics}, Policy: "bad"},
		{Name: "ok", Kind: KindPrometheus, Signals: []Signal{SignalMetrics}},
		{Name: "ok", Kind: KindPrometheus, BaseURL: "ftp://x", Signals: []Signal{SignalMetrics}},
	}
	for i, backend := range cases {
		if err := backend.Validate(); err == nil {
			t.Fatalf("case %d: expected a validation error", i)
		}
	}
	if err := (Backend{Name: "ok", Kind: KindMonoFS, Signals: []Signal{SignalMetrics}}).Validate(); err != nil {
		t.Fatalf("valid backend: %v", err)
	}
	if err := (Backend{Name: "ok", Kind: KindPrometheus, BaseURL: "http://x", Signals: []Signal{SignalMetrics}, Modes: map[Signal]Mode{SignalMetrics: ModeStore}}).Validate(); err != nil {
		t.Fatalf("store mode: %v", err)
	}
	if got := (Backend{}).QueryPolicy(); got != PolicyAlways {
		t.Fatalf("default policy = %q", got)
	}
	if !SignalLogs.Valid() || Signal("x").Valid() {
		t.Fatal("Signal.Valid")
	}
	if !(Backend{Signals: []Signal{SignalLogs}}).Supports(SignalLogs) {
		t.Fatal("Supports")
	}
	if got := (Backend{Modes: map[Signal]Mode{SignalLogs: ModeStore}}).Mode(SignalLogs); got != ModeStore {
		t.Fatalf("Mode = %q", got)
	}
	if got := (Backend{}).Mode(SignalLogs); got != ModeProxy {
		t.Fatalf("default Mode = %q", got)
	}
}

func TestStaticRegistryLifecycle(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/backends.yaml"
	content := `version: 1
backends:
  - name: prom
    kind: monofs
    signals: [metrics]
    timeout: 5s
    modes: {metrics: store}
    public: true
    priority: 1
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	registry, err := NewStaticRegistry(StaticRegistryConfig{Path: path, Logger: log.New(ioDiscard{}, "", 0)})
	if err != nil {
		t.Fatalf("NewStaticRegistry: %v", err)
	}
	if got := len(registry.Snapshot()); got != 1 {
		t.Fatalf("snapshot = %d", got)
	}
	if registry.LastRefresh().IsZero() {
		t.Fatal("expected a refresh time")
	}
	backend := registry.Snapshot()[0]
	if !backend.Public || backend.Timeout != 5*time.Second || backend.Mode(SignalMetrics) != ModeStore {
		t.Fatalf("backend = %#v", backend)
	}
	if err := registry.ReloadIfChanged(); err != nil {
		t.Fatalf("ReloadIfChanged unchanged: %v", err)
	}

	// Changing the file reloads it.
	if err := os.WriteFile(path, []byte(content+"\n# changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, time.Now().Add(2*time.Second), time.Now().Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := registry.ReloadIfChanged(); err != nil {
		t.Fatalf("ReloadIfChanged changed: %v", err)
	}

	// Run exits on cancellation.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	registry.Run(ctx)

	if _, err := NewStaticRegistry(StaticRegistryConfig{}); err == nil {
		t.Fatal("expected a missing path error")
	}
	missing, err := NewStaticRegistry(StaticRegistryConfig{Path: dir + "/missing.yaml"})
	if err == nil || missing != nil {
		t.Fatalf("missing file = %#v %v", missing, err)
	}

	// A URL policy failure rejects the file.
	blocked := dir + "/blocked.yaml"
	if err := os.WriteFile(blocked, []byte("version: 1\nbackends:\n  - name: prom\n    kind: prometheus\n    baseUrl: http://127.0.0.1:9090\n    signals: [metrics]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStaticRegistry(StaticRegistryConfig{Path: blocked}); err == nil {
		t.Fatal("expected a URL policy error")
	}

	// Invalid reloads keep the old snapshot.
	if err := os.WriteFile(path, []byte("version: 99\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := registry.Reload(); err == nil {
		t.Fatal("expected a reload error")
	}
	if got := len(registry.Snapshot()); got != 1 {
		t.Fatalf("snapshot after failed reload = %d", got)
	}

	// A deleted file surfaces a stat error.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := registry.ReloadIfChanged(); err == nil {
		t.Fatal("expected a stat error")
	}
}

func TestStaticRegistrySnapshotAndComposite(t *testing.T) {
	var empty StaticRegistry
	if empty.Snapshot() != nil || !empty.LastRefresh().IsZero() {
		t.Fatal("zero static registry should be empty")
	}
	var slice SliceRegistry
	if slice.Snapshot() != nil {
		t.Fatal("zero slice registry should be empty")
	}
	composite := NewCompositeRegistry(
		NewSliceRegistry([]Backend{{Name: "b", Priority: 2}, {Name: "a", Priority: 1}}),
		nil,
		&refreshedRegistry{},
	)
	snapshot := composite.Snapshot()
	if len(snapshot) != 2 || snapshot[0].Name != "a" {
		t.Fatalf("composite = %#v", snapshot)
	}
	if !composite.LastRefresh().IsZero() {
		t.Fatal("expected zero composite refresh")
	}
}

// Small indirections keep the test file platform-neutral.
type ioDiscard struct{}

func (ioDiscard) Write(p []byte) (int, error) { return len(p), nil }
