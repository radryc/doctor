package alerting

import (
	"context"
	"testing"
	"time"
)

func TestDispatcherRunAndHelpers(t *testing.T) {
	store := NewStore(NewMemoryStore(), "token", "/doctor/v1/alerts")
	d := &Dispatcher{Store: store, Interval: time.Hour}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	d.Run(ctx) // must return immediately after the first scan

	if got := d.owner(); got == "" {
		t.Fatal("owner is empty")
	}
	d.Owner = " custom-owner "
	if got := d.owner(); got != "custom-owner" {
		t.Fatalf("owner = %q", got)
	}

	d.ensurePendingIndex(context.Background())
	if !d.reconciled {
		t.Fatal("pending index was not reconciled")
	}
	d.ensurePendingIndex(context.Background())

	if d.now().IsZero() {
		t.Fatal("now is zero")
	}
	fixed := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	d.Now = func() time.Time { return fixed }
	if !d.now().Equal(fixed) {
		t.Fatalf("now = %v", d.now())
	}

	d.logf("test %s", "message")
}
