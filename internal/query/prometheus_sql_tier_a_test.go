package query

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/segment"
)

func TestHandleDuckDBSQLValidation(t *testing.T) {
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{}}

	cases := []struct {
		name   string
		method string
		body   string
		code   int
	}{
		{"method", http.MethodGet, "", http.StatusMethodNotAllowed},
		{"bad json", http.MethodPost, "{bad", http.StatusBadRequest},
		{"bad dataset", http.MethodPost, `{"dataset":"unknown","query":"select 1"}`, http.StatusBadRequest},
		{"missing query", http.MethodPost, `{"dataset":"logs"}`, http.StatusBadRequest},
		{"long query", http.MethodPost, `{"dataset":"logs","query":"` + strings.Repeat("a", 33*1024) + `"}`, http.StatusBadRequest},
		{"bad to", http.MethodPost, `{"dataset":"logs","query":"select 1","to":"nope"}`, http.StatusBadRequest},
		{"bad from", http.MethodPost, `{"dataset":"logs","query":"select 1","from":"nope"}`, http.StatusBadRequest},
		{"from after to", http.MethodPost, `{"dataset":"logs","query":"select 1","from":"2026-01-02T00:00:00Z","to":"2026-01-01T00:00:00Z"}`, http.StatusBadRequest},
		{"range too wide", http.MethodPost, `{"dataset":"logs","query":"select 1","from":"2026-01-01T00:00:00Z","to":"2026-01-10T00:00:00Z"}`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "/v1/sql/query", bytes.NewBufferString(tc.body))
			rec := httptest.NewRecorder()
			svc.handleDuckDBSQL(rec, req)
			if rec.Code != tc.code {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tc.code, rec.Body.String())
			}
		})
	}
}

func TestHandleDuckDBSQLSuccess(t *testing.T) {
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{}}
	body := `{"dataset":"traces","query":"select 1","limit":99999,"from":"2026-01-01T00:00:00Z","to":"2026-01-01T01:00:00Z"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/sql/query?tenant=default", bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	svc.handleDuckDBSQL(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("cache-control = %q", got)
	}
	var resp duckDBSQLResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Dataset != "traces" || resp.Nodes == nil || resp.Restricted {
		t.Fatalf("resp = %+v", resp)
	}
}

func TestDuckDBScopeAndErrorStatus(t *testing.T) {
	svc := &Service{}
	for _, dataset := range []string{"logs", "traces", "metrics", "other"} {
		visible, restricted := svc.duckDBScope(t.Context(), dataset)
		if visible != nil || restricted {
			t.Fatalf("%s scope = %v, %v", dataset, visible, restricted)
		}
	}

	cases := map[string]int{
		"permission denied":              http.StatusForbidden,
		"unauthenticated":                http.StatusForbidden,
		"internal-only dataset":          http.StatusForbidden,
		"requires an access policy":      http.StatusForbidden,
		"access policy is not available": http.StatusForbidden,
		"forbidden view":                 http.StatusBadRequest,
		"only select statements":         http.StatusBadRequest,
		"single statement only":          http.StatusBadRequest,
		"may not read":                   http.StatusBadRequest,
		"placeholders are not allowed":   http.StatusBadRequest,
		"unsupported dataset":            http.StatusBadRequest,
		"query is empty":                 http.StatusBadRequest,
		"query exceeds limit":            http.StatusBadRequest,
		"time range too wide":            http.StatusBadRequest,
		"must be before":                 http.StatusBadRequest,
		"narrow the time range":          http.StatusBadRequest,
		"unknown failure":                http.StatusBadGateway,
	}
	for message, want := range cases {
		if got := duckDBSQLErrorStatus(errString(message)); got != want {
			t.Fatalf("%q status = %d, want %d", message, got, want)
		}
	}
}

type errString string

func (e errString) Error() string { return string(e) }

func sqlTime(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func TestParseSQLTime(t *testing.T) {
	fallback := time.Unix(100, 0).UTC()
	if got, err := parseSQLTime("", fallback); err != nil || !got.Equal(fallback) {
		t.Fatalf("empty = %v, %v", got, err)
	}
	if _, err := parseSQLTime("bad", fallback); err == nil {
		t.Fatal("expected parse error")
	}
	want := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if got, err := parseSQLTime("2026-01-02T03:04:05Z", fallback); err != nil || !got.Equal(want) {
		t.Fatalf("parsed = %v, %v", got, err)
	}
}

func TestHandlePrometheusQueryExemplars(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	backend := &fakeLogEngineBackend{metrics: []segment.MetricPointRecord{
		{
			Tenant: "default", Service: "checkout", MetricName: "http_requests_total",
			Type: "sum", MetricType: "counter", Timestamp: base.Add(-time.Minute),
			Value: 3, HasValue: true, TraceID: "trace-a", SpanID: "span-a",
		},
		{
			Tenant: "default", Service: "checkout", MetricName: "http_requests_total",
			Type: "sum", MetricType: "counter", Timestamp: base.Add(-30 * time.Second),
			Value: 4, HasValue: true, TraceID: "trace-b", SpanID: "span-b",
		},
		{
			Tenant: "default", Service: "checkout", MetricName: "http_requests_total",
			Type: "sum", MetricType: "counter", Timestamp: base.Add(-15 * time.Second),
			Value: 5, HasValue: true,
		},
	}}
	svc := &Service{defaultTenant: "default", logEngine: backend}

	params := url.Values{}
	params.Set("query", "http_requests_total")
	params.Set("start", base.Add(-5*time.Minute).Format(time.RFC3339Nano))
	params.Set("end", base.Format(time.RFC3339Nano))
	req := httptest.NewRequest(http.MethodGet, "/api/v1/query_exemplars?"+params.Encode(), nil)
	rec := httptest.NewRecorder()
	svc.handlePrometheusQueryExemplars(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Status string `json:"status"`
		Data   []struct {
			SeriesLabels map[string]string `json:"seriesLabels"`
			Exemplars    []map[string]any  `json:"exemplars"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Status != "success" || len(resp.Data) != 1 {
		t.Fatalf("resp = %+v", resp)
	}
	if len(resp.Data[0].Exemplars) != 2 {
		t.Fatalf("exemplars = %+v", resp.Data[0].Exemplars)
	}
	if resp.Data[0].Exemplars[0]["labels"].(map[string]any)["trace_id"] != "trace-a" {
		t.Fatalf("first exemplar = %+v", resp.Data[0].Exemplars[0])
	}

	// A query with no selectors returns an empty success list.
	params.Set("query", "vector(1)")
	req = httptest.NewRequest(http.MethodGet, "/api/v1/query_exemplars?"+params.Encode(), nil)
	rec = httptest.NewRecorder()
	svc.handlePrometheusQueryExemplars(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"data":[]`) {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestHandlePrometheusQueryExemplarsErrors(t *testing.T) {
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{}}
	cases := []struct {
		name  string
		query string
		code  int
	}{
		{"missing query", "?", http.StatusBadRequest},
		{"bad end", "?query=up&end=nope", http.StatusBadRequest},
		{"bad start", "?query=up&start=nope&end=" + url.QueryEscape(time.Now().UTC().Format(time.RFC3339)), http.StatusBadRequest},
		{"bad promql", "?query=" + url.QueryEscape("!!!") + "&start=" + url.QueryEscape(time.Now().Add(-time.Hour).Format(time.RFC3339)) + "&end=" + url.QueryEscape(time.Now().Format(time.RFC3339)), http.StatusBadRequest},
		{"reversed range", "?query=up&start=" + url.QueryEscape(time.Now().Format(time.RFC3339)) + "&end=" + url.QueryEscape(time.Now().Add(-time.Hour).Format(time.RFC3339)), http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			svc.handlePrometheusQueryExemplars(rec, httptest.NewRequest(http.MethodGet, "/api/v1/query_exemplars"+tc.query, nil))
			if rec.Code != tc.code {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tc.code, rec.Body.String())
			}
		})
	}
}

func TestParseTraceQLMetricsQuery(t *testing.T) {
	valid := []string{
		`{ resource.service.name = "checkout" } | rate()`,
		`{ resource.service.name = "checkout" } | count_over_time() by (resource.service.name, span.name)`,
		`{ resource.service.name = "checkout" } | quantile_over_time(duration, 0.5, 0.95)`,
		`{ resource.service.name = "checkout" } | rate() by (.service.name) with (sample=true)`,
	}
	for _, raw := range valid {
		query, err := parseTraceQLMetricsQuery(raw)
		if err != nil {
			t.Fatalf("%q: %v", raw, err)
		}
		if query.Function == "" {
			t.Fatalf("%q: missing function", raw)
		}
	}

	invalid := []string{
		`resource.service.name = "checkout" | rate()`,
		`{ resource.service.name = "checkout" `,
		`{ resource.service.name = "checkout" }`,
		`{ resource.service.name = "checkout" } | unknown()`,
		`{ resource.service.name = "checkout" } | rate(1)`,
		`{ resource.service.name = "checkout" } | quantile_over_time(duration)`,
		`{ resource.service.name = "checkout" } | quantile_over_time(1, 0.5)`,
		`{ resource.service.name = "checkout" } | quantile_over_time(duration, 1.5)`,
		`{ resource.service.name = "checkout" } | rate( by (`,
		`{ resource.service.name = "checkout" } | rate() by`,
		`{ resource.service.name = "checkout" } | rate() with bad`,
		`{ resource.service.name = "checkout" } | rate() nonsense`,
		`{ resource.service.name = "checkout" } | rate() by (a,b,c,d,e,f,g,h,i)`,
	}
	for _, raw := range invalid {
		if _, err := parseTraceQLMetricsQuery(raw); err == nil {
			t.Fatalf("%q: expected error", raw)
		}
	}
}

func TestTraceQLMetricsEvaluation(t *testing.T) {
	now := time.Now().UTC().Add(-time.Minute)
	span := func(id string, offset time.Duration, duration time.Duration, svc string) segment.TraceRecord {
		return segment.TraceRecord{
			Tenant: "default", TraceID: id, SpanID: id + "-span", Service: svc,
			Name:      "op",
			StartTime: now.Add(offset), EndTime: now.Add(offset + duration),
			Attributes: map[string]string{"http.method": "GET"},
		}
	}
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{traces: []segment.TraceRecord{
		span("a", 0, 100*time.Millisecond, "checkout"),
		span("b", 10*time.Second, 200*time.Millisecond, "checkout"),
		span("c", 20*time.Second, 300*time.Millisecond, "payments"),
	}}}
	ctx := t.Context()
	from := now.Add(-time.Second)
	to := now.Add(2 * time.Minute)

	query := traceQLMetricsQuery{Function: "rate", GroupBy: []traceQLGroupBy{{Label: "service", Key: "service"}}}
	rangeResp, err := svc.evaluateTraceQLMetricsRange(ctx, "default", query, from, to, 30*time.Second)
	if err != nil {
		t.Fatalf("range: %v", err)
	}
	if len(rangeResp.Series) == 0 {
		t.Fatal("expected range series")
	}

	query.Function = "count_over_time"
	instant, err := svc.evaluateTraceQLMetricsInstant(ctx, "default", query, from, to)
	if err != nil {
		t.Fatalf("instant: %v", err)
	}
	if len(instant.Series) == 0 {
		t.Fatal("expected instant series")
	}

	query = traceQLMetricsQuery{
		Function:  "quantile_over_time",
		Quantiles: []float64{0.5, 0.9},
		GroupBy:   []traceQLGroupBy{{Label: "service", Key: "service"}},
	}
	if _, err := svc.evaluateTraceQLMetricsRange(ctx, "default", query, from, to, time.Minute); err != nil {
		t.Fatalf("quantile range: %v", err)
	}
	if _, err := svc.evaluateTraceQLMetricsInstant(ctx, "default", query, from, to); err != nil {
		t.Fatalf("quantile instant: %v", err)
	}

	// Too many steps is rejected.
	if _, err := svc.evaluateTraceQLMetricsRange(ctx, "default", query, from, to, time.Millisecond); err == nil {
		t.Fatal("expected bucket limit error")
	}
}

func TestQuantileDuration(t *testing.T) {
	if got := quantileDuration(nil, 0.5); got != 0 {
		t.Fatalf("empty = %v", got)
	}
	durations := []time.Duration{3 * time.Second, time.Second, 2 * time.Second}
	if got := quantileDuration(durations, 0); got != float64(time.Second) {
		t.Fatalf("q=0 -> %v", got)
	}
	if got := quantileDuration(durations, 1); got != float64(3*time.Second) {
		t.Fatalf("q=1 -> %v", got)
	}
	// Linear interpolation between the two middle values.
	if got := quantileDuration(durations, 0.25); got != float64(1500*time.Millisecond) {
		t.Fatalf("q=0.25 -> %v", got)
	}
	if got := quantileDuration([]time.Duration{time.Second, 2 * time.Second}, 0.5); got != float64(1500*time.Millisecond) {
		t.Fatalf("even q=0.5 -> %v", got)
	}
}

func TestSpanDurationOf(t *testing.T) {
	if got := spanDurationOf(segment.TraceRecord{}); got != 0 {
		t.Fatalf("zero = %v", got)
	}
	start := time.Now()
	if got := spanDurationOf(segment.TraceRecord{StartTime: start, EndTime: start.Add(-time.Second)}); got != 0 {
		t.Fatalf("negative = %v", got)
	}
	if got := spanDurationOf(segment.TraceRecord{StartTime: start, EndTime: start.Add(time.Second)}); got != time.Second {
		t.Fatalf("positive = %v", got)
	}
}

func TestDefaultTraceQLMetricsStep(t *testing.T) {
	from := time.Unix(0, 0)
	if got := defaultTraceQLMetricsStep(from, from.Add(30*time.Second)); got != 100*time.Millisecond {
		t.Fatalf("sub-minute step = %v", got)
	}
	if got := defaultTraceQLMetricsStep(from, from.Add(time.Hour)); got <= 0 {
		t.Fatalf("hour step = %v", got)
	}
}
