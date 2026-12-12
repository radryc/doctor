package status

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/alerting"
	doctorstore "github.com/radryc/doctor/internal/store"
)

func testComponent() Component {
	return Component{
		ID: "api", Name: "Public API",
		Sources: []Source{
			{Kind: "partition", Partition: "api-prod", Mapping: map[string]State{"failing": StateMajorOutage, "attention": StateDegraded}},
			{Kind: "probe", Probe: "api-health", Mapping: map[string]State{"fail": StateMajorOutage}},
			{Kind: "slo", SLO: "api-availability", Mapping: map[string]State{"fast_burn": StateDegraded, "exhausted": StateMajorOutage}},
		},
	}
}

func TestPageValidate(t *testing.T) {
	page := Page{ID: "public", Visibility: "public", Components: []Component{testComponent()}}
	if err := page.Validate(); err != nil {
		t.Fatalf("valid page rejected: %v", err)
	}
	cases := []Page{
		{Visibility: "public", Components: []Component{testComponent()}},         // no id
		{ID: "p", Visibility: "bogus", Components: []Component{testComponent()}}, // bad visibility
		{ID: "p", Components: nil}, // no components
		{ID: "p", Components: []Component{{ID: "a", Name: "A", Sources: []Source{{Kind: "bogus"}}}}},  // bad source
		{ID: "p", Components: []Component{{ID: "a", Sources: []Source{{Kind: "probe", Probe: "x"}}}}}, // no name
	}
	for i, c := range cases {
		if err := c.Validate(); err == nil {
			t.Fatalf("case %d: expected an error", i)
		}
	}
	dup := Page{ID: "p", Components: []Component{testComponent(), testComponent()}}
	if err := dup.Validate(); err == nil {
		t.Fatal("duplicate component should be rejected")
	}
}

func TestMaintenanceAndUpdateValidate(t *testing.T) {
	now := time.Now().UTC()
	if err := (&Maintenance{ID: "m", Page: "p", From: now, To: now.Add(time.Hour)}).Validate(); err != nil {
		t.Fatalf("valid maintenance rejected: %v", err)
	}
	if err := (&Maintenance{ID: "m", Page: "p", From: now, To: now}).Validate(); err == nil {
		t.Fatal("empty maintenance window should be rejected")
	}
	if err := (&Update{ID: "u", Page: "p", Status: UpdateInvestigating, Body: "x"}).Validate(); err != nil {
		t.Fatalf("valid update rejected: %v", err)
	}
	if err := (&Update{ID: "u", Page: "p", Status: "bogus", Body: "x"}).Validate(); err == nil {
		t.Fatal("invalid update status should be rejected")
	}
}

func TestDerivePrecedence(t *testing.T) {
	c := testComponent()
	now := time.Unix(1700000000, 0)
	incident := StateMajorOutage
	cases := []struct {
		name string
		obs  Observations
		want State
	}{
		{"incident wins", Observations{Incident: &incident, Maintenance: true, SLOState: "fast_burn"}, StateMajorOutage},
		{"maintenance next", Observations{Maintenance: true, SLOState: "fast_burn"}, StateMaintenance},
		{"slo burn", Observations{SLOState: "fast_burn"}, StateDegraded},
		{"probe failure", Observations{ProbeUp: boolPtr(false)}, StateMajorOutage},
		{"partition failing", Observations{PartitionState: "failing"}, StateMajorOutage},
		{"unknown default", Observations{}, StateUnknown},
		{"stale unknown", Observations{Stale: true}, StateUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := Derive(c, tc.obs, nil, now)
			if got != tc.want {
				t.Fatalf("state = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDeriveHysteresis(t *testing.T) {
	c := testComponent()
	start := time.Unix(1700000000, 0)
	// Start healthy-ish (partition attention -> degraded), then recover.
	state, observed := Derive(c, Observations{PartitionState: "attention"}, nil, start)
	if state != StateDegraded {
		t.Fatalf("initial = %q", state)
	}
	// A better state is pending but not yet published.
	state, observed = Derive(c, Observations{}, &observed, start.Add(time.Minute))
	if state != StateDegraded {
		t.Fatalf("recover published too early: %q", state)
	}
	// After recoverAfter (5m) it publishes.
	state, _ = Derive(c, Observations{}, &observed, start.Add(6*time.Minute))
	if state != StateUnknown {
		t.Fatalf("recover did not publish: %q", state)
	}
}

func TestDeriveDegradeDelay(t *testing.T) {
	c := testComponent()
	start := time.Unix(1700000000, 0)
	state, observed := Derive(c, Observations{}, nil, start)
	if state != StateUnknown {
		t.Fatalf("initial = %q", state)
	}
	// A worse state is pending but not published before degradeAfter (2m).
	state, observed = Derive(c, Observations{PartitionState: "failing"}, &observed, start.Add(time.Minute))
	if state != StateUnknown {
		t.Fatalf("degrade published too early: %q", state)
	}
	state, _ = Derive(c, Observations{PartitionState: "failing"}, &observed, start.Add(3*time.Minute))
	if state != StateMajorOutage {
		t.Fatalf("degrade did not publish: %q", state)
	}
}

func TestStoreCRUD(t *testing.T) {
	ctx := context.Background()
	store := NewStore(alerting.NewMemoryStore(), "tok", "/doctor/v1/status")
	page := Page{ID: "public", Tenant: "default", Visibility: "public", Components: []Component{testComponent()}}
	if err := store.PutPage(ctx, page, "absent"); err != nil {
		t.Fatalf("put page: %v", err)
	}
	got, version, err := store.GetPage(ctx, "default", "public")
	if err != nil || got == nil || got.ID != "public" || version == "absent" {
		t.Fatalf("get page = %+v,%q,%v", got, version, err)
	}
	list, err := store.ListPages(ctx, "default")
	if err != nil || len(list) != 1 {
		t.Fatalf("list pages = %+v,%v", list, err)
	}
	now := time.Now().UTC()
	if err := store.PutMaintenance(ctx, Maintenance{ID: "m", Tenant: "default", Page: "public", From: now, To: now.Add(time.Hour)}); err != nil {
		t.Fatalf("put maintenance: %v", err)
	}
	if list, _ := store.ListMaintenance(ctx, "default", "public"); len(list) != 1 {
		t.Fatalf("maintenance list = %d", len(list))
	}
	if err := store.PutUpdate(ctx, Update{ID: "u", Tenant: "default", Page: "public", Status: UpdateMonitoring, Body: "x"}); err != nil {
		t.Fatalf("put update: %v", err)
	}
	if list, _ := store.ListUpdates(ctx, "default", "public"); len(list) != 1 {
		t.Fatalf("update list = %d", len(list))
	}
	if err := store.DeletePage(ctx, "default", "public"); err != nil {
		t.Fatalf("delete page: %v", err)
	}
	if got, _, _ := store.GetPage(ctx, "default", "public"); got != nil {
		t.Fatalf("page still present: %+v", got)
	}
}

func boolPtr(v bool) *bool { return &v }

func BenchmarkDerive(b *testing.B) {
	c := testComponent()
	now := time.Unix(1700000000, 0)
	obs := Observations{PartitionState: "attention", SLOState: "fast_burn"}
	observed := &Observed{State: StateDegraded, Since: now}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = Derive(c, obs, observed, now)
	}
}

func TestMaintenanceCovers(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	window := Maintenance{From: now.Add(-time.Hour), To: now.Add(time.Hour)}
	if !window.Covers(now) {
		t.Fatal("window should cover now")
	}
	if window.Covers(now.Add(-2*time.Hour)) || window.Covers(now.Add(2*time.Hour)) {
		t.Fatal("window should not cover outside bounds")
	}
	if window.Covers(window.To) {
		t.Fatal("window end is exclusive")
	}
	var nilWindow *Maintenance
	if nilWindow.Covers(now) {
		t.Fatal("nil window should not cover")
	}
}

type noVersionStore struct {
	*alerting.MemoryStore
}

func (noVersionStore) ListVersions(context.Context, string, string) ([]doctorstore.FileVersion, error) {
	return nil, errors.New("versions unavailable")
}

func TestGetPageToleratesVersionListingFailure(t *testing.T) {
	base := alerting.NewMemoryStore()
	store := NewStore(noVersionStore{base}, "tok", "")
	page := Page{
		ID: "public", Name: "Public", Tenant: "default", Visibility: "internal",
		Components: []Component{{ID: "api", Name: "API", Sources: []Source{{Kind: "partition", Partition: "api"}}}},
	}
	ctx := context.Background()
	if err := store.PutPage(ctx, page, "absent"); err != nil {
		t.Fatal(err)
	}
	got, version, err := store.GetPage(ctx, "default", "public")
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.ID != "public" {
		t.Fatalf("page = %+v", got)
	}
	if version != "absent" {
		t.Fatalf("version = %q, want degraded fallback", version)
	}
}

func TestSanitizeMarkdown(t *testing.T) {
	cases := map[string]string{
		`<script>alert(1)</script>**ok**`:      `**ok**`,
		`<b>bold</b> and <a href="x">link</a>`: `bold and link`,
		`[click](javascript:alert(1))`:         `[click](alert(1))`,
		"line\x00with\x07control":              "linewithcontrol",
		`<iframe src="x"></iframe>safe`:        `safe`,
	}
	for input, want := range cases {
		if got := SanitizeMarkdown(input); got != want {
			t.Fatalf("SanitizeMarkdown(%q) = %q, want %q", input, got, want)
		}
	}
}
