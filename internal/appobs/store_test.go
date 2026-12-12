package appobs

import (
	"context"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/alerting"
)

func TestStoreObserveAndRegression(t *testing.T) {
	store := NewStore(alerting.NewMemoryStore(), "tok", "")
	ctx := context.Background()
	at := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	frames := []Frame{{Function: "main.run", File: "/srv/app/main.go", Line: 10}}
	issue, err := store.Observe(ctx, "default", "api", "api", "panic: boom", frames, at)
	if err != nil {
		t.Fatal(err)
	}
	if issue.Count != 1 || issue.Status != StatusOpen {
		t.Fatalf("issue = %+v", issue)
	}
	issue, err = store.Observe(ctx, "default", "api", "api", "panic: boom", frames, at.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if issue.Count != 2 || !issue.LastSeen.Equal(at.Add(time.Minute)) {
		t.Fatalf("issue = %+v", issue)
	}
	loaded, version, err := store.Get(ctx, "default", "api", issue.ID)
	if err != nil || loaded == nil || version == "" {
		t.Fatalf("loaded=%+v version=%q err=%v", loaded, version, err)
	}
	loaded.Resolve(at.Add(2 * time.Minute))
	if err := store.Put(ctx, *loaded, version); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Observe(ctx, "default", "api", "api", "panic: boom", frames, at.Add(3*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if reopened.Status != StatusOpen || !reopened.Regression || reopened.ResolvedAt != nil {
		t.Fatalf("reopened = %+v", reopened)
	}
}

func TestStoreListFilters(t *testing.T) {
	store := NewStore(alerting.NewMemoryStore(), "tok", "")
	ctx := context.Background()
	at := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	for i, service := range []string{"api", "worker"} {
		issue := NewIssue("default", "p", service, "err", []Frame{{Function: "f", File: "a.go"}}, at)
		issue.ID = issue.ID + string(rune('a'+i))
		if err := store.Put(ctx, issue, "absent"); err != nil {
			t.Fatal(err)
		}
	}
	list, err := store.List(ctx, "default", "p", "", "")
	if err != nil || len(list) != 2 {
		t.Fatalf("list=%+v err=%v", list, err)
	}
	list, _ = store.List(ctx, "default", "p", "api", "")
	if len(list) != 1 || list[0].Service != "api" {
		t.Fatalf("service filter = %+v", list)
	}
	list, _ = store.List(ctx, "default", "p", "", "resolved")
	if len(list) != 0 {
		t.Fatalf("status filter = %+v", list)
	}
	if _, _, err := store.Get(ctx, "default", "other", "missing"); err != nil {
		t.Fatalf("missing get: %v", err)
	}
}
