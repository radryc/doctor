package federation

import (
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/ruler"
	doctorstore "github.com/radryc/doctor/internal/store"
	awsstore "github.com/radryc/doctor/internal/store/aws"
)

func tierASecondCatalog(t *testing.T) *Catalog {
	t.Helper()
	catalog, err := NewCatalog([]Target{
		{ID: "aws-c", Account: "333333333333", Region: "eu-west-1", Partitions: []string{"div-c"}, Endpoint: "http://c", Token: "c"},
	}, "second")
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}

func TestMultiDelegation(t *testing.T) {
	ctx := context.Background()
	var nilMulti *Multi
	if nilMulti.Enabled() {
		t.Fatal("nil multi enabled")
	}
	if _, err := nilMulti.ListMetrics(ctx, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := nilMulti.ListServices(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := nilMulti.ListLogGroups(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := nilMulti.QueryLogs(ctx, awsstore.LogQuery{}); err != nil {
		t.Fatal(err)
	}
	if _, err := nilMulti.QueryTraces(ctx, awsstore.TraceQuery{}); err != nil {
		t.Fatal(err)
	}
	if _, err := nilMulti.GetTrace(ctx, "t"); err != nil {
		t.Fatal(err)
	}
	if _, err := nilMulti.PrometheusQuery(ctx, "up", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := nilMulti.PrometheusQueryRange(ctx, "up", time.Now(), time.Now(), time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := nilMulti.PrometheusSeries(ctx, nil, time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := nilMulti.PrometheusLabels(ctx, nil, time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := nilMulti.PrometheusLabelValues(ctx, "l", nil, time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if nilMulti.StatusFor(nil)["enabled"] != false {
		t.Fatal("nil status")
	}
	if page := nilMulti.TargetsPageFor(ctx, TargetPageOptions{}); len(page.Targets) != 0 {
		t.Fatalf("nil page = %#v", page)
	}
	if plan := nilMulti.DebugPlan(ctx, "up", SignalMetrics, "", "", ""); plan != nil {
		t.Fatalf("nil debug = %#v", plan)
	}

	fake := &fakeAWSClient{
		logs:   []awsstore.LogRecord{{Message: "m"}},
		traces: []awsstore.TraceSummary{{TraceID: "t"}},
		spans:  []awsstore.Span{{TraceID: "t"}},
	}
	multi := NewMulti(fake)
	if !multi.Enabled() {
		t.Fatal("multi should be enabled")
	}
	if metrics, err := multi.ListMetrics(ctx, "", ""); err != nil || len(metrics) != 1 {
		t.Fatalf("metrics = %#v err=%v", metrics, err)
	}
	if services, err := multi.ListServices(ctx); err != nil || len(services) != 1 {
		t.Fatalf("services = %#v err=%v", services, err)
	}
	if groups, err := multi.ListLogGroups(ctx); err != nil || len(groups) != 1 {
		t.Fatalf("groups = %#v err=%v", groups, err)
	}
	if logs, err := multi.QueryLogs(ctx, awsstore.LogQuery{}); err != nil || len(logs) != 1 {
		t.Fatalf("logs = %#v err=%v", logs, err)
	}
	if traces, err := multi.QueryTraces(ctx, awsstore.TraceQuery{}); err != nil || len(traces) != 1 {
		t.Fatalf("traces = %#v err=%v", traces, err)
	}
	if spans, err := multi.GetTrace(ctx, "t"); err != nil || len(spans) != 1 {
		t.Fatalf("spans = %#v err=%v", spans, err)
	}
	if _, err := multi.PrometheusQuery(ctx, "up", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := multi.PrometheusQueryRange(ctx, "up", time.Now(), time.Now(), time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := multi.PrometheusSeries(ctx, nil, time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := multi.PrometheusLabels(ctx, nil, time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := multi.PrometheusLabelValues(ctx, "l", nil, time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}

	// CheckScope delegates only to a ScopeChecker.
	if err := nilMulti.CheckScope(ctx, Query{}); err != nil {
		t.Fatal(err)
	}
	manager := NewManager(managerTestCatalog(t), Options{})
	scoped := NewMulti(manager)
	if err := scoped.CheckScope(ctx, Query{Signal: SignalMetrics, Account: "111111111111"}); err != nil {
		t.Fatal(err)
	}
	if err := scoped.CheckScope(ctx, Query{Signal: SignalMetrics}); err == nil {
		t.Fatal("expected scope error")
	}
	if err := NewMulti(fake).CheckScope(ctx, Query{}); err != nil {
		t.Fatal(err)
	}
}

func TestMultiStatusAndTargets(t *testing.T) {
	ctx := context.Background()
	first := NewManager(managerTestCatalog(t), Options{Source: "first"})
	second := NewManager(tierASecondCatalog(t), Options{Source: "second"})
	for i := 0; i < 5; i++ {
		first.noteTargetFailure("aws-a", errors.New("down"))
	}
	multi := NewMulti(nil, first, nil, second)
	if !multi.Enabled() {
		t.Fatal("multi should be enabled via managers")
	}
	status := multi.Status()
	if status["targets"] != 3 || status["enabled"] != true {
		t.Fatalf("status = %#v", status)
	}
	if status["account_count"] != 3 || status["open_circuits"] != 1 {
		t.Fatalf("status counts = %#v", status)
	}
	if status["version"] == "" || status["source"] == "" || status["loaded_at"] == nil {
		t.Fatalf("status metadata = %#v", status)
	}
	filtered := multi.StatusFor(func(partition string) bool { return partition == "div-a" })
	if filtered["targets"] != 1 {
		t.Fatalf("filtered = %#v", filtered)
	}

	page := multi.TargetsPageFor(ctx, TargetPageOptions{Limit: 1})
	if page.Total != 3 || page.Matched != 3 || !page.HasMore || page.NextCursor != "aws-a" {
		t.Fatalf("page = %#v", page)
	}
	next := multi.TargetsPageFor(ctx, TargetPageOptions{Limit: 10, Cursor: "aws-a"})
	if len(next.Targets) != 2 || next.HasMore {
		t.Fatalf("next page = %#v", next)
	}
	if all := multi.TargetsPageFor(ctx, TargetPageOptions{Limit: 1000}); len(all.Targets) != 3 {
		t.Fatalf("clamped page = %#v", all)
	}
	if plan := multi.DebugPlan(ctx, "up", SignalMetrics, "111111111111", "", ""); plan["enabled"] != true {
		t.Fatalf("debug = %#v", plan)
	}

	// Helper conversions.
	if toInt(int64(3)) != 3 || toInt(float64(4)) != 4 || toInt("x") != 0 {
		t.Fatal("toInt conversion")
	}
	if maxInt(1, 2) != 2 || maxInt(3, 2) != 3 {
		t.Fatal("maxInt")
	}
	if got := appendLimited([]string{"a"}, []string{"b"}, 1); len(got) != 1 || got[0] != "a" {
		t.Fatalf("appendLimited = %#v", got)
	}
	mergeCountMap(map[string]int{}, []string{})
	mergeCountMap("bad", "worse")
}

func TestManagerTargetsPage(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(managerTestCatalog(t), Options{})
	if page := (&Manager{}).TargetsPageFor(ctx, TargetPageOptions{}); len(page.Targets) != 0 {
		t.Fatalf("empty page = %#v", page)
	}

	page := manager.TargetsPage(ctx, "", "", "", "", "", 0)
	if len(page.Targets) != 2 || page.Total != 2 {
		t.Fatalf("page = %#v", page)
	}
	if page.Targets[0]["id"] != "aws-a" {
		t.Fatalf("ordering = %#v", page.Targets)
	}

	if page := manager.TargetsPage(ctx, "111111111111", "", "", "", "", 0); len(page.Targets) != 1 {
		t.Fatalf("account filter = %#v", page)
	}
	if page := manager.TargetsPage(ctx, "", "us-east-1", "div-b", "", "", 0); len(page.Targets) != 1 {
		t.Fatalf("region/partition filter = %#v", page)
	}
	if page := manager.TargetsPage(ctx, "", "", "", "div-a", "", 0); len(page.Targets) != 1 {
		t.Fatalf("query filter = %#v", page)
	}
	if page := manager.TargetsPageFor(ctx, TargetPageOptions{VisiblePartition: func(p string) bool { return p == "div-b" }}); len(page.Targets) != 1 {
		t.Fatalf("visibility = %#v", page)
	}
	if page := manager.TargetsPageFor(ctx, TargetPageOptions{IncludeMetadata: true, Limit: 1, Cursor: "aws-a"}); len(page.Targets) != 1 {
		t.Fatalf("metadata page = %#v", page)
	}
	if page := manager.TargetsPageFor(ctx, TargetPageOptions{Limit: 1000}); len(page.Targets) != 2 {
		t.Fatalf("clamped page = %#v", page)
	}
	if !targetMatchesQuery(Target{ID: "aws-a", Partitions: []string{"div-a"}}, "div-a") {
		t.Fatal("target query should match partition")
	}
	if targetMatchesQuery(Target{ID: "aws-a"}, "missing") {
		t.Fatal("target query should not match")
	}
}

type tierAFakeSnapshotStore struct {
	snapshot Snapshot
	loadErr  error
	saveErr  error
	version  string
	verErr   error
	saved    *Snapshot
}

func (s *tierAFakeSnapshotStore) Load(context.Context) (Snapshot, error) {
	if s.loadErr != nil {
		return Snapshot{}, s.loadErr
	}
	return s.snapshot, nil
}

func (s *tierAFakeSnapshotStore) Save(_ context.Context, snapshot Snapshot, _ string) (string, error) {
	if s.saveErr != nil {
		return "", s.saveErr
	}
	s.saved = &snapshot
	return snapshot.Version, nil
}

func (s *tierAFakeSnapshotStore) Version(context.Context) (string, error) {
	if s.verErr != nil {
		return "", s.verErr
	}
	return s.version, nil
}

func TestCatalogReloader(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(managerTestCatalog(t), Options{})
	logger := log.New(io.Discard, "", 0)

	reloader := NewCatalogReloader(nil, manager, "", 0, nil)
	reloader.Store = nil
	if err := reloader.Reload(ctx); err == nil {
		t.Fatal("nil store reload should fail")
	}
	if err := (&CatalogReloader{}).Reload(ctx); err == nil {
		t.Fatal("empty reloader should fail")
	}
	reloader.Run(ctx)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	reloader.Run(cancelled)

	// Missing snapshot is a no-op.
	memory := &MemorySnapshotStore{}
	reloader = NewCatalogReloader(memory, manager, "test", time.Second, logger)
	if err := reloader.Reload(ctx); err != nil {
		t.Fatal(err)
	}

	// A new version swaps the catalog.
	targets := managerTestCatalog(t).Targets()
	if _, err := memory.Save(ctx, Snapshot{Version: "v2", Targets: targets}, ""); err != nil {
		t.Fatal(err)
	}
	if err := reloader.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if manager.Version() != "v2" {
		t.Fatalf("version = %q", manager.Version())
	}
	// Same version is a no-op.
	if err := reloader.Reload(ctx); err != nil {
		t.Fatal(err)
	}

	// Version errors and load errors propagate.
	failing := &tierAFakeSnapshotStore{verErr: errors.New("version failed")}
	reloader = NewCatalogReloader(failing, manager, "test", time.Second, logger)
	if err := reloader.Reload(ctx); err == nil {
		t.Fatal("expected version error")
	}
	failing = &tierAFakeSnapshotStore{version: "v3", loadErr: errors.New("load failed")}
	reloader = NewCatalogReloader(failing, manager, "test", time.Second, logger)
	if err := reloader.Reload(ctx); err == nil {
		t.Fatal("expected load error")
	}
	failing = &tierAFakeSnapshotStore{version: "v4", loadErr: ErrSnapshotNotFound}
	reloader = NewCatalogReloader(failing, manager, "test", time.Second, logger)
	if err := reloader.Reload(ctx); err != nil {
		t.Fatal(err)
	}

	// Invalid snapshot targets fail catalog construction.
	invalid := &tierAFakeSnapshotStore{version: "bad", snapshot: Snapshot{Version: "bad", Targets: []Target{{ID: "x"}}}}
	reloader = NewCatalogReloader(invalid, manager, "test", time.Second, logger)
	if err := reloader.Reload(ctx); err == nil {
		t.Fatal("expected catalog error")
	}

	// Filter returning nil produces an empty catalog.
	filtered := &tierAFakeSnapshotStore{version: "v5", snapshot: Snapshot{Version: "v5", Targets: targets}}
	reloader = NewCatalogReloader(filtered, manager, "test", time.Second, logger)
	reloader.Metrics = &CatalogMetrics{}
	reloader.Filter = func(*Catalog) *Catalog { return nil }
	if err := reloader.Reload(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestFileAndMemorySnapshotStores(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "snapshot.json")
	file := &FileSnapshotStore{}
	if _, err := file.Load(ctx); !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("empty load = %v", err)
	}
	if _, err := file.Version(ctx); !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("empty version = %v", err)
	}
	if _, err := file.Save(ctx, Snapshot{}, ""); err == nil {
		t.Fatal("empty path save should fail")
	}

	file = &FileSnapshotStore{Path: path}
	targets := managerTestCatalog(t).Targets()
	version, err := file.Save(ctx, Snapshot{Version: "v1", Targets: targets}, "")
	if err != nil || version != "v1" {
		t.Fatalf("save = %q %v", version, err)
	}
	if got, err := file.Version(ctx); err != nil || got != "v1" {
		t.Fatalf("version = %q %v", got, err)
	}
	if snapshot, err := file.Load(ctx); err != nil || len(snapshot.Targets) != 2 {
		t.Fatalf("load = %#v %v", snapshot, err)
	}
	if _, err := file.Save(ctx, Snapshot{Version: "v2", Targets: targets}, "wrong"); err == nil {
		t.Fatal("conflict should fail")
	}
	if _, err := file.Save(ctx, Snapshot{Version: "v2", Targets: targets}, "v1"); err != nil {
		t.Fatal(err)
	}
	// Generated versions are non-empty.
	generated, err := file.Save(ctx, Snapshot{Targets: targets}, "")
	if err != nil || generated == "" {
		t.Fatalf("generated = %q %v", generated, err)
	}

	// Missing parent directory surfaces a write error.
	bad := &FileSnapshotStore{Path: filepath.Join(t.TempDir(), "missing", "snap.json")}
	if _, err := bad.Save(ctx, Snapshot{Targets: targets}, ""); err == nil {
		t.Fatal("missing directory should fail")
	}
	_ = os.Remove(path)

	memory := &MemorySnapshotStore{}
	if _, err := memory.Load(ctx); !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("memory load = %v", err)
	}
	if _, err := memory.Version(ctx); !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("memory version = %v", err)
	}
	if version, err := memory.Save(ctx, Snapshot{Version: "v1", Targets: targets}, ""); err != nil || version != "v1" {
		t.Fatalf("memory save = %q %v", version, err)
	}
	loaded, err := memory.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	loaded.Targets[0].Partitions[0] = "mutated"
	again, _ := memory.Load(ctx)
	if again.Targets[0].Partitions[0] == "mutated" {
		t.Fatal("memory store did not clone")
	}
	if version, err := memory.Version(ctx); err != nil || version != "v1" {
		t.Fatalf("memory version = %q %v", version, err)
	}
	if _, err := memory.Save(ctx, Snapshot{Version: "v2", Targets: targets}, "wrong"); err == nil {
		t.Fatal("memory conflict should fail")
	}
}

func TestMonoFSSnapshotStoreBranches(t *testing.T) {
	ctx := context.Background()
	files := ruler.NewMemoryStore()
	store := NewMonoFSSnapshotStore(files, "", "", "")
	if store.Root != "/doctor/v1/federation" || store.Tenant != "default" || store.ShardTargets != 500 {
		t.Fatalf("defaults = %#v", store)
	}
	if _, err := store.Version(ctx); !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("version = %v", err)
	}
	if _, err := store.Load(ctx); !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("load = %v", err)
	}
	if _, err := store.Save(ctx, Snapshot{}, ""); err == nil {
		t.Fatal("empty snapshot should fail")
	}
	if _, err := store.Save(ctx, Snapshot{Targets: []Target{{ID: "bad"}}}, ""); err == nil {
		t.Fatal("invalid target should fail")
	}

	store.ShardTargets = 1
	targets := managerTestCatalog(t).Targets()
	version, err := store.Save(ctx, Snapshot{Version: "v1", Targets: targets}, "")
	if err != nil || version != "v1" {
		t.Fatalf("save = %q %v", version, err)
	}
	if got, err := store.Version(ctx); err != nil || got != "v1" {
		t.Fatalf("version = %q %v", got, err)
	}
	snapshot, err := store.Load(ctx)
	if err != nil || len(snapshot.Targets) != 2 {
		t.Fatalf("load = %#v %v", snapshot, err)
	}
	if _, err := store.Save(ctx, Snapshot{Version: "v2", Targets: targets}, "wrong"); err == nil {
		t.Fatal("conflict should fail")
	}
	if _, err := store.Save(ctx, Snapshot{Version: "v2", Targets: targets}, "v1"); err != nil {
		t.Fatal(err)
	}

	// Corrupt manifest surfaces a parse error.
	_, _ = files.UpsertPaths(ctx, "", []doctorstore.PathWrite{{LogicalPath: store.manifestPath(), Content: []byte("{")}}, doctorstore.MutationContext{})
	if _, err := store.Version(ctx); err == nil {
		t.Fatal("expected manifest parse error")
	}
	if _, err := store.Load(ctx); err == nil {
		t.Fatal("expected manifest load error")
	}
}
