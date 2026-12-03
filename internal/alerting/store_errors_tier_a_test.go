package alerting

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	doctorstore "github.com/radryc/doctor/internal/store"
)

type tierAFailFiles struct {
	base        FileStore
	readErr     map[string]error
	listErr     map[string]error
	versionsErr error
	upsertErr   error
	deleteErr   error
}

func (f *tierAFailFiles) ReadFile(ctx context.Context, logicalPath string) ([]byte, error) {
	if err := f.readErr[logicalPath]; err != nil {
		return nil, err
	}
	return f.base.ReadFile(ctx, logicalPath)
}

func (f *tierAFailFiles) ListDir(ctx context.Context, logicalDir string) ([]doctorstore.DirEntry, error) {
	if err := f.listErr[logicalDir]; err != nil {
		return nil, err
	}
	return f.base.ListDir(ctx, logicalDir)
}

func (f *tierAFailFiles) UpsertPaths(ctx context.Context, token string, writes []doctorstore.PathWrite, mutation doctorstore.MutationContext) (doctorstore.BatchRevision, error) {
	if f.upsertErr != nil {
		return doctorstore.BatchRevision{}, f.upsertErr
	}
	return f.base.UpsertPaths(ctx, token, writes, mutation)
}

func (f *tierAFailFiles) DeletePaths(ctx context.Context, token string, deletes []doctorstore.PathDelete, mutation doctorstore.MutationContext) (doctorstore.BatchRevision, error) {
	if f.deleteErr != nil {
		return doctorstore.BatchRevision{}, f.deleteErr
	}
	return f.base.DeletePaths(ctx, token, deletes, mutation)
}

func (f *tierAFailFiles) ListVersions(ctx context.Context, token, logicalPath string) ([]doctorstore.FileVersion, error) {
	if f.versionsErr != nil {
		return nil, f.versionsErr
	}
	return f.base.ListVersions(ctx, token, logicalPath)
}

func tierAFailingStore(t *testing.T) (*Store, *tierAFailFiles, *MemoryStore) {
	t.Helper()
	base := NewMemoryStore()
	fail := &tierAFailFiles{
		base:    base,
		readErr: map[string]error{},
		listErr: map[string]error{},
	}
	store := NewStore(fail, "token", "/doctor/v1/alerts")
	return store, fail, base
}

func TestStoreReadErrorBranches(t *testing.T) {
	ctx := context.Background()
	store, fail, base := tierAFailingStore(t)
	boom := errors.New("boom")

	// Alert reads.
	if _, err := store.GetAlert(ctx, "default", "payments", "fp"); err == nil {
		t.Fatal("expected alert read error")
	}
	fail.readErr[store.statePath("default", "payments", "fp")] = boom
	if _, err := store.GetAlert(ctx, "default", "payments", "fp"); !errors.Is(err, boom) {
		t.Fatalf("alert read err = %v", err)
	}
	fail.readErr = map[string]error{}

	// Alert list errors.
	fail.listErr[store.Root+"/state/default/payments"] = boom
	if _, err := store.ListAlerts(ctx, "default", "payments"); !errors.Is(err, boom) {
		t.Fatalf("list alerts err = %v", err)
	}
	fail.listErr[store.Root+"/state/default"] = boom
	if _, err := store.ListTenantAlerts(ctx, "default"); !errors.Is(err, boom) {
		t.Fatalf("tenant alerts err = %v", err)
	}
	if _, err := store.ListAlertSummaries(ctx, "default"); !errors.Is(err, boom) {
		t.Fatalf("summaries err = %v", err)
	}
	fail.listErr = map[string]error{}

	// ListAlerts propagates a GetAlert failure for one entry.
	tierAWriteFile(t, store, store.statePath("default", "payments", "fp"), "status: firing\n")
	fail.readErr[store.statePath("default", "payments", "fp")] = boom
	if _, err := store.ListAlerts(ctx, "default", "payments"); !errors.Is(err, boom) {
		t.Fatalf("list alerts read err = %v", err)
	}
	fail.readErr = map[string]error{}

	// ListTenantAlerts tolerates a missing file mid-walk but not a read error.
	fail.readErr[store.Root+"/state/default/payments/fp.json"] = boom
	if _, err := store.ListTenantAlerts(ctx, "default"); !errors.Is(err, boom) {
		t.Fatalf("tenant alerts read err = %v", err)
	}
	fail.readErr = map[string]error{}

	// Versioned reads.
	alert := Alert{Fingerprint: "fp", Tenant: "default", Partition: "payments", Status: StatusFiring}
	if err := store.SaveAlert(ctx, alert, nil); err != nil {
		t.Fatal(err)
	}
	fail.readErr[store.statePath("default", "payments", "fp")] = boom
	if _, _, err := store.GetAlertVersioned(ctx, "default", "payments", "fp"); !errors.Is(err, boom) {
		t.Fatalf("versioned read err = %v", err)
	}
	fail.readErr = map[string]error{}
	fail.versionsErr = boom
	if _, _, err := store.GetAlertVersioned(ctx, "default", "payments", "fp"); err != nil {
		t.Fatalf("versioned list versions fallback err = %v", err)
	}
	fail.versionsErr = nil

	// Corrupt alert body.
	tierAWriteFile(t, store, store.statePath("default", "payments", "broken"), "status: {a: b}")
	if _, _, err := store.GetAlertVersioned(ctx, "default", "payments", "broken"); err == nil {
		t.Fatal("expected corrupt alert decode error")
	}

	// Delete failures.
	fail.deleteErr = boom
	if err := store.DeleteAlert(ctx, alert); !errors.Is(err, boom) {
		t.Fatalf("delete alert err = %v", err)
	}
	fail.deleteErr = nil

	_ = base
}

func TestStoreSilenceErrorBranches(t *testing.T) {
	ctx := context.Background()
	store, fail, _ := tierAFailingStore(t)
	boom := errors.New("boom")

	fail.listErr[store.Root+"/silences/default/payments"] = boom
	if _, err := store.ListSilences(ctx, "default", "payments"); !errors.Is(err, boom) {
		t.Fatalf("list silences err = %v", err)
	}
	fail.listErr[store.Root+"/silences/default"] = boom
	if _, err := store.ListTenantSilences(ctx, "default"); !errors.Is(err, boom) {
		t.Fatalf("tenant silences err = %v", err)
	}
	fail.listErr = map[string]error{}

	silence := Silence{ID: "s1", Tenant: "default", Partition: "payments", Matchers: []Matcher{{Name: "a", Value: "b"}}}
	if err := store.PutSilence(ctx, silence); err != nil {
		t.Fatal(err)
	}
	fail.readErr[store.silencePath("default", "payments", "s1")] = boom
	if _, err := store.GetSilence(ctx, "default", "payments", "s1"); !errors.Is(err, boom) {
		t.Fatalf("get silence err = %v", err)
	}
	if _, err := store.ListSilences(ctx, "default", "payments"); !errors.Is(err, boom) {
		t.Fatalf("list silences read err = %v", err)
	}
	if _, err := store.ListTenantSilences(ctx, "default"); !errors.Is(err, boom) {
		t.Fatalf("tenant silences read err = %v", err)
	}
	fail.readErr = map[string]error{}

	tierAWriteFile(t, store, store.silencePath("default", "payments", "broken"), "id: {a: b}")
	if _, err := store.GetSilence(ctx, "default", "payments", "broken"); err == nil {
		t.Fatal("expected corrupt silence error")
	}

	fail.deleteErr = boom
	if err := store.DeleteSilence(ctx, "default", "payments", "s1"); !errors.Is(err, boom) {
		t.Fatalf("delete silence err = %v", err)
	}
	fail.upsertErr = boom
	if err := store.PutSilence(ctx, Silence{ID: "s2", Tenant: "default", Partition: "payments"}); !errors.Is(err, boom) {
		t.Fatalf("put silence err = %v", err)
	}
}

func TestStoreConfigErrorBranches(t *testing.T) {
	ctx := context.Background()
	store, fail, _ := tierAFailingStore(t)
	boom := errors.New("boom")

	fail.readErr[store.receiverPath()] = boom
	if _, err := store.GetReceiverConfig(ctx); !errors.Is(err, boom) {
		t.Fatalf("receiver read err = %v", err)
	}
	fail.readErr[store.routingPath("default", "payments")] = boom
	if _, err := store.GetPartitionRouting(ctx, "default", "payments"); !errors.Is(err, boom) {
		t.Fatalf("routing read err = %v", err)
	}
	fail.readErr = map[string]error{}

	tierAWriteFile(t, store, store.receiverPath(), "receivers: nope")
	if _, err := store.GetReceiverConfig(ctx); err == nil {
		t.Fatal("expected corrupt receiver config")
	}
	tierAWriteFile(t, store, store.receiverPath(), "receivers:\n  - name: a\n    type: bogus\n")
	if _, err := store.GetReceiverConfig(ctx); err == nil {
		t.Fatal("expected invalid receiver config")
	}
	tierAWriteFile(t, store, store.routingPath("default", "payments"), "receivers: nope")
	if _, err := store.GetPartitionRouting(ctx, "default", "payments"); err == nil {
		t.Fatal("expected corrupt routing")
	}
	tierAWriteFile(t, store, store.routingPath("default", "payments"), "receivers:\n  - name: a\n    type: bogus\n")
	if _, err := store.GetPartitionRouting(ctx, "default", "payments"); err == nil {
		t.Fatal("expected invalid routing")
	}

	if err := store.PutReceiverConfig(ctx, ReceiverConfig{Receivers: []Receiver{{Name: "a", Type: "bogus"}}}); err == nil {
		t.Fatal("expected put receiver validation error")
	}
	if err := store.PutPartitionRouting(ctx, "default", "payments", PartitionRouting{Receivers: []Receiver{{Name: "a", Type: "bogus"}}}); err == nil {
		t.Fatal("expected put routing validation error")
	}
	fail.upsertErr = boom
	if err := store.PutReceiverConfig(ctx, ReceiverConfig{}); !errors.Is(err, boom) {
		t.Fatalf("put receiver err = %v", err)
	}
	if err := store.PutPartitionRouting(ctx, "default", "payments", PartitionRouting{}); !errors.Is(err, boom) {
		t.Fatalf("put routing err = %v", err)
	}

	fail.listErr[store.Root+"/config/routing"] = boom
	if _, err := store.ListPartitionRouting(ctx, "default"); !errors.Is(err, boom) {
		t.Fatalf("list routing err = %v", err)
	}
}

func TestStoreOutboxErrorBranches(t *testing.T) {
	ctx := context.Background()
	store, fail, base := tierAFailingStore(t)
	boom := errors.New("boom")

	record := OutboxRecord{ID: "o1", Tenant: "default", Partition: "payments", Channel: "hook", Status: "pending"}
	baseStore := NewStore(base, "token", "/doctor/v1/alerts")
	if err := baseStore.PutOutbox(ctx, record); err != nil {
		t.Fatal(err)
	}
	path := store.outboxPath("default", "payments", "o1")

	fail.readErr[path] = boom
	if _, err := store.GetOutbox(ctx, "default", "payments", "o1"); !errors.Is(err, boom) {
		t.Fatalf("get outbox err = %v", err)
	}
	if _, err := store.ListOutbox(ctx, "default", "payments"); !errors.Is(err, boom) {
		t.Fatalf("list outbox read err = %v", err)
	}
	fail.readErr = map[string]error{}

	fail.listErr[store.Root+"/outbox/default/payments"] = boom
	if _, err := store.ListOutbox(ctx, "default", "payments"); !errors.Is(err, boom) {
		t.Fatalf("list outbox dir err = %v", err)
	}
	fail.listErr[store.Root+"/outbox"] = boom
	if _, err := store.ListOutboxAll(ctx); !errors.Is(err, boom) {
		t.Fatalf("list outbox all err = %v", err)
	}
	if err := store.ReconcileOutboxMarkers(ctx); !errors.Is(err, boom) {
		t.Fatalf("reconcile err = %v", err)
	}
	fail.listErr = map[string]error{}

	tierAWriteFile(t, store, store.outboxPath("default", "payments", "broken"), "{")
	if _, err := store.GetOutbox(ctx, "default", "payments", "broken"); err == nil {
		t.Fatal("expected corrupt outbox error")
	}

	// Claim error branches.
	fail.versionsErr = boom
	if _, _, err := store.ClaimOutbox(ctx, record, "owner", time.Now(), time.Now()); !errors.Is(err, boom) {
		t.Fatalf("claim versions err = %v", err)
	}
	fail.versionsErr = nil
	fail.readErr[path] = boom
	if _, _, err := store.ClaimOutbox(ctx, record, "owner", time.Now(), time.Now()); !errors.Is(err, boom) {
		t.Fatalf("claim read err = %v", err)
	}
	fail.readErr = map[string]error{}
	tierAWriteFile(t, store, store.outboxPath("default", "payments", "broken2"), "{")
	if _, _, err := store.ClaimOutbox(ctx, OutboxRecord{ID: "broken2", Tenant: "default", Partition: "payments"}, "owner", time.Now(), time.Now()); err == nil {
		t.Fatal("expected corrupt claim decode error")
	}
	fail.upsertErr = doctorstore.ErrConflict
	if _, ok, err := store.ClaimOutbox(ctx, record, "owner", time.Now(), time.Now()); err != nil || ok {
		t.Fatalf("claim conflict = %v %v", ok, err)
	}
	fail.upsertErr = boom
	if _, ok, err := store.ClaimOutbox(ctx, record, "owner", time.Now(), time.Now()); err == nil || ok {
		t.Fatalf("claim upsert err = %v %v", ok, err)
	}
	fail.upsertErr = nil

	fail.deleteErr = boom
	if err := store.DeleteOutbox(ctx, record); !errors.Is(err, boom) {
		t.Fatalf("delete outbox err = %v", err)
	}
	fail.deleteErr = nil

	fail.upsertErr = boom
	if err := store.ReconcileOutboxMarkers(ctx); !errors.Is(err, boom) {
		t.Fatalf("reconcile upsert err = %v", err)
	}
}

func TestStorePolicyErrorBranches(t *testing.T) {
	ctx := context.Background()
	store, fail, _ := tierAFailingStore(t)
	boom := errors.New("boom")

	for _, path := range []string{store.policyPath(), store.gcpPolicyPath(), store.guardianPolicyPath("default", "payments")} {
		fail.readErr[path] = boom
	}
	if _, err := store.GetAWSPolicy(ctx); !errors.Is(err, boom) {
		t.Fatalf("aws read err = %v", err)
	}
	if _, err := store.GetGCPPolicy(ctx); !errors.Is(err, boom) {
		t.Fatalf("gcp read err = %v", err)
	}
	if _, err := store.GetGuardianPolicy(ctx, "default", "payments"); !errors.Is(err, boom) {
		t.Fatalf("guardian read err = %v", err)
	}
	fail.readErr = map[string]error{}

	tierAWriteFile(t, store, store.policyPath(), "default: [1]")
	if _, err := store.GetAWSPolicy(ctx); err == nil {
		t.Fatal("expected corrupt aws policy")
	}
	tierAWriteFile(t, store, store.gcpPolicyPath(), "default: [1]")
	if _, err := store.GetGCPPolicy(ctx); err == nil {
		t.Fatal("expected corrupt gcp policy")
	}

	fail.upsertErr = boom
	if err := store.PutAWSPolicy(ctx, AWSPolicy{}); !errors.Is(err, boom) {
		t.Fatalf("put aws err = %v", err)
	}
	if err := store.PutGCPPolicy(ctx, GCPPolicy{}); !errors.Is(err, boom) {
		t.Fatalf("put gcp err = %v", err)
	}
	if err := store.PutGuardianPolicy(ctx, "default", "payments", GuardianPolicy{}); !errors.Is(err, boom) {
		t.Fatalf("put guardian err = %v", err)
	}
}

func TestStoreNameAndPaths(t *testing.T) {
	store := NewStore(NewMemoryStore(), "", "")
	if store.Root != "/doctor/v1/alerts" {
		t.Fatalf("default root = %q", store.Root)
	}
	if !strings.HasSuffix(store.statePath("t", "p", "f"), "/t/p/f.json") {
		t.Fatalf("state path = %q", store.statePath("t", "p", "f"))
	}
	if got := store.outboxMarkerDir(); !strings.HasSuffix(got, "/outbox-pending") {
		t.Fatalf("marker dir = %q", got)
	}
}
