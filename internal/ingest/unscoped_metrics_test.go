package ingest

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/radryc/doctor/internal/segment"
)

func TestFilterUnscopedMetrics(t *testing.T) {
	record := func(partition string) segment.MetricPointRecord {
		return segment.MetricPointRecord{Tenant: "t", MetricName: "m", Partition: partition}
	}
	cases := []struct {
		name          string
		in            []segment.MetricPointRecord
		wantKept      int
		wantRejected  int
		wantPartition []string
	}{
		{name: "empty", in: nil, wantKept: 0, wantRejected: 0},
		{name: "all scoped", in: []segment.MetricPointRecord{record("a"), record("b")}, wantKept: 2, wantRejected: 0, wantPartition: []string{"a", "b"}},
		{name: "all unscoped", in: []segment.MetricPointRecord{record(""), record("")}, wantKept: 0, wantRejected: 2},
		{name: "whitespace is unscoped", in: []segment.MetricPointRecord{record("  ")}, wantKept: 0, wantRejected: 1},
		{name: "mixed", in: []segment.MetricPointRecord{record("a"), record(""), record("b")}, wantKept: 2, wantRejected: 1, wantPartition: []string{"a", "b"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kept, rejected := filterUnscopedMetrics(tc.in)
			if len(kept) != tc.wantKept || len(rejected) != tc.wantRejected {
				t.Fatalf("kept=%d rejected=%d, want kept=%d rejected=%d", len(kept), len(rejected), tc.wantKept, tc.wantRejected)
			}
			for i, want := range tc.wantPartition {
				if kept[i].Partition != want {
					t.Fatalf("kept[%d].Partition = %q, want %q", i, kept[i].Partition, want)
				}
			}
		})
	}
}

func TestFilterUnscopedMetricsDoesNotMutateInput(t *testing.T) {
	in := []segment.MetricPointRecord{
		{Tenant: "t", MetricName: "a", Partition: "p"},
		{Tenant: "t", MetricName: "b", Partition: ""},
	}
	_, _ = filterUnscopedMetrics(in)
	if in[0].Partition != "p" || in[1].Partition != "" {
		t.Fatalf("input mutated: %+v", in)
	}
}

func otlpMetricBody(partition string) string {
	attrs := `{"key": "service.name", "value": {"stringValue": "payments.app"}}`
	if partition != "" {
		attrs += fmt.Sprintf(`,{"key": "guardian.partition", "value": {"stringValue": %q}}`, partition)
	}
	return fmt.Sprintf(`{
	  "resourceMetrics": [{
	    "resource": {"attributes": [%s]},
	    "scopeMetrics": [{"metrics": [{
	      "name": "http_requests_total",
	      "unit": "1",
	      "gauge": {"dataPoints": [{"asDouble": 1, "timeUnixNano": "1700000000000000000"}]}
	    }]}]
	  }]
	}`, attrs)
}

func postMetrics(t *testing.T, svc *Service, body string) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/metrics", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	svc.handleHTTPMetrics(rec, req)
	return rec.Code
}

func TestIngestMetricsAllowsUnscopedByDefault(t *testing.T) {
	writer := &otlpJSONCaptureWriter{}
	svc := NewService("X-Doctor-Tenant", "default", writer, nil)
	if code := postMetrics(t, svc, otlpMetricBody("")); code != http.StatusAccepted {
		t.Fatalf("status = %d", code)
	}
	if len(writer.metrics) != 1 {
		t.Fatalf("default must accept unscoped metrics: got %d", len(writer.metrics))
	}
}

func TestIngestMetricsRejectsUnscopedWhenDisabled(t *testing.T) {
	writer := &otlpJSONCaptureWriter{}
	svc := NewService("X-Doctor-Tenant", "default", writer, nil)
	svc.SetAllowUnscopedMetrics(false)
	if code := postMetrics(t, svc, otlpMetricBody("")); code != http.StatusAccepted {
		t.Fatalf("status = %d", code)
	}
	if len(writer.metrics) != 0 {
		t.Fatalf("expected unscoped metric dropped, got %d", len(writer.metrics))
	}
}

func TestIngestMetricsAcceptsScopedWhenDisabled(t *testing.T) {
	writer := &otlpJSONCaptureWriter{}
	svc := NewService("X-Doctor-Tenant", "default", writer, nil)
	svc.SetAllowUnscopedMetrics(false)
	if code := postMetrics(t, svc, otlpMetricBody("payments")); code != http.StatusAccepted {
		t.Fatalf("status = %d", code)
	}
	if len(writer.metrics) != 1 {
		t.Fatalf("expected scoped metric kept, got %d", len(writer.metrics))
	}
	if got := writer.metrics[0].Partition; got != "payments" {
		t.Fatalf("partition = %q, want payments", got)
	}
}

func TestIngestMetricsPartitionFromNamespace(t *testing.T) {
	// FlattenMetrics falls back to k8s.namespace.name, so a namespace-only
	// resource is scoped and survives the rejection switch.
	writer := &otlpJSONCaptureWriter{}
	svc := NewService("X-Doctor-Tenant", "default", writer, nil)
	svc.SetAllowUnscopedMetrics(false)
	body := `{
	  "resourceMetrics": [{
	    "resource": {"attributes": [
	      {"key": "service.name", "value": {"stringValue": "payments.app"}},
	      {"key": "k8s.namespace.name", "value": {"stringValue": "payments"}}
	    ]},
	    "scopeMetrics": [{"metrics": [{
	      "name": "http_requests_total",
	      "gauge": {"dataPoints": [{"asDouble": 1, "timeUnixNano": "1700000000000000000"}]}
	    }]}]
	  }]
	}`
	if code := postMetrics(t, svc, body); code != http.StatusAccepted {
		t.Fatalf("status = %d", code)
	}
	if len(writer.metrics) != 1 {
		t.Fatalf("expected namespace-scoped metric kept, got %d", len(writer.metrics))
	}
}

func TestIngestMetricsMixedBatch(t *testing.T) {
	writer := &otlpJSONCaptureWriter{}
	svc := NewService("X-Doctor-Tenant", "default", writer, nil)
	svc.SetAllowUnscopedMetrics(false)
	// Two resources: one scoped, one unscoped, in a single request.
	body := `{
	  "resourceMetrics": [
	    {"resource": {"attributes": [{"key": "service.name", "value": {"stringValue": "a"}}, {"key": "guardian.partition", "value": {"stringValue": "p1"}}]},
	     "scopeMetrics": [{"metrics": [{"name": "m", "gauge": {"dataPoints": [{"asDouble": 1, "timeUnixNano": "1700000000000000000"}]}}]}]},
	    {"resource": {"attributes": [{"key": "service.name", "value": {"stringValue": "b"}}]},
	     "scopeMetrics": [{"metrics": [{"name": "m", "gauge": {"dataPoints": [{"asDouble": 1, "timeUnixNano": "1700000000000000000"}]}}]}]}
	  ]
	}`
	if code := postMetrics(t, svc, body); code != http.StatusAccepted {
		t.Fatalf("status = %d", code)
	}
	if len(writer.metrics) != 1 {
		t.Fatalf("expected 1 kept metric, got %d", len(writer.metrics))
	}
	if got := writer.metrics[0].Partition; got != "p1" {
		t.Fatalf("partition = %q, want p1", got)
	}
}

func BenchmarkFilterUnscopedMetrics(b *testing.B) {
	const n = 1024
	records := make([]segment.MetricPointRecord, n)
	for i := range records {
		part := "p"
		if i%4 == 0 {
			part = ""
		}
		records[i] = segment.MetricPointRecord{Tenant: "t", MetricName: "m", Partition: part}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = filterUnscopedMetrics(records)
	}
}

func BenchmarkIngestMetricsScopedFilter(b *testing.B) {
	writer := &otlpJSONCaptureWriter{}
	svc := NewService("X-Doctor-Tenant", "default", writer, nil)
	svc.SetAllowUnscopedMetrics(false)
	body := otlpMetricBody("payments")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		writer.metrics = writer.metrics[:0]
		req := httptest.NewRequest(http.MethodPost, "/v1/metrics", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		svc.handleHTTPMetrics(rec, req)
	}
}
