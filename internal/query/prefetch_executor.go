package query

import (
	"context"
	"encoding/json"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/radryc/doctor/internal/segment"
)

const (
	prefetchModeOff    = "off"
	prefetchModeShadow = "shadow"
	prefetchModeActive = "active"

	defaultPrefetchMaxConcurrency = 2
	defaultPrefetchJobTimeout     = 10 * time.Second
	defaultShadowEntryTTL         = 5 * time.Minute
)

// PrefetchBatchResult summarizes one execution cycle of PrefetchExecutor.
type PrefetchBatchResult struct {
	Shadowed int `json:"shadowed"`
	Warmed   int `json:"warmed"`
	Skipped  int `json:"skipped"`
	Failed   int `json:"failed"`
}

type shadowEntry struct {
	tenant       string
	templateHash string
	expiresAt    time.Time
	hit          bool
}

// PrefetchExecutor warms L1/L2 metric caches from predicted candidates while
// enforcing bounded concurrency, per-job deadlines, tenant isolation, and
// backend backpressure circuit breaking.
type PrefetchExecutor struct {
	svc               *Service
	mode              string
	sem               chan struct{}
	jobTimeout        time.Duration
	now               func() time.Time
	backpressureCheck func() bool

	shadowMu      sync.Mutex
	shadowPending map[string]*shadowEntry
	shadowHits    map[string]int64
	shadowExpired map[string]int64
}

// NewPrefetchExecutorFromEnv creates a PrefetchExecutor configured from
// PREFETCH_MODE (off|shadow|active, default shadow) and PREFETCH_MAX_CONCURRENCY
// (default 2).
func NewPrefetchExecutorFromEnv(svc *Service) *PrefetchExecutor {
	mode := strings.ToLower(strings.TrimSpace(os.Getenv("PREFETCH_MODE")))
	switch mode {
	case prefetchModeOff, prefetchModeShadow, prefetchModeActive:
	default:
		mode = prefetchModeShadow
	}
	conc := envIntDefault("PREFETCH_MAX_CONCURRENCY", defaultPrefetchMaxConcurrency)
	if conc <= 0 {
		conc = defaultPrefetchMaxConcurrency
	}
	return &PrefetchExecutor{
		svc:        svc,
		mode:       mode,
		sem:        make(chan struct{}, conc),
		jobTimeout: defaultPrefetchJobTimeout,
		now:        time.Now,
		backpressureCheck: func() bool {
			return globalLoadedSamples.Load() > maxGlobalLoadedSamples/2
		},
		shadowPending: make(map[string]*shadowEntry),
		shadowHits:    make(map[string]int64),
		shadowExpired: make(map[string]int64),
	}
}

func (e *PrefetchExecutor) Mode() string {
	if e == nil {
		return prefetchModeOff
	}
	return e.mode
}

func (e *PrefetchExecutor) isBackpressured() bool {
	if e == nil || e.backpressureCheck == nil {
		return false
	}
	return e.backpressureCheck()
}

// ObserveLiveQuery matches incoming live metric queries against pending shadow
// predictions to evaluate dry-run precision without warming cache.
func (e *PrefetchExecutor) ObserveLiveQuery(tenant, templateHash string, now time.Time) {
	if e == nil || templateHash == "" {
		return
	}
	if now.IsZero() {
		now = e.now()
	}
	e.shadowMu.Lock()
	defer e.shadowMu.Unlock()

	e.pruneShadowLocked(now)
	key := tenant + "\x00" + templateHash
	if entry, ok := e.shadowPending[key]; ok && !entry.hit && now.Before(entry.expiresAt) {
		entry.hit = true
		e.shadowHits[tenant]++
		doctorPrefetchJobsTotal.WithLabelValues(prefetchModeShadow, "hit", "shadow_match").Inc()
	}
}

// ShadowStats returns rolling shadow precision and total evaluated shadow
// samples for tenant.
func (e *PrefetchExecutor) ShadowStats(tenant string) (hitRate float64, samples int) {
	if e == nil {
		return 0, 0
	}
	e.shadowMu.Lock()
	defer e.shadowMu.Unlock()
	e.pruneShadowLocked(e.now())
	hits := e.shadowHits[tenant]
	expired := e.shadowExpired[tenant]
	total := int(hits + expired)
	if total == 0 {
		return 0, 0
	}
	return float64(hits) / float64(total), total
}

func (e *PrefetchExecutor) pruneShadowLocked(now time.Time) {
	for key, entry := range e.shadowPending {
		if !now.Before(entry.expiresAt) {
			if !entry.hit {
				e.shadowExpired[entry.tenant]++
				doctorPrefetchJobsTotal.WithLabelValues(prefetchModeShadow, "expired", "shadow_ttl").Inc()
			}
			delete(e.shadowPending, key)
		}
	}
}

// ExecuteCandidates evaluates predicted candidates according to PREFETCH_MODE,
// DriftWatcher budget/shadow state, concurrency limits, and backpressure.
func (e *PrefetchExecutor) ExecuteCandidates(ctx context.Context, candidates []PrefetchCandidate) PrefetchBatchResult {
	var res PrefetchBatchResult
	if e == nil || len(candidates) == 0 || e.mode == prefetchModeOff {
		return res
	}

	now := e.now().UTC()
	var wg sync.WaitGroup
	var resMu sync.Mutex

	for _, cand := range candidates {
		if ctx.Err() != nil {
			break
		}
		if cand.Tenant == "" && e.svc != nil {
			cand.Tenant = e.svc.defaultTenant
		}
		if cand.Endpoint == "" {
			cand.Endpoint = "/api/v1/query_range"
		}
		if cand.TemplateHash == "" {
			cand.TemplateHash = computeTemplateHash(cand.Endpoint, cand.QueryTemplate, cand.WindowSec, cand.StepSec)
		}

		shadowOnly := e.mode == prefetchModeShadow
		if e.svc != nil && e.svc.driftWatcher != nil {
			snap := e.svc.driftWatcher.Snapshot(cand.Tenant)
			if snap.State == DriftStateShadowRecovery {
				shadowOnly = true
			}
		}

		if shadowOnly {
			e.recordShadow(cand, now)
			resMu.Lock()
			res.Shadowed++
			resMu.Unlock()
			continue
		}

		if e.isBackpressured() {
			e.recordSkip(ctx, cand, "backpressure", now)
			resMu.Lock()
			res.Skipped++
			resMu.Unlock()
			continue
		}

		// Acquire concurrency slot or skip if saturated.
		select {
		case e.sem <- struct{}{}:
		default:
			e.recordSkip(ctx, cand, "concurrency_limit", now)
			resMu.Lock()
			res.Skipped++
			resMu.Unlock()
			continue
		}

		wg.Add(1)
		go func(c PrefetchCandidate) {
			defer wg.Done()
			defer func() { <-e.sem }()

			doctorPrefetchInflight.Inc()
			defer doctorPrefetchInflight.Dec()

			if e.isBackpressured() {
				e.recordSkip(ctx, c, "backpressure", e.now().UTC())
				resMu.Lock()
				res.Skipped++
				resMu.Unlock()
				return
			}

			jobCtx, cancel := context.WithTimeout(ctx, e.jobTimeout)
			defer cancel()
			if err := e.warmOne(jobCtx, c); err != nil {
				doctorPrefetchJobsTotal.WithLabelValues(nonEmptyBrain(c.Brain), "skipped", "exec_error").Inc()
				resMu.Lock()
				res.Failed++
				resMu.Unlock()
				return
			}
			resMu.Lock()
			res.Warmed++
			resMu.Unlock()
		}(cand)
	}

	wg.Wait()
	return res
}

func (e *PrefetchExecutor) recordShadow(cand PrefetchCandidate, now time.Time) {
	e.shadowMu.Lock()
	e.pruneShadowLocked(now)
	key := cand.Tenant + "\x00" + cand.TemplateHash
	e.shadowPending[key] = &shadowEntry{
		tenant:       cand.Tenant,
		templateHash: cand.TemplateHash,
		expiresAt:    now.Add(defaultShadowEntryTTL),
	}
	e.shadowMu.Unlock()

	doctorPrefetchJobsTotal.WithLabelValues(prefetchModeShadow, "issued", "shadow_mode").Inc()
	if e.svc != nil {
		if store := e.svc.getPrefetchStore(); store != nil {
			_ = store.WritePrefetchOutcome(context.Background(), PrefetchOutcome{
				Timestamp:      now,
				Tenant:         cand.Tenant,
				ScopeHash:      cand.ScopeHash,
				Brain:          prefetchModeShadow,
				TemplateHash:   cand.TemplateHash,
				Endpoint:       cand.Endpoint,
				WindowSec:      cand.WindowSec,
				StepSec:        cand.StepSec,
				PredictedScore: float32(cand.Confidence),
				Outcome:        "issued",
				TriggerReason:  cand.Reason,
			})
		}
	}
}

func (e *PrefetchExecutor) recordSkip(ctx context.Context, cand PrefetchCandidate, reason string, now time.Time) {
	if reason == "backpressure" {
		doctorPrefetchBackpressureSkipsTotal.Inc()
	}
	brain := nonEmptyBrain(cand.Brain)
	doctorPrefetchJobsTotal.WithLabelValues(brain, "skipped", reason).Inc()
	if e.svc != nil {
		if store := e.svc.getPrefetchStore(); store != nil {
			_ = store.WritePrefetchOutcome(ctx, PrefetchOutcome{
				Timestamp:      now,
				Tenant:         cand.Tenant,
				ScopeHash:      cand.ScopeHash,
				Brain:          brain,
				TemplateHash:   cand.TemplateHash,
				Endpoint:       cand.Endpoint,
				WindowSec:      cand.WindowSec,
				StepSec:        cand.StepSec,
				PredictedScore: float32(cand.Confidence),
				Outcome:        "skipped",
				TriggerReason:  reason,
			})
		}
	}
}

func (e *PrefetchExecutor) warmOne(ctx context.Context, cand PrefetchCandidate) error {
	if e.svc == nil {
		return nil
	}
	cache := e.svc.getEvalMetricCache()
	if cache == nil {
		return nil
	}

	now := e.now().UTC()
	var from, to time.Time
	switch cand.Endpoint {
	case "/api/v1/query":
		from = now
	default:
		win := time.Duration(cand.WindowSec) * time.Second
		if win <= 0 {
			win = time.Hour
			cand.WindowSec = 3600
		}
		to = now
		from = now.Add(-win)
	}

	scopeKey := cand.ScopeKey
	scopeHash := cand.ScopeHash
	if scopeKey == "" {
		scopeKey, scopeHash = metricScopeInfo(ctx, e.svc.policyGate, cand.Tenant, signalIdentity{
			Partition: cand.Partition,
			Intent:    cand.Intent,
			Asset:     cand.Asset,
		})
	}
	cacheKey := buildMetricCacheKey(cand.Tenant, cand.Endpoint, cand.TemplateHash, from, to, cand.WindowSec, cand.StepSec, scopeKey)
	if _, hit, _ := cache.Get(ctx, cacheKey); hit {
		return nil
	}

	start := time.Now()
	var payloadObj any
	var seriesCount int

	switch cand.Endpoint {
	case "/api/v1/query":
		data, execErr, _ := e.svc.execPrometheusInstant(ctx, cand.Tenant, cand.Partition, cand.QueryTemplate, from)
		if execErr != nil {
			return execErr
		}
		seriesCount = countResultSeries(data)
		payloadObj = map[string]any{"status": "success", "data": data}
	case "/v1/metrics/range":
		if e.svc.logEngine == nil {
			return nil
		}
		points := make([]segment.MetricPointRecord, 0, 256)
		err := e.svc.logEngine.StreamMetrics(ctx, cand.Tenant, segment.MetricQuery{MetricName: cand.QueryTemplate}, from, to, func(pt segment.MetricPointRecord) error {
			points = append(points, pt)
			return nil
		})
		if err != nil {
			return err
		}
		sort.Slice(points, func(i, j int) bool { return points[i].Timestamp.Before(points[j].Timestamp) })
		seriesCount = len(points)
		payloadObj = map[string]any{"metric": cand.QueryTemplate, "points": points}
	default:
		step := time.Duration(cand.StepSec) * time.Second
		if step <= 0 {
			step = 60 * time.Second
		}
		data, execErr, _ := e.svc.execPrometheusRange(ctx, cand.Tenant, cand.Partition, cand.QueryTemplate, from, to, step)
		if execErr != nil {
			return execErr
		}
		seriesCount = countResultSeries(data)
		payloadObj = map[string]any{"status": "success", "data": data}
	}

	raw, err := json.Marshal(payloadObj)
	if err != nil {
		return err
	}
	payload := append(raw, '\n')
	execMs := time.Since(start).Milliseconds()
	_, ttl := metricBucketAndTTL(cand.WindowSec)

	entry := &CachedMetricResult{
		Payload:        payload,
		StatusCode:     200,
		SeriesCount:    seriesCount,
		Prefetched:     true,
		Brain:          nonEmptyBrain(cand.Brain),
		TemplateHash:   cand.TemplateHash,
		QueryTemplate:  cand.QueryTemplate,
		Endpoint:       cand.Endpoint,
		WindowSec:      cand.WindowSec,
		StepSec:        cand.StepSec,
		PredictedScore: float32(cand.Confidence),
		ExecDurationMs: execMs,
		Tenant:         cand.Tenant,
		ScopeHash:      scopeHash,
	}
	if l2 := e.svc.getEvalMetricL2(); l2 != nil {
		_ = l2.Set(ctx, cacheKey, entry, ttl)
	}
	return cache.Set(ctx, cacheKey, entry, ttl)
}
