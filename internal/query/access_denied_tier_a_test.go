package query

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/histogram"
	promlabels "github.com/prometheus/prometheus/model/labels"
	promql "github.com/prometheus/prometheus/promql"

	"github.com/radryc/doctor/internal/access"
	"github.com/radryc/doctor/internal/federation"
	"github.com/radryc/doctor/internal/proxy"
	"github.com/radryc/doctor/internal/segment"
	"github.com/radryc/doctor/internal/tempo"
)

type deniedTraceUpstream struct {
	records    []segment.TraceRecord
	searchErr  error
	spanSetErr error
	tagErr     error
}

func (u *deniedTraceUpstream) Name() string { return "denied-traces" }

func (u *deniedTraceUpstream) ListServices(context.Context, string) ([]string, error) {
	return nil, u.searchErr
}

func (u *deniedTraceUpstream) SearchTraces(context.Context, string, proxy.TraceSearch) ([]proxy.TraceSummary, error) {
	if u.searchErr != nil {
		return nil, u.searchErr
	}
	return []proxy.TraceSummary{{TraceID: "t1"}}, nil
}

func (u *deniedTraceUpstream) GetTrace(context.Context, string, string) ([]segment.TraceRecord, bool, error) {
	if u.searchErr != nil {
		return nil, false, u.searchErr
	}
	return u.records, len(u.records) > 0, nil
}

func (u *deniedTraceUpstream) SearchSpanSets(context.Context, string, proxy.TraceSearch, int) (map[string]tempo.SpanSet, error) {
	return nil, u.spanSetErr
}

func (u *deniedTraceUpstream) TraceTags(context.Context, string) ([]string, error) {
	return nil, u.tagErr
}

func (u *deniedTraceUpstream) TraceTagValues(context.Context, string, string) ([]string, error) {
	return nil, u.tagErr
}

func (u *deniedTraceUpstream) TraceTagScopes(context.Context, string) ([]tempo.TagScope, error) {
	return nil, u.tagErr
}

func deniedTraceService(t *testing.T, upstream *deniedTraceUpstream) *Service {
	t.Helper()
	router := proxy.NewRouter(proxy.RouterConfig{MaxInflight: 4, BackendTimeout: time.Second}, proxy.NewCompositeRegistry())
	if err := router.Register(proxy.Backend{
		Name: "denied-traces", Kind: proxy.KindMonoFS, Signals: []proxy.Signal{proxy.SignalTraces}, Policy: proxy.PolicyAlways,
	}, proxy.Upstreams{Traces: upstream}); err != nil {
		t.Fatal(err)
	}
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{}}
	svc.SetProxyRouter(router)
	return svc
}

func TestTempoAccessDeniedBranches(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	upstream := &deniedTraceUpstream{
		records:   []segment.TraceRecord{{TraceID: "t1", SpanID: "s1", StartTime: base, EndTime: base.Add(time.Millisecond)}},
		searchErr: access.ErrAccessDenied,
	}
	svc := deniedTraceService(t, upstream)

	rec := httptest.NewRecorder()
	svc.handleTempoTraceByID(rec, httptest.NewRequest(http.MethodGet, "/api/traces/latest", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("latest status = %d, body = %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	svc.handleTempoTraceByID(rec, httptest.NewRequest(http.MethodGet, "/api/traces/t1", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("load status = %d, body = %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	svc.handleTraceByID(rec, httptest.NewRequest(http.MethodGet, "/v1/traces/t1", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("native status = %d, body = %s", rec.Code, rec.Body.String())
	}

	// Span-set enrichment and tag discovery denials are 403s.
	spanSvc := deniedTraceService(t, &deniedTraceUpstream{spanSetErr: access.ErrAccessDenied})
	req := httptest.NewRequest(http.MethodGet, "/api/search?spss=2&tags=service.name%3Dcheckout", nil)
	rec = httptest.NewRecorder()
	spanSvc.handleTempoSearch(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("spans status = %d, body = %s", rec.Code, rec.Body.String())
	}

	tagSvc := deniedTraceService(t, &deniedTraceUpstream{tagErr: access.ErrAccessDenied})
	for _, handler := range []struct {
		fn  func(http.ResponseWriter, *http.Request)
		url string
	}{
		{tagSvc.handleTempoTags, "/api/search/tags"},
		{tagSvc.handleTempoTagsV2, "/api/v2/search/tags"},
		{tagSvc.handleTempoTagValues, "/api/search/tag/service/values"},
	} {
		rec = httptest.NewRecorder()
		handler.fn(rec, httptest.NewRequest(http.MethodGet, handler.url, nil))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s status = %d, body = %s", handler.url, rec.Code, rec.Body.String())
		}
	}
}

type statusOnlyProvider struct {
	*fakeAWSBackend
}

func (p *statusOnlyProvider) Status() map[string]any { return map[string]any{"enabled": true} }

type targetOnlyProvider struct {
	*fakeAWSBackend
}

func (p *targetOnlyProvider) TargetsPage(context.Context, string, string, string, string, string, int) federation.TargetPage {
	return federation.TargetPage{Targets: []map[string]any{{"name": "target"}}}
}

func TestFederationProviderFallbacks(t *testing.T) {
	svc := &Service{aws: &statusOnlyProvider{fakeAWSBackend: &fakeAWSBackend{}}}
	rec := httptest.NewRecorder()
	svc.handleFederationStatus(rec, httptest.NewRequest(http.MethodGet, "/v1/federation/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	svc.handleFederationTargets(rec, httptest.NewRequest(http.MethodGet, "/v1/federation/targets", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("targets fallback = %d", rec.Code)
	}

	svc = &Service{aws: &targetOnlyProvider{fakeAWSBackend: &fakeAWSBackend{}}}
	rec = httptest.NewRecorder()
	svc.handleFederationTargets(rec, httptest.NewRequest(http.MethodGet, "/v1/federation/targets", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("target provider = %d", rec.Code)
	}
}

func TestHandlePrometheusQueryExemplarsStreamError(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	svc := &Service{defaultTenant: "default", logEngine: &metricRangeErrorBackend{
		fakeLogEngineBackend: &fakeLogEngineBackend{metrics: []segment.MetricPointRecord{
			{MetricName: "http_requests_total", Service: "checkout", Timestamp: base, HasValue: true, Value: 1, TraceID: "t1"},
		}},
		err: errors.New("stream failed"),
	}}
	params := url.Values{}
	params.Set("query", "http_requests_total")
	params.Set("start", base.Add(-time.Minute).Format(time.RFC3339))
	params.Set("end", base.Add(time.Minute).Format(time.RFC3339))
	rec := httptest.NewRecorder()
	svc.handlePrometheusQueryExemplars(rec, httptest.NewRequest(http.MethodGet, "/api/v1/query_exemplars?"+params.Encode(), nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestMarshalVectorHistogram(t *testing.T) {
	vector := promql.Vector{{
		Metric: promlabels.FromStrings("__name__", "latency"),
		T:      1000,
		H:      &histogram.FloatHistogram{Count: 1},
	}}
	data, err := marshalPrometheusValue(vector)
	if err != nil {
		t.Fatal(err)
	}
	if data["resultType"] != "vector" {
		t.Fatalf("data = %v", data)
	}
}
