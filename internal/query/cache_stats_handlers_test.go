package query

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/segment"
	"github.com/radryc/monofs/pkg/authz"
)

type countingMetricsBackend struct {
	fakeLogEngineBackend
	metricCalls atomic.Int64
}

func (b *countingMetricsBackend) StreamMetrics(ctx context.Context, tenant string, query segment.MetricQuery, from, to time.Time, yield func(segment.MetricPointRecord) error) error {
	b.metricCalls.Add(1)
	return b.fakeLogEngineBackend.StreamMetrics(ctx, tenant, query, from, to, func(pt segment.MetricPointRecord) error {
		if tenant != "" && pt.Tenant != "" && pt.Tenant != tenant {
			return nil
		}
		return yield(pt)
	})
}

func TestMetricQueryEndpointsCacheMissHitAndTenantIsolation(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Minute)
	backend := &countingMetricsBackend{
		fakeLogEngineBackend: fakeLogEngineBackend{
			metrics: []segment.MetricPointRecord{
				{
					Tenant:     "tenant-a",
					Service:    "api",
					Partition:  "part-a",
					MetricName: "cpu_usage",
					HasValue:   true,
					Value:      0.55,
					Timestamp:  now.Add(-2 * time.Minute),
				},
				{
					Tenant:     "tenant-b",
					Service:    "api",
					Partition:  "part-b",
					MetricName: "cpu_usage",
					HasValue:   true,
					Value:      0.99,
					Timestamp:  now.Add(-2 * time.Minute),
				},
			},
		},
	}

	svc := allowOperationalForTest(&Service{defaultTenant: "default", logEngine: backend})
	handler := svc.Handler()

	// 1. /api/v1/query instant: miss then hit
	instantURL := "/api/v1/query?tenant=tenant-a&query=cpu_usage&time=" + now.Format(time.RFC3339)
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, instantURL, nil))
	if rec1.Code != http.StatusOK || rec1.Header().Get(strataCacheHeader) != "miss" {
		t.Fatalf("instant miss: code=%d cache=%q body=%s", rec1.Code, rec1.Header().Get(strataCacheHeader), rec1.Body.String())
	}
	callsAfterMiss := backend.metricCalls.Load()
	if callsAfterMiss == 0 {
		t.Fatal("expected at least 1 backend call on cache miss")
	}

	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, instantURL, nil))
	if rec2.Code != http.StatusOK || rec2.Header().Get(strataCacheHeader) != "hit_normal" || rec2.Header().Get(strataCacheTierHeader) != "l1" {
		t.Fatalf("instant hit: code=%d cache=%q tier=%q", rec2.Code, rec2.Header().Get(strataCacheHeader), rec2.Header().Get(strataCacheTierHeader))
	}
	if calls := backend.metricCalls.Load(); calls != callsAfterMiss {
		t.Fatalf("expected %d backend calls after cached instant hit, got %d", callsAfterMiss, calls)
	}

	// 2. Different tenant MUST miss and see tenant-b's value
	recTenantB := httptest.NewRecorder()
	handler.ServeHTTP(recTenantB, httptest.NewRequest(http.MethodGet, "/api/v1/query?tenant=tenant-b&query=cpu_usage&time="+now.Format(time.RFC3339), nil))
	if recTenantB.Code != http.StatusOK || recTenantB.Header().Get(strataCacheHeader) != "miss" {
		t.Fatalf("tenant-b must miss: code=%d cache=%q", recTenantB.Code, recTenantB.Header().Get(strataCacheHeader))
	}
	if !strings.Contains(recTenantB.Body.String(), "0.99") || strings.Contains(recTenantB.Body.String(), "0.55") {
		t.Fatalf("tenant-b saw wrong cached payload: %s", recTenantB.Body.String())
	}

	// 3. Different partition filter for same tenant MUST miss
	recPartition := httptest.NewRecorder()
	handler.ServeHTTP(recPartition, httptest.NewRequest(http.MethodGet, instantURL+"&partition=part-other", nil))
	if recPartition.Header().Get(strataCacheHeader) != "miss" {
		t.Fatalf("different partition filter must miss, got %q", recPartition.Header().Get(strataCacheHeader))
	}

	// 4. /v1/metrics/range miss then hit
	rangeURL := "/v1/metrics/range?tenant=tenant-a&metric=cpu_usage&from=" + now.Add(-10*time.Minute).Format(time.RFC3339) + "&to=" + now.Format(time.RFC3339)
	recL1 := httptest.NewRecorder()
	handler.ServeHTTP(recL1, httptest.NewRequest(http.MethodGet, rangeURL, nil))
	if recL1.Header().Get(strataCacheHeader) != "miss" {
		t.Fatalf("legacy range 1st call = %q, want miss", recL1.Header().Get(strataCacheHeader))
	}
	recL2 := httptest.NewRecorder()
	handler.ServeHTTP(recL2, httptest.NewRequest(http.MethodGet, rangeURL, nil))
	if recL2.Header().Get(strataCacheHeader) != "hit_normal" {
		t.Fatalf("legacy range 2nd call = %q, want hit_normal", recL2.Header().Get(strataCacheHeader))
	}
}

func TestCacheStatsEndpointPrefetchedHitAndRBAC(t *testing.T) {
	t.Setenv("PREFETCH_MODE", "active")
	t.Setenv("PREFETCH_LLM_MODE", "local")
	t.Setenv("PREFETCH_STORE", "logengine")

	gate := newAuditTestPolicyGate(t, true)
	svc := allowOperationalForTest(&Service{
		defaultTenant: "default",
		logEngine:     &fakeLogEngineBackend{},
		policyGate:    gate,
	})
	handler := svc.Handler()

	// Seed a prefetched entry in L1 for tenant-a (as viewer scope)
	viewerCtx := authz.ContextWithIdentity(context.Background(), authz.Identity{Subject: "viewer", Email: "viewer@example.com"})
	now := time.Now().UTC().Truncate(time.Minute)
	start := now.Add(-15 * time.Minute)
	tpl := normalizePromQLTemplate("rate(http_requests_total[5m])")
	winSec := snapWindowSec(now.Sub(start))
	tplHash := computeTemplateHash("/api/v1/query_range", tpl, winSec, 60)
	scopeKey, scopeHash := metricScopeInfo(viewerCtx, gate, "tenant-a", signalIdentity{})
	cacheKey := buildMetricCacheKey("tenant-a", "/api/v1/query_range", tplHash, start, now, winSec, 60, scopeKey)

	_ = svc.getEvalMetricCache().Set(context.Background(), cacheKey, &CachedMetricResult{
		Payload:        []byte(`{"status":"success","data":{"resultType":"matrix","result":[]}}` + "\n"),
		StatusCode:     http.StatusOK,
		Prefetched:     true,
		Brain:          "habit",
		TemplateHash:   tplHash,
		QueryTemplate:  tpl,
		Endpoint:       "/api/v1/query_range",
		WindowSec:      winSec,
		StepSec:        60,
		ExecDurationMs: 620,
		Tenant:         "tenant-a",
		ScopeHash:      scopeHash,
	}, 30*time.Second)

	// Viewer fetches that range query -> hit_prefetch!
	req := httptest.NewRequest(http.MethodGet,
		"/api/v1/query_range?tenant=tenant-a&query=rate(http_requests_total%5B5m%5D)&start="+start.Format(time.RFC3339)+"&end="+now.Format(time.RFC3339)+"&step=60",
		nil).WithContext(viewerCtx)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get(strataCacheHeader) != "hit_prefetch" {
		t.Fatalf("expected hit_prefetch, got code=%d header=%q", rec.Code, rec.Header().Get(strataCacheHeader))
	}

	// POST to /v1/cache/stats -> 405
	postRec := httptest.NewRecorder()
	handler.ServeHTTP(postRec, httptest.NewRequest(http.MethodPost, "/v1/cache/stats", nil))
	if postRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /v1/cache/stats status = %d, want 405", postRec.Code)
	}

	// Viewer sees only their own tenant scope
	viewerStatsReq := httptest.NewRequest(http.MethodGet, "/v1/cache/stats?tenant=tenant-b", nil).WithContext(viewerCtx)
	viewerStatsRec := httptest.NewRecorder()
	handler.ServeHTTP(viewerStatsRec, viewerStatsReq)
	if viewerStatsRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/cache/stats status = %d", viewerStatsRec.Code)
	}
	var viewerResp cacheStatsResponse
	if err := json.Unmarshal(viewerStatsRec.Body.Bytes(), &viewerResp); err != nil {
		t.Fatalf("decode viewer stats: %v", err)
	}
	if viewerResp.Tenant != "default" {
		t.Fatalf("non-admin must be pinned to request default tenant, got %q", viewerResp.Tenant)
	}

	// Admin can query tenant-a and see the prefetched hit + saved latency
	adminCtx := authz.ContextWithIdentity(context.Background(), authz.Identity{Subject: "admin", Email: "admin@example.com"})
	adminStatsReq := httptest.NewRequest(http.MethodGet, "/v1/cache/stats?tenant=tenant-a", nil).WithContext(adminCtx)
	adminStatsRec := httptest.NewRecorder()
	handler.ServeHTTP(adminStatsRec, adminStatsReq)
	if adminStatsRec.Code != http.StatusOK {
		t.Fatalf("admin GET /v1/cache/stats status = %d", adminStatsRec.Code)
	}
	var adminResp cacheStatsResponse
	if err := json.Unmarshal(adminStatsRec.Body.Bytes(), &adminResp); err != nil {
		t.Fatalf("decode admin stats: %v", err)
	}
	if adminResp.Mode != "active" || adminResp.LLMMode != "local" || adminResp.Store != "logengine" {
		t.Fatalf("unexpected mode/llmMode/store: %+v", adminResp)
	}
	if adminResp.Window15m.HitsPrefetch != 1 || adminResp.Window15m.SavedLatencyMs != 620 {
		t.Fatalf("expected 1 prefetched hit and 620ms saved, got %+v", adminResp.Window15m)
	}
	if len(adminResp.TopTemplates) != 1 || adminResp.TopTemplates[0].TemplateHash != tplHash {
		t.Fatalf("unexpected topTemplates: %+v", adminResp.TopTemplates)
	}
}

func TestTieredL1L2ValkeyHitBackfillAndPrefetchCandidatesAPI(t *testing.T) {
	srv := startFakeValkeyServer(t, "valkey-pass")
	t.Setenv("PREFETCH_CACHE_L2_URL", "valkey://"+srv.ln.Addr().String())
	t.Setenv("PREFETCH_CACHE_L2_PASSWORD", "valkey-pass")
	t.Setenv("PREFETCH_MODE", "active")

	prevSamples := globalLoadedSamples.Swap(0)
	defer globalLoadedSamples.Store(prevSamples)

	now := time.Now().UTC().Truncate(time.Minute)
	backend := &countingMetricsBackend{
		fakeLogEngineBackend: fakeLogEngineBackend{
			metrics: []segment.MetricPointRecord{
				{Tenant: "payments", Service: "checkout", MetricName: "cpu_usage", HasValue: true, Value: 0.88, Timestamp: now.Add(-time.Minute)},
			},
		},
	}

	gate := newAuditTestPolicyGate(t, true)
	svc := allowOperationalForTest(&Service{defaultTenant: "default", logEngine: backend, policyGate: gate})
	svc.getPrefetchExecutor().now = func() time.Time { return now }
	handler := svc.Handler()

	// 1. RBAC on POST /v1/prefetch/candidates: GET->405, viewer->403, admin->200
	getRec := httptest.NewRecorder()
	handler.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/v1/prefetch/candidates", nil))
	if getRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /v1/prefetch/candidates status = %d, want 405", getRec.Code)
	}

	viewerCtx := authz.ContextWithIdentity(context.Background(), authz.Identity{Subject: "viewer", Email: "viewer@example.com"})
	viewerPost := httptest.NewRequest(http.MethodPost, "/v1/prefetch/candidates", strings.NewReader(`{"candidates":[]}`)).WithContext(viewerCtx)
	viewerPostRec := httptest.NewRecorder()
	handler.ServeHTTP(viewerPostRec, viewerPost)
	if viewerPostRec.Code != http.StatusForbidden {
		t.Fatalf("viewer POST /v1/prefetch/candidates status = %d, want 403", viewerPostRec.Code)
	}

	// Admin submits an event_llm candidate -> warms both L1 and Valkey L2
	adminCtx := authz.ContextWithIdentity(context.Background(), authz.Identity{Subject: "admin", Email: "admin@example.com"})
	body := `{"candidates":[{"tenant":"payments","endpoint":"/api/v1/query_range","queryTemplate":"cpu_usage","windowSec":900,"stepSec":60,"brain":"event_llm","confidence":0.91,"reason":"alert"}]}`
	adminPost := httptest.NewRequest(http.MethodPost, "/v1/prefetch/candidates", strings.NewReader(body)).WithContext(adminCtx)
	adminPostRec := httptest.NewRecorder()
	handler.ServeHTTP(adminPostRec, adminPost)
	if adminPostRec.Code != http.StatusOK {
		t.Fatalf("admin POST /v1/prefetch/candidates status = %d: %s", adminPostRec.Code, adminPostRec.Body.String())
	}
	var batch PrefetchBatchResult
	if err := json.Unmarshal(adminPostRec.Body.Bytes(), &batch); err != nil || batch.Warmed != 1 {
		t.Fatalf("expected 1 warmed candidate, got batch=%+v err=%v", batch, err)
	}

	// Simulate a second replica with empty L1 pointing to the same Valkey L2
	svcReplica2 := &Service{defaultTenant: "default", logEngine: backend, policyGate: gate}
	handler2 := svcReplica2.Handler()

	qURL := "/api/v1/query_range?tenant=payments&query=cpu_usage&start=" + now.Add(-15*time.Minute).Format(time.RFC3339) + "&end=" + now.Format(time.RFC3339) + "&step=60"
	recL2Hit := httptest.NewRecorder()
	handler2.ServeHTTP(recL2Hit, httptest.NewRequest(http.MethodGet, qURL, nil).WithContext(adminCtx))
	if recL2Hit.Code != http.StatusOK || recL2Hit.Header().Get(strataCacheHeader) != "hit_prefetch" || recL2Hit.Header().Get(strataCacheTierHeader) != "l2" {
		t.Fatalf("replica2 expected hit_prefetch from l2, got code=%d cache=%q tier=%q", recL2Hit.Code, recL2Hit.Header().Get(strataCacheHeader), recL2Hit.Header().Get(strataCacheTierHeader))
	}

	// Second call on replica2 now hits backfilled L1
	recL1Hit := httptest.NewRecorder()
	handler2.ServeHTTP(recL1Hit, httptest.NewRequest(http.MethodGet, qURL, nil).WithContext(adminCtx))
	if recL1Hit.Header().Get(strataCacheHeader) != "hit_normal" || recL1Hit.Header().Get(strataCacheTierHeader) != "l1" {
		t.Fatalf("replica2 second call expected hit_normal from l1, got cache=%q tier=%q", recL1Hit.Header().Get(strataCacheHeader), recL1Hit.Header().Get(strataCacheTierHeader))
	}

	// /v1/cache/stats reports L2 connected=true
	statsRec := httptest.NewRecorder()
	handler2.ServeHTTP(statsRec, httptest.NewRequest(http.MethodGet, "/v1/cache/stats", nil).WithContext(adminCtx))
	var statsResp cacheStatsResponse
	if err := json.Unmarshal(statsRec.Body.Bytes(), &statsResp); err != nil {
		t.Fatalf("decode stats: %v", err)
	}
	l2Tier := statsResp.Tiers["l2"]
	if !l2Tier.Enabled || !l2Tier.Connected || l2Tier.Backend != "valkey" {
		t.Fatalf("expected enabled+connected valkey l2 tier, got %+v", l2Tier)
	}
}
