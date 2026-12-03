package incident

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/alerting"
	doctorstore "github.com/radryc/doctor/internal/store"
)

func tierAWriteRaw(t *testing.T, store *Store, logicalPath, content string) {
	t.Helper()
	_, err := store.Files.UpsertPaths(context.Background(), store.Token, []doctorstore.PathWrite{{
		LogicalPath:       logicalPath,
		Content:           []byte(content),
		ExpectedVersionID: store.latestVersion(context.Background(), logicalPath),
	}}, doctorstore.MutationContext{PrincipalID: "test"})
	if err != nil {
		t.Fatalf("write raw %s: %v", logicalPath, err)
	}
}

func TestTierADirectHelpers(t *testing.T) {
	cases := map[string]int{"critical": 3, "page": 3, "warning": 2, "warn": 2, "info": 1, "": 1, "other": 1}
	for value, want := range cases {
		if got := severityRank(value); got != want {
			t.Fatalf("severityRank(%q) = %d, want %d", value, got, want)
		}
	}

	matchers := []alerting.Matcher{
		{Name: "severity", Operator: "=", Value: "critical"},
		{Name: "service", Operator: "=", Value: "checkout"},
	}
	labels := map[string]string{"severity": "critical", "service": "checkout"}
	if !matchesMatchers(matchers, labels) {
		t.Fatal("matchesMatchers should match")
	}
	if matchesMatchers(matchers, map[string]string{"severity": "critical"}) {
		t.Fatal("matchesMatchers should fail on a missing label")
	}

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if got := nextUpdate(now, AlertSet{}); got != nil {
		t.Fatalf("nextUpdate without interval = %v", got)
	}
	if got := derefSet(nil); got.Tenant != "" || got.Partition != "" {
		t.Fatalf("derefSet(nil) = %+v", got)
	}
	svc := &Service{}
	if got := svc.latestIncidentVersion(context.Background(), Incident{}); got != "absent" {
		t.Fatalf("latestIncidentVersion(nil store) = %q", got)
	}
	emptyStore := NewStore(alerting.NewMemoryStore(), nil, "", "")
	if set := (&Service{Store: emptyStore}).loadSet(context.Background(), "default", "doctor", "missing"); set != nil {
		t.Fatalf("loadSet(empty store) = %+v", set)
	}

	var buffer strings.Builder
	svc.Logger = log.New(&buffer, "", 0)
	svc.logf("hello %s", "world")
	if !strings.Contains(buffer.String(), "hello world") {
		t.Fatalf("logf output = %q", buffer.String())
	}
	(&Service{}).logf("no logger")

	key, chosen := groupKey(map[string]string{"partition": "doctor"}, []string{"partition", "service"})
	if key != "partition=doctor,service=_" || chosen["service"] != "_" {
		t.Fatalf("groupKey = %q, %#v", key, chosen)
	}
}

func TestTierASetMatches(t *testing.T) {
	set := AlertSet{
		Partition:     "doctor",
		SeverityFloor: "critical",
		Match:         []alerting.Matcher{{Name: "severity", Operator: "=", Value: "critical"}},
	}
	alert := alerting.Alert{
		Partition: "doctor",
		Status:    alerting.StatusFiring,
		Severity:  "critical",
		Labels:    map[string]string{"severity": "critical", "service": "checkout"},
	}
	if !setMatches(set, alert) {
		t.Fatal("matching alert should match")
	}
	if setMatches(AlertSet{Partition: "other", Match: set.Match}, alert) {
		t.Fatal("wrong partition should not match")
	}
	if setMatches(set, alerting.Alert{Partition: "doctor", Status: alerting.StatusResolved, Severity: "critical", Labels: alert.Labels}) {
		t.Fatal("resolved alert should not match")
	}
	if setMatches(set, alerting.Alert{Partition: "doctor", Status: alerting.StatusFiring, Severity: "warning", Labels: alert.Labels}) {
		t.Fatal("severity below floor should not match")
	}
	if setMatches(set, alerting.Alert{Partition: "doctor", Status: alerting.StatusFiring, Severity: "critical"}) {
		t.Fatal("missing matcher label should not match")
	}
	excluded := set
	excluded.Exclude = []alerting.Matcher{{Name: "service", Operator: "=", Value: "checkout"}}
	if setMatches(excluded, alert) {
		t.Fatal("excluded alert should not match")
	}
	silenced := set
	yes := true
	silenced.RespectSilences = &yes
	silent := alert
	silent.SilenceIDs = []string{"silence-1"}
	if setMatches(silenced, silent) {
		t.Fatal("silenced alert should not match")
	}
	ackedSet := set
	ackedSet.RespectAcks = &yes
	acked := alert
	acked.Acked = true
	if setMatches(ackedSet, acked) {
		t.Fatal("acked alert should not match")
	}
	pending := alert
	pending.Status = alerting.StatusPending
	if !setMatches(set, pending) {
		t.Fatal("pending alert should match")
	}
}

func TestTierATenantPartition(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/v1/incidents", nil)
	tenant, partition := tenantPartition(req)
	if tenant != "default" || partition != "" {
		t.Fatalf("tenantPartition = %q, %q", tenant, partition)
	}
	req.Header.Set("X-Doctor-Tenant", "edge")
	tenant, _ = tenantPartition(req)
	if tenant != "edge" {
		t.Fatalf("header tenant = %q", tenant)
	}
	req = httptest.NewRequest(http.MethodGet, "/v1/incidents?tenant=acme&partition=doctor", nil)
	req.Header.Set("X-Doctor-Tenant", "edge")
	tenant, partition = tenantPartition(req)
	if tenant != "acme" || partition != "doctor" {
		t.Fatalf("query tenantPartition = %q, %q", tenant, partition)
	}
}

func TestTierAReconcileAutoResolveAndReopen(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	yes := true
	policy := Policy{
		AutoMitigate:     &yes,
		AutoResolve:      &yes,
		MitigateDelay:    alerting.Duration(10 * time.Minute),
		AutoResolveDelay: alerting.Duration(10 * time.Minute),
		ReopenWindow:     alerting.Duration(time.Hour),
	}
	if err := f.store.PutPolicy(ctx, "default", "doctor", policy); err != nil {
		t.Fatal(err)
	}
	f.seedSet(t, "doctor", "platform-critical")
	f.seedAlert(t, "fp1", "CheckoutDown", "checkout", alerting.StatusFiring)
	if err := f.service.ReconcileTenant(ctx, "default"); err != nil {
		t.Fatal(err)
	}
	incidents, _ := f.store.ListIncidents(ctx, "default", "doctor")
	id := incidents[0].ID

	f.seedAlert(t, "fp1", "CheckoutDown", "checkout", alerting.StatusResolved)
	if err := f.service.ReconcileTenant(ctx, "default"); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(11 * time.Minute)
	f.service.Now = func() time.Time { return f.now }
	if err := f.service.ReconcileTenant(ctx, "default"); err != nil {
		t.Fatal(err)
	}
	inc := mustIncident(t, f, id)
	if inc.State != StateMitigated || !inc.AutoMitigated || inc.ResolveDueAt == nil {
		t.Fatalf("after auto mitigate = %+v", inc)
	}

	f.now = f.now.Add(11 * time.Minute)
	f.service.Now = func() time.Time { return f.now }
	if err := f.service.ReconcileTenant(ctx, "default"); err != nil {
		t.Fatal(err)
	}
	inc = mustIncident(t, f, id)
	if inc.State != StateResolved || !inc.AutoResolved {
		t.Fatalf("after auto resolve = %+v", inc)
	}

	f.seedAlert(t, "fp1", "CheckoutDown", "checkout", alerting.StatusFiring)
	if err := f.service.ReconcileTenant(ctx, "default"); err != nil {
		t.Fatal(err)
	}
	inc = mustIncident(t, f, id)
	if inc.State != StateOpen || inc.ReopenCount != 1 {
		t.Fatalf("after auto reopen = %+v", inc)
	}
}

func TestTierAReconcileResolvedWithoutGroup(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	set := f.seedSet(t, "doctor", "platform-critical")
	now := f.now
	resolved := Incident{
		ID: "resolved-1", Tenant: "default", Partition: "doctor", Set: set.Name,
		GroupKey: "stale", State: StateResolved, OpenedAt: now, ResolvedAt: &now,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := f.store.SaveIncident(ctx, resolved, "absent", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.service.ReconcileTenant(ctx, "default"); err != nil {
		t.Fatal(err)
	}
	incidents, _ := f.store.ListIncidents(ctx, "default", "doctor")
	if len(incidents) != 1 || incidents[0].ID != resolved.ID {
		t.Fatalf("incidents = %#v", incidents)
	}
}

func TestTierAOpenIncidentConflict(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	set := f.seedSet(t, "doctor", "platform-critical")
	group := &alertGroup{
		Key:    "partition=doctor,service=checkout",
		Labels: map[string]string{"partition": "doctor", "service": "checkout"},
		Alerts: []alerting.Alert{{
			Fingerprint: "fp1", Status: alerting.StatusFiring, Severity: "critical",
			StartsAt: f.now, Labels: map[string]string{"alertname": "CheckoutDown", "severity": "critical"},
		}},
	}
	policy := DefaultPolicy()
	f.service.openIncident(ctx, set, policy, group)
	f.service.openIncident(ctx, set, policy, group)
	incidents, _ := f.store.ListIncidents(ctx, "default", "doctor")
	if len(incidents) != 1 {
		t.Fatalf("incidents after conflict = %d", len(incidents))
	}
}

func TestTierAServiceMaybePeriodicUpdateDirect(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	set := AlertSet{
		Tenant: "default", Partition: "doctor", Name: "s",
		Notify: NotifySpec{UpdateInterval: alerting.Duration(30 * time.Minute)},
	}
	policy := DefaultPolicy()

	inc := Incident{ID: "i1", Tenant: "default", Partition: "doctor", State: StateOpen, OpenedAt: f.now}
	f.service.maybePeriodicUpdate(ctx, &inc, set, policy)
	if inc.NextUpdateAt == nil {
		t.Fatal("expected NextUpdateAt to be seeded")
	}

	due := f.now.Add(-time.Minute)
	inc = Incident{ID: "i2", Tenant: "default", Partition: "doctor", State: StateAcknowledged, OpenedAt: f.now, NextUpdateAt: &due}
	set.Notify.UpdateWhileAcked = true
	f.service.maybePeriodicUpdate(ctx, &inc, set, policy)
	if len(inc.Timeline) == 0 || inc.Timeline[len(inc.Timeline)-1].Kind != EventNotified {
		t.Fatalf("expected periodic update: %+v", inc.Timeline)
	}
	if inc.NextUpdateAt == nil || !inc.NextUpdateAt.After(f.now) {
		t.Fatalf("expected next update scheduled: %v", inc.NextUpdateAt)
	}

	set.Notify.UpdateWhileAcked = false
	inc = Incident{ID: "i3", Tenant: "default", Partition: "doctor", State: StateAcknowledged, OpenedAt: f.now, NextUpdateAt: &due}
	f.service.maybePeriodicUpdate(ctx, &inc, set, policy)
	if len(inc.Timeline) != 0 {
		t.Fatalf("acked update should be suppressed: %+v", inc.Timeline)
	}

	no := false
	set.Notify.Reminders = &no
	inc = Incident{ID: "i4", Tenant: "default", Partition: "doctor", State: StateOpen, OpenedAt: f.now, NextUpdateAt: &due}
	f.service.maybePeriodicUpdate(ctx, &inc, set, policy)
	if len(inc.Timeline) != 0 {
		t.Fatalf("reminders disabled should suppress updates: %+v", inc.Timeline)
	}

	set.Notify.Reminders = nil
	inc = Incident{ID: "i5", Tenant: "default", Partition: "doctor", State: StateMitigated, OpenedAt: f.now, NextUpdateAt: &due}
	f.service.maybePeriodicUpdate(ctx, &inc, set, policy)
	if len(inc.Timeline) != 0 {
		t.Fatalf("mitigated incident should not update: %+v", inc.Timeline)
	}
}

func TestTierACreatePostmortemRevision(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	inc := tierAOpenConfiguredIncident(t, f, PostmortemSpec{Engine: EngineBuiltin, AnalysisProvider: AnalysisNone})
	tierAMitigateAndResolve(t, f, inc.ID)
	first, err := f.service.Postmortem(ctx, "default", "doctor", inc.ID)
	if err != nil || first.Revision != 1 {
		t.Fatalf("first postmortem = %+v, %v", first, err)
	}
	if _, err := f.service.Reopen(ctx, "default", "doctor", inc.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	tierAMitigateAndResolve(t, f, inc.ID)
	second, err := f.service.Postmortem(ctx, "default", "doctor", inc.ID)
	if err != nil || second.Revision != 2 {
		t.Fatalf("second postmortem = %+v, %v", second, err)
	}
}

func TestTierACreatePostmortemCorruptPrevious(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	inc := tierAOpenConfiguredIncident(t, f, PostmortemSpec{Engine: EngineBuiltin, AnalysisProvider: AnalysisNone})
	tierAWriteRaw(t, f.store, f.store.postmortemPath("default", "doctor", inc.ID), "not json")
	if _, err := f.service.Mitigate(ctx, "default", "doctor", inc.ID, "alice", "manual", true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.Resolve(ctx, "default", "doctor", inc.ID, "alice", "done"); err != nil {
		// The resolution itself succeeds; only postmortem creation logs the
		// corrupt previous document.
		t.Fatalf("resolve: %v", err)
	}
	if _, err := f.service.Postmortem(ctx, "default", "doctor", inc.ID); err == nil {
		t.Fatal("Postmortem should report the corrupt document")
	}
}

func TestTierAAgentAnalyzerErrors(t *testing.T) {
	ctx := context.Background()
	input := AnalysisInput{Incident: Incident{ID: "inc-1", Partition: "doctor"}}
	if (AgentAnalyzer{}).Name() != AnalysisAgent {
		t.Fatal("agent analyzer name")
	}
	if _, err := (AgentAnalyzer{}).Analyze(ctx, input); err == nil {
		t.Fatal("empty URL should fail")
	}
	if _, err := (AgentAnalyzer{URL: "://bad"}).Analyze(ctx, input); err == nil {
		t.Fatal("invalid URL should fail")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer server.Close()
	if _, err := (AgentAnalyzer{URL: server.URL}).Analyze(ctx, input); err == nil {
		t.Fatal("non-2xx response should fail")
	}
	badJSON := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("not json"))
	}))
	defer badJSON.Close()
	if _, err := (AgentAnalyzer{URL: badJSON.URL}).Analyze(ctx, input); err == nil {
		t.Fatal("invalid JSON response should fail")
	}
	closed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := closed.URL
	closed.Close()
	if _, err := (AgentAnalyzer{URL: url}).Analyze(ctx, input); err == nil {
		t.Fatal("closed server should fail")
	}
}

func TestTierAGoogleAccessTokenErrors(t *testing.T) {
	ctx := context.Background()
	key := tierARSAKey(t)
	account := googleServiceAccount{ClientEmail: "svc@example.com", PrivateKey: tierAPKCS1PEM(t, key), TokenURI: "://bad"}
	if _, err := googleAccessToken(ctx, http.DefaultClient, account, ""); err == nil {
		t.Fatal("invalid token URI should fail")
	}

	badJSON := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("not json"))
	}))
	defer badJSON.Close()
	account.TokenURI = badJSON.URL
	if _, err := googleAccessToken(ctx, http.DefaultClient, account, ""); err == nil {
		t.Fatal("invalid token JSON should fail")
	}

	closed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedURL := closed.URL
	closed.Close()
	account.TokenURI = closedURL
	if _, err := googleAccessToken(ctx, http.DefaultClient, account, ""); err == nil {
		t.Fatal("closed token server should fail")
	}
}

func TestTierAStoreDecodeAndErrors(t *testing.T) {
	ctx := context.Background()
	files := alerting.NewMemoryStore()
	store := NewStore(files, nil, "", "/doctor/v1/alerts")
	set := tierAValidSet()
	if err := store.PutAlertSet(ctx, set, "absent"); err != nil {
		t.Fatal(err)
	}
	second := set
	second.Name = "second"
	if err := store.PutAlertSet(ctx, second, ""); err != nil {
		t.Fatalf("PutAlertSet with empty expected: %v", err)
	}
	tierAWriteRaw(t, store, store.setsDir("default")+"/doctor/bad.yaml", "name: [")
	tierAWriteRaw(t, store, store.setsDir("default")+"/doctor/notes.txt", "ignore me")
	sets, err := store.ListAlertSets(ctx, "default")
	if err != nil || len(sets) != 2 {
		t.Fatalf("ListAlertSets with bad files = %d, %v", len(sets), err)
	}

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	inc := Incident{ID: "inc-1", Tenant: "default", Partition: "doctor", Set: set.Name, GroupKey: "k", State: StateOpen, OpenedAt: now}
	if err := store.SaveIncident(ctx, inc, "", nil, nil); err != nil {
		t.Fatalf("SaveIncident with empty expected: %v", err)
	}
	tierAWriteRaw(t, store, store.incidentsDir("default", "doctor")+"/bad.yaml", "id: [")
	incidents, err := store.ListIncidents(ctx, "default", "doctor")
	if err != nil || len(incidents) != 1 {
		t.Fatalf("ListIncidents with bad yaml = %d, %v", len(incidents), err)
	}

	tierAWriteRaw(t, store, store.activePath("default", "doctor", set.Name, "k"), "not json")
	if _, err := store.GetActive(ctx, "default", "doctor", set.Name, "k"); err == nil {
		t.Fatal("GetActive should fail on invalid JSON")
	}

	doc := Postmortem{IncidentID: inc.ID, Tenant: "default", Partition: "doctor", Status: PostmortemDraft}
	if err := store.SavePostmortem(ctx, doc, ""); err != nil {
		t.Fatalf("SavePostmortem with empty expected: %v", err)
	}
	tierAWriteRaw(t, store, store.postmortemPath("default", "doctor", inc.ID), "not json")
	if _, _, err := store.GetPostmortem(ctx, "default", "doctor", inc.ID); err == nil {
		t.Fatal("GetPostmortem should fail on invalid JSON")
	}
	svc := &Service{Store: store}
	if _, err := svc.Postmortem(ctx, "default", "doctor", inc.ID); err == nil {
		t.Fatal("Postmortem should report the corrupt document")
	}
}

func tierAAPIServerWith(t *testing.T, f *fixture) *httptest.Server {
	t.Helper()
	api := &API{Store: f.store, Service: f.service, AllowAll: true}
	server := httptest.NewServer(api.Handler())
	t.Cleanup(server.Close)
	return server
}

func TestTierAAPIMoreErrors(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	server := tierAAPIServerWith(t, f)
	set := f.seedSet(t, "doctor", "platform-critical")
	f.seedAlert(t, "fp1", "CheckoutDown", "checkout", alerting.StatusFiring)
	if err := f.service.ReconcileTenant(ctx, "default"); err != nil {
		t.Fatal(err)
	}
	incidents, _ := f.store.ListIncidents(ctx, "default", "doctor")
	id := incidents[0].ID

	if code, _ := tierADo(t, server, http.MethodPost, "/v1/incidents/missing/ack?tenant=default&partition=doctor", ""); code != http.StatusNotFound {
		t.Fatalf("ack missing = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodPost, "/v1/incidents/missing/notes?tenant=default&partition=doctor", `{"message":"x"}`); code != http.StatusNotFound {
		t.Fatalf("notes missing = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodGet, "/v1/incidents/"+id+"/postmortem?tenant=default&partition=doctor", ""); code != http.StatusNotFound {
		t.Fatalf("postmortem before resolve = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodGet, "/v1/incidents/?tenant=default", ""); code != http.StatusNotFound {
		t.Fatalf("empty incident route = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodGet, "/v1/alert-sets/?tenant=default&partition=doctor", ""); code != http.StatusNotFound {
		t.Fatalf("empty alert set route = %d", code)
	}

	if code, _ := tierADo(t, server, http.MethodPost, "/v1/incidents/"+id+"/mitigate?tenant=default&partition=doctor", `{"override":true}`); code != http.StatusOK {
		t.Fatalf("mitigate = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodPost, "/v1/incidents/"+id+"/resolve?tenant=default&partition=doctor", `{"resolution":"done"}`); code != http.StatusOK {
		t.Fatalf("resolve = %d", code)
	}
	doc, version, err := f.store.GetPostmortem(ctx, "default", "doctor", id)
	if err != nil || doc == nil {
		t.Fatal(err)
	}
	doc.Engine = "bogus"
	if err := f.store.SavePostmortem(ctx, *doc, version); err != nil {
		t.Fatal(err)
	}
	if code, _ := tierADo(t, server, http.MethodPost, "/v1/incidents/"+id+"/postmortem/publish?tenant=default&partition=doctor", ""); code != http.StatusBadGateway {
		t.Fatalf("publish unknown engine = %d", code)
	}
	tierAWriteRaw(t, f.store, f.store.postmortemPath("default", "doctor", id), "not json")
	if code, _ := tierADo(t, server, http.MethodGet, "/v1/incidents/"+id+"/postmortem?tenant=default&partition=doctor", ""); code != http.StatusInternalServerError {
		t.Fatalf("corrupt postmortem = %d", code)
	}

	tierAWriteRaw(t, f.store, f.store.setPath(set.Tenant, set.Partition, set.Name), "name: [")
	if code, _ := tierADo(t, server, http.MethodGet, "/v1/alert-sets/"+set.Name+"?tenant=default&partition=doctor", ""); code != http.StatusInternalServerError {
		t.Fatalf("corrupt alert set = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodPut, "/v1/alert-sets/"+set.Name+"?tenant=default&partition=doctor", `{"match":[{"name":"severity"}]}`); code != http.StatusInternalServerError {
		t.Fatalf("corrupt alert set update = %d", code)
	}
	tierAWriteRaw(t, f.store, f.store.policyPath("default", "doctor"), "mitigateDelay: [")
	if code, _ := tierADo(t, server, http.MethodGet, "/v1/incident-policy?tenant=default&partition=doctor", ""); code != http.StatusInternalServerError {
		t.Fatalf("corrupt policy = %d", code)
	}

	// An analyzer failure surfaces as 502 from the analyze endpoint.
	f2 := newFixture(t)
	f2.service.Analyzers = map[string]Analyzer{AnalysisAgent: &tierAAnalyzer{name: AnalysisAgent, err: errors.New("agent down")}}
	inc2 := tierAOpenConfiguredIncident(t, f2, PostmortemSpec{Engine: EngineBuiltin, AnalysisProvider: AnalysisAgent})
	tierAMitigateAndResolve(t, f2, inc2.ID)
	server2 := tierAAPIServerWith(t, f2)
	if code, body := tierADo(t, server2, http.MethodPost, "/v1/incidents/"+inc2.ID+"/postmortem/analyze?tenant=default&partition=doctor", ""); code != http.StatusBadGateway {
		t.Fatalf("analyze failure = %d %s", code, body)
	}
}
