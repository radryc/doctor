package query

import (
	"context"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/radryc/prefetcher"
)

const (
	defaultMetricCacheL1MaxMB    = 256
	defaultMetricCacheMaxEntryKB = 512
	defaultBrainHabit            = prefetcher.BrainHabit
	defaultBrainEventLLM         = prefetcher.BrainEventLLM
	metricCacheTierL1            = prefetcher.TierL1
	metricCacheResultHitNormal   = prefetcher.ResultHitNormal
	metricCacheResultHitPrefetch = prefetcher.ResultHitPrefetch
	metricCacheResultMiss        = prefetcher.ResultMiss
	metricCacheResultBypass      = prefetcher.ResultBypass
)

var (
	doctorMetricCacheRequestsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "doctor",
		Subsystem: "query",
		Name:      "metric_cache_requests_total",
		Help:      "Metric cache lookup and bypass counts by tier and result.",
	}, []string{"tier", "result"})

	doctorMetricCacheEntries = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "doctor",
		Subsystem: "query",
		Name:      "metric_cache_entries",
		Help:      "Current number of entries in the evaluated metric cache by tier.",
	}, []string{"tier"})

	doctorMetricCacheBytes = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "doctor",
		Subsystem: "query",
		Name:      "metric_cache_bytes",
		Help:      "Current byte footprint of the evaluated metric cache by tier.",
	}, []string{"tier"})

	doctorMetricCacheEvictionsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "doctor",
		Subsystem: "query",
		Name:      "metric_cache_evictions_total",
		Help:      "Metric cache evictions by tier, reason, and whether the entry was used.",
	}, []string{"tier", "reason", "used"})

	doctorMetricCacheOpDurationSeconds = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "doctor",
		Subsystem: "query",
		Name:      "metric_cache_op_duration_seconds",
		Help:      "Latency of evaluated metric cache operations by tier and op.",
		Buckets:   []float64{0.00001, 0.00005, 0.0001, 0.0005, 0.001, 0.005, 0.01, 0.05},
	}, []string{"tier", "op"})

	doctorPrefetchJobsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "doctor",
		Subsystem: "query",
		Name:      "prefetch_jobs_total",
		Help:      "Prefetch job lifecycle outcomes by brain, outcome, and reason.",
	}, []string{"brain", "outcome", "reason"})

	doctorPrefetchSavedLatencySecondsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "doctor",
		Subsystem: "query",
		Name:      "prefetch_saved_latency_seconds_total",
		Help:      "Cumulative query latency saved by prefetched cache hits.",
	}, []string{"brain"})

	doctorPrefetchWastedLatencySecondsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "doctor",
		Subsystem: "query",
		Name:      "prefetch_wasted_latency_seconds_total",
		Help:      "Cumulative execution latency spent on prefetched entries that expired unused.",
	}, []string{"brain"})

	doctorPrefetchHitRate = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "doctor",
		Subsystem: "query",
		Name:      "prefetch_hit_rate",
		Help:      "Rolling prefetch precision by tenant, brain, and window.",
	}, []string{"tenant", "brain", "window"})

	doctorPrefetchDriftState = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "doctor",
		Subsystem: "query",
		Name:      "prefetch_drift_state",
		Help:      "Current prefetch drift state per tenant (0=HEALTHY, 1=DRIFT_THROTTLED, 2=SHADOW_RECOVERY, 3=PAUSED_BACKPRESSURE).",
	}, []string{"tenant"})

	doctorPrefetchInflight = promauto.NewGauge(prometheus.GaugeOpts{
		Namespace: "doctor",
		Subsystem: "query",
		Name:      "prefetch_inflight",
		Help:      "Number of currently executing background prefetch queries.",
	})

	doctorPrefetchBackpressureSkipsTotal = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: "doctor",
		Subsystem: "query",
		Name:      "prefetch_backpressure_skips_total",
		Help:      "Total prefetch jobs skipped or aborted due to backend backpressure.",
	})
)

// doctorPrefetchObserver bridges standalone github.com/radryc/prefetcher
// callbacks into Doctor's Prometheus metrics registry.
type doctorPrefetchObserver struct{}

func (doctorPrefetchObserver) OnCacheRequest(tier, result string) {
	doctorMetricCacheRequestsTotal.WithLabelValues(tier, result).Inc()
}

func (doctorPrefetchObserver) OnCacheGauge(tier string, entries int, usedBytes int64) {
	doctorMetricCacheEntries.WithLabelValues(tier).Set(float64(entries))
	doctorMetricCacheBytes.WithLabelValues(tier).Set(float64(usedBytes))
}

func (doctorPrefetchObserver) OnCacheEviction(tier, reason string, used bool) {
	usedLabel := "false"
	if used {
		usedLabel = "true"
	}
	doctorMetricCacheEvictionsTotal.WithLabelValues(tier, reason, usedLabel).Inc()
}

func (doctorPrefetchObserver) OnCacheOpDuration(tier, op string, d time.Duration) {
	doctorMetricCacheOpDurationSeconds.WithLabelValues(tier, op).Observe(d.Seconds())
}

func (doctorPrefetchObserver) OnPrefetchJob(brain, outcome, reason string) {
	doctorPrefetchJobsTotal.WithLabelValues(brain, outcome, reason).Inc()
}

func (doctorPrefetchObserver) OnPrefetchSavedLatency(brain string, seconds float64) {
	doctorPrefetchSavedLatencySecondsTotal.WithLabelValues(brain).Add(seconds)
}

func (doctorPrefetchObserver) OnPrefetchWastedLatency(brain string, seconds float64) {
	doctorPrefetchWastedLatencySecondsTotal.WithLabelValues(brain).Add(seconds)
}

func (doctorPrefetchObserver) OnPrefetchHitRate(tenant, brain, window string, rate float64) {
	doctorPrefetchHitRate.WithLabelValues(tenant, brain, window).Set(rate)
}

func (doctorPrefetchObserver) OnDriftState(tenant string, stateValue float64) {
	doctorPrefetchDriftState.WithLabelValues(tenant).Set(stateValue)
}

type CachedMetricResult = prefetcher.CachedEntry
type CacheWindowStats = prefetcher.WindowStats
type CacheTierStats = prefetcher.TierStats
type BrainPerfStats = prefetcher.BrainStats
type TopPrefetchedTemplate = prefetcher.TopTemplate
type MetricCacheStats = prefetcher.StatsSnapshot

func cloneCachedMetricResult(in *CachedMetricResult) *CachedMetricResult {
	return prefetcher.CloneCachedEntry(in)
}

func nonEmptyBrain(brain string) string {
	return prefetcher.NonEmptyBrain(brain)
}

type MetricCache interface {
	Get(ctx context.Context, key string) (*CachedMetricResult, bool, error)
	Set(ctx context.Context, key string, entry *CachedMetricResult, ttl time.Duration) error
	Stats() MetricCacheStats
	StatsForTenant(tenant string) MetricCacheStats
}

type l1MetricCache struct {
	inner *prefetcher.L1Cache
	now   func() time.Time
}

func newL1MetricCacheFromEnv(onOutcome func(PrefetchOutcome)) *l1MetricCache {
	maxMB := envIntDefault("PREFETCH_CACHE_L1_MAX_MB", defaultMetricCacheL1MaxMB)
	if maxMB <= 0 {
		return nil
	}
	maxEntryKB := envIntDefault("PREFETCH_CACHE_L1_MAX_ENTRY_KB", defaultMetricCacheMaxEntryKB)
	if maxEntryKB <= 0 {
		maxEntryKB = defaultMetricCacheMaxEntryKB
	}
	return newL1MetricCache(int64(maxMB)*1024*1024, int64(maxEntryKB)*1024, onOutcome)
}

func envIntDefault(name string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return v
}

func newL1MetricCache(maxBytes, maxEntryBytes int64, onOutcome func(PrefetchOutcome)) *l1MetricCache {
	if maxBytes <= 0 {
		return nil
	}
	w := &l1MetricCache{now: time.Now}
	w.inner = prefetcher.NewL1Cache(maxBytes, maxEntryBytes, onOutcome, doctorPrefetchObserver{})
	w.inner.Now = func() time.Time { return w.now() }
	return w
}

func (c *l1MetricCache) Get(ctx context.Context, key string) (*CachedMetricResult, bool, error) {
	if c == nil || c.inner == nil {
		return nil, false, nil
	}
	return c.inner.Get(ctx, key)
}

func (c *l1MetricCache) RecordMiss(tenant string) {
	if c == nil || c.inner == nil {
		return
	}
	c.inner.RecordMiss(tenant)
}

func (c *l1MetricCache) Set(ctx context.Context, key string, entry *CachedMetricResult, ttl time.Duration) error {
	if c == nil || c.inner == nil {
		return nil
	}
	return c.inner.Set(ctx, key, entry, ttl)
}

func (c *l1MetricCache) PruneExpired() int {
	if c == nil || c.inner == nil {
		return 0
	}
	return c.inner.PruneExpired()
}

func (c *l1MetricCache) Stats() MetricCacheStats {
	if c == nil || c.inner == nil {
		return (*prefetcher.L1Cache)(nil).Stats()
	}
	return c.inner.Stats()
}

func (c *l1MetricCache) StatsForTenant(tenant string) MetricCacheStats {
	if c == nil || c.inner == nil {
		return (*prefetcher.L1Cache)(nil).StatsForTenant(tenant)
	}
	return c.inner.StatsForTenant(tenant)
}
