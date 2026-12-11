package oncall

import (
	"context"
	"errors"
	"io"
	"log"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/alerting"
)

func testLogger() *log.Logger { return log.New(io.Discard, "", 0) }

type failingTimerStore struct{ err error }

func (f failingTimerStore) Save(context.Context, *Escalation) error { return f.err }
func (f failingTimerStore) Load(context.Context, string, string, string) (*Escalation, error) {
	return nil, f.err
}
func (f failingTimerStore) ListDue(context.Context, time.Time) ([]*Escalation, error) {
	return nil, f.err
}

func TestPagerFunc(t *testing.T) {
	var got PageRequest
	p := PagerFunc(func(_ context.Context, req PageRequest) error { got = req; return nil })
	if err := p.Page(context.Background(), PageRequest{Step: 2}); err != nil {
		t.Fatalf("page: %v", err)
	}
	if got.Step != 2 {
		t.Fatalf("request = %+v", got)
	}
}

func TestEngineDefaults(t *testing.T) {
	e := &Engine{Timers: NewMemoryTimerStore()}
	if e.maxRepeats() != 10 {
		t.Fatalf("default max repeats = %d, want 10", e.maxRepeats())
	}
	if e.now().IsZero() {
		t.Fatal("default now is zero")
	}
	if e.logger() == nil {
		t.Fatal("default logger is nil")
	}
	if n, err := e.Scan(context.Background()); err != nil || n != 0 {
		t.Fatalf("empty scan = %d,%v", n, err)
	}
}

func TestEngineStartErrors(t *testing.T) {
	ctx := context.Background()
	valid := EscalationPolicy{ID: "p", Steps: []Step{{Target: Target{Channel: "x"}}}}

	if _, err := (&Engine{Timers: NewMemoryTimerStore()}).Start(ctx, EscalationPolicy{ID: "p"}, AlertRef{Fingerprint: "f"}); err == nil {
		t.Fatal("expected an invalid-policy error")
	}
	if _, err := (&Engine{Timers: NewMemoryTimerStore()}).Start(ctx, valid, AlertRef{}); err == nil {
		t.Fatal("expected a missing-fingerprint error")
	}
	if _, err := (&Engine{}).Start(ctx, valid, AlertRef{Fingerprint: "f"}); err == nil {
		t.Fatal("expected a missing-timer-store error")
	}
	if _, err := (&Engine{Timers: failingTimerStore{err: errors.New("boom")}}).Start(ctx, valid, AlertRef{Fingerprint: "f"}); err == nil {
		t.Fatal("expected a save error")
	}
}

func TestEngineScanErrors(t *testing.T) {
	if _, err := (&Engine{Timers: failingTimerStore{err: errors.New("boom")}}).Scan(context.Background()); err == nil {
		t.Fatal("expected a list-due error")
	}
	// Policy unavailable: the escalation is skipped, not failed.
	policies := newTestStore(t)
	store := NewMemoryTimerStore()
	now := time.Now().UTC().Add(-time.Minute)
	_ = store.Save(context.Background(), &Escalation{
		Tenant: "t", Partition: "p", PolicyID: "missing", AlertFingerprint: "fp",
		State: EscalationWaiting, NextFireAt: now,
	})
	e := &Engine{Timers: store, Policies: policies, Pager: &fakePager{}, Logger: testLogger()}
	if n, err := e.Scan(context.Background()); err != nil || n != 0 {
		t.Fatalf("missing policy scan = %d,%v", n, err)
	}
}

func TestEngineScanExhaustsBeyondSteps(t *testing.T) {
	ctx := context.Background()
	policies := newTestStore(t)
	putPolicy(t, policies, EscalationPolicy{ID: "p", Tenant: "default", Partition: "p", Steps: []Step{{Target: Target{Channel: "x"}}}})
	store := NewMemoryTimerStore()
	_ = store.Save(ctx, &Escalation{
		Tenant: "default", Partition: "p", PolicyID: "p", AlertFingerprint: "fp",
		State: EscalationWaiting, Step: 5, NextFireAt: time.Now().UTC().Add(-time.Minute),
	})
	e := &Engine{Timers: store, Policies: policies, Pager: &fakePager{}, Logger: testLogger()}
	if _, err := e.Scan(ctx); err != nil {
		t.Fatalf("scan: %v", err)
	}
	esc, _ := store.Load(ctx, "default", "p", "fp")
	if esc == nil || esc.State != EscalationExhausted {
		t.Fatalf("state = %+v, want exhausted", esc)
	}
}

func TestEngineStopErrors(t *testing.T) {
	ctx := context.Background()
	if err := (&Engine{}).Ack(ctx, "t", "p", "f", "a"); err == nil {
		t.Fatal("expected a missing-timer-store error")
	}
	e := &Engine{Timers: NewMemoryTimerStore(), Policies: newTestStore(t)}
	if err := e.Ack(ctx, "t", "p", "missing", "a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing ack err = %v, want ErrNotFound", err)
	}
	if err := e.Ack(ctx, "t", "p", "missing", "a"); err == nil {
		t.Fatal("expected an error")
	}
	if err := (&Engine{Timers: failingTimerStore{err: errors.New("boom")}}).Ack(ctx, "t", "p", "f", "a"); err == nil {
		t.Fatal("expected a load error")
	}
}

func TestDurationOrZero(t *testing.T) {
	if durationOrZero("not-a-duration") != 0 || durationOrZero("-5m") != 0 {
		t.Fatal("invalid/negative durations must be zero")
	}
	if durationOrZero("5m") != 5*time.Minute {
		t.Fatal("valid duration parsed incorrectly")
	}
}

func TestTimerStoreEdges(t *testing.T) {
	ctx := context.Background()
	var nilEsc *Escalation
	if err := NewMemoryTimerStore().Save(ctx, nilEsc); err == nil {
		t.Fatal("memory save(nil) should fail")
	}
	if err := NewMonoFSTimerStore(alerting.NewMemoryStore(), "t", "").Save(ctx, nilEsc); err == nil {
		t.Fatal("monofs save(nil) should fail")
	}
	mono := NewMonoFSTimerStore(alerting.NewMemoryStore(), "t", "")
	if due, err := mono.ListDue(ctx, time.Now()); err != nil || len(due) != 0 {
		t.Fatalf("fresh ListDue = %d,%v", len(due), err)
	}
	if got, err := mono.Load(ctx, "t", "p", "f"); err != nil || got != nil {
		t.Fatalf("fresh Load = %+v,%v", got, err)
	}
	if due, err := NewMemoryTimerStore().ListDue(ctx, time.Now()); err != nil || len(due) != 0 {
		t.Fatalf("empty memory ListDue = %d,%v", len(due), err)
	}
}

func TestTimerStoreLoadWithoutPartition(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	mem := NewMemoryTimerStore()
	if err := mem.Save(ctx, &Escalation{Tenant: "t", Partition: "p", PolicyID: "pol", AlertFingerprint: "fp", State: EscalationWaiting, NextFireAt: now}); err != nil {
		t.Fatalf("memory save: %v", err)
	}
	if got, err := mem.Load(ctx, "t", "", "fp"); err != nil || got == nil {
		t.Fatalf("memory load without partition = %+v,%v", got, err)
	}
	mono := NewMonoFSTimerStore(alerting.NewMemoryStore(), "tok", "")
	if err := mono.Save(ctx, &Escalation{Tenant: "t", Partition: "p", PolicyID: "pol", AlertFingerprint: "fp", State: EscalationWaiting, NextFireAt: now}); err != nil {
		t.Fatalf("monofs save: %v", err)
	}
	if got, err := mono.Load(ctx, "t", "", "fp"); err != nil || got == nil {
		t.Fatalf("monofs load without partition = %+v,%v", got, err)
	}
}
