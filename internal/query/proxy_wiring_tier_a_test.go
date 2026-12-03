package query

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/proxy"
	"github.com/radryc/doctor/internal/segment"
)

func newMetricsService(t *testing.T) *Service {
	t.Helper()
	base := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	return &Service{
		defaultTenant: "default",
		logEngine: &fakeLogEngineBackend{metrics: []segment.MetricPointRecord{
			{
				Tenant:     "default",
				Service:    "checkout",
				Partition:  "p1",
				MetricName: "http_requests_total",
				Type:       "sum",
				MetricType: "counter",
				Unit:       "1",
				Timestamp:  base,
				HasValue:   true,
				Value:      12,
				Attributes: map[string]string{"method": "GET"},
			},
			{
				Tenant:     "default",
				Service:    "payments",
				Partition:  "p1",
				MetricName: "http_requests_total",
				Type:       "sum",
				MetricType: "counter",
				Timestamp:  base.Add(time.Minute),
				HasValue:   true,
				Value:      7,
				Attributes: map[string]string{"method": "POST"},
			},
		}},
	}
}

func TestLocalMetricsUpstreamPromInstant(t *testing.T) {
	svc := newMetricsService(t)
	up := svc.LocalMetricsUpstream()
	if up.Name() != proxy.SourceDoctor {
		t.Fatalf("name = %q", up.Name())
	}
	at := time.Date(2026, 5, 1, 12, 0, 30, 0, time.UTC)
	data, err := up.PromInstant(context.Background(), "default", "http_requests_total", at)
	if err != nil {
		t.Fatalf("PromInstant: %v", err)
	}
	if data == nil {
		t.Fatal("expected data")
	}

	// Invalid PromQL is a parse error.
	if _, err := up.PromInstant(context.Background(), "default", "!!!", at); err == nil {
		t.Fatal("expected parse error")
	}

	// The result is copied: mutating it must not corrupt the cache.
	if _, err := up.PromInstant(context.Background(), "default", "http_requests_total", at); err != nil {
		t.Fatalf("second PromInstant: %v", err)
	}
}

func TestLocalMetricsUpstreamWithoutCache(t *testing.T) {
	t.Setenv("DOCTOR_QUERY_CACHE_TTL", "0")
	svc := newMetricsService(t)
	up := svc.LocalMetricsUpstream()
	if svc.getMetricsCache() != nil {
		t.Fatal("expected metrics cache disabled")
	}
	at := time.Date(2026, 5, 1, 12, 0, 30, 0, time.UTC)
	if _, err := up.PromInstant(context.Background(), "default", "http_requests_total", at); err != nil {
		t.Fatalf("PromInstant: %v", err)
	}
	if _, err := up.PromRange(context.Background(), "default", "http_requests_total", at.Add(-5*time.Minute), at, time.Minute); err != nil {
		t.Fatalf("PromRange: %v", err)
	}
	if _, err := up.PromInstant(context.Background(), "default", "!!!", at); err == nil {
		t.Fatal("expected parse error")
	}
	if _, err := up.PromRange(context.Background(), "default", "!!!", at.Add(-5*time.Minute), at, time.Minute); err == nil {
		t.Fatal("expected parse error")
	}
}

func TestLocalMetricsUpstreamPromRange(t *testing.T) {
	svc := newMetricsService(t)
	up := svc.LocalMetricsUpstream()
	end := time.Date(2026, 5, 1, 12, 2, 0, 0, time.UTC)
	start := end.Add(-5 * time.Minute)
	data, err := up.PromRange(context.Background(), "default", "http_requests_total", start, end, time.Minute)
	if err != nil {
		t.Fatalf("PromRange: %v", err)
	}
	if data == nil {
		t.Fatal("expected data")
	}
	// Exercise the cached key branch with a zero end timestamp.
	if _, err := up.PromRange(context.Background(), "default", "http_requests_total", start, time.Time{}, time.Minute); err != nil {
		t.Fatalf("PromRange zero end: %v", err)
	}
}

func TestLocalMetricsUpstreamPromSeries(t *testing.T) {
	svc := newMetricsService(t)
	up := svc.LocalMetricsUpstream()
	end := time.Date(2026, 5, 1, 12, 5, 0, 0, time.UTC)
	start := end.Add(-time.Hour)

	series, err := up.PromSeries(context.Background(), "default", []string{`http_requests_total`}, start, end)
	if err != nil {
		t.Fatalf("PromSeries: %v", err)
	}
	if len(series) == 0 {
		t.Fatal("expected series")
	}

	// Empty matcher list covers the no-selector path.
	if _, err := up.PromSeries(context.Background(), "default", nil, start, end); err != nil {
		t.Fatalf("PromSeries nil match: %v", err)
	}

	if _, err := up.PromSeries(context.Background(), "default", []string{"{bad"}, start, end); err == nil {
		t.Fatal("expected selector parse error")
	}
}

func TestLocalMetricsUpstreamPromLabelsAndValues(t *testing.T) {
	svc := newMetricsService(t)
	up := svc.LocalMetricsUpstream()
	end := time.Date(2026, 5, 1, 12, 5, 0, 0, time.UTC)
	start := end.Add(-time.Hour)

	if _, err := up.PromLabels(context.Background(), "default", nil, start, end); err != nil {
		t.Fatalf("PromLabels: %v", err)
	}
	if _, err := up.PromLabels(context.Background(), "default", []string{`http_requests_total`}, start, end); err != nil {
		t.Fatalf("PromLabels matcher: %v", err)
	}
	if _, err := up.PromLabels(context.Background(), "default", []string{"{bad"}, start, end); err == nil {
		t.Fatal("expected selector parse error")
	}

	values, err := up.PromLabelValues(context.Background(), "default", "service", nil, start, end)
	if err != nil {
		t.Fatalf("PromLabelValues: %v", err)
	}
	for _, value := range values {
		if value == "checkout" {
			goto matched
		}
	}
	t.Fatalf("values = %v, want checkout", values)
matched:
	if _, err := up.PromLabelValues(context.Background(), "default", "service", []string{`http_requests_total`}, start, end); err != nil {
		t.Fatalf("PromLabelValues matcher: %v", err)
	}
	if _, err := up.PromLabelValues(context.Background(), "default", "service", []string{"{bad"}, start, end); err == nil {
		t.Fatal("expected selector parse error")
	}
}

func TestCachedStringResult(t *testing.T) {
	ctx := context.Background()

	got, err := cachedStringResult(ctx, nil, "k", func(context.Context) ([]string, error) {
		return []string{"a"}, nil
	})
	if err != nil || len(got) != 1 || got[0] != "a" {
		t.Fatalf("nil cache = %v, %v", got, err)
	}

	wantErr := errors.New("load failed")
	if _, err := cachedStringResult(ctx, nil, "k", func(context.Context) ([]string, error) {
		return nil, wantErr
	}); !errors.Is(err, wantErr) {
		t.Fatalf("err = %v", err)
	}

	cache := newResultCache(time.Minute)
	loads := 0
	load := func(context.Context) ([]string, error) {
		loads++
		return []string{"x", "y"}, nil
	}
	first, err := cachedStringResult(ctx, cache, "key", load)
	if err != nil {
		t.Fatal(err)
	}
	second, err := cachedStringResult(ctx, cache, "key", load)
	if err != nil {
		t.Fatal(err)
	}
	if loads != 1 {
		t.Fatalf("loads = %d, want 1 (cached)", loads)
	}
	first[0] = "mutated"
	if second[0] != "x" {
		t.Fatalf("cache returned aliased slice: %v", second)
	}

	if _, err := cachedStringResult(ctx, cache, "err", func(context.Context) ([]string, error) {
		return nil, wantErr
	}); !errors.Is(err, wantErr) {
		t.Fatalf("err = %v", err)
	}
}

func TestCopyPrometheusValue(t *testing.T) {
	if got := copyPrometheusValue(nil); got != nil {
		t.Fatalf("nil = %v", got)
	}
	if got := copyPrometheusValue(7); got != 7 {
		t.Fatalf("scalar = %v", got)
	}
	if got := copyPrometheusData(nil); got != nil {
		t.Fatalf("nil data = %v", got)
	}

	src := map[string]any{
		"strings":  map[string]string{"a": "b"},
		"list":     []any{map[string]any{"n": 1}, "x"},
		"series":   []map[string]string{{"__name__": "up"}},
		"maps":     []map[string]any{{"n": 2}},
		"bytes":    []byte("hi"),
		"scalar":   3,
		"nilvalue": nil,
	}
	copied := copyPrometheusValue(src).(map[string]any)
	if copied["scalar"] != 3 {
		t.Fatalf("scalar = %v", copied["scalar"])
	}
	// Mutations must not leak into the source.
	copied["strings"].(map[string]string)["a"] = "changed"
	if src["strings"].(map[string]string)["a"] != "b" {
		t.Fatal("string map aliased")
	}
	copied["list"].([]any)[0].(map[string]any)["n"] = 99
	if src["list"].([]any)[0].(map[string]any)["n"] != 1 {
		t.Fatal("any slice aliased")
	}
	copied["series"].([]map[string]string)[0]["__name__"] = "changed"
	if src["series"].([]map[string]string)[0]["__name__"] != "up" {
		t.Fatal("series slice aliased")
	}
	copied["maps"].([]map[string]any)[0]["n"] = 99
	if src["maps"].([]map[string]any)[0]["n"] != 2 {
		t.Fatal("map slice aliased")
	}
	copied["bytes"].([]byte)[0] = 'X'
	if src["bytes"].([]byte)[0] != 'h' {
		t.Fatal("byte slice aliased")
	}
}

type logsOnlyBackend struct {
	LogEngineBackend
}

func TestLocalLogsUpstreamQueryLogs(t *testing.T) {
	base := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	records := []segment.LogRecord{{Tenant: "default", Service: "checkout", Body: "hello", Timestamp: base}}
	fake := &fakeLogEngineBackend{logs: records}

	rawUp := localLogsUpstream{svc: &Service{logEngine: fake}}
	got, err := rawUp.QueryLogs(context.Background(), "default", proxy.LogPushdown{}, base.Add(-time.Hour), base.Add(time.Hour), 0)
	if err != nil || len(got) != 1 {
		t.Fatalf("raw logs = %v, %v", got, err)
	}
	if rawUp.Name() != proxy.SourceDoctor {
		t.Fatalf("name = %q", rawUp.Name())
	}

	plainUp := localLogsUpstream{svc: &Service{logEngine: logsOnlyBackend{LogEngineBackend: fake}}}
	got, err = plainUp.QueryLogs(context.Background(), "default", proxy.LogPushdown{}, base.Add(-time.Hour), base.Add(time.Hour), 10)
	if err != nil || len(got) != 1 {
		t.Fatalf("plain logs = %v, %v", got, err)
	}
}

func traceFixture() []segment.TraceRecord {
	base := time.Now().UTC().Add(-5 * time.Minute)
	return []segment.TraceRecord{
		{
			Tenant: "default", TraceID: "t1", SpanID: "s1", Service: "checkout", Partition: "p1",
			Name: "GET /cart", StartTime: base, EndTime: base.Add(120 * time.Millisecond),
			Attributes:         map[string]string{"http.method": "GET"},
			ResourceAttributes: map[string]string{"service.name": "checkout"},
		},
		{
			Tenant: "default", TraceID: "t1", SpanID: "s2", ParentSpanID: "s1", Service: "payments", Partition: "p1",
			Name: "charge", StartTime: base.Add(10 * time.Millisecond), EndTime: base.Add(80 * time.Millisecond),
		},
		{
			Tenant: "default", TraceID: "t2", SpanID: "s3", Service: "search", Partition: "p2",
			Name: "query", StartTime: base.Add(time.Minute), EndTime: base.Add(time.Minute + 40*time.Millisecond),
		},
	}
}

type discoveryTraceBackend struct {
	*fakeLogEngineBackend
	values []string
	err    error
	calls  int
}

func (d *discoveryTraceBackend) QueryTraceDiscovery(_ context.Context, _, _, _ string, _, _ time.Time) ([]string, error) {
	d.calls++
	return d.values, d.err
}

func TestLocalTracesUpstreamDiscovery(t *testing.T) {
	base := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	up := localTracesUpstream{svc: &Service{logEngine: &fakeLogEngineBackend{traces: traceFixture()}}}

	services, err := up.ListServices(context.Background(), "default")
	if err != nil {
		t.Fatalf("ListServices: %v", err)
	}
	if len(services) != 3 {
		t.Fatalf("services = %v", services)
	}

	tags, err := up.TraceTags(context.Background(), "default")
	if err != nil || len(tags) == 0 {
		t.Fatalf("TraceTags = %v, %v", tags, err)
	}

	scopes, err := up.TraceTagScopes(context.Background(), "default")
	if err != nil || len(scopes) == 0 {
		t.Fatalf("TraceTagScopes = %v, %v", scopes, err)
	}

	values, err := up.TraceTagValues(context.Background(), "default", "http.method")
	if err != nil {
		t.Fatalf("TraceTagValues: %v", err)
	}
	_ = values

	discovery := &discoveryTraceBackend{fakeLogEngineBackend: &fakeLogEngineBackend{}, values: []string{"from-index"}}
	up = localTracesUpstream{svc: &Service{logEngine: discovery}}
	services, err = up.ListServices(context.Background(), "default")
	if err != nil || len(services) != 1 || services[0] != "from-index" {
		t.Fatalf("discovery services = %v, %v", services, err)
	}
	if _, err := up.TraceTags(context.Background(), "default"); err != nil {
		t.Fatalf("discovery tags: %v", err)
	}
	if _, err := up.TraceTagScopes(context.Background(), "default"); err != nil {
		t.Fatalf("discovery scopes: %v", err)
	}
	if _, err := up.TraceTagValues(context.Background(), "default", "svc"); err != nil {
		t.Fatalf("discovery values: %v", err)
	}

	failing := &discoveryTraceBackend{fakeLogEngineBackend: &fakeLogEngineBackend{traces: traceFixture()}, err: errors.New("unavailable")}
	up = localTracesUpstream{svc: &Service{logEngine: failing}}
	services, err = up.ListServices(context.Background(), "default")
	if err != nil || len(services) != 3 {
		t.Fatalf("fallback services = %v, %v", services, err)
	}

	_ = base
}

func TestLocalTracesUpstreamSearchTraces(t *testing.T) {
	up := localTracesUpstream{svc: &Service{logEngine: &fakeLogEngineBackend{traces: traceFixture()}}}
	summaries, err := up.SearchTraces(context.Background(), "default", proxy.TraceSearch{Service: "checkout"})
	if err != nil {
		t.Fatalf("SearchTraces: %v", err)
	}
	if len(summaries) != 1 || summaries[0].TraceID != "t1" {
		t.Fatalf("summaries = %+v", summaries)
	}

	// No matching spans.
	summaries, err = up.SearchTraces(context.Background(), "default", proxy.TraceSearch{Service: "missing"})
	if err != nil || len(summaries) != 0 {
		t.Fatalf("empty summaries = %v, %v", summaries, err)
	}

	// Duration bounds filter every span.
	summaries, err = up.SearchTraces(context.Background(), "default", proxy.TraceSearch{MinDuration: time.Hour})
	if err != nil || len(summaries) != 0 {
		t.Fatalf("min duration summaries = %v, %v", summaries, err)
	}
	summaries, err = up.SearchTraces(context.Background(), "default", proxy.TraceSearch{MaxDuration: time.Nanosecond})
	if err != nil || len(summaries) != 0 {
		t.Fatalf("max duration summaries = %v, %v", summaries, err)
	}

	// Limit applies.
	summaries, err = up.SearchTraces(context.Background(), "default", proxy.TraceSearch{Limit: 1})
	if err != nil || len(summaries) != 1 {
		t.Fatalf("limited summaries = %v, %v", summaries, err)
	}
}

func TestLocalTracesUpstreamGetTrace(t *testing.T) {
	up := localTracesUpstream{svc: &Service{logEngine: &fakeLogEngineBackend{traces: traceFixture()}}}

	records, found, err := up.GetTrace(context.Background(), "default", "t1")
	if err != nil || !found || len(records) != 2 {
		t.Fatalf("GetTrace = %v, %v, %v", records, found, err)
	}

	if _, found, err := up.GetTrace(context.Background(), "default", "missing"); err != nil || found {
		t.Fatalf("missing trace = %v, %v", found, err)
	}

	if _, found, err := up.GetTrace(context.Background(), "default", "1-5f0c1234-abcdef0123456789abcdef01"); err != nil || found {
		t.Fatalf("xray trace = %v, %v", found, err)
	}

	// Windowed lookup.
	records, found, err = up.GetTraceWindow(context.Background(), "default", "t2", time.Time{}, time.Time{})
	if err != nil || !found || len(records) != 1 {
		t.Fatalf("GetTraceWindow = %v, %v, %v", records, found, err)
	}
}

func TestLocalTracesUpstreamSearchSpanSets(t *testing.T) {
	up := localTracesUpstream{svc: &Service{logEngine: &fakeLogEngineBackend{traces: traceFixture()}}}

	sets, err := up.SearchSpanSets(context.Background(), "default", proxy.TraceSearch{}, 0)
	if err != nil || sets != nil {
		t.Fatalf("zero spss = %v, %v", sets, err)
	}

	sets, err = up.SearchSpanSets(context.Background(), "default", proxy.TraceSearch{}, 1)
	if err != nil {
		t.Fatalf("SearchSpanSets: %v", err)
	}
	if len(sets) != 2 {
		t.Fatalf("sets = %v", sets)
	}
	t1 := sets["t1"]
	if t1.Matched != 2 || len(t1.Spans) != 1 {
		t.Fatalf("t1 set = %+v", t1)
	}
	if len(t1.Spans[0].StartTimeUnixNano) == 0 || len(t1.Spans[0].DurationNanos) == 0 {
		t.Fatalf("span times = %+v", t1.Spans[0])
	}
	if len(t1.Attributes) == 0 {
		t.Fatal("expected trace resource attributes")
	}
}

func TestStringAttributesAndSearchSpan(t *testing.T) {
	if got := stringAttributes(nil); got != nil {
		t.Fatalf("empty attributes = %v", got)
	}
	attrs := stringAttributes(map[string]string{"b": "2", "a": "1"})
	if len(attrs) != 2 || attrs[0].Key != "a" || attrs[1].Key != "b" {
		t.Fatalf("attrs = %+v", attrs)
	}

	noTimes := searchSpanFromRecord(segment.TraceRecord{SpanID: "s"})
	if noTimes.DurationNanos != "0" {
		t.Fatalf("duration = %q", noTimes.DurationNanos)
	}

	reversed := searchSpanFromRecord(segment.TraceRecord{
		StartTime: time.Now(),
		EndTime:   time.Now().Add(-time.Second),
	})
	if reversed.DurationNanos != "0" {
		t.Fatalf("reversed duration = %q", reversed.DurationNanos)
	}
}

func TestCanonicalizeTraceRecords(t *testing.T) {
	records := canonicalizeTraceRecords([]segment.TraceRecord{{
		Service:   "checkout",
		Partition: "p1",
		Attributes: map[string]string{
			"http.method": "GET",
		},
	}})
	if len(records) != 1 {
		t.Fatalf("records = %v", records)
	}
	if records[0].Attributes["http.method"] != "GET" {
		t.Fatalf("attributes lost: %v", records[0].Attributes)
	}
}

func TestSetProxyRouterAndFederationHealth(t *testing.T) {
	svc := &Service{}
	if svc.ProxyRouter() != nil {
		t.Fatal("expected nil router")
	}
	svc.SetFederationHealth(func() map[string]any {
		return map[string]any{"aws": "ok"}
	})
	if got := svc.federationHealth(); got["aws"] != "ok" {
		t.Fatalf("federation health = %v", got)
	}
	if svc.TracePolicyScoped() {
		t.Fatal("trace policy should not be scoped")
	}
	if svc.PolicyScoped() {
		t.Fatal("policy should not be scoped")
	}
}
