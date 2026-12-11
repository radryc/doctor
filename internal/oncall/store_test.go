package oncall

import (
	"context"
	"errors"
	"testing"

	doctorstore "github.com/radryc/doctor/internal/store"
)

func TestScheduleStoreCRUD(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	sched := weeklySchedule("platform-primary")

	if _, _, err := store.GetSchedule(ctx, "default", "platform", sched.ID); err != nil {
		t.Fatalf("get missing: %v", err)
	}
	if err := store.PutSchedule(ctx, sched, "absent"); err != nil {
		t.Fatalf("put: %v", err)
	}
	got, version, err := store.GetSchedule(ctx, "default", "platform", sched.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got == nil || got.ID != sched.ID {
		t.Fatalf("got %+v, want schedule %q", got, sched.ID)
	}
	if version == "" || version == "absent" {
		t.Fatalf("got version %q, want a real version", version)
	}
	list, err := store.ListSchedules(ctx, "default", "platform")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("got %d schedules, want 1", len(list))
	}
	if err := store.DeleteSchedule(ctx, "default", "platform", sched.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	got, _, err = store.GetSchedule(ctx, "default", "platform", sched.ID)
	if err != nil {
		t.Fatalf("get after delete: %v", err)
	}
	if got != nil {
		t.Fatalf("schedule still present after delete: %+v", got)
	}
}

func TestScheduleStoreRejectsInvalid(t *testing.T) {
	store := newTestStore(t)
	bad := Schedule{Version: 1, ID: "bad", Tenant: "default", Partition: "platform"}
	if err := store.PutSchedule(context.Background(), bad, "absent"); err == nil {
		t.Fatal("expected validation error for schedule without rotations/layers")
	}
}

func TestScheduleStoreCASConflict(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	sched := weeklySchedule("platform-primary")
	if err := store.PutSchedule(ctx, sched, "absent"); err != nil {
		t.Fatalf("put: %v", err)
	}
	err := store.PutSchedule(ctx, sched, "absent")
	if !errors.Is(err, doctorstore.ErrConflict) {
		t.Fatalf("got %v, want ErrConflict", err)
	}
}

func TestEscalationStoreCRUD(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	policy := EscalationPolicy{
		Version: 1, ID: "platform-critical", Tenant: "default", Partition: "platform",
		Match: Match{Severity: "critical", Labels: map[string]string{"team": "platform-sre"}},
		Steps: []Step{
			{Delay: "0m", Target: Target{Schedule: "platform-primary"}},
			{Delay: "10m", Target: Target{Schedule: "platform-primary", Notify: []string{"slack", "fcb"}}},
		},
		Repeat: "15m",
	}
	if err := store.PutEscalation(ctx, policy, "absent"); err != nil {
		t.Fatalf("put: %v", err)
	}
	got, _, err := store.GetEscalation(ctx, "default", "platform", policy.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got == nil || got.ID != policy.ID || got.Until != "acknowledged" {
		t.Fatalf("got %+v, want policy with default Until", got)
	}
	if err := store.PutEscalation(ctx, EscalationPolicy{Version: 1, ID: "empty", Tenant: "default", Partition: "platform"}, "absent"); err == nil {
		t.Fatal("expected validation error for escalation with no steps")
	}
	if err := store.DeleteEscalation(ctx, "default", "platform", policy.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
}
