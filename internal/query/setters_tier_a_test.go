package query

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/proxy"
	"github.com/radryc/doctor/internal/quota"
	"github.com/radryc/doctor/internal/segment"
	awsstore "github.com/radryc/doctor/internal/store/aws"
	monofsstore "github.com/radryc/doctor/internal/store/monofs"
)

func TestServiceSetters(t *testing.T) {
	svc := &Service{}

	svc.SetTenantHeader("")
	if svc.tenantHeader != "X-Doctor-Tenant" {
		t.Fatalf("default tenant header = %q", svc.tenantHeader)
	}
	svc.SetTenantHeader("X-Custom-Tenant")
	if svc.tenantHeader != "X-Custom-Tenant" {
		t.Fatalf("tenant header = %q", svc.tenantHeader)
	}

	svc.SetGuardianURL("http://guardian")
	svc.SetGuardianAPIURL("http://guardian-api")
	svc.SetDefaultPartition("p1")
	svc.SetDashboardStore(newDashboardTestService().dashboardStore)
	svc.SetQuota(enforcingQuotaProvider(t), quota.NewEngine(nil, 1, nil))
	if svc.quotaProvider == nil || svc.quotaEngine == nil || svc.dashboardStore == nil {
		t.Fatalf("setters did not install dependencies: %+v", svc)
	}

	// Ingest usage with and without a URL.
	svc.SetIngestUsage("", "token")
	if svc.ingestURL != "" {
		t.Fatalf("ingest URL = %q", svc.ingestURL)
	}
	svc.SetIngestUsage("http://ingest/", " token ")
	if svc.ingestURL != "http://ingest" || svc.ingestToken != "token" || svc.ingestClient == nil {
		t.Fatalf("ingest = %q/%q/%v", svc.ingestURL, svc.ingestToken, svc.ingestClient)
	}

	// Rules proxy lifecycle.
	svc.SetRulesURL("")
	if svc.rulesProxy != nil {
		t.Fatal("rules proxy should be nil for an empty URL")
	}
	svc.SetRulesURL("http://[::1")
	if svc.rulesProxy != nil {
		t.Fatal("rules proxy should be nil for an invalid URL")
	}
	svc.SetRulesToken("rules-token")
	svc.SetRulesIdentitySecret("secret")
	svc.SetRulesURL("http://rules.local")
	if svc.rulesProxy == nil {
		t.Fatal("rules proxy not installed")
	}

	// Sentinel proxy lifecycle.
	svc.SetSentinelURL("")
	if svc.sentinelProxy != nil {
		t.Fatal("sentinel proxy should be nil for an empty URL")
	}
	svc.SetSentinelURL("not a url")
	if svc.sentinelProxy != nil {
		t.Fatal("sentinel proxy should be nil for an invalid URL")
	}
	svc.SetSentinelToken("sentinel-token")
	svc.SetSentinelIdentitySecret("secret")
	svc.SetSentinelURL("http://sentinel.local")
	if svc.sentinelProxy == nil {
		t.Fatal("sentinel proxy not installed")
	}
}

func TestDuckDBScopeWithGate(t *testing.T) {
	svc := newDashboardRBACService(t)
	for _, dataset := range []string{"logs", "traces", "metrics"} {
		visible, restricted := svc.duckDBScope(context.Background(), dataset)
		if visible == nil && restricted {
			t.Fatalf("%s scope = %v, %v", dataset, visible, restricted)
		}
	}
}

type failingSQLBackend struct {
	*fakeLogEngineBackend
}

func (b *failingSQLBackend) QueryDuckDBSQL(context.Context, string, string, string, time.Time, time.Time, int, []string, bool) (monofsstore.DuckDBSQLResponse, error) {
	return monofsstore.DuckDBSQLResponse{}, errString("clickhouse unavailable")
}

func TestHandleDuckDBSQLErrorStatus(t *testing.T) {
	svc := &Service{defaultTenant: "default", logEngine: &failingSQLBackend{&fakeLogEngineBackend{}}}
	body := `{"dataset":"logs","query":"select 1","from":"2026-01-01T00:00:00Z","to":"2026-01-01T01:00:00Z"}`
	rec := httptest.NewRecorder()
	svc.handleDuckDBSQL(rec, httptest.NewRequest(http.MethodPost, "/v1/sql/query", strings.NewReader(body)))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestTempoTagDiscoveryViaRouter(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	upstream := &fakeProxyTracesUpstream{records: tempoFixture(), summary: []proxy.TraceSummary{{TraceID: "t1", StartTime: base}}}
	svc := newTraceRouterService(t, upstream)

	// Two calls exercise the cache read path.
	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		svc.handleTempoTags(rec, httptest.NewRequest(http.MethodGet, "/api/search/tags", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("tags status = %d, body = %s", rec.Code, rec.Body.String())
		}
		rec = httptest.NewRecorder()
		svc.handleTempoTagsV2(rec, httptest.NewRequest(http.MethodGet, "/api/v2/search/tags", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("tags v2 status = %d, body = %s", rec.Code, rec.Body.String())
		}
		rec = httptest.NewRecorder()
		svc.handleTempoTagValues(rec, httptest.NewRequest(http.MethodGet, "/api/search/tag/service/values", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("values status = %d, body = %s", rec.Code, rec.Body.String())
		}
	}

	// The V2 handler surfaces collection errors.
	failing := &Service{defaultTenant: "default", logEngine: errorTraceBackend{&fakeLogEngineBackend{}}}
	rec := httptest.NewRecorder()
	failing.handleTempoTagsV2(rec, httptest.NewRequest(http.MethodGet, "/api/v2/search/tags", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
}

type canceledLogsBackend struct {
	*fakeLogEngineBackend
}

func (b *canceledLogsBackend) QueryLogs(ctx context.Context, _ string, _, _ string, _, _ time.Time, _ int) ([]segment.LogRecord, error) {
	return nil, ctx.Err()
}

func TestHandleLogServicesCanceledContext(t *testing.T) {
	svc := &Service{defaultTenant: "default", logEngine: &canceledLogsBackend{&fakeLogEngineBackend{}}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rec := httptest.NewRecorder()
	svc.handleLogServices(rec, httptest.NewRequest(http.MethodGet, "/v1/logs/services", nil).WithContext(ctx))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if got := rec.Header().Get("X-Doctor-Cache"); got != "error" {
		t.Fatalf("cache header = %q", got)
	}
}

func TestServeServiceDiscoveryWithAWSAndTraceOnly(t *testing.T) {
	backend := discoveryFixtureBackend()
	backend.traces = append(backend.traces, segment.TraceRecord{
		Tenant: "default", TraceID: "t9", SpanID: "s9", Service: "traceonly",
		StartTime: time.Now().UTC().Add(-time.Minute), EndTime: time.Now().UTC().Add(-time.Minute + time.Millisecond),
	})
	backend.metrics = append(backend.metrics, segment.MetricPointRecord{
		Tenant: "default", MetricName: "orphan_metric", Type: "sum", Timestamp: time.Now().UTC().Add(-time.Minute), Value: 1, HasValue: true,
	})
	svc := &Service{defaultTenant: "default", logEngine: backend}
	svc.aws = &fakeAWSBackend{services: []awsstore.ServiceInfo{{Name: "xray-api", Region: "us-east-1", Account: "123"}}}

	rec := httptest.NewRecorder()
	svc.serveServiceDiscovery(rec, httptest.NewRequest(http.MethodGet, "/v1/services/discover", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var payload struct {
		Services []map[string]any `json:"services"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	names := map[string]map[string]any{}
	for _, service := range payload.Services {
		names[service["name"].(string)] = service
	}
	if _, ok := names["xray-api"]; !ok {
		t.Fatalf("aws service missing: %+v", payload.Services)
	}
	traceOnly, ok := names["traceonly"]
	if !ok {
		t.Fatalf("trace-only service missing: %+v", payload.Services)
	}
	if traceOnly["has_traces"] != true {
		t.Fatalf("trace-only service = %+v", traceOnly)
	}
}
