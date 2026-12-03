package query

import (
	"context"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/segment"
)

func prefetchTestService(t *testing.T) (*Service, time.Time) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Minute)
	t.Setenv("PREFETCH_CACHE_L1_MAX_MB", "16")
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{metrics: []segment.MetricPointRecord{
		{Tenant: "default", Service: "checkout", MetricName: "http_requests_total", Type: "sum", MetricType: "counter", Timestamp: now.Add(-time.Minute), HasValue: true, Value: 2},
	}}}
	return svc, now
}

func TestPrefetchWarmOneEndpoints(t *testing.T) {
	svc, now := prefetchTestService(t)
	exec := NewPrefetchExecutorFromEnv(svc)
	exec.now = func() time.Time { return now }
	exec.backpressureCheck = func() bool { return false }

	instant := PrefetchCandidate{
		Tenant: "default", Endpoint: "/api/v1/query", QueryTemplate: "http_requests_total",
		TemplateHash: "tpl-instant", WindowSec: 900, StepSec: 60, Brain: "habit", Confidence: 0.8,
	}
	if err := exec.warmOne(context.Background(), instant); err != nil {
		t.Fatalf("instant warm: %v", err)
	}
	// A second run hits the cache and does no work.
	if err := exec.warmOne(context.Background(), instant); err != nil {
		t.Fatalf("cached warm: %v", err)
	}

	rangeCandidate := PrefetchCandidate{
		Tenant: "default", Endpoint: "/api/v1/query_range", QueryTemplate: "http_requests_total",
		TemplateHash: "tpl-range", WindowSec: 900, StepSec: 60, Brain: "habit",
	}
	if err := exec.warmOne(context.Background(), rangeCandidate); err != nil {
		t.Fatalf("range warm: %v", err)
	}

	metricsRange := PrefetchCandidate{
		Tenant: "default", Endpoint: "/v1/metrics/range", QueryTemplate: "http_requests_total",
		TemplateHash: "tpl-metric-range", WindowSec: 900,
	}
	if err := exec.warmOne(context.Background(), metricsRange); err != nil {
		t.Fatalf("metrics range warm: %v", err)
	}

	// A zero window and step fall back to defaults.
	defaulted := PrefetchCandidate{
		Tenant: "default", Endpoint: "/api/v1/query_range", QueryTemplate: "http_requests_total",
		TemplateHash: "tpl-defaults",
	}
	if err := exec.warmOne(context.Background(), defaulted); err != nil {
		t.Fatalf("default warm: %v", err)
	}

	// Invalid PromQL fails the warm without panicking.
	if err := exec.warmOne(context.Background(), PrefetchCandidate{
		Tenant: "default", Endpoint: "/api/v1/query", QueryTemplate: "!!!", TemplateHash: "bad",
	}); err == nil {
		t.Fatal("expected invalid query error")
	}
}

func TestPrefetchWarmOneWithoutServiceOrCache(t *testing.T) {
	svc, now := prefetchTestService(t)
	exec := NewPrefetchExecutorFromEnv(svc)
	exec.now = func() time.Time { return now }

	if err := exec.warmOne(context.Background(), PrefetchCandidate{}); err == nil {
		t.Fatal("expected empty query error")
	}

	// /v1/metrics/range with no log engine is a no-op.
	svc.logEngine = nil
	if err := exec.warmOne(context.Background(), PrefetchCandidate{
		Tenant: "default", Endpoint: "/v1/metrics/range", QueryTemplate: "cpu", TemplateHash: "no-engine",
	}); err != nil {
		t.Fatalf("no engine: %v", err)
	}

	// A project with the L1 cache disabled skips warming entirely.
	svc, _ = prefetchTestService(t)
	t.Setenv("PREFETCH_CACHE_L1_MAX_MB", "0")
	disabled := NewPrefetchExecutorFromEnv(svc)
	disabled.now = func() time.Time { return now }
	if err := disabled.warmOne(context.Background(), PrefetchCandidate{
		Tenant: "default", Endpoint: "/api/v1/query", QueryTemplate: "http_requests_total", TemplateHash: "x",
	}); err != nil {
		t.Fatalf("disabled cache: %v", err)
	}

	var nilSvcExec = &PrefetchExecutor{}
	if err := nilSvcExec.warmOne(context.Background(), PrefetchCandidate{}); err != nil {
		t.Fatalf("nil service: %v", err)
	}
}

func TestPrefetchExecutorModesAndConcurrency(t *testing.T) {
	svc, now := prefetchTestService(t)

	var nilExec *PrefetchExecutor
	if got := nilExec.Mode(); got != prefetchModeOff {
		t.Fatalf("nil mode = %q", got)
	}
	if nilExec.isBackpressured() {
		t.Fatal("nil executor must not be backpressured")
	}
	nilExec.ObserveLiveQuery("t", "hash", now)
	if rate, samples := nilExec.ShadowStats("t"); rate != 0 || samples != 0 {
		t.Fatalf("nil stats = %v, %v", rate, samples)
	}
	if res := nilExec.ExecuteCandidates(context.Background(), []PrefetchCandidate{{TemplateHash: "x"}}); res != (PrefetchBatchResult{}) {
		t.Fatalf("nil execute = %+v", res)
	}

	exec := NewPrefetchExecutorFromEnv(svc)
	exec.mode = prefetchModeOff
	exec.now = func() time.Time { return now }
	if res := exec.ExecuteCandidates(context.Background(), []PrefetchCandidate{{TemplateHash: "x"}}); res != (PrefetchBatchResult{}) {
		t.Fatalf("off execute = %+v", res)
	}

	// Saturated semaphore skips candidates without touching the backend.
	exec = NewPrefetchExecutorFromEnv(svc)
	exec.mode = prefetchModeActive
	exec.now = func() time.Time { return now }
	exec.backpressureCheck = func() bool { return false }
	exec.sem = make(chan struct{}, 1)
	exec.sem <- struct{}{}
	res := exec.ExecuteCandidates(context.Background(), []PrefetchCandidate{{
		Tenant: "default", Endpoint: "/api/v1/query", QueryTemplate: "http_requests_total", TemplateHash: "sat",
	}})
	if res.Skipped != 1 || res.Warmed != 0 {
		t.Fatalf("saturated = %+v", res)
	}

	// A cancelled context stops scheduling.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res = exec.ExecuteCandidates(ctx, []PrefetchCandidate{{TemplateHash: "cancelled"}})
	if res.Warmed != 0 {
		t.Fatalf("cancelled = %+v", res)
	}
}

func TestPrefetchShadowLifecycle(t *testing.T) {
	svc, now := prefetchTestService(t)
	t.Setenv("PREFETCH_MODE", "shadow")
	exec := NewPrefetchExecutorFromEnv(svc)
	exec.now = func() time.Time { return now }

	exec.ObserveLiveQuery("t", "", now) // no hash no-op
	exec.ObserveLiveQuery("t", "hash-1", now)

	// The first observation has no pending entry yet.
	if rate, samples := exec.ShadowStats("t"); rate != 0 || samples != 0 {
		t.Fatalf("empty stats = %v, %v", rate, samples)
	}

	exec.recordShadow(PrefetchCandidate{
		Tenant: "t", Endpoint: "/api/v1/query", QueryTemplate: "up", TemplateHash: "hash-1", Brain: "habit",
	}, now)
	exec.ObserveLiveQuery("t", "hash-1", now.Add(time.Second))
	if rate, samples := exec.ShadowStats("t"); rate != 1 || samples != 1 {
		t.Fatalf("hit stats = %v, %v", rate, samples)
	}

	// Expired predictions count against precision.
	exec.recordShadow(PrefetchCandidate{
		Tenant: "t", Endpoint: "/api/v1/query", QueryTemplate: "up", TemplateHash: "hash-2",
	}, now)
	exec.now = func() time.Time { return now.Add(10 * time.Minute) }
	if rate, samples := exec.ShadowStats("t"); samples != 2 || rate != 0.5 {
		t.Fatalf("expired stats = %v, %v", rate, samples)
	}
}
