package alerting

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	doctorstore "github.com/radryc/doctor/internal/store"
)

func tierAStore(t *testing.T) *Store {
	t.Helper()
	return NewStore(NewMemoryStore(), "token", "/doctor/v1/alerts")
}

func tierAWriteFile(t *testing.T, store *Store, path, content string) {
	t.Helper()
	ctx := context.Background()
	_, err := store.Files.UpsertPaths(ctx, store.Token, []doctorstore.PathWrite{{
		LogicalPath: path, Content: []byte(content), ExpectedVersionID: store.latestVersion(ctx, path),
	}}, doctorstore.MutationContext{PrincipalID: "test"})
	if err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestStoreAlertCRUDAndListing(t *testing.T) {
	ctx := context.Background()
	store := tierAStore(t)
	now := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)

	alerts := []Alert{
		{Fingerprint: "fp-a", Tenant: "default", Partition: "payments", Status: StatusFiring, Severity: "critical", UpdatedAt: now},
		{Fingerprint: "fp-b", Tenant: "default", Partition: "payments", Status: StatusPending, Severity: "warning", UpdatedAt: now.Add(time.Minute)},
		{Fingerprint: "fp-c", Tenant: "default", Partition: "payments", Status: StatusResolved, Severity: "critical", UpdatedAt: now.Add(2 * time.Minute)},
		{Fingerprint: "fp-d", Tenant: "default", Partition: "search", Status: StatusFiring, Severity: "warning", UpdatedAt: now},
	}
	for _, alert := range alerts {
		if err := store.SaveAlert(ctx, alert, nil); err != nil {
			t.Fatal(err)
		}
	}

	got, err := store.GetAlert(ctx, "default", "payments", "fp-a")
	if err != nil || got.Fingerprint != "fp-a" {
		t.Fatalf("get = %#v err=%v", got, err)
	}
	if _, err := store.GetAlert(ctx, "default", "payments", "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing alert err = %v", err)
	}

	list, err := store.ListAlerts(ctx, "default", "payments")
	if err != nil || len(list) != 3 {
		t.Fatalf("list = %#v err=%v", list, err)
	}
	if list[0].Fingerprint != "fp-c" {
		t.Fatalf("sorted first = %q", list[0].Fingerprint)
	}

	tenantAlerts, err := store.ListTenantAlerts(ctx, "default")
	if err != nil || len(tenantAlerts) != 4 {
		t.Fatalf("tenant alerts = %#v err=%v", tenantAlerts, err)
	}
	if _, ok := tenantAlerts[alertStateKey("search", "fp-d")]; !ok {
		t.Fatalf("tenant alerts missing search: %#v", tenantAlerts)
	}

	summaries, err := store.ListAlertSummaries(ctx, "default")
	if err != nil || len(summaries) != 2 {
		t.Fatalf("summaries = %#v err=%v", summaries, err)
	}
	if summaries[0].Partition != "payments" || summaries[0].Total != 3 {
		t.Fatalf("payments summary = %#v", summaries[0])
	}
	if summaries[0].Firing != 1 || summaries[0].Pending != 1 || summaries[0].Critical != 1 {
		t.Fatalf("payments counts = %#v", summaries[0])
	}

	if err := store.DeleteAlert(ctx, alerts[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetAlert(ctx, "default", "payments", "fp-a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete err = %v", err)
	}
	// Deleting a missing alert is a no-op.
	if err := store.DeleteAlert(ctx, alerts[0]); err != nil {
		t.Fatalf("delete missing = %v", err)
	}

	// Empty tenant defaults to "default" and empty stores list cleanly.
	if _, err := store.ListTenantAlerts(ctx, ""); err != nil {
		t.Fatal(err)
	}
	empty := tierAStore(t)
	if out, err := empty.ListAlerts(ctx, "default", "payments"); err != nil || out != nil {
		t.Fatalf("empty list = %#v err=%v", out, err)
	}
	if out, err := empty.ListTenantAlerts(ctx, "default"); err != nil || len(out) != 0 {
		t.Fatalf("empty tenant list = %#v err=%v", out, err)
	}
	if out, err := empty.ListAlertSummaries(ctx, "default"); err != nil || out != nil {
		t.Fatalf("empty summaries = %#v err=%v", out, err)
	}
}

func TestStoreTenantAlertsFallbacksAndSkips(t *testing.T) {
	ctx := context.Background()
	store := tierAStore(t)
	// Alert body without partition/fingerprint fields uses the directory and
	// filename fallbacks.
	tierAWriteFile(t, store, store.Root+"/state/default/payments/fallback.json", "status: firing\nseverity: warning\n")
	// Non-JSON entries and hostile YAML are skipped.
	tierAWriteFile(t, store, store.Root+"/state/default/payments/notes.txt", "ignore me")
	tierAWriteFile(t, store, store.Root+"/state/default/payments/broken.json", "status: {a: b}")
	// A plain file in the tenant root is skipped.
	tierAWriteFile(t, store, store.Root+"/state/default/README", "x")

	out, err := store.ListTenantAlerts(ctx, "default")
	if err != nil {
		t.Fatal(err)
	}
	alert, ok := out[alertStateKey("payments", "fallback")]
	if !ok || alert.Fingerprint != "fallback" {
		t.Fatalf("tenant alerts = %#v", out)
	}
}

func TestStoreSilences(t *testing.T) {
	ctx := context.Background()
	store := tierAStore(t)
	created := time.Date(2026, 4, 2, 10, 0, 0, 0, time.UTC)

	for i, id := range []string{"s1", "s2"} {
		silence := Silence{
			ID: id, Tenant: "default", Partition: "payments",
			CreatedAt: created.Add(time.Duration(i) * time.Minute),
		}
		if err := store.PutSilence(ctx, silence); err != nil {
			t.Fatal(err)
		}
	}
	// A silence without a partition is annotated from its directory.
	tierAWriteFile(t, store, store.Root+"/silences/default/search/s3.yaml", "id: s3\nmatchers: []\n")
	tierAWriteFile(t, store, store.Root+"/silences/default/search/broken.yaml", "id: {a: b}")
	tierAWriteFile(t, store, store.Root+"/silences/default/search/notes.txt", "x")

	got, err := store.GetSilence(ctx, "default", "payments", "s1")
	if err != nil || got.ID != "s1" {
		t.Fatalf("get silence = %#v err=%v", got, err)
	}
	if _, err := store.GetSilence(ctx, "default", "payments", "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing silence err = %v", err)
	}

	list, err := store.ListSilences(ctx, "default", "payments")
	if err != nil || len(list) != 2 {
		t.Fatalf("list silences = %#v err=%v", list, err)
	}
	if list[0].ID != "s2" {
		t.Fatalf("silence order = %#v", list)
	}

	tenantList, err := store.ListTenantSilences(ctx, "default")
	if err != nil || len(tenantList) != 3 {
		t.Fatalf("tenant silences = %#v err=%v", tenantList, err)
	}
	for _, silence := range tenantList {
		if silence.ID == "s3" && silence.Partition != "search" {
			t.Fatalf("partition fallback = %#v", silence)
		}
	}

	if err := store.DeleteSilence(ctx, "default", "payments", "s1"); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteSilence(ctx, "default", "payments", "s1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second silence delete err = %v", err)
	}
	if err := store.DeleteSilence(ctx, "default", "payments", "never"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete missing silence err = %v", err)
	}

	empty := tierAStore(t)
	if out, err := empty.ListSilences(ctx, "default", "payments"); err != nil || out != nil {
		t.Fatalf("empty silences = %#v err=%v", out, err)
	}
	if out, err := empty.ListTenantSilences(ctx, "default"); err != nil || out != nil {
		t.Fatalf("empty tenant silences = %#v err=%v", out, err)
	}
}

func TestStorePoliciesRoundTrip(t *testing.T) {
	ctx := context.Background()
	store := tierAStore(t)

	// Defaults are returned when nothing is stored.
	aws, err := store.GetAWSPolicy(ctx)
	if err != nil || aws.Default != AWSPolicyManagedOnly {
		t.Fatalf("default aws = %#v err=%v", aws, err)
	}
	gcp, err := store.GetGCPPolicy(ctx)
	if err != nil || gcp.Default != GCPPolicyImportAll {
		t.Fatalf("default gcp = %#v err=%v", gcp, err)
	}

	if err := store.PutAWSPolicy(ctx, AWSPolicy{
		Default: AWSPolicyImportAll,
		Include: []AWSPolicyRule{{NameRegex: "^prod-"}},
	}); err != nil {
		t.Fatal(err)
	}
	aws, err = store.GetAWSPolicy(ctx)
	if err != nil || aws.Default != AWSPolicyImportAll || len(aws.Include) != 1 {
		t.Fatalf("aws roundtrip = %#v err=%v", aws, err)
	}
	if err := store.PutAWSPolicy(ctx, AWSPolicy{Default: "bogus"}); err == nil {
		t.Fatal("expected invalid aws policy error")
	}

	if err := store.PutGCPPolicy(ctx, GCPPolicy{
		Default: GCPPolicyIgnoreAll,
		Include: []GCPPolicyRule{{NameRegex: "^prod-"}},
	}); err != nil {
		t.Fatal(err)
	}
	gcp, err = store.GetGCPPolicy(ctx)
	if err != nil || gcp.Default != GCPPolicyIgnoreAll || len(gcp.Include) != 1 {
		t.Fatalf("gcp roundtrip = %#v err=%v", gcp, err)
	}
	if err := store.PutGCPPolicy(ctx, GCPPolicy{Default: "bogus"}); err == nil {
		t.Fatal("expected invalid gcp policy error")
	}

	// Stored but missing default is normalized back to the safe mode.
	tierAWriteFile(t, store, store.policyPath(), "source: aws\n")
	aws, err = store.GetAWSPolicy(ctx)
	if err != nil || aws.Default != AWSPolicyManagedOnly {
		t.Fatalf("normalized aws = %#v err=%v", aws, err)
	}
	tierAWriteFile(t, store, store.gcpPolicyPath(), "include: []\n")
	gcp, err = store.GetGCPPolicy(ctx)
	if err != nil || gcp.Default != GCPPolicyImportAll {
		t.Fatalf("normalized gcp = %#v err=%v", gcp, err)
	}
}

func TestStoreGuardianPolicy(t *testing.T) {
	ctx := context.Background()
	store := tierAStore(t)

	policy, err := store.GetGuardianPolicy(ctx, "default", "payments")
	if err != nil || policy.Tenant != "default" || policy.Partition != "payments" {
		t.Fatalf("default guardian policy = %#v err=%v", policy, err)
	}

	if err := store.PutGuardianPolicy(ctx, "default", "payments", GuardianPolicy{}); err != nil {
		t.Fatal(err)
	}
	policy, err = store.GetGuardianPolicy(ctx, "default", "payments")
	if err != nil || policy.Version == 0 || policy.Alerts == nil {
		t.Fatalf("roundtrip guardian policy = %#v err=%v", policy, err)
	}

	tierAWriteFile(t, store, store.guardianPolicyPath("default", "search"), "version: 2\n")
	policy, err = store.GetGuardianPolicy(ctx, "default", "search")
	if err != nil || policy.Tenant != "default" || policy.Partition != "search" || policy.Alerts == nil {
		t.Fatalf("fallback guardian policy = %#v err=%v", policy, err)
	}

	tierAWriteFile(t, store, store.guardianPolicyPath("default", "broken"), "version: not-a-number")
	if _, err := store.GetGuardianPolicy(ctx, "default", "broken"); err == nil {
		t.Fatal("expected corrupt guardian policy error")
	}
}

func TestStoreReceiverAndRoutingConfig(t *testing.T) {
	ctx := context.Background()
	store := tierAStore(t)

	cfg, err := store.GetReceiverConfig(ctx)
	if err != nil || cfg == nil {
		t.Fatalf("default receivers = %#v err=%v", cfg, err)
	}
	if err := store.PutReceiverConfig(ctx, ReceiverConfig{Receivers: []Receiver{{Name: "hook", Type: "webhook", URL: "http://example"}}}); err != nil {
		t.Fatal(err)
	}
	cfg, err = store.GetReceiverConfig(ctx)
	if err != nil || len(cfg.Receivers) != 1 {
		t.Fatalf("receivers roundtrip = %#v err=%v", cfg, err)
	}

	if err := store.PutPartitionRouting(ctx, "default", "payments", PartitionRouting{
		Receivers: []Receiver{{Name: "hook", Type: "webhook", URL: "http://example"}},
	}); err != nil {
		t.Fatal(err)
	}
	routing, err := store.GetPartitionRouting(ctx, "default", "payments")
	if err != nil || len(routing.Receivers) != 1 {
		t.Fatalf("routing = %#v err=%v", routing, err)
	}
	// Missing partition routing falls back to the global config.
	routing, err = store.GetPartitionRouting(ctx, "default", "search")
	if err != nil || len(routing.Receivers) != 1 {
		t.Fatalf("fallback routing = %#v err=%v", routing, err)
	}

	list, err := store.ListPartitionRouting(ctx, "default")
	if err != nil || len(list) != 1 || list[0].Partition != "payments" {
		t.Fatalf("routing list = %#v err=%v", list, err)
	}

	// Corrupt routing documents surface an error.
	tierAWriteFile(t, store, store.routingPath("default", "broken"), "receivers: nope")
	if _, err := store.GetPartitionRouting(ctx, "default", "broken"); err == nil {
		t.Fatal("expected corrupt routing error")
	}
}

func TestStoreOutboxWritesAndPending(t *testing.T) {
	ctx := context.Background()
	store := tierAStore(t)

	records := []OutboxRecord{
		{ID: "rec-1", Kind: EventKindIncident, Tenant: "default", Partition: "payments", Channel: "hook", Status: "pending"},
		{ID: "rec-2", Kind: EventKindIncident, Tenant: "default", Partition: "payments", Channel: "hook", Status: "pending", CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)},
	}
	writes, err := store.OutboxWrites(ctx, records)
	if err != nil {
		t.Fatal(err)
	}
	if len(writes) != 4 {
		t.Fatalf("writes = %d, want 4", len(writes))
	}
	if _, err := store.Files.UpsertPaths(ctx, store.Token, writes, doctorstore.MutationContext{PrincipalID: "test"}); err != nil {
		t.Fatal(err)
	}

	pending, err := store.ListOutboxPending(ctx)
	if err != nil || len(pending) != 2 {
		t.Fatalf("pending = %#v err=%v", pending, err)
	}
	all, err := store.ListOutboxAll(ctx)
	if err != nil || len(all) != 2 {
		t.Fatalf("outbox all = %#v err=%v", all, err)
	}
	byTenant, err := store.ListOutbox(ctx, "default", "payments")
	if err != nil || len(byTenant) != 2 {
		t.Fatalf("outbox partition = %#v err=%v", byTenant, err)
	}

	// Pending index repairs: bad JSON, missing record, failed record.
	tierAWriteFile(t, store, store.outboxMarkerDir()+"/bad.json", "{")
	missing, _ := json.Marshal(outboxMarker{Tenant: "default", Partition: "payments", ID: "missing"})
	tierAWriteFile(t, store, store.outboxMarkerDir()+"/missing.json", string(missing))
	failed := OutboxRecord{ID: "rec-3", Kind: EventKindIncident, Tenant: "default", Partition: "payments", Channel: "hook", Status: "failed"}
	if err := store.PutOutbox(ctx, failed); err != nil {
		t.Fatal(err)
	}
	pending, err = store.ListOutboxPending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 2 {
		t.Fatalf("pending after cleanup = %#v", pending)
	}

	// Outbox reads tolerate missing directories.
	empty := tierAStore(t)
	if out, err := empty.ListOutbox(ctx, "default", "payments"); err != nil || out != nil {
		t.Fatalf("empty outbox = %#v err=%v", out, err)
	}
	if out, err := empty.ListOutboxAll(ctx); err != nil || out != nil {
		t.Fatalf("empty outbox all = %#v err=%v", out, err)
	}
	if out, err := empty.ListOutboxPending(ctx); err != nil || out != nil {
		t.Fatalf("empty pending = %#v err=%v", out, err)
	}
}

func TestStoreOutboxGetAndDelete(t *testing.T) {
	ctx := context.Background()
	store := tierAStore(t)
	record := OutboxRecord{ID: "rec-1", Tenant: "default", Partition: "payments", Channel: "hook", Status: "pending"}
	if err := store.PutOutbox(ctx, record); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetOutbox(ctx, "default", "payments", "rec-1")
	if err != nil || got.ID != "rec-1" {
		t.Fatalf("get outbox = %#v err=%v", got, err)
	}
	if _, err := store.GetOutbox(ctx, "default", "payments", "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing outbox err = %v", err)
	}
	if err := store.DeleteOutbox(ctx, record); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetOutbox(ctx, "default", "payments", "rec-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted outbox err = %v", err)
	}
	// Deleting again is a no-op.
	if err := store.DeleteOutbox(ctx, record); err != nil {
		t.Fatalf("delete missing outbox = %v", err)
	}
}
