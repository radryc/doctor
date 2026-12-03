package query

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/histogram"
	promlabels "github.com/prometheus/prometheus/model/labels"
	promql "github.com/prometheus/prometheus/promql"

	"github.com/radryc/doctor/internal/access"
	"github.com/radryc/doctor/internal/proxy"
	"github.com/radryc/doctor/internal/segment"
	"github.com/radryc/monofs/pkg/authz"
	"github.com/radryc/monofs/pkg/authz/policy"
)

type metricRangeErrorBackend struct {
	*fakeLogEngineBackend
	err error
}

func (b *metricRangeErrorBackend) StreamMetrics(context.Context, string, segment.MetricQuery, time.Time, time.Time, func(segment.MetricPointRecord) error) error {
	return b.err
}

type seriesIndexErrorBackend struct {
	*fakeLogEngineBackend
}

func (b *seriesIndexErrorBackend) StreamMetricSeries(context.Context, string, segment.MetricQuery, time.Time, time.Time, func(segment.MetricSeriesMeta) error) error {
	return errors.New("series index failed")
}

func TestHandleMetricRangeErrors(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	for _, tc := range []struct {
		name string
		err  error
		code int
	}{
		{"too broad", errMetricQueryTooBroad, http.StatusUnprocessableEntity},
		{"generic", errors.New("stream failed"), http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &Service{defaultTenant: "default", logEngine: &metricRangeErrorBackend{fakeLogEngineBackend: &fakeLogEngineBackend{}, err: tc.err}}
			rec := httptest.NewRecorder()
			svc.handleMetricRange(rec, httptest.NewRequest(http.MethodGet, "/v1/metrics/range?metric=cpu&from="+base.Add(-time.Hour).Format(time.RFC3339)+"&to="+base.Format(time.RFC3339), nil))
			if rec.Code != tc.code {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestHandleRecentTracesError(t *testing.T) {
	svc := &Service{defaultTenant: "default", logEngine: errorTraceBackend{&fakeLogEngineBackend{}}}
	rec := httptest.NewRecorder()
	svc.handleRecentTraces(rec, httptest.NewRequest(http.MethodGet, "/v1/traces/recent", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestHandleUIUser(t *testing.T) {
	cases := []authz.Identity{
		{Email: "e@example.com", Subject: "s", ClientID: "c"},
		{Subject: "s", ClientID: "c"},
		{ClientID: "c"},
	}
	for _, identity := range cases {
		svc := &Service{}
		req := httptest.NewRequest(http.MethodGet, "/v1/ui/user", nil)
		req = req.WithContext(authz.ContextWithIdentity(req.Context(), identity))
		rec := httptest.NewRecorder()
		svc.handleUIUser(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d", rec.Code)
		}
	}
}

func TestHandleSpanSearchRouterAccessDenied(t *testing.T) {
	svc := newTraceRouterService(t, &fakeProxyTracesUpstream{err: access.ErrAccessDenied})
	rec := httptest.NewRecorder()
	svc.handleSpanSearch(rec, httptest.NewRequest(http.MethodGet, "/v1/spans/search?trace_id=t1", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestHandleLogSearchAWSScopeError(t *testing.T) {
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{}, aws: &scopeCheckingAWS{}}
	rec := httptest.NewRecorder()
	svc.handleLogSearch(rec, httptest.NewRequest(http.MethodGet, "/v1/logs/search?log_group=/aws/lambda/foo", nil))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestHandleGuardianTopologyFetchErrors(t *testing.T) {
	svc := guardianTestService(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/partitions":
			writeJSON(w, http.StatusOK, []map[string]any{{"name": "p1"}})
		default:
			_, _ = w.Write([]byte("{not json"))
		}
	})
	rec := httptest.NewRecorder()
	svc.handleGuardianTopology(rec, httptest.NewRequest(http.MethodGet, "/v1/guardian/topology?partition=p1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("single status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	svc.handleGuardianTopology(rec, httptest.NewRequest(http.MethodGet, "/v1/guardian/topology", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("fleet status = %d", rec.Code)
	}
}

func TestGuardianHealthAggregatePending(t *testing.T) {
	health := guardianHealthFromPartitionSummaries("", []guardianPartitionSummary{
		{Name: "a", Health: "pending", Status: "Pending"},
	})
	if health == nil {
		t.Fatal("expected aggregate health")
	}
	overall := health["overall_health"].(map[string]any)
	if overall["level"] != "pending" {
		t.Fatalf("level = %v", overall["level"])
	}
}

func TestDiscoveryScanPartitionsScoped(t *testing.T) {
	svc := newDashboardRBACService(t)
	viewer := authz.ContextWithIdentity(context.Background(), authz.Identity{
		Subject: "viewer@example.com", Email: "viewer@example.com",
	})
	if got := svc.discoveryScanPartitions(viewer, policy.SignalLogs); len(got) > 0 {
		for _, partition := range got {
			if partition == "monofs" {
				t.Fatalf("viewer scanned hidden partition: %v", got)
			}
		}
	}
	svc.discoveryScanPartitions(viewer, policy.SignalMetrics)
}

func TestPrometheusSelectorSetErrors(t *testing.T) {
	if _, err := parsePrometheusSelectorSets([]string{"up + other"}); err == nil {
		t.Fatal("expected multi-selector error")
	}
	if _, err := parsePrometheusSelectorSets([]string{"{bad"}); err == nil {
		t.Fatal("expected parse error")
	}
	if got, err := parsePrometheusSelectorSets([]string{"rate(up[5m])"}); err != nil || len(got) != 1 {
		t.Fatalf("selector = %v, %v", got, err)
	}
}

type failingDiscoveryUpstream struct {
	*discoveryTestUpstream
}

func (u *failingDiscoveryUpstream) PromLabelValues(context.Context, string, string, []string, time.Time, time.Time) ([]string, error) {
	return nil, errString("discovery failed")
}

func TestPrometheusLabelValuesRouterError(t *testing.T) {
	router := proxy.NewRouter(proxy.RouterConfig{MaxInflight: 2, BackendTimeout: time.Second}, proxy.NewCompositeRegistry())
	if err := router.Register(proxy.Backend{Name: "edge", Kind: proxy.KindPrometheus, BaseURL: "http://edge", Signals: []proxy.Signal{proxy.SignalMetrics}, Policy: proxy.PolicyAlways}, proxy.Upstreams{Metrics: &failingDiscoveryUpstream{&discoveryTestUpstream{}}}); err != nil {
		t.Fatal(err)
	}
	svc := &Service{defaultTenant: "default"}
	svc.SetProxyRouter(router)
	rec := httptest.NewRecorder()
	svc.handlePrometheusLabelValues(rec, httptest.NewRequest(http.MethodGet, "/api/v1/label/instance/values", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Doctor-Partial") == "" {
		t.Fatalf("expected partial warning header, headers=%v", rec.Header())
	}
}

func TestHandlePrometheusSeriesIndexError(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	svc := &Service{defaultTenant: "default", logEngine: &seriesIndexErrorBackend{&fakeLogEngineBackend{metrics: []segment.MetricPointRecord{
		{MetricName: "up", Service: "checkout", Timestamp: base, HasValue: true, Value: 1},
	}}}}
	rec := httptest.NewRecorder()
	svc.handlePrometheusSeries(rec, httptest.NewRequest(http.MethodGet, "/api/v1/series?match%5B%5D="+url.QueryEscape("{__name__=~\".+\"}"), nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestWritePrometheusDiscoveryErrorTooBroad(t *testing.T) {
	rec := httptest.NewRecorder()
	writePrometheusDiscoveryError(rec, errMetricQueryTooBroad)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestSampleExemplars(t *testing.T) {
	if got := sampleExemplars(promql.Sample{}); got != nil {
		t.Fatalf("empty exemplars = %v", got)
	}
	sample := promql.Sample{
		Metric: promlabels.FromStrings("trace_id", "t1", "span_id", "s1"),
		T:      1000,
		F:      2,
	}
	exemplars := sampleExemplars(sample)
	if len(exemplars) != 1 {
		t.Fatalf("exemplars = %v", exemplars)
	}
	labels := exemplars[0]["labels"].(map[string]string)
	if labels["trace_id"] != "t1" || labels["span_id"] != "s1" {
		t.Fatalf("labels = %v", labels)
	}
}

func TestMarshalMatrixHistograms(t *testing.T) {
	matrix := promql.Matrix{{
		Metric:     promlabels.FromStrings("__name__", "latency"),
		Histograms: []promql.HPoint{{T: 1000, H: &histogram.FloatHistogram{}}},
	}}
	data, err := marshalPrometheusValue(matrix)
	if err != nil || data["resultType"] != "matrix" {
		t.Fatalf("data = %v, %v", data, err)
	}
	if !strings.Contains(fmt.Sprint(data), "histograms") {
		t.Fatalf("data = %v", data)
	}
}
