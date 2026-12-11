package oncall

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/alerting"
)

func TestMemoryTimerStore(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryTimerStore()
	now := time.Unix(1700000000, 0)
	esc := &Escalation{Tenant: "t", Partition: "p", PolicyID: "pol", AlertFingerprint: "fp", State: EscalationWaiting, NextFireAt: now}
	if err := store.Save(ctx, esc); err != nil {
		t.Fatalf("save: %v", err)
	}
	got, err := store.Load(ctx, "t", "p", "fp")
	if err != nil || got == nil || got.AlertFingerprint != "fp" {
		t.Fatalf("load = %+v err=%v", got, err)
	}
	if due, _ := store.ListDue(ctx, now.Add(time.Second)); len(due) != 1 {
		t.Fatalf("due = %d, want 1", len(due))
	}
	if due, _ := store.ListDue(ctx, now.Add(-time.Second)); len(due) != 0 {
		t.Fatalf("not-yet-due = %d, want 0", len(due))
	}
	if got, _ := store.Load(ctx, "t", "p", "nope"); got != nil {
		t.Fatalf("missing load = %+v", got)
	}
}

func TestMonoFSTimerStore(t *testing.T) {
	ctx := context.Background()
	files := alerting.NewMemoryStore()
	store := NewMonoFSTimerStore(files, "tok", "/doctor/v1/oncall")
	now := time.Unix(1700000000, 0)
	esc := &Escalation{Tenant: "t", Partition: "p", PolicyID: "pol", AlertFingerprint: "fp", State: EscalationWaiting, NextFireAt: now}
	if err := store.Save(ctx, esc); err != nil {
		t.Fatalf("save: %v", err)
	}
	got, err := store.Load(ctx, "t", "p", "fp")
	if err != nil || got == nil || got.PolicyID != "pol" {
		t.Fatalf("load = %+v err=%v", got, err)
	}
	if due, err := store.ListDue(ctx, now.Add(time.Minute)); err != nil || len(due) != 1 {
		t.Fatalf("due = %d err=%v, want 1", len(due), err)
	}
	// A stopped escalation is no longer due.
	got.State = EscalationAcknowledged
	if err := store.Save(ctx, got); err != nil {
		t.Fatalf("re-save: %v", err)
	}
	if due, _ := store.ListDue(ctx, now.Add(2*time.Minute)); len(due) != 0 {
		t.Fatalf("acknowledged escalation still due: %d", len(due))
	}
	if got, _ := store.Load(ctx, "t", "p", "missing"); got != nil {
		t.Fatalf("missing load = %+v", got)
	}
}

func TestNewMonoFSTimerStoreDefaultRoot(t *testing.T) {
	store := NewMonoFSTimerStore(alerting.NewMemoryStore(), "", "")
	if store.Root != "/doctor/v1/oncall" || store.stateRoot() != "/doctor/v1/oncall/state" {
		t.Fatalf("root = %q stateRoot = %q", store.Root, store.stateRoot())
	}
}

func BenchmarkMonoFSTimerStoreSave(b *testing.B) {
	files := alerting.NewMemoryStore()
	store := NewMonoFSTimerStore(files, "tok", "/doctor/v1/oncall")
	esc := &Escalation{Tenant: "t", Partition: "p", PolicyID: "pol", AlertFingerprint: "fp", State: EscalationWaiting, NextFireAt: time.Unix(1700000000, 0)}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := store.Save(context.Background(), esc); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkMonoFSTimerStoreListDue(b *testing.B) {
	files := alerting.NewMemoryStore()
	store := NewMonoFSTimerStore(files, "tok", "/doctor/v1/oncall")
	now := time.Unix(1700000000, 0)
	for i := 0; i < 100; i++ {
		esc := &Escalation{Tenant: "t", Partition: "p", PolicyID: "pol", AlertFingerprint: fmt.Sprintf("fp%d", i), State: EscalationWaiting, NextFireAt: now}
		_ = store.Save(context.Background(), esc)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := store.ListDue(context.Background(), now.Add(time.Minute)); err != nil {
			b.Fatal(err)
		}
	}
}
