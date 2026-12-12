package cost

import (
	"context"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/alerting"
)

func TestStoreRowsAndRules(t *testing.T) {
	store := NewStore(alerting.NewMemoryStore(), "tok", "")
	ctx := context.Background()
	day1 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	batch := Batch{
		Tenant: "default", Period: "2026-12-01",
		Rows: []Row{
			{Service: "EC2", ResourceID: "i-1", UsageStart: day1, Cost: 10, Currency: "USD", Tags: map[string]string{"partition": "payments"}},
			{Service: "S3", ResourceID: "b-1", UsageStart: day1, Cost: 5, Currency: "USD", Tags: map[string]string{"partition": "payments"}},
		},
	}
	if err := store.PutRows(ctx, batch); err != nil {
		t.Fatal(err)
	}
	second := Batch{Tenant: "default", Period: "2026-12-02", Rows: []Row{{Service: "EC2", UsageStart: day1.AddDate(0, 0, 1), Cost: 7, Currency: "USD"}}}
	if err := store.PutRows(ctx, second); err != nil {
		t.Fatal(err)
	}
	days, err := store.ListDays(ctx, "default")
	if err != nil || len(days) != 2 || days[0] != "2026-12-01" {
		t.Fatalf("days=%v err=%v", days, err)
	}
	rows, included, err := store.Rows(ctx, "default", day1, day1)
	if err != nil || len(rows) != 2 || len(included) != 1 {
		t.Fatalf("rows=%d included=%v err=%v", len(rows), included, err)
	}
	all, _, err := store.Rows(ctx, "default", time.Time{}, time.Time{})
	if err != nil || len(all) != 3 {
		t.Fatalf("all=%d err=%v", len(all), err)
	}
	if err := store.PutRules(ctx, "default", []byte("rules:\n  - match: {tag: partition}\n    allocate: {by: tag, key: partition}\n")); err != nil {
		t.Fatal(err)
	}
	rules, err := store.Rules(ctx, "default")
	if err != nil || len(rules) != 1 {
		t.Fatalf("rules=%+v err=%v", rules, err)
	}
	if err := store.PutRows(ctx, Batch{Tenant: "default", Period: "bad"}); err == nil {
		t.Fatal("bad period should fail")
	}
}
