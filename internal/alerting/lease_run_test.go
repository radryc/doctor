package alerting

import (
	"context"
	"testing"
	"time"

	doctorstore "github.com/radryc/doctor/internal/store"
)

func TestLeaseManagerDefaultsAndLeader(t *testing.T) {
	t.Parallel()

	m := NewLeaseManager(NewMemoryStore(), "token", "/lease", "owner", 0, 0, 0, nil)
	if m.TTL != 30*time.Second || m.Renew != 10*time.Second {
		t.Fatalf("defaults = %v/%v", m.TTL, m.Renew)
	}
	if m.Leader() {
		t.Fatal("new manager reports leader")
	}
	m.setLeader(true)
	if !m.Leader() {
		t.Fatal("setLeader(true) did not stick")
	}
	m.setLeader(false)
	if m.Leader() {
		t.Fatal("setLeader(false) did not stick")
	}
}

func TestLeaseManagerRunHoldsLeadership(t *testing.T) {
	files := NewMemoryStore()
	m := NewLeaseManager(files, "token", "/lease", "owner", 0, time.Hour, 10*time.Millisecond, nil)
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(ctx, func(ctx context.Context) {
			close(started)
			<-ctx.Done()
		})
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("onLeader was not called")
	}
	if !m.Leader() {
		cancel()
		t.Fatal("manager did not report leadership while running")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
	if m.Leader() {
		t.Fatal("manager still reports leadership after stop")
	}
}

func TestLeaseAcquireRenewAndMalformed(t *testing.T) {
	files := NewMemoryStore()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	m := NewLeaseManager(files, "token", "/lease", "owner", 0, time.Minute, time.Second, nil)
	m.Now = func() time.Time { return now }
	if !m.TryAcquire(context.Background()) {
		t.Fatal("first acquire failed")
	}
	// Same owner renews.
	m.Now = func() time.Time { return now.Add(30 * time.Second) }
	if !m.TryAcquire(context.Background()) {
		t.Fatal("renew failed")
	}

	// Malformed lease does not grant leadership.
	bad := NewMemoryStore()
	if _, err := bad.UpsertPaths(context.Background(), "token", []doctorstore.PathWrite{{
		LogicalPath: "/lease", Content: []byte(`{not json`), ExpectedVersionID: "",
	}}, doctorstore.MutationContext{}); err != nil {
		t.Fatal(err)
	}
	broken := NewLeaseManager(bad, "token", "/lease", "owner", 0, time.Minute, time.Second, nil)
	if broken.TryAcquire(context.Background()) {
		t.Fatal("malformed lease granted leadership")
	}
}
