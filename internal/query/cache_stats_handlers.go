package query

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/radryc/monofs/pkg/authz"
)

const (
	strataCacheHeader     = "X-Strata-Cache"
	strataCacheTierHeader = "X-Strata-Cache-Tier"
)

type cacheStatsResponse struct {
	Mode          string                    `json:"mode"`
	LLMMode       string                    `json:"llmMode"`
	Store         string                    `json:"store"`
	DriftState    string                    `json:"driftState"`
	ModelRevision string                    `json:"modelRevision"`
	HalfLifeDays  float64                   `json:"halfLifeDays"`
	ActiveBudget  int                       `json:"activeBudget"`
	DriftEvents   []DriftEvent              `json:"driftEvents"`
	Tenant        string                    `json:"tenant,omitempty"`
	Window15m     CacheWindowStats          `json:"window15m"`
	Tiers         map[string]CacheTierStats `json:"tiers"`
	Brains        map[string]BrainPerfStats `json:"brains"`
	TopTemplates  []TopPrefetchedTemplate   `json:"topTemplates"`
}

func (s *Service) getDriftWatcher() *DriftWatcher {
	if s == nil {
		return nil
	}
	s.driftWatcherOnce.Do(func() {
		if s.driftWatcher == nil {
			s.driftWatcher = NewDriftWatcherFromEnv()
		}
	})
	return s.driftWatcher
}

func (s *Service) getPrefetchExecutor() *PrefetchExecutor {
	if s == nil {
		return nil
	}
	s.prefetchExecOnce.Do(func() {
		if s.prefetchExec == nil {
			s.prefetchExec = NewPrefetchExecutorFromEnv(s)
		}
	})
	return s.prefetchExec
}

func (s *Service) getPrefetchStore() PrefetchStore {
	if s == nil {
		return nil
	}
	s.prefetchStoreOnce.Do(func() {
		if s.prefetchStore == nil {
			s.prefetchStore = NewPrefetchStoreFromEnv(s.logEngine)
		}
	})
	return s.prefetchStore
}

func (s *Service) getEvalMetricCache() *l1MetricCache {
	if s == nil {
		return nil
	}
	s.evalMetricCacheOnce.Do(func() {
		if s.evalMetricCache != nil {
			return
		}
		persistOutcomes := strings.EqualFold(strings.TrimSpace(os.Getenv("PREFETCH_ENABLED")), "true")
		s.evalMetricCache = newL1MetricCacheFromEnv(func(o PrefetchOutcome) {
			if !persistOutcomes {
				return
			}
			if store := s.getPrefetchStore(); store != nil {
				_ = store.WritePrefetchOutcome(context.Background(), o)
			}
		})
	})
	return s.evalMetricCache
}

func (s *Service) getEvalMetricL2() *valkeyL2Cache {
	if s == nil {
		return nil
	}
	s.evalMetricL2Once.Do(func() {
		if s.evalMetricL2 == nil {
			s.evalMetricL2 = newValkeyL2CacheFromEnv()
		}
	})
	return s.evalMetricL2
}

type metricCacheLookup struct {
	cache        *l1MetricCache
	l2           *valkeyL2Cache
	cacheKey     string
	tenant       string
	endpoint     string
	template     string
	templateHash string
	windowSec    int64
	stepSec      int64
	scopeHash    string
	ttl          time.Duration
	startedAt    time.Time
}

func (s *Service) prepareMetricCacheLookup(r *http.Request, tenant, endpoint, rawQuery string, from, to time.Time, stepSec int64) metricCacheLookup {
	template := normalizePromQLTemplate(rawQuery)
	windowSec := int64(0)
	if !from.IsZero() && !to.IsZero() && to.After(from) {
		windowSec = snapWindowSec(to.Sub(from))
	}
	templateHash := computeTemplateHash(endpoint, template, windowSec, stepSec)
	scopeKey, scopeHash := metricScopeInfo(r.Context(), s.policyGate, tenant, identityFromRequest(r))
	_, ttl := metricBucketAndTTL(windowSec)
	cacheKey := buildMetricCacheKey(tenant, endpoint, templateHash, from, to, windowSec, stepSec, scopeKey)
	return metricCacheLookup{
		cache:        s.getEvalMetricCache(),
		l2:           s.getEvalMetricL2(),
		cacheKey:     cacheKey,
		tenant:       tenant,
		endpoint:     endpoint,
		template:     template,
		templateHash: templateHash,
		windowSec:    windowSec,
		stepSec:      stepSec,
		scopeHash:    scopeHash,
		ttl:          ttl,
		startedAt:    time.Now(),
	}
}

func (l metricCacheLookup) recordTelemetry(r *http.Request, cacheStatus, cacheTier string) {
	recordQueryAuditTelemetry(r, func(tel *queryAuditTelemetry) {
		tel.QueryTemplate = l.template
		tel.TemplateHash = l.templateHash
		tel.Endpoint = l.endpoint
		tel.WindowSec = l.windowSec
		tel.StepSec = l.stepSec
		tel.CacheStatus = cacheStatus
		tel.CacheTier = cacheTier
		tel.ScopeHash = l.scopeHash
	})
}

func (l metricCacheLookup) tryServe(w http.ResponseWriter, r *http.Request, s *Service) bool {
	if s != nil && s.prefetchExec != nil {
		s.prefetchExec.ObserveLiveQuery(l.tenant, l.templateHash, l.startedAt)
	}
	var entry *CachedMetricResult
	tier := metricCacheTierL1
	if l.cache != nil {
		if got, hit, err := l.cache.Get(r.Context(), l.cacheKey); err == nil && hit && got != nil {
			entry = got
		}
	}
	if entry == nil && l.l2 != nil {
		if got, remTTL, hit, err := l.l2.Get(r.Context(), l.cacheKey); err == nil && hit && got != nil {
			entry = got
			tier = metricCacheTierL2
			if l.cache != nil && remTTL > 0 {
				backfill := cloneCachedMetricResult(got)
				backfill.Prefetched = false
				backfill.HitCount = 1
				_ = l.cache.Set(r.Context(), l.cacheKey, backfill, remTTL)
			}
		}
	}
	if entry == nil {
		return false
	}
	if !s.enforceSeriesLimitCount(w, r, entry.SeriesCount) {
		return true
	}
	statusLabel := metricCacheResultHitNormal
	if entry.Prefetched {
		statusLabel = metricCacheResultHitPrefetch
	}
	w.Header().Set(strataCacheHeader, statusLabel)
	w.Header().Set(strataCacheTierHeader, tier)
	l.recordTelemetry(r, statusLabel, tier)

	statusCode := entry.StatusCode
	if statusCode == 0 {
		statusCode = http.StatusOK
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_, _ = w.Write(entry.Payload)
	return true
}

func (l metricCacheLookup) storeAndWrite(w http.ResponseWriter, r *http.Request, statusCode int, seriesCount int, payloadObj any) {
	raw, err := json.Marshal(payloadObj)
	if err != nil {
		writeInternalError(w, r, err)
		return
	}
	payload := append(raw, '\n')
	execMs := time.Since(l.startedAt).Milliseconds()

	w.Header().Set(strataCacheHeader, metricCacheResultMiss)
	w.Header().Set(strataCacheTierHeader, "none")
	l.recordTelemetry(r, metricCacheResultMiss, "none")

	if l.cache != nil {
		l.cache.RecordMiss(l.tenant)
		if statusCode == http.StatusOK {
			entry := &CachedMetricResult{
				Payload:        payload,
				StatusCode:     statusCode,
				SeriesCount:    seriesCount,
				Prefetched:     false,
				TemplateHash:   l.templateHash,
				QueryTemplate:  l.template,
				Endpoint:       l.endpoint,
				WindowSec:      l.windowSec,
				StepSec:        l.stepSec,
				ExecDurationMs: execMs,
				Tenant:         l.tenant,
				ScopeHash:      l.scopeHash,
			}
			_ = l.cache.Set(r.Context(), l.cacheKey, entry, l.ttl)
			if l.l2 != nil {
				_ = l.l2.Set(r.Context(), l.cacheKey, entry, l.ttl)
			}
		}
	} else if l.l2 != nil && statusCode == http.StatusOK {
		_ = l.l2.Set(r.Context(), l.cacheKey, &CachedMetricResult{
			Payload:        payload,
			StatusCode:     statusCode,
			SeriesCount:    seriesCount,
			Prefetched:     false,
			TemplateHash:   l.templateHash,
			QueryTemplate:  l.template,
			Endpoint:       l.endpoint,
			WindowSec:      l.windowSec,
			StepSec:        l.stepSec,
			ExecDurationMs: execMs,
			Tenant:         l.tenant,
			ScopeHash:      l.scopeHash,
		}, l.ttl)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_, _ = w.Write(payload)
}

func (s *Service) handleCacheStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	identity, _ := authz.IdentityFromContext(r.Context())
	requestedTenant := strings.TrimSpace(r.URL.Query().Get("tenant"))

	scopedToTenant := ""
	if s.policyGate != nil && s.policyGate.Enforced() && !s.policyGate.CanReadAudit(identity) {
		scopedToTenant = s.defaultTenant
		if scopedToTenant == "" {
			scopedToTenant = s.tenantFromRequest(r)
		}
	} else if requestedTenant != "" {
		scopedToTenant = requestedTenant
	}

	var stats MetricCacheStats
	if cache := s.getEvalMetricCache(); cache != nil {
		if scopedToTenant != "" {
			stats = cache.StatsForTenant(scopedToTenant)
		} else {
			stats = cache.Stats()
		}
	} else {
		stats = MetricCacheStats{
			Tiers: map[string]CacheTierStats{
				metricCacheTierL1: {Enabled: false},
				"l2":              {Enabled: false, Backend: "valkey"},
			},
			Brains: map[string]BrainPerfStats{
				defaultBrainHabit:    {},
				defaultBrainEventLLM: {},
			},
			TopTemplates: []TopPrefetchedTemplate{},
		}
	}

	mode := strings.ToLower(strings.TrimSpace(os.Getenv("PREFETCH_MODE")))
	if mode == "" {
		mode = "shadow"
	}
	llmMode := strings.ToLower(strings.TrimSpace(os.Getenv("PREFETCH_LLM_MODE")))
	if llmMode == "" {
		llmMode = "local"
	}
	storeName := prefetchStoreBackendLogEngine
	if store := s.getPrefetchStore(); store != nil {
		storeName = store.BackendName()
	}
	if l2 := s.getEvalMetricL2(); l2 != nil {
		if stats.Tiers == nil {
			stats.Tiers = make(map[string]CacheTierStats)
		}
		stats.Tiers[metricCacheTierL2] = l2.TierStats(r.Context())
	}
	driftSnap := s.getDriftWatcher().Snapshot(scopedToTenant)

	writeJSON(w, http.StatusOK, cacheStatsResponse{
		Mode:          mode,
		LLMMode:       llmMode,
		Store:         storeName,
		DriftState:    driftSnap.State,
		ModelRevision: driftSnap.ModelRevision,
		HalfLifeDays:  driftSnap.HalfLifeDays,
		ActiveBudget:  driftSnap.ActiveBudget,
		DriftEvents:   driftSnap.RecentEvents,
		Tenant:        scopedToTenant,
		Window15m:     stats.Window15m,
		Tiers:         stats.Tiers,
		Brains:        stats.Brains,
		TopTemplates:  stats.TopTemplates,
	})
}

type prefetchCandidatesRequest struct {
	Candidates []PrefetchCandidate `json:"candidates"`
}

func (s *Service) handlePrefetchCandidates(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	identity, _ := authz.IdentityFromContext(r.Context())
	if s.policyGate != nil && s.policyGate.Enforced() && !s.policyGate.CanReadAudit(identity) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden: audit or admin scope required"})
		return
	}
	var req prefetchCandidatesRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON request"})
		return
	}
	res := s.getPrefetchExecutor().ExecuteCandidates(r.Context(), req.Candidates)
	writeJSON(w, http.StatusOK, res)
}
