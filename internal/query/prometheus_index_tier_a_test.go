package query

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	promlabels "github.com/prometheus/prometheus/model/labels"

	"github.com/radryc/doctor/internal/segment"
	awsstore "github.com/radryc/doctor/internal/store/aws"
)

func newPromQuerier(backend LogEngineBackend, synthesize bool) *doctorPromQuerier {
	now := time.Now().UTC()
	return &doctorPromQuerier{
		backend:              backend,
		tenant:               "default",
		synthesizeHistograms: synthesize,
		mint:                 now.Add(-time.Hour).UnixMilli(),
		maxt:                 now.Add(time.Hour).UnixMilli(),
	}
}

func TestBuildIndexNoMetricNameSelector(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	backend := &fakeLogEngineBackend{metrics: []segment.MetricPointRecord{
		{Tenant: "default", Service: "checkout", MetricName: "http_requests_total", Type: "sum", Timestamp: base, HasValue: true, Value: 1},
	}}
	q := newPromQuerier(backend, false)
	index, err := q.buildIndex(context.Background(), []*promlabels.Matcher{
		promlabels.MustNewMatcher(promlabels.MatchEqual, "service", "checkout"),
	})
	if err != nil || index == nil || len(index.series) != 1 {
		t.Fatalf("index = %+v, %v", index, err)
	}
}

func TestBuildIndexMissingMetricName(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	backend := &fakeLogEngineBackend{metrics: []segment.MetricPointRecord{
		{Tenant: "default", Service: "checkout", MetricName: "http_requests_total", Type: "sum", Timestamp: base, HasValue: true, Value: 1},
	}}
	q := newPromQuerier(backend, false)
	index, err := q.buildIndex(context.Background(), []*promlabels.Matcher{
		promlabels.MustNewMatcher(promlabels.MatchEqual, promlabels.MetricName, "missing_metric"),
	})
	if err != nil || index == nil || len(index.series) != 0 {
		t.Fatalf("index = %+v, %v", index, err)
	}
}

func TestBuildIndexManyMetricNames(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	metrics := make([]segment.MetricPointRecord, 0, 40)
	for i := 0; i < 40; i++ {
		metrics = append(metrics, segment.MetricPointRecord{
			Tenant: "default", Service: "checkout", MetricName: fmt.Sprintf("wide_metric_%02d", i),
			Type: "sum", Timestamp: base, HasValue: true, Value: float64(i),
		})
	}
	backend := &fakeLogEngineBackend{metrics: metrics}
	q := newPromQuerier(backend, false)
	index, err := q.buildIndex(context.Background(), []*promlabels.Matcher{
		promlabels.MustNewMatcher(promlabels.MatchRegexp, promlabels.MetricName, "wide_metric_.*"),
	})
	if err != nil {
		t.Fatalf("buildIndex: %v", err)
	}
	if len(index.series) != 40 {
		t.Fatalf("series = %d, want 40", len(index.series))
	}
}

func TestBuildHistogramFamilyIndex(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	metrics := []segment.MetricPointRecord{
		{Tenant: "default", Service: "checkout", MetricName: "latency_seconds_bucket", Type: "histogram", MetricType: "histogram", Timestamp: base, HasValue: true, Value: 1, Attributes: map[string]string{"le": "0.5"}},
		{Tenant: "default", Service: "checkout", MetricName: "latency_seconds_bucket", Type: "histogram", MetricType: "histogram", Timestamp: base, HasValue: true, Value: 2, Attributes: map[string]string{"le": "1"}},
		{Tenant: "default", Service: "checkout", MetricName: "latency_seconds_bucket", Type: "histogram", MetricType: "histogram", Timestamp: base, HasValue: true, Value: 2, Attributes: map[string]string{"le": "+Inf"}},
		{Tenant: "default", Service: "checkout", MetricName: "latency_seconds_count", Type: "histogram", MetricType: "histogram", Timestamp: base, HasValue: true, Value: 2},
		{Tenant: "default", Service: "checkout", MetricName: "latency_seconds_sum", Type: "histogram", MetricType: "histogram", Timestamp: base, HasValue: true, Value: 1.5},
	}
	backend := &fakeLogEngineBackend{metrics: metrics}
	q := newPromQuerier(backend, true)
	index, ok, err := q.buildHistogramFamilyIndex(context.Background(), []*promlabels.Matcher{
		promlabels.MustNewMatcher(promlabels.MatchEqual, promlabels.MetricName, "latency_seconds"),
	}, time.Unix(0, 0), time.Now())
	if err != nil || !ok {
		t.Fatalf("histogram index ok=%v err=%v", ok, err)
	}
	if len(index.series) == 0 {
		t.Fatalf("index = %+v", index)
	}

	// A base name without a bucket sibling is not synthesized.
	if _, ok, err := q.buildHistogramFamilyIndex(context.Background(), []*promlabels.Matcher{
		promlabels.MustNewMatcher(promlabels.MatchEqual, promlabels.MetricName, "missing"),
	}, time.Unix(0, 0), time.Now()); err != nil || ok {
		t.Fatalf("missing family ok=%v err=%v", ok, err)
	}

	// No exact name matcher is not synthesized.
	if _, ok, err := q.buildHistogramFamilyIndex(context.Background(), nil, time.Unix(0, 0), time.Now()); err != nil || ok {
		t.Fatalf("nil matchers ok=%v err=%v", ok, err)
	}
}

func TestPrometheusDiscoveryAWSAndGCP(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	svc, _ := prometheusTierAService(t)
	svc.aws = &fakeAWSBackend{
		metricDescriptors: []awsstore.MetricDescriptor{{MetricName: "CPUUtilization", Namespace: "AWS/EC2"}},
		promResponse: map[string]any{
			"status": "success",
			"data":   []any{map[string]any{"__name__": "CPUUtilization", "InstanceId": "i-1"}},
		},
	}
	svc.gcp = &fakeGCPCatalogClient{names: []string{"run_googleapis_com_request_count"}}

	// Metric names from all providers are merged and searchable.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/label/__name__/values?source=all&q=CPU"+promRange(base), nil)
	rec := httptest.NewRecorder()
	svc.handlePrometheusLabelValues(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data []string `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, name := range resp.Data {
		if name == "CPUUtilization" {
			found = true
		}
	}
	if !found {
		t.Fatalf("data = %v", resp.Data)
	}

	// Non-metric label values from GCP are included.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/label/InstanceId/values?source=all&match%5B%5D="+url.QueryEscape(`CPUUtilization`)+promRange(base), nil)
	rec = httptest.NewRecorder()
	svc.handlePrometheusLabelValues(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	found = false
	for _, value := range resp.Data {
		if value == "i-1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("values = %v", resp.Data)
	}
}

func TestPrometheusMetadataIncludesAWS(t *testing.T) {
	svc, base := prometheusTierAService(t)
	svc.aws = &fakeAWSBackend{metricDescriptors: []awsstore.MetricDescriptor{{MetricName: "Invocations", Namespace: "AWS/Lambda"}}}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/metadata"+promRange(base), nil)
	rec := httptest.NewRecorder()
	svc.handlePrometheusMetadata(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data map[string][]map[string]string `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if _, ok := resp.Data["Invocations"]; !ok {
		t.Fatalf("metadata = %v", resp.Data)
	}
}

func TestPrometheusMetadataFamilyCoverage(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	backend := &fakeLogEngineBackend{metrics: []segment.MetricPointRecord{
		{MetricName: "latency_seconds_bucket", Service: "api", MetricType: "histogram", Timestamp: base, HasValue: true, Value: 1, Description: "Latency", Unit: "s"},
		{MetricName: "latency_seconds_count", Service: "api", MetricType: "histogram", Timestamp: base, HasValue: true, Value: 1},
		{MetricName: "latency_seconds_sum", Service: "api", MetricType: "histogram", Timestamp: base, HasValue: true, Value: 1},
	}}
	svc := &Service{defaultTenant: "default", logEngine: backend}
	rec := httptest.NewRecorder()
	svc.handlePrometheusMetadata(rec, httptest.NewRequest(http.MethodGet, "/api/v1/metadata", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data map[string][]map[string]string `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if _, ok := resp.Data["latency_seconds"]; !ok {
		t.Fatalf("metadata = %v", resp.Data)
	}
}
