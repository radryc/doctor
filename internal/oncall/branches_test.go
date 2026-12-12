package oncall

import (
	"context"
	"testing"
	"time"

	"net/http"
	"net/http/httptest"

	"github.com/radryc/doctor/internal/alerting"
	doctorstore "github.com/radryc/doctor/internal/store"
)

func TestScheduleValidateRejects(t *testing.T) {
	valid := Rotation{Users: []string{"a"}, Start: "2026-01-01T00:00:00Z", Duration: "168h"}
	cases := []struct {
		name string
		s    Schedule
	}{
		{"missing id", Schedule{Rotations: []Rotation{valid}}},
		{"no rotations or layers", Schedule{ID: "s"}},
		{"rotation without users", Schedule{ID: "s", Rotations: []Rotation{{Start: "2026-01-01T00:00:00Z", Duration: "168h"}}}},
		{"rotation bad start", Schedule{ID: "s", Rotations: []Rotation{{Users: []string{"a"}, Start: "not-a-time", Duration: "168h"}}}},
		{"rotation bad duration", Schedule{ID: "s", Rotations: []Rotation{{Users: []string{"a"}, Start: "2026-01-01T00:00:00Z", Duration: "0"}}}},
		{"bad timezone", Schedule{ID: "s", Timezone: "Not/AZone", Rotations: []Rotation{valid}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.s.Validate(); err == nil {
				t.Fatalf("expected an error for %s", tc.name)
			}
		})
	}
}

func TestScheduleValidateLayer(t *testing.T) {
	s := Schedule{ID: "s", Layers: []Layer{{ID: "l", Users: []string{"a"}, Start: "2026-01-01T00:00:00Z", Duration: "168h"}}}
	if err := s.Validate(); err != nil {
		t.Fatalf("valid layer rejected: %v", err)
	}
}

func TestScheduleNormalizeDefaults(t *testing.T) {
	s := Schedule{}
	s.Normalize()
	if s.Version != 1 || s.Timezone != "UTC" {
		t.Fatalf("normalize = %+v", s)
	}
}

func TestOverrideValidateRejects(t *testing.T) {
	from := time.Now().UTC()
	to := from.Add(24 * time.Hour)
	cases := []struct {
		name string
		o    Override
	}{
		{"missing id", Override{Schedule: "s", User: "u", From: from, To: to, Reason: "r"}},
		{"missing schedule", Override{ID: "o", User: "u", From: from, To: to, Reason: "r"}},
		{"missing user", Override{ID: "o", Schedule: "s", From: from, To: to, Reason: "r"}},
		{"missing window", Override{ID: "o", Schedule: "s", User: "u", Reason: "r"}},
		{"empty window", Override{ID: "o", Schedule: "s", User: "u", From: to, To: from, Reason: "r"}},
		{"missing reason", Override{ID: "o", Schedule: "s", User: "u", From: from, To: to}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.o.Validate(); err == nil {
				t.Fatalf("expected an error for %s", tc.name)
			}
		})
	}
}

func TestOverrideNormalizeVersion(t *testing.T) {
	o := Override{}
	o.Normalize()
	if o.Version != 1 {
		t.Fatalf("version = %d", o.Version)
	}
}

func TestEscalationValidateRejects(t *testing.T) {
	cases := []struct {
		name string
		e    EscalationPolicy
	}{
		{"missing id", EscalationPolicy{Steps: []Step{{Target: Target{Channel: "x"}}}}},
		{"no steps", EscalationPolicy{ID: "e"}},
		{"bad delay", EscalationPolicy{ID: "e", Steps: []Step{{Delay: "soon", Target: Target{Channel: "x"}}}}},
		{"empty target", EscalationPolicy{ID: "e", Steps: []Step{{Delay: "0m"}}}},
		{"bad repeat", EscalationPolicy{ID: "e", Repeat: "later", Steps: []Step{{Target: Target{Channel: "x"}}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.e.Validate(); err == nil {
				t.Fatalf("expected an error for %s", tc.name)
			}
		})
	}
}

func TestEscalationNormalizeDefaults(t *testing.T) {
	e := EscalationPolicy{}
	e.Normalize()
	if e.Version != 1 || e.Until != "acknowledged" {
		t.Fatalf("normalize = %+v", e)
	}
}

func TestParseStartBranches(t *testing.T) {
	if at, err := parseStart(""); err != nil || !at.IsZero() {
		t.Fatalf("empty start = %v, %v", at, err)
	}
	if _, err := parseStart("nope"); err == nil {
		t.Fatal("expected an error for an invalid start")
	}
}

func TestRotationUserBranches(t *testing.T) {
	at := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	if _, ok := rotationUser(Rotation{}, at); ok {
		t.Fatal("empty users must not match")
	}
	if _, ok := rotationUser(Rotation{Users: []string{"a"}, Start: "bad", Duration: "168h"}, at); ok {
		t.Fatal("bad start must not match")
	}
	if _, ok := rotationUser(Rotation{Users: []string{"a"}, Start: "2026-01-01T00:00:00Z", Duration: "0"}, at); ok {
		t.Fatal("bad duration must not match")
	}
	if _, ok := rotationUser(Rotation{Users: []string{"a"}, Start: "2026-07-01T00:00:00Z", Duration: "168h"}, at); ok {
		t.Fatal("time before start must not match")
	}
}

func TestScheduleResolverName(t *testing.T) {
	if (&ScheduleResolver{}).Name() != "schedule" {
		t.Fatal("unexpected resolver name")
	}
}

func TestScheduleResolverLayerAndFallback(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	resolver := &ScheduleResolver{Store: store}

	layer := Schedule{
		ID: "layered", Tenant: "default", Partition: "p", Timezone: "UTC",
		Layers: []Layer{{ID: "l", Users: []string{"dave"}, Start: "2026-01-01T00:00:00Z", Duration: "168h"}},
	}
	if err := store.PutSchedule(ctx, layer, "absent"); err != nil {
		t.Fatalf("put layered: %v", err)
	}
	res, err := resolver.Resolve(ctx, Request{Tenant: "default", Partition: "p", Schedule: "layered", At: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)})
	if err != nil || res.Source != "layer" || res.User != "dave" {
		t.Fatalf("layer resolve = %+v err=%v", res, err)
	}

	future := Schedule{
		ID: "future", Tenant: "default", Partition: "p", Timezone: "UTC",
		Rotations: []Rotation{{ID: "r", Users: []string{"eve"}, Start: "2027-01-01T00:00:00Z", Duration: "168h"}},
	}
	if err := store.PutSchedule(ctx, future, "absent"); err != nil {
		t.Fatalf("put future: %v", err)
	}
	res, err = resolver.Resolve(ctx, Request{Tenant: "default", Partition: "p", Schedule: "future", At: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)})
	if err != nil || res.Source != "fallback" || res.User != "" {
		t.Fatalf("fallback resolve = %+v err=%v", res, err)
	}
}

func TestOverrideStoreCRUD(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	ov := Override{
		ID: "o", Tenant: "default", Partition: "p", Schedule: "s", User: "u",
		From: time.Now().UTC(), To: time.Now().UTC().Add(time.Hour), Reason: "r", CreatedBy: "x",
	}
	if err := store.PutOverride(ctx, ov, "absent"); err != nil {
		t.Fatalf("put: %v", err)
	}
	got, version, err := store.GetOverride(ctx, "default", "p", "o")
	if err != nil || got == nil || got.ID != "o" || version == "" {
		t.Fatalf("get = %+v version=%q err=%v", got, version, err)
	}
	if err := store.DeleteOverride(ctx, "default", "p", "o"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	got, _, err = store.GetOverride(ctx, "default", "p", "o")
	if err != nil || got != nil {
		t.Fatalf("get after delete = %+v err=%v", got, err)
	}
}

func TestEscalationListAndDelete(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	policy := EscalationPolicy{ID: "e", Tenant: "default", Partition: "p", Steps: []Step{{Target: Target{Channel: "x"}}}}
	if err := store.PutEscalation(ctx, policy, "absent"); err != nil {
		t.Fatalf("put: %v", err)
	}
	list, err := store.ListEscalations(ctx, "default", "p")
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %+v err=%v", list, err)
	}
	if err := store.DeleteEscalation(ctx, "default", "p", "e"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	got, _, err := store.GetEscalation(ctx, "default", "p", "e")
	if err != nil || got != nil {
		t.Fatalf("get after delete = %+v err=%v", got, err)
	}
}

func TestNewStoreDefaultRoot(t *testing.T) {
	store := NewStore(alerting.NewMemoryStore(), "", "")
	if store.Root != "/doctor/v1/oncall" {
		t.Fatalf("root = %q", store.Root)
	}
}

func TestScheduleListMissingDir(t *testing.T) {
	store := newTestStore(t)
	list, err := store.ListSchedules(context.Background(), "nobody", "nowhere")
	if err != nil || list != nil {
		t.Fatalf("list = %+v err=%v", list, err)
	}
}

func TestStoreDecodeErrors(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	write := func(path string) {
		t.Helper()
		_, err := store.Files.UpsertPaths(ctx, store.Token, []doctorstore.PathWrite{{
			LogicalPath:       path,
			Content:           []byte(":::not yaml"),
			ExpectedVersionID: "absent",
		}}, doctorstore.MutationContext{})
		if err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	write(store.schedulePath("default", "p", "s"))
	if _, _, err := store.GetSchedule(ctx, "default", "p", "s"); err == nil {
		t.Fatal("expected a schedule decode error")
	}
	write(store.overridePath("default", "p", "o"))
	if _, _, err := store.GetOverride(ctx, "default", "p", "o"); err == nil {
		t.Fatal("expected an override decode error")
	}
	write(store.escalationPath("default", "p", "e"))
	if _, _, err := store.GetEscalation(ctx, "default", "p", "e"); err == nil {
		t.Fatal("expected an escalation decode error")
	}
}

func TestListSkipsMalformed(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	write := func(path string) {
		t.Helper()
		if _, err := store.Files.UpsertPaths(ctx, store.Token, []doctorstore.PathWrite{{
			LogicalPath: path, Content: []byte(":::not yaml"), ExpectedVersionID: "absent",
		}}, doctorstore.MutationContext{}); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	write(store.schedulePath("default", "p", "bad"))
	write(store.overridePath("default", "p", "bad"))
	write(store.escalationPath("default", "p", "bad"))

	if list, err := store.ListSchedules(ctx, "default", "p"); err != nil || len(list) != 0 {
		t.Fatalf("schedules = %+v err=%v", list, err)
	}
	if list, err := store.ListOverrides(ctx, "default", "p"); err != nil || len(list) != 0 {
		t.Fatalf("overrides = %+v err=%v", list, err)
	}
	if list, err := store.ListEscalations(ctx, "default", "p"); err != nil || len(list) != 0 {
		t.Fatalf("escalations = %+v err=%v", list, err)
	}
}

func TestProviderOptionsHelpers(t *testing.T) {
	custom := &http.Client{}
	if got := (ProviderOptions{Client: custom}).httpClient(); got != custom {
		t.Fatal("expected the custom client")
	}
	if got := (ProviderOptions{}).httpClient(); got == nil {
		t.Fatal("expected a default client")
	}
	if atOrNow(time.Time{}).IsZero() {
		t.Fatal("atOrNow(zero) must be non-zero")
	}
	if got := firstNonEmpty("", "  ", ""); got != "" {
		t.Fatalf("firstNonEmpty = %q, want empty", got)
	}
}

func TestProviderTransportErrors(t *testing.T) {
	// A closed server makes client.Do fail, exercising each adapter's transport
	// error branch.
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close()

	if _, err := (&GoAlertResolver{Options: ProviderOptions{BaseURL: url}}).Resolve(context.Background(), Request{Schedule: "s"}); err == nil {
		t.Fatal("goalert: expected a transport error")
	}
	if _, err := (&FCBResolver{Options: ProviderOptions{BaseURL: url}}).Resolve(context.Background(), Request{Schedule: "s"}); err == nil {
		t.Fatal("fcb: expected a transport error")
	}
	if _, err := (&PagerDutyResolver{Options: ProviderOptions{BaseURL: url}}).Resolve(context.Background(), Request{Schedule: "s"}); err == nil {
		t.Fatal("pagerduty: expected a transport error")
	}
}

func TestAtOrNowNormalizesToUTC(t *testing.T) {
	loc := time.FixedZone("X", 3600)
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, loc)
	if got := atOrNow(at); got.Location() != time.UTC {
		t.Fatalf("atOrNow did not normalize to UTC: %v", got.Location())
	}
}

func TestFCBAndPagerDutyBadJSONFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("not json"))
	}))
	defer srv.Close()

	res, err := (&FCBResolver{Options: ProviderOptions{BaseURL: srv.URL, Fallback: staticFallback()}}).Resolve(context.Background(), Request{Schedule: "s"})
	if err != nil || !res.Degraded || res.User != "fallback@example.com" {
		t.Fatalf("fcb = %+v err=%v", res, err)
	}
	res, err = (&PagerDutyResolver{Options: ProviderOptions{BaseURL: srv.URL, Fallback: staticFallback()}}).Resolve(context.Background(), Request{Schedule: "s"})
	if err != nil || !res.Degraded || res.User != "fallback@example.com" {
		t.Fatalf("pagerduty = %+v err=%v", res, err)
	}
}

func TestStorePutEmptyExpectedDefaultsToAbsent(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	sched := weeklySchedule("s2")
	if err := store.PutSchedule(ctx, sched, ""); err != nil {
		t.Fatalf("put schedule: %v", err)
	}
	if err := store.PutSchedule(ctx, sched, ""); err == nil {
		t.Fatal("expected a conflict on the second create")
	}

	now := time.Now().UTC()
	ov := Override{ID: "o", Tenant: "default", Partition: "p", Schedule: "s", User: "u", From: now, To: now.Add(time.Hour), Reason: "r", CreatedBy: "x"}
	if err := store.PutOverride(ctx, ov, ""); err != nil {
		t.Fatalf("put override: %v", err)
	}
	ep := EscalationPolicy{ID: "e", Tenant: "default", Partition: "p", Steps: []Step{{Target: Target{Channel: "x"}}}}
	if err := store.PutEscalation(ctx, ep, ""); err != nil {
		t.Fatalf("put escalation: %v", err)
	}
}

func TestStoreDeleteAbsent(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	if err := store.DeleteSchedule(ctx, "d", "p", "nope"); err != nil {
		t.Fatalf("delete schedule: %v", err)
	}
	if err := store.DeleteOverride(ctx, "d", "p", "nope"); err != nil {
		t.Fatalf("delete override: %v", err)
	}
	if err := store.DeleteEscalation(ctx, "d", "p", "nope"); err != nil {
		t.Fatalf("delete escalation: %v", err)
	}
}
