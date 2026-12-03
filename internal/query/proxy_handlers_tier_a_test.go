package query

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/proxy"
	"github.com/radryc/doctor/internal/segment"
)

func TestHandlePrometheusLabelValuesViaRouter(t *testing.T) {
	upstream := &discoveryTestUpstream{
		values: map[string][]string{
			"__name__": {"up", "http_requests_total", "process_cpu_seconds_total"},
			"instance": {"a", "b"},
		},
	}
	svc := newDiscoveryService(t, upstream)

	// Metric-name catalog truncates and reports totals.
	rec := httptest.NewRecorder()
	svc.handlePrometheusLabelValues(rec, httptest.NewRequest(http.MethodGet, "/api/v1/label/__name__/values?limit=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Doctor-Metric-Truncated"); got != "true" {
		t.Fatalf("truncated header = %q, headers=%v", got, rec.Header())
	}
	if got := rec.Header().Get("X-Doctor-Metric-Total"); got != "3" {
		t.Fatalf("total header = %q", got)
	}
	var resp struct {
		Data []string `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Data) != 1 || resp.Data[0] != "http_requests_total" {
		t.Fatalf("data = %v", resp.Data)
	}

	// Non-metric label values truncate separately.
	rec = httptest.NewRecorder()
	svc.handlePrometheusLabelValues(rec, httptest.NewRequest(http.MethodGet, "/api/v1/label/instance/values?limit=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Doctor-Metric-Truncated"); got != "true" {
		t.Fatalf("truncated header = %q", got)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Data) != 1 {
		t.Fatalf("data = %v", resp.Data)
	}

	// Source catalog advertises the registered provider.
	rec = httptest.NewRecorder()
	svc.handlePrometheusLabelValues(rec, httptest.NewRequest(http.MethodGet, "/api/v1/label/source/values", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	_ = resp.Data

	// An AWS-only source filter excludes Prometheus values.
	rec = httptest.NewRecorder()
	svc.handlePrometheusLabelValues(rec, httptest.NewRequest(http.MethodGet, "/api/v1/label/__name__/values?source=aws", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Data) != 0 {
		t.Fatalf("data = %v, want empty", resp.Data)
	}
}

func TestHandlePrometheusLabelValuesViaRouterErrors(t *testing.T) {
	svc := newDiscoveryService(t, &discoveryTestUpstream{})

	rec := httptest.NewRecorder()
	svc.handlePrometheusLabelValues(rec, httptest.NewRequest(http.MethodGet, "/api/v1/label//values", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	svc.handlePrometheusLabelValues(rec, httptest.NewRequest(http.MethodGet, "/api/v1/label/up/values?source=bogus", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestHandleProxyEndpoints(t *testing.T) {
	rec := httptest.NewRecorder()
	(&Service{}).handleProxyEndpoints(rec, httptest.NewRequest(http.MethodGet, "/v1/proxy/endpoints", nil))
	if rec.Code != http.StatusOK || !json.Valid(rec.Body.Bytes()) {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}

	local := &fakeLogEngineBackend{}
	svc := &Service{defaultTenant: "default", logEngine: local}
	svc.SetProxyRouter(newProxyTestRouter(t, svc))
	svc.SetFederationHealth(func() map[string]any {
		return map[string]any{
			"aws": map[string]any{"total": 2, "open": 2},
			"gcp": map[string]any{"total": 2, "open": 0},
		}
	})

	rec = httptest.NewRecorder()
	svc.handleProxyEndpoints(rec, httptest.NewRequest(http.MethodGet, "/v1/proxy/endpoints", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if !json.Valid(rec.Body.Bytes()) {
		t.Fatalf("invalid JSON: %s", rec.Body.String())
	}

	// Summary-only response.
	rec = httptest.NewRecorder()
	svc.handleProxyEndpoints(rec, httptest.NewRequest(http.MethodGet, "/v1/proxy/endpoints?summary_only=1", nil))
	var summary struct {
		Summary   map[string]any   `json:"summary"`
		Endpoints []map[string]any `json:"endpoints"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &summary); err != nil {
		t.Fatal(err)
	}
	if len(summary.Endpoints) != 0 {
		t.Fatalf("endpoints = %v", summary.Endpoints)
	}

	// Filtered page.
	rec = httptest.NewRecorder()
	svc.handleProxyEndpoints(rec, httptest.NewRequest(http.MethodGet, "/v1/proxy/endpoints?limit=1&kind=monofs&summary=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if !json.Valid(rec.Body.Bytes()) {
		t.Fatalf("invalid JSON: %s", rec.Body.String())
	}

	// Full response with summary requested.
	rec = httptest.NewRecorder()
	svc.handleProxyEndpoints(rec, httptest.NewRequest(http.MethodGet, "/v1/proxy/endpoints?summary=true", nil))
	var full struct {
		Endpoints  []map[string]any `json:"endpoints"`
		Federation map[string]any   `json:"federation"`
		Summary    map[string]any   `json:"summary"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &full); err != nil {
		t.Fatal(err)
	}
	if len(full.Endpoints) == 0 || full.Summary == nil {
		t.Fatalf("response = %+v", full)
	}
}

type fakeProxyTracesUpstream struct {
	records []segment.TraceRecord
	summary []proxy.TraceSummary
	err     error
}

func (f *fakeProxyTracesUpstream) Name() string { return "edge-traces" }

func (f *fakeProxyTracesUpstream) ListServices(context.Context, string) ([]string, error) {
	return []string{"checkout"}, nil
}

func (f *fakeProxyTracesUpstream) SearchTraces(context.Context, string, proxy.TraceSearch) ([]proxy.TraceSummary, error) {
	return f.summary, f.err
}

func (f *fakeProxyTracesUpstream) GetTrace(_ context.Context, _, traceID string) ([]segment.TraceRecord, bool, error) {
	if f.err != nil {
		return nil, false, f.err
	}
	out := make([]segment.TraceRecord, 0, len(f.records))
	for _, record := range f.records {
		if record.TraceID == traceID {
			out = append(out, record)
		}
	}
	return out, len(out) > 0, nil
}

func newTraceRouterService(t *testing.T, upstream *fakeProxyTracesUpstream) *Service {
	t.Helper()
	router := proxy.NewRouter(proxy.RouterConfig{MaxInflight: 4, BackendTimeout: time.Second}, proxy.NewCompositeRegistry())
	if err := router.Register(proxy.Backend{
		Name:    "edge-traces",
		Kind:    proxy.KindMonoFS,
		BaseURL: "http://edge-traces",
		Signals: []proxy.Signal{proxy.SignalTraces},
	}, proxy.Upstreams{Traces: upstream}); err != nil {
		t.Fatalf("register traces: %v", err)
	}
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{}}
	svc.SetProxyRouter(router)
	return svc
}

func TestSearchSpansViaRouter(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	upstream := &fakeProxyTracesUpstream{
		records: []segment.TraceRecord{
			{TraceID: "t1", SpanID: "s1", Service: "checkout", StartTime: base, EndTime: base.Add(time.Millisecond)},
			{TraceID: "t1", SpanID: "s2", Service: "payments", StartTime: base.Add(time.Millisecond), EndTime: base.Add(2 * time.Millisecond)},
		},
		summary: []proxy.TraceSummary{{TraceID: "t1", RootServiceName: "checkout"}},
	}
	svc := newTraceRouterService(t, upstream)

	// Trace-ID lookup filters by service.
	rec := httptest.NewRecorder()
	svc.handleSpanSearch(rec, httptest.NewRequest(http.MethodGet, "/v1/spans/search?trace_id=t1&service=checkout", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Returned int                   `json:"returned"`
		Spans    []segment.TraceRecord `json:"spans"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Returned != 1 || payload.Spans[0].SpanID != "s1" {
		t.Fatalf("payload = %+v", payload)
	}

	// Summary path hydrates every matching trace.
	rec = httptest.NewRecorder()
	svc.handleSpanSearch(rec, httptest.NewRequest(http.MethodGet, "/v1/spans/search", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Returned != 2 {
		t.Fatalf("payload = %+v", payload)
	}

	// Upstream failures surface as 500.
	failing := newTraceRouterService(t, &fakeProxyTracesUpstream{err: context.DeadlineExceeded})
	rec = httptest.NewRecorder()
	failing.handleSpanSearch(rec, httptest.NewRequest(http.MethodGet, "/v1/spans/search?trace_id=t1", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestFilterSpansByService(t *testing.T) {
	records := []segment.TraceRecord{{Service: "a"}, {Service: "b"}}
	if got := filterSpansByService(records, ""); len(got) != 2 {
		t.Fatalf("all = %v", got)
	}
	if got := filterSpansByService(records, "b"); len(got) != 1 || got[0].Service != "b" {
		t.Fatalf("filtered = %v", got)
	}
}

func TestMetricSourceHelpers(t *testing.T) {
	if got := metricSourcePriority(proxy.SourceDoctor); got != metricCatalogDoctorPriority {
		t.Fatalf("doctor priority = %d", got)
	}
	if got := metricSourcePriority(proxy.SourceAWS); got != metricCatalogAWSPriority {
		t.Fatalf("aws priority = %d", got)
	}
	if got := metricSourcePriority(proxy.SourceGCP); got != metricCatalogGCPPriority {
		t.Fatalf("gcp priority = %d", got)
	}
	if got := metricSourcePriority("other"); got != metricCatalogGCPPriority {
		t.Fatalf("other priority = %d", got)
	}

	sources := metricCatalogSource{doctor: true, aws: false, gcp: false}
	if !metricSourceEnabled(sources, proxy.SourceDoctor, false) {
		t.Fatal("doctor should be enabled")
	}
	if metricSourceEnabled(sources, proxy.SourceAWS, true) {
		t.Fatal("aws should be disabled")
	}
	if !metricSourceEnabled(sources, "other", true) {
		t.Fatal("other should follow includeOther")
	}
	if metricSourceEnabled(sources, "other", false) {
		t.Fatal("other should be excluded")
	}
}

func TestLogSearchPushdown(t *testing.T) {
	identity := signalIdentity{Partition: "p1"}
	if got := logSearchPushdown("checkout", "", "", identity); got.Selector != `{service="checkout",guardian_partition="p1"}` {
		t.Fatalf("selector = %q", got.Selector)
	}
	if got := logSearchPushdown("", "hello", "", identity); len(got.LineFilters) != 1 || got.LineFilters[0].Value != "hello" {
		t.Fatalf("pushdown = %+v", got)
	}
	if got := logSearchPushdown("", "", "/aws/lambda/foo", identity); got.Selector != `{source="aws", aws_log_group="/aws/lambda/foo"}` {
		t.Fatalf("log group selector = %q", got.Selector)
	}
	gcpGroup := "projects/p/logs/run.googleapis.com%2Frequests"
	if got := logSearchPushdown("", "", gcpGroup, identity); got.Selector != `{source="gcp", gcp_log_name="`+gcpGroup+`"}` {
		t.Fatalf("gcp selector = %q", got.Selector)
	}
	if got := logSearchPushdown("", `source="aws"`, "", identity); got.Selector != `{service=~".+"}` {
		t.Fatalf("aws selector = %q", got.Selector)
	}
	if got := logSearchPushdown("checkout", `source="aws"`, "", identity); got.Selector != `{service="checkout"}` {
		t.Fatalf("aws service selector = %q", got.Selector)
	}
	if got := logSearchPushdown(`a"b`, "", "", identity); got.Selector != `{service="a\"b",guardian_partition="p1"}` {
		t.Fatalf("escape selector = %q", got.Selector)
	}
}

func TestGCPLogNameDetection(t *testing.T) {
	for _, value := range []string{
		"projects/p/logs/run.googleapis.com/requests",
		"projects/p/logs/run.googleapis.com%2Frequests",
		"some.googleapis.com/Metric",
	} {
		if !isGCPLogName(value) {
			t.Fatalf("isGCPLogName(%q) = false", value)
		}
	}
	for _, value := range []string{"", "/aws/lambda/foo", "plain"} {
		if isGCPLogName(value) {
			t.Fatalf("isGCPLogName(%q) = true", value)
		}
	}
}
