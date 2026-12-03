package incident

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/alerting"
	doctorstore "github.com/radryc/doctor/internal/store"
)

func tierAValidSet() AlertSet {
	set := AlertSet{
		Tenant:        "default",
		Partition:     "doctor",
		Name:          "platform-critical",
		SeverityFloor: "critical",
		Match:         []alerting.Matcher{{Name: "severity", Operator: "=", Value: "critical"}},
		GroupBy:       []string{"partition", "service"},
		Postmortem: PostmortemSpec{
			Engine:           EngineBuiltin,
			AnalysisProvider: AnalysisNone,
		},
	}
	_ = set.Validate()
	return set
}

func tierAOpenIncident(t *testing.T, f *fixture) Incident {
	t.Helper()
	f.seedSet(t, "doctor", "platform-critical")
	f.seedAlert(t, "fp1", "CheckoutDown", "checkout", alerting.StatusFiring)
	if err := f.service.ReconcileTenant(context.Background(), "default"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	incidents, err := f.store.ListIncidents(context.Background(), "default", "doctor")
	if err != nil || len(incidents) != 1 {
		t.Fatalf("incidents = %d, err = %v", len(incidents), err)
	}
	return incidents[0]
}

func tierAWriteBadYAML(t *testing.T, store *Store, logicalPath string) {
	t.Helper()
	_, err := store.Files.UpsertPaths(context.Background(), store.Token, []doctorstore.PathWrite{{
		LogicalPath:       logicalPath,
		Content:           []byte("name: [unterminated"),
		ExpectedVersionID: store.latestVersion(context.Background(), logicalPath),
	}}, doctorstore.MutationContext{PrincipalID: "test"})
	if err != nil {
		t.Fatalf("write bad yaml: %v", err)
	}
}

func TestTierAAlertSetNormalizeValidate(t *testing.T) {
	base := tierAValidSet
	cases := []struct {
		name   string
		mutate func(*AlertSet)
		want   string
	}{
		{"empty name", func(s *AlertSet) { s.Name = "  " }, "must match"},
		{"bad name", func(s *AlertSet) { s.Name = "Platform" }, "must match"},
		{"missing tenant", func(s *AlertSet) { s.Tenant = "" }, "tenant and partition"},
		{"missing partition", func(s *AlertSet) { s.Partition = "" }, "tenant and partition"},
		{"no match", func(s *AlertSet) { s.Match = nil }, "at least one match"},
		{"match no name", func(s *AlertSet) { s.Match = []alerting.Matcher{{Value: "x"}} }, "match[0] has no name"},
		{"exclude no name", func(s *AlertSet) { s.Exclude = []alerting.Matcher{{Value: "x"}} }, "exclude[0] has no name"},
		{"unknown severity", func(s *AlertSet) { s.SeverityFloor = "emergency" }, "unknown severityFloor"},
		{"empty groupBy", func(s *AlertSet) { s.GroupBy = []string{"partition", " "} }, "empty groupBy label"},
		{"unknown provider", func(s *AlertSet) { s.Postmortem.AnalysisProvider = "robot" }, "unknown analysis provider"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			set := base()
			tc.mutate(&set)
			err := set.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() error = %v, want contains %q", err, tc.want)
			}
		})
	}

	no := false
	yes := true
	explicit := AlertSet{
		Tenant:          " tenant ",
		Partition:       " doctor ",
		Name:            " platform-critical ",
		Enabled:         &no,
		RespectSilences: &no,
		RespectAcks:     &yes,
		SeverityFloor:   " warning ",
		Match:           []alerting.Matcher{{Name: "severity", Operator: "=", Value: "warning"}},
		Exclude:         []alerting.Matcher{{Name: "service", Operator: "=", Value: "noisy"}},
		Notify:          NotifySpec{Reminders: &no},
		Postmortem:      PostmortemSpec{AnalysisProvider: AnalysisNone},
	}
	if err := explicit.Validate(); err != nil {
		t.Fatalf("Validate(valid explicit) = %v", err)
	}
	if explicit.Name != "platform-critical" || explicit.Tenant != "tenant" || explicit.Partition != "doctor" {
		t.Fatalf("Normalize did not trim: %+v", explicit)
	}
	if len(explicit.GroupBy) != 1 || explicit.GroupBy[0] != "partition" {
		t.Fatalf("groupBy = %#v", explicit.GroupBy)
	}
	if explicit.Notify.UpdateInterval <= 0 {
		t.Fatal("update interval should default")
	}
	if explicit.IsEnabled() {
		t.Fatal("IsEnabled = true, want false")
	}
	if explicit.RespectsSilences() {
		t.Fatal("RespectsSilences = true, want false")
	}
	if !explicit.RespectsAcks() {
		t.Fatal("RespectsAcks = false, want true")
	}
	if explicit.NotifyReminders() {
		t.Fatal("NotifyReminders = true, want false")
	}
}

func TestTierAPolicyNormalizeAndHelpers(t *testing.T) {
	var p Policy
	p.Normalize()
	def := DefaultPolicy()
	if p.Version != def.Version || p.MaxUpdatesPerHour != def.MaxUpdatesPerHour {
		t.Fatalf("normalized policy = %+v", p)
	}
	if p.MitigateDelay != def.MitigateDelay || p.AutoResolveDelay != def.AutoResolveDelay {
		t.Fatalf("delays not defaulted: %+v", p)
	}
	if p.ResumeWindow != def.ResumeWindow || p.ReopenWindow != def.ReopenWindow {
		t.Fatalf("windows not defaulted: %+v", p)
	}
	if p.AnalysisProvider != def.AnalysisProvider || p.PostmortemEngine != def.PostmortemEngine {
		t.Fatalf("provider/engine not defaulted: %+v", p)
	}
	if !p.AutoMitigateEnabled() || p.AutoResolveEnabled() {
		t.Fatal("unexpected default policy flags")
	}

	yes := true
	override := Policy{AutoMitigate: &yes, AutoResolve: &yes}
	override.Normalize()
	if !override.AutoMitigateEnabled() || !override.AutoResolveEnabled() {
		t.Fatal("explicit flags should be honoured")
	}
}

func TestTierAIncidentHelpers(t *testing.T) {
	open := Incident{State: StateOpen}
	if !open.Active() {
		t.Fatal("open incident should be active")
	}
	if (Incident{State: StateResolved}).Active() {
		t.Fatal("resolved incident should not be active")
	}

	if got := (Incident{Title: "Custom", Set: "s"}).TitleText(); got != "Custom" {
		t.Fatalf("TitleText = %q", got)
	}
	if got := (Incident{Set: "s", MemberAlerts: []MemberAlert{{Alertname: "CheckoutDown"}}}).TitleText(); got != "CheckoutDown" {
		t.Fatalf("TitleText = %q", got)
	}
	if got := (Incident{Set: "fallback"}).TitleText(); got != "fallback" {
		t.Fatalf("TitleText = %q", got)
	}

	inc := Incident{}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	inc.Append(at, EventNote, "alice", "hello")
	inc.Append(at.Add(time.Minute), EventNote, "alice", "again")
	if inc.Seq != 2 || len(inc.Timeline) != 2 || inc.Timeline[1].Seq != 2 {
		t.Fatalf("Append = %+v", inc.Timeline)
	}
	if inc.Timeline[0].At.Location() != time.UTC {
		t.Fatal("Append should store UTC timestamps")
	}
}

func TestTierAStoreAlertSetLifecycle(t *testing.T) {
	ctx := context.Background()
	files := alerting.NewMemoryStore()
	store := NewStore(files, nil, "", "")
	if store.Root != "/doctor/v1/alerts" {
		t.Fatalf("root = %q", store.Root)
	}
	if sets, err := store.ListAlertSets(ctx, "default"); err != nil || sets != nil {
		t.Fatalf("empty ListAlertSets = %#v, %v", sets, err)
	}
	set := tierAValidSet()
	if err := store.PutAlertSet(ctx, set, "absent"); err != nil {
		t.Fatalf("PutAlertSet: %v", err)
	}
	sets, err := store.ListAlertSets(ctx, "default")
	if err != nil || len(sets) != 1 || sets[0].Name != set.Name {
		t.Fatalf("ListAlertSets = %#v, %v", sets, err)
	}
	got, version, err := store.GetAlertSet(ctx, "default", "doctor", set.Name)
	if err != nil || got == nil || version == "absent" {
		t.Fatalf("GetAlertSet = %#v, %q, %v", got, version, err)
	}
	if err := store.PutAlertSet(ctx, set, version); err != nil {
		t.Fatalf("PutAlertSet update: %v", err)
	}
	if got, version, err := store.GetAlertSet(ctx, "default", "doctor", "missing"); err != nil || got != nil || version != "absent" {
		t.Fatalf("GetAlertSet(missing) = %#v, %q, %v", got, version, err)
	}
	tierAWriteBadYAML(t, store, store.setPath("default", "doctor", set.Name))
	if _, _, err := store.GetAlertSet(ctx, "default", "doctor", set.Name); err == nil {
		t.Fatal("GetAlertSet should fail on corrupt yaml")
	}
	if err := store.DeleteAlertSet(ctx, "default", "doctor", set.Name); err != nil {
		t.Fatalf("DeleteAlertSet: %v", err)
	}
	if err := store.DeleteAlertSet(ctx, "default", "doctor", set.Name); err != nil {
		t.Fatalf("DeleteAlertSet missing: %v", err)
	}
	if got, version, err := store.GetAlertSet(ctx, "default", "doctor", set.Name); err != nil || got != nil || version != "absent" {
		t.Fatalf("GetAlertSet after delete = %#v, %q, %v", got, version, err)
	}
}

func TestTierAStoreIncidentLifecycle(t *testing.T) {
	ctx := context.Background()
	files := alerting.NewMemoryStore()
	store := NewStore(files, nil, "", "/doctor/v1/alerts")
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	inc := Incident{
		ID: "inc-1", Tenant: "default", Partition: "doctor", Set: "platform",
		GroupKey: "k", State: StateOpen, OpenedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	if err := store.SaveIncident(ctx, inc, "absent", &ActiveRef{IncidentID: inc.ID}, nil); err != nil {
		t.Fatalf("SaveIncident: %v", err)
	}
	got, version, err := store.GetIncident(ctx, "default", "doctor", inc.ID)
	if err != nil || got == nil || version == "absent" || got.ID != inc.ID {
		t.Fatalf("GetIncident = %#v, %q, %v", got, version, err)
	}
	active, err := store.GetActive(ctx, "default", "doctor", "platform", "k")
	if err != nil || active == nil || active.IncidentID != inc.ID {
		t.Fatalf("GetActive = %#v, %v", active, err)
	}
	if incidents, err := store.ListIncidents(ctx, "default", "doctor"); err != nil || len(incidents) != 1 {
		t.Fatalf("ListIncidents = %#v, %v", incidents, err)
	}
	if incidents, err := store.ListTenantIncidents(ctx, "default"); err != nil || len(incidents) != 1 {
		t.Fatalf("ListTenantIncidents = %#v, %v", incidents, err)
	}
	if found, err := store.FindIncident(ctx, "default", inc.ID); err != nil || found == nil {
		t.Fatalf("FindIncident = %#v, %v", found, err)
	}
	if found, err := store.FindIncident(ctx, "default", "  "); err != nil || found != nil {
		t.Fatalf("FindIncident(empty) = %#v, %v", found, err)
	}
	if found, err := store.FindIncident(ctx, "other", inc.ID); err != nil || found != nil {
		t.Fatalf("FindIncident(other tenant) = %#v, %v", found, err)
	}
	if incidents, err := store.ListIncidents(ctx, "default", "missing"); err != nil || incidents != nil {
		t.Fatalf("ListIncidents(missing) = %#v, %v", incidents, err)
	}
	if incidents, err := store.ListTenantIncidents(ctx, "missing"); err != nil || incidents != nil {
		t.Fatalf("ListTenantIncidents(missing) = %#v, %v", incidents, err)
	}
	if got, version, err := store.GetIncident(ctx, "default", "doctor", "missing"); err != nil || got != nil || version != "absent" {
		t.Fatalf("GetIncident(missing) = %#v, %q, %v", got, version, err)
	}
	if err := store.DeleteActive(ctx, "default", "doctor", "platform", "k"); err != nil {
		t.Fatalf("DeleteActive: %v", err)
	}
	if active, err := store.GetActive(ctx, "default", "doctor", "platform", "k"); err != nil || active != nil {
		t.Fatalf("GetActive after delete = %#v, %v", active, err)
	}
	if err := store.DeleteActive(ctx, "default", "doctor", "platform", "k"); err != nil {
		t.Fatalf("DeleteActive again: %v", err)
	}

	if doc, version, err := store.GetPostmortem(ctx, "default", "doctor", inc.ID); err != nil || doc != nil || version != "absent" {
		t.Fatalf("GetPostmortem(missing) = %#v, %q, %v", doc, version, err)
	}
	doc := Postmortem{IncidentID: inc.ID, Tenant: "default", Partition: "doctor", Status: PostmortemDraft}
	if err := store.SavePostmortem(ctx, doc, "absent"); err != nil {
		t.Fatalf("SavePostmortem: %v", err)
	}
	if got, _, err := store.GetPostmortem(ctx, "default", "doctor", inc.ID); err != nil || got == nil || got.Status != PostmortemDraft {
		t.Fatalf("GetPostmortem = %#v, %v", got, err)
	}

	policy, err := store.GetPolicy(ctx, "default", "doctor")
	if err != nil || duration(policy.MitigateDelay) != 30*time.Minute {
		t.Fatalf("GetPolicy default = %+v, %v", policy, err)
	}
	custom := Policy{MitigateDelay: alerting.Duration(5 * time.Minute)}
	if err := store.PutPolicy(ctx, "default", "doctor", custom); err != nil {
		t.Fatalf("PutPolicy: %v", err)
	}
	if got, err := store.GetPolicy(ctx, "default", "doctor"); err != nil || duration(got.MitigateDelay) != 5*time.Minute {
		t.Fatalf("GetPolicy custom = %+v, %v", got, err)
	}

	tierAWriteBadYAML(t, store, store.policyPath("default", "doctor"))
	if _, err := store.GetPolicy(ctx, "default", "doctor"); err == nil {
		t.Fatal("GetPolicy should fail on corrupt yaml")
	}
	tierAWriteBadYAML(t, store, store.incidentPath("default", "doctor", inc.ID))
	if _, _, err := store.GetIncident(ctx, "default", "doctor", inc.ID); err == nil {
		t.Fatal("GetIncident should fail on corrupt yaml")
	}
}

func TestTierAServiceIncidentOperations(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	inc := tierAOpenIncident(t, f)
	id := inc.ID

	if _, err := f.service.Ack(ctx, "default", "doctor", "missing", "alice"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Ack(missing) = %v", err)
	}
	acked, err := f.service.Ack(ctx, "default", "doctor", id, "alice")
	if err != nil || acked.State != StateAcknowledged || acked.Owner != "alice" || acked.AcknowledgedAt == nil {
		t.Fatalf("Ack = %+v, %v", acked, err)
	}
	if found, err := f.service.AckByID(ctx, "default", id, "alice", true); err != nil || !found {
		t.Fatalf("AckByID(already acked) = %t, %v", found, err)
	}
	unacked, err := f.service.Unack(ctx, "default", "doctor", id, "alice")
	if err != nil || unacked.State != StateOpen || unacked.Owner != "" || unacked.AcknowledgedAt != nil {
		t.Fatalf("Unack = %+v, %v", unacked, err)
	}
	if _, err := f.service.Unack(ctx, "default", "doctor", id, "alice"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("Unack twice = %v", err)
	}
	if _, err := f.service.Unack(ctx, "default", "doctor", "missing", "alice"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Unack(missing) = %v", err)
	}
	if found, err := f.service.AckByID(ctx, "default", id, "alice", false); err != nil || !found {
		t.Fatalf("AckByID(unack no-op) = %t, %v", found, err)
	}

	if _, err := f.service.Note(ctx, "default", "doctor", id, "alice", "   "); err == nil {
		t.Fatal("Note(empty) should fail")
	}
	noted, err := f.service.Note(ctx, "default", "doctor", id, "alice", "investigating")
	if err != nil || noted.Timeline[len(noted.Timeline)-1].Kind != EventNote {
		t.Fatalf("Note = %+v, %v", noted, err)
	}
	if _, err := f.service.Note(ctx, "default", "doctor", "missing", "alice", "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Note(missing) = %v", err)
	}

	if _, err := f.service.Resolve(ctx, "default", "doctor", id, "alice", "done"); !errors.Is(err, ErrResolveFromOpen) {
		t.Fatalf("Resolve(open) = %v", err)
	}
	if _, err := f.service.Resolve(ctx, "default", "doctor", "missing", "alice", "done"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Resolve(missing) = %v", err)
	}

	mitigated, err := f.service.Mitigate(ctx, "default", "doctor", id, "alice", "override", true)
	if err != nil || mitigated.State != StateMitigated || mitigated.AutoMitigated {
		t.Fatalf("Mitigate = %+v, %v", mitigated, err)
	}
	if _, err := f.service.Mitigate(ctx, "default", "doctor", id, "alice", "again", true); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("Mitigate twice = %v", err)
	}
	if _, err := f.service.Mitigate(ctx, "default", "doctor", "missing", "alice", "x", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Mitigate(missing) = %v", err)
	}
	if _, err := f.service.Ack(ctx, "default", "doctor", id, "alice"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("Ack(mitigated) = %v", err)
	}

	resolved, err := f.service.Resolve(ctx, "default", "doctor", id, "alice", "rolled back")
	if err != nil || resolved.State != StateResolved || resolved.ResolvedAt == nil {
		t.Fatalf("Resolve = %+v, %v", resolved, err)
	}
	if doc, err := f.service.Postmortem(ctx, "default", "doctor", id); err != nil || doc == nil {
		t.Fatalf("Postmortem after resolve = %#v, %v", doc, err)
	}
	if found, err := f.service.AckByID(ctx, "default", id, "alice", true); err != nil || !found {
		t.Fatalf("AckByID(resolved) = %t, %v", found, err)
	}

	reopened, err := f.service.Reopen(ctx, "default", "doctor", id, "alice")
	if err != nil || reopened.State != StateOpen || reopened.ReopenCount != 1 || reopened.ResolvedAt != nil {
		t.Fatalf("Reopen = %+v, %v", reopened, err)
	}
	if _, err := f.service.Reopen(ctx, "default", "doctor", id, "alice"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("Reopen twice = %v", err)
	}
	if _, err := f.service.Reopen(ctx, "default", "doctor", "missing", "alice"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Reopen(missing) = %v", err)
	}
}

func TestTierAServiceReopenWindowExpires(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	inc := tierAOpenIncident(t, f)

	if _, err := f.service.Mitigate(ctx, "default", "doctor", inc.ID, "alice", "override", true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.Resolve(ctx, "default", "doctor", inc.ID, "alice", "done"); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(2 * time.Hour)
	f.service.Now = func() time.Time { return f.now }
	if _, err := f.service.Reopen(ctx, "default", "doctor", inc.ID, "alice"); err == nil || !strings.Contains(err.Error(), "reopen window") {
		t.Fatalf("Reopen after window = %v", err)
	}
}

func TestTierAServiceRefreshActive(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	inc := tierAOpenIncident(t, f)

	refreshed, err := f.service.RefreshActive(ctx, "default", "doctor", inc.ID)
	if err != nil || refreshed == nil || refreshed.State != StateOpen {
		t.Fatalf("RefreshActive = %#v, %v", refreshed, err)
	}
	if _, err := f.service.RefreshActive(ctx, "default", "doctor", "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("RefreshActive(missing) = %v", err)
	}

	// Drive the periodic update: the incident's NextUpdateAt is now due.
	f.now = f.now.Add(31 * time.Minute)
	f.service.Now = func() time.Time { return f.now }
	refreshed, err = f.service.RefreshActive(ctx, "default", "doctor", inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	foundNotified := false
	for _, entry := range refreshed.Timeline {
		if entry.Kind == EventNotified {
			foundNotified = true
		}
	}
	if !foundNotified {
		t.Fatal("expected a periodic update timeline entry")
	}

	// An acknowledged incident without updateWhileAcked must not emit updates.
	if _, err := f.service.Ack(ctx, "default", "doctor", inc.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	before := len(mustIncident(t, f, inc.ID).Timeline)
	f.now = f.now.Add(31 * time.Minute)
	f.service.Now = func() time.Time { return f.now }
	refreshed, err = f.service.RefreshActive(ctx, "default", "doctor", inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(refreshed.Timeline) != before {
		t.Fatalf("acked incident got %d extra updates", len(refreshed.Timeline)-before)
	}
}

func TestTierAServiceRefreshActiveEmptyGroupAndRefire(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	set := f.seedSet(t, "doctor", "platform-critical")
	now := f.now
	manual := Incident{
		ID: "manual-1", Tenant: "default", Partition: "doctor", Set: set.Name,
		GroupKey: "partition=doctor,service=ghost", State: StateOpen,
		OpenedAt: now, CreatedAt: now, UpdatedAt: now,
		MemberFingerprints: []string{"ghost"},
	}
	if err := f.store.SaveIncident(ctx, manual, "absent", nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.RefreshActive(ctx, "default", "doctor", manual.ID); err != nil {
		t.Fatal(err)
	}
	got := mustIncident(t, f, manual.ID)
	if got.MembersClearAt == nil || got.MitigateDueAt == nil {
		t.Fatalf("expected members-cleared countdown: %+v", got)
	}

	// A member alert firing again before mitigation cancels the countdown.
	f.seedAlert(t, "ghost", "GhostDown", "ghost", alerting.StatusFiring)
	if _, err := f.service.RefreshActive(ctx, "default", "doctor", manual.ID); err != nil {
		t.Fatal(err)
	}
	got = mustIncident(t, f, manual.ID)
	if got.MembersClearAt != nil || got.MitigateDueAt != nil {
		t.Fatalf("expected countdown cleared: %+v", got)
	}

	// Mitigate manually, then a genuinely newer alert refires the incident.
	if _, err := f.service.Mitigate(ctx, "default", "doctor", manual.ID, "alice", "override", true); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(5 * time.Minute)
	f.service.Now = func() time.Time { return f.now }
	alert := alerting.Alert{
		ID: "ghost-new", Fingerprint: "ghost", Source: "test", Tenant: "default", Partition: "doctor",
		Status: alerting.StatusFiring, Severity: "critical",
		Labels:   map[string]string{"alertname": "GhostDown", "severity": "critical"},
		StartsAt: f.now, CreatedAt: f.now, UpdatedAt: f.now,
	}
	if err := f.alerts.SaveAlert(ctx, alert, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.RefreshActive(ctx, "default", "doctor", manual.ID); err != nil {
		t.Fatal(err)
	}
	got = mustIncident(t, f, manual.ID)
	if got.State != StateOpen || got.MitigatedAt != nil {
		t.Fatalf("expected refired incident: %+v", got)
	}
}

func TestTierAServicePreviewAndEarlyReconcile(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	set := f.seedSet(t, "doctor", "platform-critical")
	f.seedAlert(t, "fp1", "CheckoutDown", "checkout", alerting.StatusFiring)
	f.seedAlert(t, "fp2", "CartDown", "cart", alerting.StatusFiring)
	preview, err := f.service.Preview(ctx, set)
	if err != nil {
		t.Fatal(err)
	}
	if got := preview["matchedAlerts"]; got != 2 {
		t.Fatalf("matchedAlerts = %v", got)
	}
	groups, ok := preview["groups"].([]map[string]any)
	if !ok || len(groups) != 2 {
		t.Fatalf("groups = %#v", preview["groups"])
	}
	if groups[0]["key"].(string) > groups[1]["key"].(string) {
		t.Fatal("preview groups are not sorted")
	}

	empty := &Service{}
	if err := empty.ReconcileTenant(ctx, "default"); err != nil {
		t.Fatalf("nil store reconcile = %v", err)
	}
	f2 := newFixture(t)
	if err := f2.service.ReconcileTenant(ctx, "default"); err != nil {
		t.Fatalf("empty reconcile = %v", err)
	}
}

func TestTierAServiceNotificationPayload(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	set := f.seedSet(t, "doctor", "platform-critical")
	now := f.now
	receivers := []alerting.Receiver{
		{Name: "hook one", Type: "webhook", URL: "https://example.invalid/hook"},
		{Name: "hook-two", Type: "webhook", URL: "https://example.invalid/two"},
		{Name: "alerts-only", Type: "webhook", URL: "https://example.invalid/three", Events: []string{"alert"}},
	}
	routing := alerting.PartitionRouting{
		Version:           1,
		Receivers:         receivers,
		PartitionReceiver: "hook one",
		DefaultReceiver:   "hook-two",
	}
	if err := f.alerts.PutPartitionRouting(ctx, "default", "doctor", routing); err != nil {
		t.Fatalf("PutPartitionRouting: %v", err)
	}

	f.service.Delivery = true
	f.service.BaseURL = "https://doctor.example/"
	if _, got := f.service.resolveReceivers(ctx, set); len(got) != 2 {
		t.Fatalf("resolved receivers = %#v", got)
	}

	explicit := set
	explicit.Notify.Receivers = []string{"hook one", "missing", "hook one", ""}
	if _, got := f.service.resolveReceivers(ctx, explicit); len(got) != 1 {
		t.Fatalf("explicit receivers = %#v", got)
	}
	alertsOnly := set
	alertsOnly.Notify.Receivers = []string{"alerts-only"}
	if _, got := f.service.resolveReceivers(ctx, alertsOnly); len(got) != 0 {
		t.Fatalf("alerts-only receivers = %#v", got)
	}

	members := make([]MemberAlert, 0, 8)
	for i := 0; i < 8; i++ {
		members = append(members, MemberAlert{Alertname: "alert", Severity: "critical"})
	}
	timeline := make([]TimelineEntry, 0, 8)
	for i := 0; i < 8; i++ {
		timeline = append(timeline, TimelineEntry{At: now, Kind: EventNote, Message: "m"})
	}
	inc := Incident{
		ID: "inc-1", Tenant: "default", Partition: "doctor", Set: set.Name, GroupKey: "g",
		State: StateMitigated, Severity: "critical", Owner: "alice", OpenedAt: now,
		MemberAlerts: members, Timeline: timeline, Seq: 3,
		MitigatedAt: &now, ResolvedAt: &now,
	}
	out := f.service.notifications(ctx, set, inc, "incident.mitigated", "alice", "note")
	if len(out) != 2 {
		t.Fatalf("notifications = %#v", out)
	}
	if out[0].ID != "inc-1-3-hook-one" {
		t.Fatalf("notification id = %q", out[0].ID)
	}
	payload := string(out[0].Payload)
	for _, want := range []string{"https://doctor.example/#/incidents/inc-1", "incident.mitigated", "Timeline", "Member alerts"} {
		if !strings.Contains(payload, want) {
			t.Fatalf("payload missing %q: %s", want, payload)
		}
	}

	// Delivery disabled or no receivers means no notifications.
	f.service.Delivery = false
	if got := f.service.notifications(ctx, set, inc, "incident.note", "alice", "x"); got != nil {
		t.Fatalf("delivery disabled produced %#v", got)
	}
	f.service.Delivery = true
	if got := f.service.notifications(ctx, AlertSet{Tenant: "default", Partition: "empty"}, inc, "incident.note", "alice", "x"); got != nil {
		t.Fatalf("no receivers produced %#v", got)
	}
	if got := f.service.notifications(ctx, set, Incident{ID: "x", State: StateOpen, OpenedAt: now}, "incident.opened", "alice", ""); len(got) != 2 {
		t.Fatalf("minimal incident produced %#v", got)
	}

	// A service without an alert store resolves no receivers.
	noAlerts := &Service{}
	if routing, got := noAlerts.resolveReceivers(ctx, set); len(got) != 0 || routing.PartitionReceiver != "" {
		t.Fatalf("nil alert store receivers = %#v, %#v", routing, got)
	}
}

func TestTierASafeNameAndURL(t *testing.T) {
	cases := map[string]string{
		"":                      "receiver",
		"  ":                    "receiver",
		"web hook":              "web-hook",
		"a/b:c":                 "a-b-c",
		"---edge---":            "edge",
		strings.Repeat("a", 70): strings.Repeat("a", 60),
	}
	for input, want := range cases {
		if got := safeName(input); got != want {
			t.Fatalf("safeName(%q) = %q, want %q", input, got, want)
		}
	}
	svc := &Service{}
	if got := svc.incidentURL(Incident{ID: "abc"}); got != "/#/incidents/abc" {
		t.Fatalf("incidentURL = %q", got)
	}
	svc.BaseURL = "https://example.test/"
	if got := svc.incidentURL(Incident{ID: "abc"}); got != "https://example.test/#/incidents/abc" {
		t.Fatalf("incidentURL = %q", got)
	}
}
