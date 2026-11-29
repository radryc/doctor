package query

import (
	"fmt"
	"testing"
	"time"
)

func TestDriftWatcherFullRecoveryLifecycle(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	w := NewDriftWatcher(0.40, 0.55)

	// < 20 samples: even low precision does NOT trigger drift prematurely
	d0 := w.Evaluate("payments", CacheWindowStats{HitsPrefetch: 1, ExpiredUnused: 9, PrefetchPrecision: 0.10}, 0, 0, false, now)
	if d0.State != DriftStateHealthy || d0.TriggerRefit {
		t.Fatalf("expected HEALTHY with <20 samples, got %+v", d0)
	}

	// >= 20 samples and < 40% precision -> DRIFT_THROTTLED
	d1 := w.Evaluate("payments", CacheWindowStats{HitsPrefetch: 6, ExpiredUnused: 14, PrefetchPrecision: 0.30}, 0, 0, false, now.Add(time.Minute))
	if d1.State != DriftStateThrottled || !d1.TriggerRefit || d1.ActiveBudget != 5 || d1.HalfLifeDays != 2.0 {
		t.Fatalf("expected DRIFT_THROTTLED, got %+v", d1)
	}

	// Refit completes -> SHADOW_RECOVERY
	w.MarkRefitComplete("payments", "v3", now.Add(2*time.Minute))
	snap := w.Snapshot("payments")
	if snap.State != DriftStateShadowRecovery || snap.ModelRevision != "v3" {
		t.Fatalf("expected SHADOW_RECOVERY with rev v3, got %+v", snap)
	}

	// 1st shadow window >= 55% stays in SHADOW_RECOVERY
	d2 := w.Evaluate("payments", CacheWindowStats{}, 0.60, 10, false, now.Add(17*time.Minute))
	if d2.State != DriftStateShadowRecovery || !d2.ShadowOnly {
		t.Fatalf("expected SHADOW_RECOVERY after 1st pass, got %+v", d2)
	}

	// 2nd consecutive shadow window >= 55% -> HEALTHY with restored budget & half-life
	d3 := w.Evaluate("payments", CacheWindowStats{}, 0.65, 10, false, now.Add(32*time.Minute))
	if d3.State != DriftStateHealthy || d3.ActiveBudget != 20 || d3.HalfLifeDays != 14.0 || d3.ShadowOnly {
		t.Fatalf("expected restored HEALTHY after 2nd pass, got %+v", d3)
	}

	// Failed shadow pass resets back to DRIFT_THROTTLED
	w.Evaluate("payments", CacheWindowStats{HitsPrefetch: 5, ExpiredUnused: 15, PrefetchPrecision: 0.25}, 0, 0, false, now.Add(40*time.Minute))
	w.MarkRefitComplete("payments", "v4", now.Add(41*time.Minute))
	dFail := w.Evaluate("payments", CacheWindowStats{}, 0.30, 8, false, now.Add(56*time.Minute))
	if dFail.State != DriftStateThrottled || !dFail.TriggerRefit {
		t.Fatalf("expected failed shadow recovery to return to DRIFT_THROTTLED, got %+v", dFail)
	}
}

func TestDriftWatcherBaselineDropBackpressureAndMissCap(t *testing.T) {
	now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	w := NewDriftWatcherFromEnv()

	// Establish 80% baseline
	w.Evaluate("ops", CacheWindowStats{HitsPrefetch: 16, ExpiredUnused: 4, PrefetchPrecision: 0.80}, 0, 0, false, now)

	// Drop to 55% (still > 40% floor, but > 15pp drop from 80%) -> DRIFT_THROTTLED
	dDrop := w.Evaluate("ops", CacheWindowStats{HitsPrefetch: 11, ExpiredUnused: 9, PrefetchPrecision: 0.55}, 0, 0, false, now.Add(5*time.Minute))
	if dDrop.State != DriftStateThrottled || dDrop.Reason != "hit_rate_drop_from_baseline" {
		t.Fatalf("expected baseline-drop drift, got %+v", dDrop)
	}

	// Backpressure pauses and restores prior state when cleared
	dPause := w.Evaluate("ops", CacheWindowStats{}, 0, 0, true, now.Add(6*time.Minute))
	if dPause.State != DriftStatePausedBackpressure || dPause.ActiveBudget != 0 {
		t.Fatalf("expected PAUSED_BACKPRESSURE, got %+v", dPause)
	}
	dResume := w.Evaluate("ops", CacheWindowStats{}, 0, 0, false, now.Add(7*time.Minute))
	if dResume.State != DriftStateThrottled {
		t.Fatalf("expected resume to DRIFT_THROTTLED, got %+v", dResume)
	}

	// Record 12 misses -> capped at 10 per tenant, isolated from other tenants
	for i := 0; i < 12; i++ {
		w.RecordMiss("ops", []string{fmt.Sprintf("p%d", i)}, []string{"actual"}, now.Add(time.Duration(i)*time.Second))
	}
	snapOps := w.Snapshot("ops")
	snapOther := w.Snapshot("other")
	if len(snapOps.RecentMisses) != 10 || snapOps.RecentMisses[0].Predicted[0] != "p2" {
		t.Fatalf("expected ring cap of 10 starting at p2, got %+v", snapOps.RecentMisses)
	}
	if snapOther.State != DriftStateHealthy || len(snapOther.RecentMisses) != 0 {
		t.Fatalf("expected isolated snapshot for other tenant, got %+v", snapOther)
	}
}
