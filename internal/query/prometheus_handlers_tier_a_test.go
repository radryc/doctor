package query

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/segment"
	awsstore "github.com/radryc/doctor/internal/store/aws"
)

func prometheusTierAService(t *testing.T) (*Service, time.Time) {
	t.Helper()
	base := time.Now().UTC().Add(-time.Minute)
	backend := &fakeLogEngineBackend{metrics: []segment.MetricPointRecord{
		{
			Tenant: "default", Service: "checkout", Partition: "p1", MetricName: "http_requests_total",
			Type: "sum", MetricType: "counter", Timestamp: base, HasValue: true, Value: 10,
			Attributes: map[string]string{"method": "GET"},
		},
		{
			Tenant: "default", Service: "payments", Partition: "p1", MetricName: "process_cpu_seconds_total",
			Type: "gauge", MetricType: "gauge", Timestamp: base, HasValue: true, Value: 2,
			Attributes: map[string]string{"method": "POST"},
		},
	}}
	return &Service{defaultTenant: "default", logEngine: backend}, base
}

func promRange(base time.Time) string {
	return "&start=" + url.QueryEscape(base.Add(-15*time.Minute).Format(time.RFC3339)) +
		"&end=" + url.QueryEscape(base.Add(time.Minute).Format(time.RFC3339))
}

func TestHandlePrometheusLabelsLocalAndAWS(t *testing.T) {
	svc, base := prometheusTierAService(t)

	// Local-only request still succeeds.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/labels"+strings.Replace(promRange(base), "&", "?", 1), nil)
	rec := httptest.NewRecorder()
	svc.handlePrometheusLabels(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	// With AWS enabled the source label is always surfaced.
	svc.aws = &fakeAWSBackend{promResponse: map[string]any{"status": "success", "data": []any{"InstanceId"}}}
	req = httptest.NewRequest(http.MethodGet, "/api/v1/labels?match%5B%5D="+url.QueryEscape(`{__name__="CPUUtilization"}`)+promRange(base), nil)
	rec = httptest.NewRecorder()
	svc.handlePrometheusLabels(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data []string `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	foundSource := false
	for _, name := range resp.Data {
		if name == labelSource {
			foundSource = true
		}
	}
	if !foundSource {
		t.Fatalf("labels = %v, want source", resp.Data)
	}

	// An unparseable selector is tolerated when AWS discovery is available.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/labels?match%5B%5D="+url.QueryEscape("{bad")+promRange(base), nil)
	rec = httptest.NewRecorder()
	svc.handlePrometheusLabels(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestHandlePrometheusLabelsBadSelector(t *testing.T) {
	svc, base := prometheusTierAService(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/labels?match%5B%5D="+url.QueryEscape("{bad")+promRange(base), nil)
	rec := httptest.NewRecorder()
	svc.handlePrometheusLabels(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestHandlePrometheusLabelValuesCatalog(t *testing.T) {
	svc, base := prometheusTierAService(t)
	svc.aws = &fakeAWSBackend{promResponse: map[string]any{"status": "success", "data": []any{"InstanceId"}}}

	// Metric-name catalog with search, limit and source=all.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/label/__name__/values?source=all&limit=1"+promRange(base), nil)
	rec := httptest.NewRecorder()
	svc.handlePrometheusLabelValues(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Doctor-Metric-Total"); got == "" {
		t.Fatal("expected metric total header")
	}
	if got := rec.Header().Get("X-Doctor-Metric-Truncated"); got != "true" {
		t.Fatalf("truncated header = %q", got)
	}
	var resp struct {
		Data []string `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Data) != 1 {
		t.Fatalf("data = %v", resp.Data)
	}

	// Non-metric label values merge AWS series values.
	svc.aws = &fakeAWSBackend{promResponse: map[string]any{
		"status": "success",
		"data": []any{
			map[string]any{"__name__": "CPUUtilization", "InstanceId": "i-1"},
		},
	}}
	req = httptest.NewRequest(http.MethodGet, "/api/v1/label/InstanceId/values?source=all&match%5B%5D="+url.QueryEscape(`CPUUtilization`)+promRange(base), nil)
	rec = httptest.NewRecorder()
	svc.handlePrometheusLabelValues(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Data) != 1 || resp.Data[0] != "i-1" {
		t.Fatalf("values = %v", resp.Data)
	}

	// The source label is synthesized from enabled providers.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/label/source/values?source=all"+promRange(base), nil)
	rec = httptest.NewRecorder()
	svc.handlePrometheusLabelValues(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Data) == 0 {
		t.Fatal("expected source values")
	}
}

func TestHandlePrometheusLabelValuesErrors(t *testing.T) {
	svc, base := prometheusTierAService(t)

	rec := httptest.NewRecorder()
	svc.handlePrometheusLabelValues(rec, httptest.NewRequest(http.MethodGet, "/api/v1/label/service", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	svc.handlePrometheusLabelValues(rec, httptest.NewRequest(http.MethodGet, "/api/v1/label//values", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	svc.handlePrometheusLabelValues(rec, httptest.NewRequest(http.MethodGet, "/api/v1/label/service/values?source=bogus", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	svc.handlePrometheusLabelValues(rec, httptest.NewRequest(http.MethodGet, "/api/v1/label/service/values?match%5B%5D="+url.QueryEscape("{bad")+promRange(base), nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestHandlePrometheusSeries(t *testing.T) {
	svc, base := prometheusTierAService(t)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/series?match%5B%5D="+url.QueryEscape(`{__name__=~".+"}`)+promRange(base), nil)
	rec := httptest.NewRecorder()
	svc.handlePrometheusSeries(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data []map[string]string `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Data) == 0 {
		t.Fatalf("series = %+v", resp.Data)
	}

	// Missing selector.
	rec = httptest.NewRecorder()
	svc.handlePrometheusSeries(rec, httptest.NewRequest(http.MethodGet, "/api/v1/series", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	// Invalid selector without federation.
	rec = httptest.NewRecorder()
	svc.handlePrometheusSeries(rec, httptest.NewRequest(http.MethodGet, "/api/v1/series?match%5B%5D="+url.QueryEscape("{bad"), nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	// AWS series are merged in.
	svc.aws = &fakeAWSBackend{promResponse: map[string]any{
		"status": "success",
		"data":   []any{map[string]any{"__name__": "CPUUtilization", "InstanceId": "i-1"}},
	}}
	req = httptest.NewRequest(http.MethodGet, "/api/v1/series?match%5B%5D="+url.QueryEscape(`CPUUtilization`)+promRange(base), nil)
	rec = httptest.NewRecorder()
	svc.handlePrometheusSeries(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "CPUUtilization") {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestHandlePrometheusMetadata(t *testing.T) {
	svc, base := prometheusTierAService(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/metadata"+strings.Replace(promRange(base), "&", "?", 1), nil)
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
	if len(resp.Data) == 0 {
		t.Fatalf("metadata = %+v", resp.Data)
	}
}

func TestHandlePrometheusRules(t *testing.T) {
	rec := httptest.NewRecorder()
	(&Service{}).handlePrometheusRules(rec, httptest.NewRequest(http.MethodGet, "/api/v1/rules", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"groups":[]`) {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestHandlePrometheusQueryRangeLocal(t *testing.T) {
	svc, base := prometheusTierAService(t)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/query_range?query=http_requests_total"+promRange(base)+"&step=60", nil)
	rec := httptest.NewRecorder()
	svc.handlePrometheusQueryRange(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	// Empty local result transparently federates the selector to AWS.
	svc.aws = &fakeAWSBackend{promResponse: map[string]any{
		"status": "success",
		"data": map[string]any{
			"resultType": "matrix",
			"result": []any{map[string]any{
				"metric": map[string]any{"__name__": "CPUUtilization"},
				"values": []any{[]any{float64(base.Unix()), "42"}},
			}},
		},
	}}
	req = httptest.NewRequest(http.MethodGet, "/api/v1/query_range?query=CPUUtilization"+promRange(base)+"&step=60", nil)
	rec = httptest.NewRecorder()
	svc.handlePrometheusQueryRange(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "CPUUtilization") {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestHandlePrometheusQueryRangeErrors(t *testing.T) {
	svc, base := prometheusTierAService(t)
	cases := []string{
		"?query=",
		"?query=up&end=bogus",
		"?query=up&start=bogus&end=" + url.QueryEscape(base.Format(time.RFC3339)),
		"?query=up&step=bogus",
		"?query=up&start=" + url.QueryEscape(base.Format(time.RFC3339)) + "&end=" + url.QueryEscape(base.Add(-time.Hour).Format(time.RFC3339)),
		"?query=up&step=1s&start=" + url.QueryEscape(base.Add(-72*time.Hour).Format(time.RFC3339)) + "&end=" + url.QueryEscape(base.Format(time.RFC3339)),
	}
	for _, raw := range cases {
		rec := httptest.NewRecorder()
		svc.handlePrometheusQueryRange(rec, httptest.NewRequest(http.MethodGet, "/api/v1/query_range"+raw, nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d, body = %s", raw, rec.Code, rec.Body.String())
		}
	}
}

func TestHandlePrometheusQueryErrors(t *testing.T) {
	svc, _ := prometheusTierAService(t)
	rec := httptest.NewRecorder()
	svc.handlePrometheusQuery(rec, httptest.NewRequest(http.MethodGet, "/api/v1/query", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	svc.handlePrometheusQuery(rec, httptest.NewRequest(http.MethodGet, "/api/v1/query?query=up&time=bogus", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	svc.handlePrometheusQuery(rec, httptest.NewRequest(http.MethodGet, "/api/v1/query?query="+url.QueryEscape("!!!"), nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestPrometheusDiscoveryHelpers(t *testing.T) {
	if got, err := parseMetricCatalogSource(""); err != nil || !got.doctor || !got.aws || got.gcp {
		t.Fatalf("default source = %+v, %v", got, err)
	}
	if got, err := parseMetricCatalogSource("all"); err != nil || !got.doctor || !got.aws || !got.gcp {
		t.Fatalf("all source = %+v, %v", got, err)
	}
	if got, err := parseMetricCatalogSource("doctor,gcp"); err != nil || !got.doctor || got.aws || !got.gcp {
		t.Fatalf("mixed source = %+v, %v", got, err)
	}
	if _, err := parseMetricCatalogSource("bogus"); err == nil {
		t.Fatal("expected unknown source error")
	}

	if got := parseMetricCatalogLimit(""); got != 0 {
		t.Fatalf("empty limit = %d", got)
	}
	if got := parseMetricCatalogLimit("-1"); got != 0 {
		t.Fatalf("negative limit = %d", got)
	}
	if got := parseMetricCatalogLimit("999999"); got != metricCatalogLimit {
		t.Fatalf("capped limit = %d", got)
	}

	names := []string{"run.googleapis.com/x", "compute.googleapis.com/y", "run.googleapis.com/z"}
	filtered := filterMetricCatalog(names, "run.")
	if len(filtered) != 2 || !strings.HasPrefix(filtered[0], "run.") {
		t.Fatalf("filtered = %v", filtered)
	}
	values := map[string]int{"a": metricCatalogGCPPriority, "b": metricCatalogDoctorPriority, "c": metricCatalogAWSPriority}
	ordered := sortedPriorityValues(values)
	if len(ordered) != 3 || ordered[0] != "b" {
		t.Fatalf("ordered = %v", ordered)
	}
	arranged := arrangeMetricCatalog([]string{"a", "b", "c", "d"}, map[string]int{
		"a": metricCatalogDoctorPriority,
		"b": metricCatalogDoctorPriority,
		"c": metricCatalogAWSPriority,
		"d": metricCatalogGCPPriority,
	}, 2)
	if len(arranged) != 2 {
		t.Fatalf("arranged = %v", arranged)
	}
	if got := arrangeMetricCatalog([]string{"a"}, nil, 5); len(got) != 1 {
		t.Fatalf("arranged no limit = %v", got)
	}
}

func TestPrometheusMetricFamilyHelpers(t *testing.T) {
	if family, typ := prometheusMetricFamily("http_requests_total", "counter"); family == "" || typ == "" {
		t.Fatalf("family = %q, type = %q", family, typ)
	}
	metadata := map[string][]map[string]string{"http_requests": {{"type": "histogram"}}}
	if !coveredByMetricFamily("http_requests_bucket", metadata) {
		t.Fatal("expected covered histogram series")
	}
	if coveredByMetricFamily("other_bucket", metadata) {
		t.Fatal("unexpected coverage")
	}
}

func TestAWSMetricNamesAndDiscovery(t *testing.T) {
	aws := &fakeAWSBackend{metricDescriptors: []awsstore.MetricDescriptor{
		{MetricName: "CPUUtilization", Namespace: "AWS/EC2"},
		{MetricName: "Invocations", Namespace: "AWS/Lambda"},
	}}
	svc := &Service{aws: aws}
	names := svc.awsMetricNames(t.Context())
	if len(names) != 2 {
		t.Fatalf("names = %v", names)
	}
	if !svc.awsDiscoveryReady(t.Context()) {
		t.Fatal("expected AWS discovery ready")
	}
	if !svc.awsReady() {
		t.Fatal("expected AWS ready")
	}
}
