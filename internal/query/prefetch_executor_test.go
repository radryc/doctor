package query

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/segment"
)

func TestPrefetchExecutorShadowModeAndBackpressure(t *testing.T) {
	now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	backend := &countingMetricsBackend{
		fakeLogEngineBackend: fakeLogEngineBackend{
			metrics: []segment.MetricPointRecord{
				{Tenant: "payments", Service: "api", MetricName: "cpu_usage", HasValue: true, Value: 0.4, Timestamp: now.Add(-time.Minute)},
			},
		},
	}

	t.Setenv("PREFETCH_MODE", "shadow")
	svc := allowOperationalForTest(&Service{defaultTenant: "default", logEngine: backend})
	exec := svc.getPrefetchExecutor()
	exec.now = func() time.Time { return now }

	res := exec.ExecuteCandidates(context.Background(), []PrefetchCandidate{
		{
			Tenant:        "payments",
			Endpoint:      "/api/v1/query_range",
			QueryTemplate: "cpu_usage",
			TemplateHash:  "tpl-shadow",
			WindowSec:     3600,
			StepSec:       60,
			Brain:         "habit",
			Confidence:    0.85,
			Reason:        "habit_slot",
		},
	})
	if res.Shadowed != 1 || res.Warmed != 0 || backend.metricCalls.Load() != 0 {
		t.Fatalf("shadow mode must not touch backend: res=%+v calls=%d", res, backend.metricCalls.Load())
	}

	exec.ObserveLiveQuery("payments", "tpl-shadow", now.Add(30*time.Second))
	hitRate, samples := exec.ShadowStats("payments")
	if samples != 1 || hitRate != 1.0 {
		t.Fatalf("expected shadow hitRate=1.0 samples=1, got rate=%v samples=%d", hitRate, samples)
	}

	// Active mode with backpressure tripped -> skipped with 0 backend calls
	t.Setenv("PREFETCH_MODE", "active")
	execActive := NewPrefetchExecutorFromEnv(svc)
	prevSamples := globalLoadedSamples.Swap(maxGlobalLoadedSamples)
	defer globalLoadedSamples.Store(prevSamples)

	bpRes := execActive.ExecuteCandidates(context.Background(), []PrefetchCandidate{
		{
			Tenant:        "payments",
			Endpoint:      "/api/v1/query_range",
			QueryTemplate: "cpu_usage",
			WindowSec:     3600,
			StepSec:       60,
			Brain:         "habit",
		},
	})
	if bpRes.Skipped != 1 || bpRes.Warmed != 0 || backend.metricCalls.Load() != 0 {
		t.Fatalf("expected backpressure skip with 0 backend calls: res=%+v calls=%d", bpRes, backend.metricCalls.Load())
	}
}

func TestPrefetchExecutorActiveWarmingAndConcurrencyCap(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Minute)
	backend := &countingMetricsBackend{
		fakeLogEngineBackend: fakeLogEngineBackend{
			metrics: []segment.MetricPointRecord{
				{Tenant: "tenant-a", Service: "checkout", MetricName: "cpu_usage", HasValue: true, Value: 0.72, Timestamp: now.Add(-2 * time.Minute)},
			},
		},
	}

	t.Setenv("PREFETCH_MODE", "active")
	t.Setenv("PREFETCH_MAX_CONCURRENCY", "2")
	prevSamples := globalLoadedSamples.Swap(0)
	defer globalLoadedSamples.Store(prevSamples)

	svc := allowOperationalForTest(&Service{defaultTenant: "default", logEngine: backend})
	exec := svc.getPrefetchExecutor()
	exec.now = func() time.Time { return now }

	tpl := normalizePromQLTemplate("cpu_usage")
	tplHash := computeTemplateHash("/api/v1/query_range", tpl, 900, 60)

	res := exec.ExecuteCandidates(context.Background(), []PrefetchCandidate{
		{
			Tenant:        "tenant-a",
			Endpoint:      "/api/v1/query_range",
			QueryTemplate: tpl,
			TemplateHash:  tplHash,
			WindowSec:     900,
			StepSec:       60,
			Brain:         "habit",
			Confidence:    0.9,
			Reason:        "habit_slot",
		},
	})
	if res.Warmed != 1 || res.Failed != 0 {
		t.Fatalf("expected 1 warmed candidate, got %+v", res)
	}

	// Subsequent HTTP query for tenant-a hits prefetched entry!
	handler := svc.Handler()
	urlA := "/api/v1/query_range?tenant=tenant-a&query=cpu_usage&start=" + now.Add(-15*time.Minute).Format(time.RFC3339) + "&end=" + now.Format(time.RFC3339) + "&step=60"
	recA := httptest.NewRecorder()
	handler.ServeHTTP(recA, httptest.NewRequest(http.MethodGet, urlA, nil))
	if recA.Code != http.StatusOK || recA.Header().Get(strataCacheHeader) != "hit_prefetch" {
		t.Fatalf("expected hit_prefetch for tenant-a, got code=%d cache=%q", recA.Code, recA.Header().Get(strataCacheHeader))
	}

	// Tenant B must NOT hit tenant-a's prefetched entry
	urlB := "/api/v1/query_range?tenant=tenant-b&query=cpu_usage&start=" + now.Add(-15*time.Minute).Format(time.RFC3339) + "&end=" + now.Format(time.RFC3339) + "&step=60"
	recB := httptest.NewRecorder()
	handler.ServeHTTP(recB, httptest.NewRequest(http.MethodGet, urlB, nil))
	if recB.Header().Get(strataCacheHeader) != "miss" {
		t.Fatalf("expected miss for tenant-b, got %q", recB.Header().Get(strataCacheHeader))
	}

	// Verify concurrency semaphore enforces cap
	if cap(exec.sem) != 2 {
		t.Fatalf("expected concurrency cap 2, got %d", cap(exec.sem))
	}
}
