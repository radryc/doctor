package query

import (
	"context"
	"testing"
	"time"
)

type fakePrefetchStore struct {
	aggs        []TemplateBucketStat
	transitions []TemplateTransition
	top         []TemplateSummary
	outcomes    []PrefetchOutcome
}

func (f *fakePrefetchStore) BackendName() string { return "logengine" }
func (f *fakePrefetchStore) QueryHistoryAggregates(_ context.Context, _, _ string, _, _ time.Time) ([]TemplateBucketStat, error) {
	return f.aggs, nil
}
func (f *fakePrefetchStore) QuerySessionTransitions(_ context.Context, _, _ string, _, _ time.Time, _ time.Duration) ([]TemplateTransition, error) {
	return f.transitions, nil
}
func (f *fakePrefetchStore) ListTopTemplates(_ context.Context, _, _ string, _ time.Time, _ int) ([]TemplateSummary, error) {
	return f.top, nil
}
func (f *fakePrefetchStore) WritePrefetchOutcome(_ context.Context, o PrefetchOutcome) error {
	f.outcomes = append(f.outcomes, o)
	return nil
}
func (f *fakePrefetchStore) ReadPrefetchOutcomes(_ context.Context, _ string, _, _ time.Time) ([]PrefetchOutcomeStat, error) {
	return nil, nil
}

func TestHabitEngineRecencyDecayAndCalendarRanking(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC) // Monday + month_end (Nov 30)
	store := &fakePrefetchStore{
		aggs: []TemplateBucketStat{
			{
				TemplateHash:  "fast-tpl",
				QueryTemplate: "up",
				Endpoint:      "/api/v1/query",
				DayOfWeek:     int(now.Weekday()),
				HourOfDay:     9,
				Hits:          500,
				AvgDurationMs: 12, // below 50ms floor
				LastSeen:      now.Add(-1 * time.Hour),
			},
			{
				TemplateHash:  "stale-tpl",
				QueryTemplate: "old_report",
				Endpoint:      "/api/v1/query_range",
				WindowSec:     3600,
				StepSec:       60,
				DayOfWeek:     int(now.Weekday()),
				HourOfDay:     9,
				Hits:          50,
				AvgDurationMs: 400,
				LastSeen:      now.Add(-28 * 24 * time.Hour),
			},
			{
				TemplateHash:  "fresh-tpl",
				QueryTemplate: "monthly_revenue_latency",
				Endpoint:      "/api/v1/query_range",
				WindowSec:     3600,
				StepSec:       60,
				DayOfWeek:     int(now.Weekday()),
				HourOfDay:     9,
				Hits:          50,
				AvgDurationMs: 400,
				LastSeen:      now.Add(-2 * time.Hour),
			},
		},
		transitions: []TemplateTransition{
			{FromTemplateHash: "fresh-tpl", ToTemplateHash: "followup-a", ToQueryTemplate: "db_latency", ToEndpoint: "/api/v1/query_range", ToWindowSec: 3600, ToStepSec: 60, Count: 8},
			{FromTemplateHash: "fresh-tpl", ToTemplateHash: "followup-b", ToQueryTemplate: "pod_restarts", ToEndpoint: "/api/v1/query_range", ToWindowSec: 3600, ToStepSec: 60, Count: 2},
		},
	}

	engine := &HabitEngine{}
	state14, err := engine.Fit(context.Background(), store, "payments", "scope-1", now, 14.0)
	if err != nil {
		t.Fatalf("Fit(14d) error: %v", err)
	}
	if state14.Templates["fresh-tpl"].TotalWeight <= state14.Templates["stale-tpl"].TotalWeight {
		t.Fatalf("expected fresh template weight > stale weight")
	}

	// Fast 2-day half-life during drift shrinks stale weight even further
	state2, err := engine.Fit(context.Background(), store, "payments", "scope-1", now, 2.0)
	if err != nil {
		t.Fatalf("Fit(2d) error: %v", err)
	}
	if state2.Templates["stale-tpl"].TotalWeight >= state14.Templates["stale-tpl"].TotalWeight {
		t.Fatalf("expected 2d half-life to decay stale weight more strongly")
	}

	preds := engine.PredictScheduled(state14, now, 10, 50.0, 0.01)
	if len(preds) != 2 {
		t.Fatalf("expected 2 predictions (fast-tpl filtered out), got %d: %+v", len(preds), preds)
	}
	if preds[0].TemplateHash != "fresh-tpl" {
		t.Fatalf("expected fresh-tpl ranked #1, got %+v", preds[0])
	}
	if preds[0].Reason != "habit_monday" {
		t.Fatalf("expected calendar flag reason, got %q", preds[0].Reason)
	}

	next := engine.PredictNextClick(state14, "fresh-tpl", 5, 0.35)
	if len(next) != 1 || next[0].TemplateHash != "followup-a" || next[0].Confidence != 0.8 {
		t.Fatalf("unexpected next-click predictions: %+v", next)
	}
}

func TestModelStateStoreSaveLoadRollback(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		store ModelStateStore
	}{
		{"memory", NewMemoryModelStateStore()},
		{"disk", NewDiskModelStateStore(t.TempDir())},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rev1, err := tc.store.Save(ctx, "payments:scope1", []byte(`{"v":1}`))
			if err != nil || rev1 != "v1" {
				t.Fatalf("Save v1: rev=%q err=%v", rev1, err)
			}
			rev2, err := tc.store.Save(ctx, "payments:scope1", []byte(`{"v":2}`))
			if err != nil || rev2 != "v2" {
				t.Fatalf("Save v2: rev=%q err=%v", rev2, err)
			}
			data, rev, err := tc.store.Load(ctx, "payments:scope1")
			if err != nil || rev != "v2" || string(data) != `{"v":2}` {
				t.Fatalf("Load v2: data=%q rev=%q err=%v", string(data), rev, err)
			}
			rolled, err := tc.store.Rollback(ctx, "payments:scope1")
			if err != nil || rolled != "v1" {
				t.Fatalf("Rollback: rev=%q err=%v", rolled, err)
			}
			data, rev, err = tc.store.Load(ctx, "payments:scope1")
			if err != nil || rev != "v1" || string(data) != `{"v":1}` {
				t.Fatalf("Load after rollback: data=%q rev=%q err=%v", string(data), rev, err)
			}
			if _, err := tc.store.Rollback(ctx, "payments:scope1"); err == nil {
				t.Fatal("expected rollback at v1 to fail")
			}
		})
	}

	t.Setenv("PREFETCH_MODEL_STATE_STORE", "disk")
	t.Setenv("PREFETCH_MODEL_STATE_DIR", t.TempDir())
	if _, ok := NewModelStateStoreFromEnv().(*DiskModelStateStore); !ok {
		t.Fatal("expected DiskModelStateStore when PREFETCH_MODEL_STATE_DIR is set")
	}
	t.Setenv("PREFETCH_MODEL_STATE_STORE", "memory")
	t.Setenv("PREFETCH_MODEL_STATE_DIR", "")
	if _, ok := NewModelStateStoreFromEnv().(*MemoryModelStateStore); !ok {
		t.Fatal("expected MemoryModelStateStore when PREFETCH_MODEL_STATE_DIR is empty")
	}
}
