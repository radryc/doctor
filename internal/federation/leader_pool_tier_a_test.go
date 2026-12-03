package federation

import (
	"context"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/ruler"
	doctorstore "github.com/radryc/doctor/internal/store"
)

func TestLeaderLeaseBranches(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	files := ruler.NewMemoryStore()
	lease := NewLeaderLease(files, "", "", "", "", 0)
	if lease.Path != "/doctor/v1/federation/default/controller/leader.json" || lease.TTL != 90*time.Second {
		t.Fatalf("defaults = %#v", lease)
	}
	lease.Now = func() time.Time { return now }
	if acquired, err := lease.Acquire(ctx); err == nil || acquired {
		t.Fatalf("empty holder = %v %v", acquired, err)
	}
	lease.Holder = "holder-a"
	if acquired, err := lease.Acquire(ctx); err != nil || !acquired {
		t.Fatalf("acquire = %v %v", acquired, err)
	}
	if acquired, err := lease.Renew(ctx); err != nil || !acquired {
		t.Fatalf("renew = %v %v", acquired, err)
	}

	other := NewLeaderLease(files, "", "", "", "holder-b", time.Hour)
	other.Now = func() time.Time { return now }
	if acquired, err := other.Acquire(ctx); err != nil || acquired {
		t.Fatalf("live lease stolen = %v %v", acquired, err)
	}
	other.Now = func() time.Time { return now.Add(2 * time.Hour) }
	if acquired, err := other.Acquire(ctx); err != nil || !acquired {
		t.Fatalf("expired lease = %v %v", acquired, err)
	}
	// Releasing a lease held by someone else is a no-op.
	lease.Now = func() time.Time { return now }
	if err := lease.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if err := other.Release(ctx); err != nil {
		t.Fatal(err)
	}

	// Missing lease release is a no-op.
	missing := NewLeaderLease(files, "", "/missing", "default", "holder", time.Hour)
	if err := missing.Release(ctx); err != nil {
		t.Fatal(err)
	}

	// Corrupt lease documents surface parse errors.
	corrupt := NewLeaderLease(files, "", "/corrupt", "default", "holder", time.Hour)
	if _, err := files.UpsertPaths(ctx, "", []doctorstore.PathWrite{{
		LogicalPath: corrupt.Path, Content: []byte("{"), ExpectedVersionID: "",
	}}, doctorstore.MutationContext{}); err != nil {
		t.Fatal(err)
	}
	if _, err := corrupt.Acquire(ctx); err == nil {
		t.Fatal("corrupt acquire should fail")
	}
	if err := corrupt.Release(ctx); err == nil {
		t.Fatal("corrupt release should fail")
	}

	var nilLease *LeaderLease
	if _, err := nilLease.Acquire(ctx); err == nil {
		t.Fatal("nil lease acquire should fail")
	}
	if err := nilLease.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if nilLease.now().IsZero() {
		t.Fatal("nil lease now should fall back to the clock")
	}
}

func TestClientPoolBranches(t *testing.T) {
	now := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	pool := newClientPool(0, 0)
	if pool.max != 10000 || pool.idleTTL != 15*time.Minute {
		t.Fatalf("defaults = %#v", pool)
	}
	pool.now = func() time.Time { return now }

	var nilPool *clientPool
	if _, ok := nilPool.get(Target{}); ok {
		t.Fatal("nil get")
	}
	if nilPool.put(Target{}, nil) != nil {
		t.Fatal("nil put")
	}
	nilPool.prune(nil)
	if nilPool.len() != 0 {
		t.Fatal("nil len")
	}

	first := &fakeAWSClient{}
	second := &fakeAWSClient{}
	target := Target{ID: "aws-a", Endpoint: "http://a", Token: "a"}
	if _, ok := pool.get(target); ok {
		t.Fatal("empty pool hit")
	}
	if got := pool.put(target, first); got != first {
		t.Fatal("put returned wrong client")
	}
	if got, ok := pool.get(target); !ok || got != first {
		t.Fatalf("get = %#v %v", got, ok)
	}
	// A second put for the same target keeps the original client.
	if got := pool.put(target, second); got != first {
		t.Fatal("duplicate put replaced client")
	}
	// A changed target identity invalidates the cached client.
	changed := target
	changed.Endpoint = "http://b"
	if _, ok := pool.get(changed); ok {
		t.Fatal("changed target hit")
	}

	// Idle clients expire.
	pool.put(target, first)
	pool.now = func() time.Time { return now.Add(time.Hour) }
	if _, ok := pool.get(target); ok {
		t.Fatal("idle client hit")
	}

	// The pool evicts past its maximum.
	pool.now = func() time.Time { return now }
	small := newClientPool(1, time.Minute)
	small.now = func() time.Time { return now }
	small.put(Target{ID: "a"}, first)
	small.put(Target{ID: "b"}, second)
	if small.len() != 1 {
		t.Fatalf("pool size = %d", small.len())
	}
	if _, ok := small.get(Target{ID: "a"}); ok {
		t.Fatal("old entry was not evicted")
	}

	// Prune drops invalid targets and honours the idle TTL.
	small.prune(func(Target) bool { return false })
	if small.len() != 0 {
		t.Fatal("prune did not drop invalid entries")
	}
	small.put(Target{ID: "c"}, first)
	small.now = func() time.Time { return now.Add(2 * time.Minute) }
	small.prune(func(Target) bool { return true })
	if small.len() != 0 {
		t.Fatal("prune did not drop idle entries")
	}
}
