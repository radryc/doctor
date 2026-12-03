package query

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/proxy"
	"github.com/radryc/doctor/internal/segment"
)

func TestHandlePrometheusQueryRangeViaRouter(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{metrics: []segment.MetricPointRecord{
		{Tenant: "default", Service: "checkout", MetricName: "http_requests_total", Type: "sum", MetricType: "counter", Timestamp: now.Add(-time.Minute), HasValue: true, Value: 2},
	}}}
	svc.SetProxyRouter(newProxyTestRouter(t, svc))

	start := now.Add(-15 * time.Minute).Format(time.RFC3339)
	end := now.Format(time.RFC3339)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/query_range?query=http_requests_total&start="+start+"&end="+end+"&step=60", nil)
	rec := httptest.NewRecorder()
	svc.handlePrometheusQueryRange(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Status string `json:"status"`
		Data   struct {
			ResultType string `json:"resultType"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Status != "success" || payload.Data.ResultType != "matrix" {
		t.Fatalf("payload = %+v", payload)
	}

	// Parse errors from the router are 400s.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/query_range?query=%21%21%21&start="+start+"&end="+end+"&step=60", nil)
	rec = httptest.NewRecorder()
	svc.handlePrometheusQueryRange(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestMetricsRangeViaRouter(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{metrics: []segment.MetricPointRecord{
		{Tenant: "default", Service: "checkout", MetricName: "http_requests_total", Type: "sum", MetricType: "counter", Timestamp: now.Add(-time.Minute), HasValue: true, Value: 2},
	}}}
	svc.SetProxyRouter(newProxyTestRouter(t, svc))

	data, _, _, err := svc.metricsRangeViaRouter(t.Context(), "default", "http_requests_total", now.Add(-15*time.Minute), now, time.Minute, signalIdentity{})
	if err != nil {
		t.Fatalf("metricsRangeViaRouter: %v", err)
	}
	if data == nil {
		t.Fatal("expected range data")
	}

	if _, _, _, err := svc.metricsRangeViaRouter(t.Context(), "default", "!!!", now.Add(-15*time.Minute), now, time.Minute, signalIdentity{}); err == nil {
		t.Fatal("expected invalid query error")
	}
}

func TestWriteProxyWarnings(t *testing.T) {
	rec := httptest.NewRecorder()
	writeProxyWarnings(rec, nil)
	if rec.Header().Get("X-Doctor-Partial") != "" {
		t.Fatal("unexpected partial header")
	}

	writeProxyWarnings(rec, []proxy.Warning{
		{Backend: "aws", Message: "timeout"},
		{Backend: "monofs", Message: "access denied (observed)"},
		{Backend: "gcp", Message: "access denied (observed)"},
	})
	if got := rec.Header().Get("X-Doctor-Partial"); got == "" {
		t.Fatal("expected partial header")
	}
	if got := rec.Header().Get("X-Doctor-Access-Observed"); got != "2" {
		t.Fatalf("observed header = %q", got)
	}

	rec = httptest.NewRecorder()
	writeAggregationHeader(rec, proxy.QueryMeta{})
	if rec.Header().Get("X-Doctor-Federation-Aggregation") != "" {
		t.Fatal("unexpected aggregation header")
	}
	writeAggregationHeader(rec, proxy.QueryMeta{Aggregation: "global"})
	if got := rec.Header().Get("X-Doctor-Federation-Aggregation"); got != "global" {
		t.Fatalf("aggregation header = %q", got)
	}
}

func TestHandlePrometheusLabelValuesViaRouterMultiSource(t *testing.T) {
	router := proxy.NewRouter(proxy.RouterConfig{MaxInflight: 4, BackendTimeout: time.Second}, proxy.NewCompositeRegistry())
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{}}
	for _, backend := range []struct {
		name string
		kind string
		url  string
	}{
		{"doctor", proxy.KindMonoFS, ""},
		{"edge-aws", proxy.KindAWS, "http://edge-aws"},
		{"edge-gcp", proxy.KindGCP, "http://edge-gcp"},
	} {
		upstream := &discoveryTestUpstream{
			name:   backend.name,
			values: map[string][]string{"instance": {"i-1"}},
		}
		if err := router.Register(proxy.Backend{
			Name:    backend.name,
			Kind:    backend.kind,
			BaseURL: backend.url,
			Signals: []proxy.Signal{proxy.SignalMetrics},
			Policy:  proxy.PolicyAlways,
		}, proxy.Upstreams{Metrics: upstream}); err != nil {
			t.Fatalf("register %s: %v", backend.name, err)
		}
	}
	svc.SetProxyRouter(router)

	rec := httptest.NewRecorder()
	svc.handlePrometheusLabelValues(rec, httptest.NewRequest(http.MethodGet, "/api/v1/label/source/values?source=all", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data []string `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, value := range resp.Data {
		found[value] = true
	}
	// The local backend contributes doctor; the AWS and GCP registrations add
	// their provider names.
	if !found[proxy.SourceDoctor] || !found[proxy.SourceAWS] || !found[proxy.SourceGCP] {
		t.Fatalf("source values = %v", resp.Data)
	}

	// A source=doctor filter keeps only doctor values.
	rec = httptest.NewRecorder()
	svc.handlePrometheusLabelValues(rec, httptest.NewRequest(http.MethodGet, "/api/v1/label/instance/values?source=doctor", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
}
