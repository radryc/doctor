package status

import (
	"context"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/alerting"
	doctorstore "github.com/radryc/doctor/internal/store"
)

func TestStateValid(t *testing.T) {
	for _, s := range []State{StateOperational, StateDegraded, StatePartialOutage, StateMajorOutage, StateMaintenance, StateUnknown} {
		if !s.Valid() {
			t.Fatalf("%q should be valid", s)
		}
	}
	if State("bogus").Valid() {
		t.Fatal("bogus state should be invalid")
	}
}

func TestPageNormalizeDefaults(t *testing.T) {
	p := Page{}
	p.Normalize()
	if p.Version != 1 || p.Visibility != "internal" {
		t.Fatalf("normalize = %+v", p)
	}
}

func TestSourceValidateBranches(t *testing.T) {
	cases := []Source{
		{Kind: "partition"},
		{Kind: "probe"},
		{Kind: "slo"},
		{Kind: "bogus"},
		{Kind: "partition", Partition: "p", Mapping: map[string]State{"x": State("bogus")}},
	}
	for i, s := range cases {
		if err := s.Validate(); err == nil {
			t.Fatalf("case %d: expected an error", i)
		}
	}
}

func TestComponentValidateNoSources(t *testing.T) {
	if err := (&Component{ID: "a", Name: "A"}).Validate(); err == nil {
		t.Fatal("component without sources should be rejected")
	}
}

func TestMaintenanceValidateBranches(t *testing.T) {
	now := time.Now().UTC()
	if err := (&Maintenance{Page: "p", From: now, To: now.Add(time.Hour)}).Validate(); err == nil {
		t.Fatal("missing id should be rejected")
	}
	if err := (&Maintenance{ID: "m", From: now, To: now.Add(time.Hour)}).Validate(); err == nil {
		t.Fatal("missing page should be rejected")
	}
}

func TestUpdateValidateBranches(t *testing.T) {
	cases := []Update{
		{Page: "p", Status: UpdateInvestigating, Body: "x"},
		{ID: "u", Status: UpdateInvestigating, Body: "x"},
		{ID: "u", Page: "p", Status: UpdateInvestigating},
	}
	for i, u := range cases {
		if err := u.Validate(); err == nil {
			t.Fatalf("case %d: expected an error", i)
		}
	}
}

func TestStoreMissingAndInvalid(t *testing.T) {
	ctx := context.Background()
	store := NewStore(alerting.NewMemoryStore(), "tok", "")
	if got, version, err := store.GetPage(ctx, "default", "missing"); err != nil || got != nil || version != "absent" {
		t.Fatalf("missing get = %+v,%q,%v", got, version, err)
	}
	if list, err := store.ListPages(ctx, "default"); err != nil || list != nil {
		t.Fatalf("missing list = %+v,%v", list, err)
	}
	if err := store.PutPage(ctx, Page{}, "absent"); err == nil {
		t.Fatal("invalid page should be rejected")
	}
	if err := store.PutMaintenance(ctx, Maintenance{}); err == nil {
		t.Fatal("invalid maintenance should be rejected")
	}
	if err := store.PutUpdate(ctx, Update{}); err == nil {
		t.Fatal("invalid update should be rejected")
	}
	if err := store.DeletePage(ctx, "default", "missing"); err != nil {
		t.Fatalf("delete missing = %v", err)
	}
}

func TestDerivePendingReset(t *testing.T) {
	c := testComponent()
	start := time.Unix(1700000000, 0)
	_, observed := Derive(c, Observations{}, nil, start)
	// Worse state becomes pending.
	_, observed = Derive(c, Observations{PartitionState: "failing"}, &observed, start.Add(time.Minute))
	if observed.Pending != StateMajorOutage {
		t.Fatalf("pending = %q", observed.Pending)
	}
	// It clears before the degrade delay elapses.
	state, observed := Derive(c, Observations{}, &observed, start.Add(2*time.Minute))
	if state != StateUnknown || observed.Pending != "" {
		t.Fatalf("pending reset = %q/%q", state, observed.Pending)
	}
}

func TestParseDur(t *testing.T) {
	if parseDur("", time.Minute) != time.Minute {
		t.Fatal("empty should use the fallback")
	}
	if parseDur("bogus", time.Minute) != time.Minute {
		t.Fatal("invalid should use the fallback")
	}
	if parseDur("-5s", time.Minute) != time.Minute {
		t.Fatal("negative should use the fallback")
	}
	if parseDur("3m", time.Minute) != 3*time.Minute {
		t.Fatal("valid should parse")
	}
}

func TestComponentDelays(t *testing.T) {
	c := Component{}
	if c.DegradeDelay() != 2*time.Minute || c.RecoverDelay() != 5*time.Minute || c.StaleDelay() != 5*time.Minute {
		t.Fatalf("defaults = %v/%v/%v", c.DegradeDelay(), c.RecoverDelay(), c.StaleDelay())
	}
	explicit := Component{DegradeAfter: "1m", RecoverAfter: "2m", StaleAfter: "3m"}
	if explicit.DegradeDelay() != time.Minute || explicit.RecoverDelay() != 2*time.Minute || explicit.StaleDelay() != 3*time.Minute {
		t.Fatalf("explicit = %v/%v/%v", explicit.DegradeDelay(), explicit.RecoverDelay(), explicit.StaleDelay())
	}
}

func TestMappedStateEdge(t *testing.T) {
	if _, ok := mappedState(testComponent(), ""); ok {
		t.Fatal("empty key must not match")
	}
	if _, ok := mappedState(testComponent(), "nokey"); ok {
		t.Fatal("unknown key must not match")
	}
}

func TestStoreListMissingAndMalformed(t *testing.T) {
	ctx := context.Background()
	store := NewStore(alerting.NewMemoryStore(), "tok", "")
	if list, err := store.ListMaintenance(ctx, "t", "p"); err != nil || list != nil {
		t.Fatalf("missing maintenance = %+v,%v", list, err)
	}
	if list, err := store.ListUpdates(ctx, "t", "p"); err != nil || list != nil {
		t.Fatalf("missing updates = %+v,%v", list, err)
	}

	write := func(path string) {
		t.Helper()
		if _, err := store.Files.UpsertPaths(ctx, "tok", []doctorstore.PathWrite{{
			LogicalPath: path, Content: []byte(":::not yaml"), ExpectedVersionID: "absent",
		}}, doctorstore.MutationContext{}); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	write(store.pagesDir("default") + "/bad.yaml")
	write(store.maintenanceDir("default", "p") + "/bad.yaml")
	write(store.updatesDir("default", "p") + "/bad.yaml")
	if list, _ := store.ListPages(ctx, "default"); len(list) != 0 {
		t.Fatalf("pages = %d", len(list))
	}
	if list, _ := store.ListMaintenance(ctx, "default", "p"); len(list) != 0 {
		t.Fatalf("maintenance = %d", len(list))
	}
	if list, _ := store.ListUpdates(ctx, "default", "p"); len(list) != 0 {
		t.Fatalf("updates = %d", len(list))
	}
}
