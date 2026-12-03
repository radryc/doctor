package query

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/federation"
	"github.com/radryc/doctor/internal/quota"
	"github.com/radryc/doctor/internal/segment"
	"github.com/radryc/monofs/pkg/authz/policy"
)

type allStreamsBackend struct {
	*fakeLogEngineBackend
}

func (b *allStreamsBackend) StreamMetrics(ctx context.Context, tenant string, _ segment.MetricQuery, from, to time.Time, yield func(segment.MetricPointRecord) error) error {
	for _, metric := range b.metrics {
		if !from.IsZero() && metric.Timestamp.Before(from) {
			continue
		}
		if !to.IsZero() && metric.Timestamp.After(to) {
			continue
		}
		if err := yield(metric); err != nil {
			return err
		}
	}
	return nil
}

func TestDiscoverLabelsAllStreams(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	backend := &allStreamsBackend{fakeLogEngineBackend: &fakeLogEngineBackend{metrics: []segment.MetricPointRecord{
		{MetricName: "http_requests_total", Service: "checkout", Partition: "p1", Timestamp: base, HasValue: true, Value: 1, Attributes: map[string]string{"method": "GET"}},
		{MetricName: "process_cpu", Service: "payments", Partition: "p1", Timestamp: base, HasValue: true, Value: 1, Attributes: map[string]string{"method": "POST"}},
	}}}
	q := newPromQuerier(backend, false)

	values, err := q.discoverLabelValues(context.Background(), "method", nil)
	if err != nil || len(values) != 2 {
		t.Fatalf("values = %v, %v", values, err)
	}
	if _, err := q.discoverLabelValues(context.Background(), "", nil); err == nil {
		t.Fatal("expected empty-name error")
	}

	names, err := q.discoverLabelNames(context.Background(), nil)
	if err != nil || len(names) == 0 {
		t.Fatalf("names = %v, %v", names, err)
	}

	// Partition scoping filters emitted series inside the callback.
	scoped := &doctorPromQuerier{
		backend:   backend,
		tenant:    "default",
		partition: "p1",
		mint:      base.Add(-time.Hour).UnixMilli(),
		maxt:      time.Now().Add(time.Hour).UnixMilli(),
	}
	values, err = scoped.discoverLabelValues(context.Background(), "method", nil)
	if err != nil || len(values) != 2 {
		t.Fatalf("scoped values = %v, %v", values, err)
	}

	// The legacy sample scan covers label names and values without an index.
	scoped.backend = &sampleOnlyBackend{allStreamsBackend: backend}
	names, err = scoped.discoverLabelNames(context.Background(), nil)
	if err != nil || len(names) == 0 {
		t.Fatalf("sample names = %v, %v", names, err)
	}
}

func TestDiscoverLabelsScanLimit(t *testing.T) {
	backend := &limitStreamMetricsBackend{}
	q := newPromQuerier(backend, false)
	values, err := q.discoverLabelValues(context.Background(), "method", nil)
	if err != nil {
		t.Fatalf("errDiscoveryScanLimit should be swallowed: %v", err)
	}
	if len(values) != 0 {
		t.Fatalf("values = %v", values)
	}
}

type limitStreamMetricsBackend struct {
	*fakeLogEngineBackend
}

func (b *limitStreamMetricsBackend) StreamMetrics(context.Context, string, segment.MetricQuery, time.Time, time.Time, func(segment.MetricPointRecord) error) error {
	return errDiscoveryScanLimit
}

func TestHandleTraceByIDResolutionErrors(t *testing.T) {
	failing := &Service{defaultTenant: "default", logEngine: errorTraceBackend{&fakeLogEngineBackend{}}}
	rec := httptest.NewRecorder()
	failing.handleTraceByID(rec, httptest.NewRequest(http.MethodGet, "/v1/traces/latest", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}

	empty := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{}}
	rec = httptest.NewRecorder()
	empty.handleTraceByID(rec, httptest.NewRequest(http.MethodGet, "/v1/traces/latest-service:missing", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d", rec.Code)
	}

	// Router-level trace failures surface as 500s.
	routerSvc := newTraceRouterService(t, &fakeProxyTracesUpstream{err: context.DeadlineExceeded})
	rec = httptest.NewRecorder()
	routerSvc.handleTraceByID(rec, httptest.NewRequest(http.MethodGet, "/v1/traces/t1", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestHandleLokiQueryRangeBranches(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	logs := []segment.LogRecord{
		{Tenant: "default", Service: "checkout", Timestamp: base, Body: "one"},
		{Tenant: "default", Service: "checkout", Timestamp: base.Add(time.Second), Body: "two"},
	}
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{logs: logs}}

	rec := httptest.NewRecorder()
	svc.handleLokiQueryRange(rec, httptest.NewRequest(http.MethodGet, "/loki/api/v1/query_range?query=%7Bbad&start=bad", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	svc.handleLokiQueryRange(rec, httptest.NewRequest(http.MethodGet, "/loki/api/v1/query_range?query="+url.QueryEscape(`{service="checkout"}`)+lokiRangeParams(base)+"&limit=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	// AWS-scoped queries are rejected by a scope-checking federation client.
	wide := "start=" + strconv.FormatInt(base.Add(-72*time.Hour).UnixNano(), 10) + "&end=" + strconv.FormatInt(base.UnixNano(), 10)
	scoped := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{}, aws: &scopeCheckingAWS{}}
	rec = httptest.NewRecorder()
	scoped.handleLokiQueryRange(rec, httptest.NewRequest(http.MethodGet, "/loki/api/v1/query_range?query="+url.QueryEscape(`{source="aws"}`)+"&"+wide, nil))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestHandleLokiQueryRangeMetricErrors(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	query := url.QueryEscape(`sum by (service) (count_over_time({service=~".+"}[5m]))`)

	failing := &Service{defaultTenant: "default", logEngine: logsOnlyBackend{LogEngineBackend: failingLogsBackend{&fakeLogEngineBackend{}}}}
	rec := httptest.NewRecorder()
	failing.handleLokiQueryRange(rec, httptest.NewRequest(http.MethodGet, "/loki/api/v1/query_range?query="+query+lokiRangeParams(base), nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}

	// Quota enforcement rejects an over-wide metric result.
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{logs: []segment.LogRecord{
		{Tenant: "default", Service: "checkout", Timestamp: base, Body: "one"},
		{Tenant: "default", Service: "payments", Timestamp: base, Body: "two"},
	}}}
	svc.quotaProvider = enforcingQuotaProvider(t)
	rec = httptest.NewRecorder()
	svc.handleLokiQueryRange(rec, httptest.NewRequest(http.MethodGet, "/loki/api/v1/query_range?query="+query+lokiRangeParams(base), nil))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestHandleLokiQueryRangeLogSeriesLimit(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{logs: []segment.LogRecord{
		{Tenant: "default", Service: "checkout", Timestamp: base, Body: "one"},
		{Tenant: "default", Service: "payments", Timestamp: base, Body: "two"},
	}}}
	svc.quotaProvider = enforcingQuotaProvider(t)
	rec := httptest.NewRecorder()
	svc.handleLokiQueryRange(rec, httptest.NewRequest(http.MethodGet, "/loki/api/v1/query_range?query="+url.QueryEscape(`{service=~".+"}`)+lokiRangeParams(base), nil))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func enforcingQuotaProvider(t *testing.T) *quota.Provider {
	t.Helper()
	bundle := policy.Bundle{
		FormatVersion: 1,
		Version:       "v1",
		Quotas: &policy.QuotaBundle{
			Defaults: policy.Quota{
				Enforcement: "enforce",
				Query:       &policy.QueryQuota{MaxSeries: 1},
			},
		},
	}
	pol := policy.New(bundle)
	return quota.NewProvider(quota.ProviderOptions{PolicyFunc: func() *policy.Policy { return pol }})
}

type sampleOnlyBackend struct {
	*allStreamsBackend
}

func (b *sampleOnlyBackend) StreamMetricSeries(context.Context, string, segment.MetricQuery, time.Time, time.Time, func(segment.MetricSeriesMeta) error) error {
	return nil
}

type scopeCheckingAWS struct {
	*fakeAWSBackend
}

func (s *scopeCheckingAWS) CheckScope(context.Context, federation.Query) error {
	return errString("scope is too broad")
}
