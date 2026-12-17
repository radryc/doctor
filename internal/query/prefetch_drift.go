package query

import (
	"os"
	"strconv"
	"strings"

	"github.com/radryc/prefetcher"
)

const (
	DriftStateHealthy            = prefetcher.StateHealthy
	DriftStateThrottled          = prefetcher.StateThrottled
	DriftStateShadowRecovery     = prefetcher.StateShadowRecovery
	DriftStatePausedBackpressure = prefetcher.StatePausedBackpressure

	defaultDriftMinHitRate         = 0.40
	defaultShadowRecoveryHitRate   = 0.55
	defaultNormalPrefetchBudget    = 20
	defaultThrottledPrefetchBudget = 5
)

type DriftEvent = prefetcher.DriftEvent
type RecentMissRecord = prefetcher.RecentMissRecord
type DriftTenantSnapshot = prefetcher.DriftSnapshot
type DriftDecision = prefetcher.DriftDecision
type DriftWatcher = prefetcher.DriftWatcher

func NewDriftWatcherFromEnv() *DriftWatcher {
	minHit := envFloatDefault("PREFETCH_DRIFT_MIN_HIT_RATE", defaultDriftMinHitRate)
	recHit := envFloatDefault("PREFETCH_SHADOW_RECOVERY_HIT_RATE", defaultShadowRecoveryHitRate)
	return NewDriftWatcher(minHit, recHit)
}

func NewDriftWatcher(minHitRate, recoveryHitRate float64) *DriftWatcher {
	return prefetcher.NewDriftWatcherWithObserver(minHitRate, recoveryHitRate, doctorPrefetchObserver{})
}

func envFloatDefault(name string, fallback float64) float64 {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || v <= 0 || v > 1 {
		return fallback
	}
	return v
}
