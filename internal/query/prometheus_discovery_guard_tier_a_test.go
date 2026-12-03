package query

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	promlabels "github.com/prometheus/prometheus/model/labels"
	promparser "github.com/prometheus/prometheus/promql/parser"

	"github.com/radryc/doctor/internal/segment"
)

type noSeriesIndexBackend struct {
	*fakeLogEngineBackend
}

func (b *noSeriesIndexBackend) StreamMetricSeries(context.Context, string, segment.MetricQuery, time.Time, time.Time, func(segment.MetricSeriesMeta) error) error {
	return nil
}

type failingStreamMetricsBackend struct {
	*fakeLogEngineBackend
	seriesIndex bool
}

func (b *failingStreamMetricsBackend) StreamMetrics(ctx context.Context, tenant string, query segment.MetricQuery, from, to time.Time, yield func(segment.MetricPointRecord) error) error {
	if fakeMetricDiscoveryMode(query) == doctorMetricDiscoveryModeLabels {
		return errors.New("label discovery failed")
	}
	return b.fakeLogEngineBackend.StreamMetrics(ctx, tenant, query, from, to, yield)
}

func (b *failingStreamMetricsBackend) StreamMetricSeries(ctx context.Context, tenant string, query segment.MetricQuery, from, to time.Time, yield func(segment.MetricSeriesMeta) error) error {
	if b.seriesIndex {
		return nil
	}
	return b.fakeLogEngineBackend.StreamMetricSeries(ctx, tenant, query, from, to, yield)
}

func discoveryMetricFixture() []segment.MetricPointRecord {
	base := time.Now().UTC().Add(-time.Minute)
	return []segment.MetricPointRecord{
		{
			Tenant: "default", Service: "checkout", Partition: "p1", MetricName: "http_requests_total",
			Type: "sum", MetricType: "counter", Timestamp: base, HasValue: true, Value: 1,
			Attributes: map[string]string{"method": "GET", "guardian.pusher": "prod"},
		},
		{
			Tenant: "default", Service: "payments", Partition: "p1", MetricName: "process_cpu",
			Type: "gauge", MetricType: "gauge", Timestamp: base.Add(time.Second), HasValue: true, Value: 2,
			Attributes: map[string]string{"method": "POST"},
		},
	}
}

func TestPrometheusQuerierLabelNamesAndValues(t *testing.T) {
	fake := &failingStreamMetricsBackend{fakeLogEngineBackend: &fakeLogEngineBackend{metrics: discoveryMetricFixture()}}
	q := &doctorPromQuerier{backend: fake, tenant: "default", mint: time.Now().Add(-time.Hour).UnixMilli(), maxt: time.Now().Add(time.Hour).UnixMilli()}

	// LabelNames falls back to the series index when manifest discovery is
	// empty for the fake backend.
	names, _, err := q.LabelNames(context.Background(), nil)
	if err != nil || len(names) == 0 {
		t.Fatalf("label names = %v, %v", names, err)
	}

	values, _, err := q.LabelValues(context.Background(), "service", nil)
	if err != nil || len(values) == 0 {
		t.Fatalf("label values = %v, %v", values, err)
	}
	if values, _, err := q.LabelValues(context.Background(), "", nil); err != nil || len(values) != 0 {
		t.Fatalf("empty label values = %v, %v", values, err)
	}

	// Metric-name discovery is answered directly.
	metricNames, _, err := q.LabelValues(context.Background(), promlabels.MetricName, nil)
	if err != nil || len(metricNames) != 2 {
		t.Fatalf("metric names = %v, %v", metricNames, err)
	}

	// Dotted resource attributes are queried as well as the normalized name.
	if values, _, err := q.LabelValues(context.Background(), "guardian_pusher", nil); err != nil || len(values) == 0 {
		t.Fatalf("dotted values = %v, %v", values, err)
	}
}

func TestPrometheusQuerierSampleFallback(t *testing.T) {
	fake := &failingStreamMetricsBackend{fakeLogEngineBackend: &fakeLogEngineBackend{metrics: discoveryMetricFixture()}}
	q := &doctorPromQuerier{backend: fake, tenant: "default", mint: time.Now().Add(-time.Hour).UnixMilli(), maxt: time.Now().Add(time.Hour).UnixMilli()}

	names, _, err := q.LabelNames(context.Background(), nil)
	if err != nil || len(names) == 0 {
		t.Fatalf("names = %v, %v", names, err)
	}

	// A metric-name matcher exercises resolveRawMetricNames in the sample scan.
	matcher := promlabels.MustNewMatcher(promlabels.MatchEqual, promlabels.MetricName, "http_requests_total")
	maps, err := q.seriesLabelMaps(context.Background(), []*promlabels.Matcher{matcher})
	if err != nil || len(maps) != 1 {
		t.Fatalf("maps = %v, %v", maps, err)
	}

	// An exact service matcher narrows the sample scan.
	serviceMatcher := promlabels.MustNewMatcher(promlabels.MatchEqual, "service", "checkout")
	maps, err = q.seriesLabelMaps(context.Background(), []*promlabels.Matcher{serviceMatcher})
	if err != nil || len(maps) != 1 {
		t.Fatalf("service maps = %v, %v", maps, err)
	}
}

func TestPrometheusQuerierDiscoveryErrors(t *testing.T) {
	fake := &failingStreamMetricsBackend{fakeLogEngineBackend: &fakeLogEngineBackend{metrics: discoveryMetricFixture()}, seriesIndex: true}
	q := &doctorPromQuerier{backend: fake, tenant: "default", mint: time.Now().Add(-time.Hour).UnixMilli(), maxt: time.Now().Add(time.Hour).UnixMilli()}

	// Manifest discovery errors fall back to the series index.
	if names, _, err := q.LabelNames(context.Background(), nil); err != nil || len(names) == 0 {
		t.Fatalf("names = %v, %v", names, err)
	}
	if values, _, err := q.LabelValues(context.Background(), "service", nil); err != nil || len(values) == 0 {
		t.Fatalf("values = %v, %v", values, err)
	}
}

func TestFormulaHelpers(t *testing.T) {
	if !matcherMatchesAllMetricNames(promlabels.MustNewMatcher(promlabels.MatchRegexp, promlabels.MetricName, ".+")) {
		t.Fatal("regex .+ should match all")
	}
	if matcherMatchesAllMetricNames(promlabels.MustNewMatcher(promlabels.MatchEqual, promlabels.MetricName, "up")) {
		t.Fatal("equality must not match all")
	}
	if !matcherMatchesAllMetricNames(promlabels.MustNewMatcher(promlabels.MatchNotEqual, promlabels.MetricName, "")) {
		t.Fatal("!= \"\" matches all")
	}
	if !matcherMatchesAllMetricNames(promlabels.MustNewMatcher(promlabels.MatchNotRegexp, promlabels.MetricName, "")) {
		t.Fatal("!~ \"\" matches all")
	}
	if matcherMatchesAllMetricNames(promlabels.MustNewMatcher(promlabels.MatchNotRegexp, promlabels.MetricName, "up")) {
		t.Fatal("!~ up must not match all")
	}
	for _, value := range []string{"", ".+", ".*", "^.+$", "(?s).+"} {
		if !allMetricNameRegex(value) {
			t.Fatalf("%q should match all", value)
		}
	}
	if allMetricNameRegex("up") {
		t.Fatal("up should not match all")
	}
}

func TestFindBroadSelector(t *testing.T) {
	parse := func(raw string) promparser.Expr {
		expr, err := promparser.NewParser(promparser.Options{}).ParseExpr(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		return expr
	}
	broad := []string{
		`{__name__=~".+"}`,
		`rate({__name__=~".+"}[5m])`,
		`sum({__name__=~".+"})`,
		`({__name__=~".+"})`,
		`-{__name__=~".+"}`,
		`{__name__=~".+"} + 1`,
		`1 + {__name__=~".+"}`,
		`{__name__!=""}`,
	}
	for _, raw := range broad {
		if findBroadSelector(parse(raw)) == nil {
			t.Fatalf("%q not detected as broad", raw)
		}
	}
	narrow := []string{
		`up`,
		`{__name__="up"}`,
		`{service="checkout",__name__=~".+"}`,
	}
	for _, raw := range narrow {
		if findBroadSelector(parse(raw)) != nil {
			t.Fatalf("%q detected as broad", raw)
		}
	}

	if err := rejectBroadRangeSelector(parse(`{__name__=~".+"}`), time.Now(), time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("short range rejected: %v", err)
	}
	if err := rejectBroadRangeSelector(parse(`{__name__=~".+"}`), time.Now(), time.Now().Add(time.Hour)); !errors.Is(err, errBroadRangeSelector) {
		t.Fatalf("err = %v", err)
	}
	if err := rejectBroadRangeSelector(parse(`up`), time.Now(), time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("narrow selector rejected: %v", err)
	}
}

func TestPrefetchStoreQueryRows(t *testing.T) {
	body := `{"a":"x","b":1}` + "\n\n" + `{"a":"y","b":2}` + "\n"
	store, server := newPrefetchStoreTestServer(t, 200, body)
	rows, err := store.queryRows(context.Background(), "select 1")
	if err != nil || len(rows) != 2 || rows[0]["a"] != "x" {
		t.Fatalf("rows = %v, %v", rows, err)
	}
	_ = server

	t.Run("http error", func(t *testing.T) {
		store, _ := newPrefetchStoreTestServer(t, 500, "nope")
		if _, err := store.queryRows(context.Background(), "select 1"); err == nil {
			t.Fatal("expected HTTP error")
		}
	})

	t.Run("decode error", func(t *testing.T) {
		store, _ := newPrefetchStoreTestServer(t, 200, "{bad\n")
		if _, err := store.queryRows(context.Background(), "select 1"); err == nil {
			t.Fatal("expected decode error")
		}
	})

	t.Run("invalid endpoint", func(t *testing.T) {
		store := &ClickHousePrefetchStore{endpoint: "://bad"}
		if _, err := store.queryRows(context.Background(), "select 1"); err == nil {
			t.Fatal("expected URL error")
		}
	})
}

func TestPrefetchStoreValueCoercion(t *testing.T) {
	if got := asString("x"); got != "x" {
		t.Fatalf("asString = %q", got)
	}
	if got := asString(1); got != "" {
		t.Fatalf("asString non-string = %q", got)
	}
	cases := []struct {
		value any
		want  int64
	}{
		{int64(1), 1},
		{int(2), 2},
		{float64(3.9), 3},
		{"4", 4},
		{"bad", 0},
		{nil, 0},
	}
	for _, tc := range cases {
		if got := asInt64(tc.value); got != tc.want {
			t.Fatalf("asInt64(%v) = %d, want %d", tc.value, got, tc.want)
		}
	}
	floatCases := []struct {
		value any
		want  float64
	}{
		{1.5, 1.5},
		{int64(2), 2},
		{int(3), 3},
		{"4.5", 4.5},
		{"bad", 0},
		{nil, 0},
	}
	for _, tc := range floatCases {
		if got := asFloat64(tc.value); got != tc.want {
			t.Fatalf("asFloat64(%v) = %v, want %v", tc.value, got, tc.want)
		}
	}
	now := time.Now().UTC().Truncate(time.Second)
	if got := asTime(now.Format(time.RFC3339Nano)); !got.Equal(now) {
		t.Fatalf("asTime RFC3339 = %v", got)
	}
	if got := asTime("2026-01-02 03:04:05"); got.IsZero() {
		t.Fatal("asTime SQL format returned zero")
	}
	if got := asTime(1); !got.IsZero() {
		t.Fatalf("asTime(non-string) = %v", got)
	}
	if got := asTime("bad"); !got.IsZero() {
		t.Fatalf("asTime(bad) = %v", got)
	}

	m := rowToMap([]string{"a", "b", "c"}, []any{1, "two"})
	if m["a"] != 1 || m["b"] != "two" {
		t.Fatalf("rowToMap = %v", m)
	}
	if _, ok := m["c"]; ok {
		t.Fatalf("missing column should be omitted: %v", m)
	}
}

func newPrefetchStoreTestServer(t *testing.T, status int, body string) (*ClickHousePrefetchStore, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	store := NewClickHousePrefetchStore(server.URL, "audit", "", "")
	store.client = server.Client()
	return store, server
}
