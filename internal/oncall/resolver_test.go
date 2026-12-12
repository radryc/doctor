package oncall

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/alerting"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	return NewStore(alerting.NewMemoryStore(), "test-token", "/doctor/v1/oncall")
}

func mustTime(t *testing.T, raw string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return parsed
}

func weeklySchedule(id string) Schedule {
	return Schedule{
		Version:   1,
		ID:        id,
		Name:      id,
		Tenant:    "default",
		Partition: "platform",
		Timezone:  "Europe/Berlin",
		Rotations: []Rotation{{
			ID:       "week-a",
			Users:    []string{"alice", "bob"},
			Start:    "2026-12-01T00:00:00Z",
			Duration: "168h",
		}},
	}
}

func TestRotationReturnsCorrectUserAtBoundaries(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	if err := store.PutSchedule(ctx, weeklySchedule("platform-primary"), "absent"); err != nil {
		t.Fatalf("put schedule: %v", err)
	}
	resolver := &ScheduleResolver{Store: store}

	start := mustTime(t, "2026-12-01T00:00:00Z")
	cases := []struct {
		name string
		at   time.Time
		want string
	}{
		{"shift start", start, "alice"},
		{"last instant of alice shift", start.Add(168*time.Hour - time.Second), "alice"},
		{"first instant of bob shift", start.Add(168 * time.Hour), "bob"},
		{"third shift returns to alice", start.Add(2 * 168 * time.Hour), "alice"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolver.Resolve(ctx, Request{Tenant: "default", Partition: "platform", Schedule: "platform-primary", At: tc.at})
			if err != nil {
				t.Fatalf("resolve: %v", err)
			}
			if got.User != tc.want || got.Source != "rotation" {
				t.Fatalf("at %s: got user=%q source=%q, want user=%q source=rotation", tc.at, got.User, got.Source, tc.want)
			}
		})
	}
}

// TestRotationAcrossDST asserts the shift is deterministic across a daylight
// saving transition. Durations are evaluated in absolute time, so the active
// user does not depend on the local wall clock.
func TestRotationAcrossDST(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	sched := weeklySchedule("platform-primary")
	sched.Rotations[0].Start = "2026-03-01T00:00:00Z"
	if err := store.PutSchedule(ctx, sched, "absent"); err != nil {
		t.Fatalf("put schedule: %v", err)
	}
	resolver := &ScheduleResolver{Store: store}

	// 2026-03-29 is the EU spring-forward day. Four weeks after start is the
	// fifth shift (index 4), which modulo two users is alice.
	got, err := resolver.Resolve(ctx, Request{
		Tenant: "default", Partition: "platform", Schedule: "platform-primary",
		At: mustTime(t, "2026-03-29T12:00:00Z"),
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got.User != "alice" || got.Source != "rotation" {
		t.Fatalf("DST day: got user=%q source=%q, want alice/rotation", got.User, got.Source)
	}
}

func TestOverrideTakesPrecedenceAndExpires(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	if err := store.PutSchedule(ctx, weeklySchedule("platform-primary"), "absent"); err != nil {
		t.Fatalf("put schedule: %v", err)
	}
	override := Override{
		Version: 1, ID: "alice-vacation", Tenant: "default", Partition: "platform",
		Schedule: "platform-primary", User: "carol",
		From: mustTime(t, "2026-12-20T00:00:00Z"), To: mustTime(t, "2026-12-27T00:00:00Z"),
		Reason: "Alice vacation", CreatedBy: "alice",
	}
	if err := store.PutOverride(ctx, override, "absent"); err != nil {
		t.Fatalf("put override: %v", err)
	}
	resolver := &ScheduleResolver{Store: store}

	inside, err := resolver.Resolve(ctx, Request{
		Tenant: "default", Partition: "platform", Schedule: "platform-primary",
		At: mustTime(t, "2026-12-22T12:00:00Z"),
	})
	if err != nil {
		t.Fatalf("resolve inside: %v", err)
	}
	if inside.User != "carol" || inside.Source != "override" || inside.Override != "alice-vacation" {
		t.Fatalf("inside: got %+v, want carol/override/alice-vacation", inside)
	}

	after, err := resolver.Resolve(ctx, Request{
		Tenant: "default", Partition: "platform", Schedule: "platform-primary",
		At: mustTime(t, "2026-12-28T12:00:00Z"),
	})
	if err != nil {
		t.Fatalf("resolve after: %v", err)
	}
	if after.Source != "rotation" {
		t.Fatalf("after: got source=%q, want rotation", after.Source)
	}

	// The expired override is ignored, not deleted.
	all, err := store.ListOverrides(ctx, "default", "platform")
	if err != nil {
		t.Fatalf("list overrides: %v", err)
	}
	if len(all) != 1 {
		t.Fatalf("expired override should be retained: got %d overrides", len(all))
	}
}

func TestResolveMissingSchedule(t *testing.T) {
	ctx := context.Background()
	resolver := &ScheduleResolver{Store: newTestStore(t)}
	_, err := resolver.Resolve(ctx, Request{Tenant: "default", Partition: "platform", Schedule: "nope"})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v, want ErrNotFound", err)
	}
}

func TestStaticResolver(t *testing.T) {
	resolver := &StaticResolver{User: "oncall@example.com"}
	res, err := resolver.Resolve(context.Background(), Request{Tenant: "default", Partition: "platform"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.User != "oncall@example.com" || res.Source != "static" {
		t.Fatalf("got %+v, want static oncall@example.com", res)
	}
}

func TestOverrideOverlapRejected(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	first := Override{
		Version: 1, ID: "a", Tenant: "default", Partition: "platform",
		Schedule: "p", User: "alice",
		From: mustTime(t, "2026-12-20T00:00:00Z"), To: mustTime(t, "2026-12-27T00:00:00Z"),
		Reason: "a", CreatedBy: "x",
	}
	if err := store.PutOverride(ctx, first, "absent"); err != nil {
		t.Fatalf("first override: %v", err)
	}
	second := Override{
		Version: 1, ID: "b", Tenant: "default", Partition: "platform",
		Schedule: "p", User: "bob",
		From: mustTime(t, "2026-12-25T00:00:00Z"), To: mustTime(t, "2026-12-30T00:00:00Z"),
		Reason: "b", CreatedBy: "x",
	}
	err := store.PutOverride(ctx, second, "absent")
	if !errors.Is(err, ErrOverrideOverlap) {
		t.Fatalf("got %v, want ErrOverrideOverlap", err)
	}
}
