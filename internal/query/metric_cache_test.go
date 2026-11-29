package query

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestL1MetricCacheHitMissAndPrefetchLifecycle(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	var outcomes []PrefetchOutcome
	cache := newL1MetricCache(4096, 1024, func(o PrefetchOutcome) {
		outcomes = append(outcomes, o)
	})
	cache.now = func() time.Time { return now }

	// Miss
	if _, hit, err := cache.Get(context.Background(), "missing"); err != nil || hit {
		t.Fatalf("expected miss, got hit=%v err=%v", hit, err)
	}
	cache.RecordMiss("tenant-a")

	// Set a prefetched entry
	err := cache.Set(context.Background(), "k1", &CachedMetricResult{
		Payload:        []byte(`{"status":"success"}`),
		StatusCode:     200,
		Prefetched:     true,
		Brain:          "habit",
		TemplateHash:   "tpl1",
		QueryTemplate:  `rate(http_requests_total[5m])`,
		Endpoint:       "/api/v1/query_range",
		WindowSec:      3600,
		StepSec:        60,
		ExecDurationMs: 450,
		Tenant:         "tenant-a",
		ScopeHash:      "scope-a",
	}, 30*time.Second)
	if err != nil {
		t.Fatalf("Set error: %v", err)
	}

	// First read -> hit_prefetch outcome and defensive payload clone
	got, hit, err := cache.Get(context.Background(), "k1")
	if err != nil || !hit {
		t.Fatalf("expected hit, got hit=%v err=%v", hit, err)
	}
	got.Payload[0] = 'X'
	got2, hit2, _ := cache.Get(context.Background(), "k1")
	if !hit2 || got2.Payload[0] != '{' {
		t.Fatalf("cache entry mutated through caller slice: %q", string(got2.Payload))
	}

	// Expire after already being hit: must NOT emit expired outcome
	now = now.Add(31 * time.Second)
	if removed := cache.PruneExpired(); removed != 1 {
		t.Fatalf("PruneExpired removed = %d, want 1", removed)
	}

	if len(outcomes) != 2 {
		t.Fatalf("expected 2 outcomes (issued, hit), got %d: %+v", len(outcomes), outcomes)
	}
	if outcomes[0].Outcome != "issued" || outcomes[1].Outcome != "hit" || outcomes[1].SavedMs != 450 {
		t.Fatalf("unexpected outcomes: %+v", outcomes)
	}

	stats := cache.StatsForTenant("tenant-a")
	if stats.Window15m.HitsPrefetch != 1 || stats.Window15m.HitsNormal != 1 || stats.Window15m.Misses != 1 {
		t.Fatalf("unexpected window stats: %+v", stats.Window15m)
	}
	if stats.Window15m.SavedLatencyMs != 450 {
		t.Fatalf("savedLatencyMs = %d, want 450", stats.Window15m.SavedLatencyMs)
	}
	if len(stats.TopTemplates) != 1 || stats.TopTemplates[0].TemplateHash != "tpl1" {
		t.Fatalf("unexpected top templates: %+v", stats.TopTemplates)
	}
}

func TestL1MetricCacheTTLExpirationAndLRUEvictionOutcomes(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	var outcomes []PrefetchOutcome
	// Max 500 bytes, max entry 350 bytes
	cache := newL1MetricCache(500, 350, func(o PrefetchOutcome) {
		outcomes = append(outcomes, o)
	})
	cache.now = func() time.Time { return now }

	// Entry 1: unused prefetched entry expires on Get
	_ = cache.Set(context.Background(), "ttl-key", &CachedMetricResult{
		Payload:        []byte("1234567890"),
		StatusCode:     200,
		Prefetched:     true,
		Brain:          "event_llm",
		TemplateHash:   "tpl-ttl",
		ExecDurationMs: 300,
		Tenant:         "tenant-a",
	}, 10*time.Second)

	now = now.Add(11 * time.Second)
	if _, hit, _ := cache.Get(context.Background(), "ttl-key"); hit {
		t.Fatal("expected expired entry to miss")
	}

	// Entry 2 & Entry 3: LRU byte-cap eviction of unused prefetched entry
	_ = cache.Set(context.Background(), "lru-1", &CachedMetricResult{
		Payload:        make([]byte, 180),
		StatusCode:     200,
		Prefetched:     true,
		Brain:          "habit",
		TemplateHash:   "tpl-lru",
		ExecDurationMs: 200,
		Tenant:         "tenant-b",
	}, 60*time.Second)
	_ = cache.Set(context.Background(), "lru-2", &CachedMetricResult{
		Payload:    make([]byte, 180),
		StatusCode: 200,
		Tenant:     "tenant-b",
	}, 60*time.Second)

	// Size cap bypass (> 350 bytes)
	_ = cache.Set(context.Background(), "too-big", &CachedMetricResult{
		Payload:    make([]byte, 300),
		StatusCode: 200,
		Tenant:     "tenant-b",
	}, 60*time.Second)
	if _, hit, _ := cache.Get(context.Background(), "too-big"); hit {
		t.Fatal("expected oversized entry to bypass cache")
	}

	var expiredTTL, expiredLRU int
	for _, o := range outcomes {
		if o.Outcome == "expired" && o.TriggerReason == "ttl" {
			expiredTTL++
		}
		if o.Outcome == "expired" && o.TriggerReason == "lru" {
			expiredLRU++
		}
	}
	if expiredTTL != 1 || expiredLRU != 1 {
		t.Fatalf("expected 1 ttl and 1 lru expiration outcome, got ttl=%d lru=%d (%+v)", expiredTTL, expiredLRU, outcomes)
	}

	// Tenant isolation on StatsForTenant
	statsA := cache.StatsForTenant("tenant-a")
	statsB := cache.StatsForTenant("tenant-b")
	if statsA.Window15m.WastedLatencyMs != 300 || statsB.Window15m.WastedLatencyMs != 200 {
		t.Fatalf("tenant isolation failed: A=%+v B=%+v", statsA.Window15m, statsB.Window15m)
	}
}

func TestL1MetricCacheFromEnvAndConcurrency(t *testing.T) {
	t.Setenv("PREFETCH_CACHE_L1_MAX_MB", "0")
	if disabled := newL1MetricCacheFromEnv(nil); disabled != nil {
		t.Fatal("expected nil cache when PREFETCH_CACHE_L1_MAX_MB=0")
	}

	t.Setenv("PREFETCH_CACHE_L1_MAX_MB", "1")
	t.Setenv("PREFETCH_CACHE_L1_MAX_ENTRY_KB", "64")
	cache := newL1MetricCacheFromEnv(nil)
	if cache == nil {
		t.Fatal("expected enabled cache")
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				key := fmt.Sprintf("k-%d-%d", id, i%10)
				_ = cache.Set(context.Background(), key, &CachedMetricResult{
					Payload:        []byte(`{"ok":true}`),
					StatusCode:     200,
					Prefetched:     i%2 == 0,
					Brain:          "habit",
					TemplateHash:   "tpl",
					ExecDurationMs: 100,
					Tenant:         "default",
				}, time.Minute)
				_, _, _ = cache.Get(context.Background(), key)
				_ = cache.Stats()
			}
		}(g)
	}
	wg.Wait()
}
