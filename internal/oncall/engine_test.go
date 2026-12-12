package oncall

import (
	"context"
	"fmt"
	"io"
	"log"
	"sync"
	"testing"
	"time"
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) Now() time.Time          { return c.t }
func (c *fakeClock) Advance(d time.Duration) { c.t = c.t.Add(d) }

type fakePager struct {
	mu       sync.Mutex
	requests []PageRequest
	err      error
}

func (f *fakePager) Page(_ context.Context, req PageRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.requests = append(f.requests, req)
	return nil
}

func (f *fakePager) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

type fakeResolver struct{ user string }

func (f *fakeResolver) Name() string { return "fake" }
func (f *fakeResolver) Resolve(context.Context, Request) (Resolution, error) {
	return Resolution{User: f.user, Source: "fake"}, nil
}

func newEngine(t *testing.T) (*Engine, *fakePager, *fakeClock, *Store) {
	t.Helper()
	policies := newTestStore(t)
	clock := &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	pager := &fakePager{}
	e := &Engine{
		Timers:     NewMemoryTimerStore(),
		Policies:   policies,
		Pager:      pager,
		Resolver:   &fakeResolver{user: "alice@example.com"},
		Now:        clock.Now,
		MaxRepeats: 2,
		Logger:     log.New(io.Discard, "", 0),
	}
	return e, pager, clock, policies
}

func putPolicy(t *testing.T, store *Store, policy EscalationPolicy) {
	t.Helper()
	if err := store.PutEscalation(context.Background(), policy, "absent"); err != nil {
		t.Fatalf("put policy: %v", err)
	}
}

func TestEngineStartAndScanFiresSteps(t *testing.T) {
	e, pager, clock, policies := newEngine(t)
	policy := EscalationPolicy{
		ID: "p", Tenant: "default", Partition: "platform",
		Steps: []Step{
			{Delay: "0m", Target: Target{Schedule: "primary"}},
			{Delay: "10m", Target: Target{Schedule: "primary", Notify: []string{"slack"}}},
			{Delay: "20m", Target: Target{Channel: "incident-commander"}},
		},
	}
	putPolicy(t, policies, policy)

	esc, err := e.Start(context.Background(), policy, AlertRef{Tenant: "default", Partition: "platform", Fingerprint: "fp1", Severity: "critical"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if !esc.NextFireAt.Equal(clock.t) {
		t.Fatalf("first fire = %v, want %v", esc.NextFireAt, clock.t)
	}

	// Step 0 fires immediately.
	if n, err := e.Scan(context.Background()); err != nil || n != 1 {
		t.Fatalf("scan t0: n=%d err=%v", n, err)
	}
	// Step 1 is due at +10m.
	clock.Advance(9 * time.Minute)
	if n, _ := e.Scan(context.Background()); n != 0 {
		t.Fatalf("scan +9m fired %d, want 0", n)
	}
	clock.Advance(time.Minute)
	if n, _ := e.Scan(context.Background()); n != 1 {
		t.Fatalf("scan +10m fired %d, want 1", n)
	}
	// Step 2 at +20m exhausts.
	clock.Advance(10 * time.Minute)
	if n, _ := e.Scan(context.Background()); n != 1 {
		t.Fatalf("scan +20m fired %d, want 1", n)
	}
	esc, _ = e.Timers.Load(context.Background(), "default", "platform", "fp1")
	if esc == nil || esc.State != EscalationExhausted {
		t.Fatalf("state = %+v, want exhausted", esc)
	}
	if pager.count() != 3 {
		t.Fatalf("paged %d times, want 3", pager.count())
	}
	if pager.requests[0].ResolvedUser != "alice@example.com" {
		t.Fatalf("schedule step not resolved: %+v", pager.requests[0])
	}
}

func TestEngineAckCancelsTimers(t *testing.T) {
	e, pager, clock, policies := newEngine(t)
	policy := EscalationPolicy{
		ID: "p", Tenant: "default", Partition: "platform",
		Steps: []Step{{Delay: "0m", Target: Target{Channel: "x"}}, {Delay: "10m", Target: Target{Channel: "y"}}},
	}
	putPolicy(t, policies, policy)
	if _, err := e.Start(context.Background(), policy, AlertRef{Tenant: "default", Partition: "platform", Fingerprint: "fp2"}); err != nil {
		t.Fatalf("start: %v", err)
	}
	_, _ = e.Scan(context.Background())
	if err := e.Ack(context.Background(), "default", "platform", "fp2", "bob"); err != nil {
		t.Fatalf("ack: %v", err)
	}
	// Ack is idempotent.
	if err := e.Ack(context.Background(), "default", "platform", "fp2", "bob"); err != nil {
		t.Fatalf("re-ack: %v", err)
	}
	clock.Advance(time.Hour)
	if n, _ := e.Scan(context.Background()); n != 0 {
		t.Fatalf("acked escalation fired %d more times", n)
	}
	esc, _ := e.Timers.Load(context.Background(), "default", "platform", "fp2")
	if esc == nil || esc.State != EscalationAcknowledged || esc.AckBy != "bob" {
		t.Fatalf("state = %+v", esc)
	}
	if pager.count() != 1 {
		t.Fatalf("paged %d times, want 1", pager.count())
	}
}

func TestEngineResolveAndSilence(t *testing.T) {
	e, _, _, policies := newEngine(t)
	policy := EscalationPolicy{
		ID: "p", Tenant: "default", Partition: "platform",
		Steps: []Step{{Delay: "0m", Target: Target{Channel: "x"}}},
	}
	putPolicy(t, policies, policy)
	for _, tc := range []struct {
		fp    string
		stop  func() error
		state EscalationState
	}{
		{"r1", func() error { return e.Resolve(context.Background(), "default", "platform", "r1") }, EscalationResolved},
		{"s1", func() error { return e.Silence(context.Background(), "default", "platform", "s1") }, EscalationSilenced},
	} {
		if _, err := e.Start(context.Background(), policy, AlertRef{Tenant: "default", Partition: "platform", Fingerprint: tc.fp}); err != nil {
			t.Fatalf("start %s: %v", tc.fp, err)
		}
		if err := tc.stop(); err != nil {
			t.Fatalf("stop %s: %v", tc.fp, err)
		}
		esc, _ := e.Timers.Load(context.Background(), "default", "platform", tc.fp)
		if esc == nil || esc.State != tc.state {
			t.Fatalf("%s state = %+v, want %s", tc.fp, esc, tc.state)
		}
	}
}

func TestEngineRepeatUntilAck(t *testing.T) {
	e, pager, clock, policies := newEngine(t)
	e.MaxRepeats = 2
	policy := EscalationPolicy{
		ID: "p", Tenant: "default", Partition: "platform",
		Steps:  []Step{{Delay: "0m", Target: Target{Channel: "x"}}},
		Repeat: "5m",
	}
	putPolicy(t, policies, policy)
	if _, err := e.Start(context.Background(), policy, AlertRef{Tenant: "default", Partition: "platform", Fingerprint: "fp3"}); err != nil {
		t.Fatalf("start: %v", err)
	}
	// Fire once at t0, then twice on repeat, then exhaust.
	for i := 0; i < 3; i++ {
		if n, _ := e.Scan(context.Background()); n != 1 {
			t.Fatalf("scan %d fired %d, want 1", i, n)
		}
		clock.Advance(5 * time.Minute)
	}
	if n, _ := e.Scan(context.Background()); n != 0 {
		t.Fatalf("post-exhaust fired %d", n)
	}
	if pager.count() != 3 {
		t.Fatalf("paged %d times, want 3 (1 step + 2 repeats)", pager.count())
	}
}

func TestEnginePagerErrorRetries(t *testing.T) {
	e, pager, clock, policies := newEngine(t)
	policy := EscalationPolicy{ID: "p", Tenant: "default", Partition: "platform", Steps: []Step{{Delay: "0m", Target: Target{Channel: "x"}}}}
	putPolicy(t, policies, policy)
	if _, err := e.Start(context.Background(), policy, AlertRef{Tenant: "default", Partition: "platform", Fingerprint: "fp4"}); err != nil {
		t.Fatalf("start: %v", err)
	}
	pager.err = context.DeadlineExceeded
	if n, _ := e.Scan(context.Background()); n != 0 {
		t.Fatalf("failed page fired %d, want 0", n)
	}
	// The escalation is still waiting and fires on the next scan.
	pager.err = nil
	clock.Advance(time.Second)
	if n, _ := e.Scan(context.Background()); n != 1 {
		t.Fatalf("retry fired %d, want 1", n)
	}
	if pager.requests[0].Step != 0 || pager.requests[0].StepAttempt != 1 {
		t.Fatalf("retry request = %+v, want step 0 attempt 1", pager.requests[0])
	}
}

func BenchmarkEngineScan(b *testing.B) {
	e := &Engine{
		Timers:     NewMemoryTimerStore(),
		Pager:      PagerFunc(func(context.Context, PageRequest) error { return nil }),
		Now:        func() time.Time { return time.Unix(1700000000, 0) },
		MaxRepeats: 10,
	}
	clock := time.Unix(1700000000, 0)
	for i := 0; i < 1000; i++ {
		esc := &Escalation{
			Version: 1, Tenant: "t", Partition: "p", PolicyID: "pol",
			AlertFingerprint: fmt.Sprintf("fp%d", i), State: EscalationWaiting,
			NextFireAt: clock.Add(-time.Second),
		}
		_ = e.Timers.Save(context.Background(), esc)
	}
	// No Policies means no step fires; this measures the due-scan walk.
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = e.Scan(context.Background())
	}
}

func TestEngineDispatchesRunbook(t *testing.T) {
	e, pager, _, policies := newEngine(t)
	var got RunbookRequest
	e.Runbook = RunbookDispatcherFunc(func(_ context.Context, req RunbookRequest) error {
		got = req
		return nil
	})
	policy := EscalationPolicy{
		ID: "p-runbook", Tenant: "default", Partition: "platform",
		Steps: []Step{{Delay: "0m", Target: Target{Schedule: "primary", Runbook: "restart-api"}}},
	}
	putPolicy(t, policies, policy)
	if _, err := e.Start(context.Background(), policy, AlertRef{
		Tenant: "default", Partition: "platform", Fingerprint: "fp-rb", Severity: "critical",
		Labels: map[string]string{"alertname": "HighErrors"},
	}); err != nil {
		t.Fatal(err)
	}
	if n, err := e.Scan(context.Background()); err != nil || n != 1 {
		t.Fatalf("scan n=%d err=%v", n, err)
	}
	if pager.count() != 1 {
		t.Fatalf("pager count = %d", pager.count())
	}
	if got.Runbook != "restart-api" || got.Partition != "platform" || got.AlertFingerprint != "fp-rb" {
		t.Fatalf("dispatch = %+v", got)
	}
	if got.Parameters["label.alertname"] != "HighErrors" || got.Parameters["policy"] != "p-runbook" {
		t.Fatalf("parameters = %+v", got.Parameters)
	}
}

func TestEscalationRunbookTargetValidates(t *testing.T) {
	policy := EscalationPolicy{
		ID: "p", Tenant: "default", Partition: "platform",
		Steps: []Step{{Delay: "0m", Target: Target{Runbook: "restart-api"}}},
	}
	if err := policy.Validate(); err != nil {
		t.Fatalf("runbook-only target rejected: %v", err)
	}
	empty := EscalationPolicy{
		ID: "p", Tenant: "default", Partition: "platform",
		Steps: []Step{{Delay: "0m", Target: Target{}}},
	}
	if err := empty.Validate(); err == nil {
		t.Fatal("empty target should be rejected")
	}
}
