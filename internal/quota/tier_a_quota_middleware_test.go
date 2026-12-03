package quota

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/store"
	"github.com/radryc/monofs/pkg/authz"
	"github.com/radryc/monofs/pkg/authz/policy"
)

func tierAMiddlewareEngine(t *testing.T, q policy.Quota, partitions map[string]policy.Quota, enforce bool) *Engine {
	t.Helper()
	return fixedEngine(t, testProvider(t, q, partitions, nil, []string{"checkout", "payments"}, enforce), 1)
}

func TestTierAMiddlewarePaths(t *testing.T) {
	engine := tierAMiddlewareEngine(t, policy.Quota{}, nil, true)
	called := 0
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called++ })
	handler := engine.Middleware(next)

	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/other", nil))
	if called != 1 {
		t.Fatalf("non-API path called = %d", called)
	}
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/query?query=up", nil))
	if called != 2 {
		t.Fatalf("limited path called = %d", called)
	}

	var nilEngine *Engine
	nilEngine.Middleware(next).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/query", nil))
	(&Engine{}).Middleware(next).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/query", nil))
	if called != 4 {
		t.Fatalf("nil engine middleware called = %d", called)
	}
}

func TestTierAMiddlewareLimits(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(2 * time.Hour)
	rangePath := "/api/v1/query_range?query=up&partition=checkout&start=" + start.Format(time.RFC3339) + "&end=" + end.Format(time.RFC3339) + "&step=1s"
	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true })

	sampleEngine := tierAMiddlewareEngine(t, policy.Quota{Query: &policy.QueryQuota{MaxSamples: 10}}, nil, true)
	rec := httptest.NewRecorder()
	sampleEngine.Middleware(next).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, rangePath, nil))
	if rec.Code != http.StatusTooManyRequests || called {
		t.Fatalf("samples limit = %d called=%t", rec.Code, called)
	}

	partitionEngine := tierAMiddlewareEngine(t, policy.Quota{Query: &policy.QueryQuota{MaxPartitions: 1}}, nil, true)
	rec = httptest.NewRecorder()
	partitionEngine.Middleware(next).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/query?partition=checkout&guardian_partition=payments", nil))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("partitions limit = %d", rec.Code)
	}

	observeEngine := tierAMiddlewareEngine(t, policy.Quota{Query: &policy.QueryQuota{MaxPartitions: 1, MaxSamples: 10}}, nil, false)
	called = false
	rec = httptest.NewRecorder()
	observeEngine.Middleware(next).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/query?partition=checkout&guardian_partition=payments", nil))
	if rec.Code != http.StatusOK || !called {
		t.Fatalf("observe mode = %d called=%t", rec.Code, called)
	}

	badRange := tierAMiddlewareEngine(t, policy.Quota{Query: &policy.QueryQuota{MaxRange: "not-a-duration"}}, nil, true)
	called = false
	badRange.Middleware(next).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, rangePath, nil))
	if !called {
		t.Fatal("invalid maxRange should not block")
	}
}

func TestTierAMiddlewareAcquireRejection(t *testing.T) {
	engine := tierAMiddlewareEngine(t, policy.Quota{Query: &policy.QueryQuota{RequestsPerSecond: 1}}, nil, true)
	called := 0
	handler := engine.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called++ }))

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/query?partition=checkout", nil))
	if rec.Code != http.StatusOK || called != 1 {
		t.Fatalf("first request = %d called=%d", rec.Code, called)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/query?partition=checkout", nil))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second request = %d", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" || rec.Header().Get("X-Doctor-Quota-Bucket") == "" {
		t.Fatalf("quota headers = %#v", rec.Header())
	}
}

func TestTierAEnforceRequest(t *testing.T) {
	var nilEngine *Engine
	if nilEngine.enforceRequest(authz.Identity{}, nil) {
		t.Fatal("nil engine should not enforce")
	}
	(&Engine{}).enforceRequest(authz.Identity{}, nil)
	if tierAMiddlewareEngine(t, policy.Quota{}, nil, true).enforceRequest(authz.Identity{}, nil) != true {
		t.Fatal("deployment enforce should apply")
	}
	mixed := tierAMiddlewareEngine(t, policy.Quota{}, map[string]policy.Quota{
		"checkout": {Enforcement: "observe"},
		"payments": {Enforcement: "enforce"},
	}, false)
	if !mixed.enforceRequest(authz.Identity{}, []string{"checkout", "payments"}) {
		t.Fatal("partition enforce should apply")
	}
	if mixed.enforceRequest(authz.Identity{}, []string{"checkout"}) {
		t.Fatal("observe partition should not enforce")
	}
	subject := fixedEngine(t, testProvider(t, policy.Quota{}, nil, map[string]policy.Quota{
		"user:alice": {Enforcement: "enforce"},
	}, nil, false), 1)
	if !subject.enforceRequest(authz.Identity{Subject: "alice"}, nil) {
		t.Fatal("subject enforce should apply")
	}
}

func TestTierAPartitionsFromRequestMore(t *testing.T) {
	if PartitionsFromRequest(nil) != nil {
		t.Fatal("nil request should return nil")
	}
	r := httptest.NewRequest(http.MethodGet, `/api/v1/query?guardian_partition=a&guardian.partition=b&q=up{guardian_partition="c"}&serviceName=x.y.z&service_name=a.b.c&service=duplicate`, nil)
	partitions := PartitionsFromRequest(r)
	want := map[string]bool{"a": true, "b": true, "c": true, "x": true}
	if len(partitions) != len(want) {
		t.Fatalf("partitions = %#v", partitions)
	}
	for _, partition := range partitions {
		if !want[partition] {
			t.Fatalf("unexpected partition %q", partition)
		}
	}
	for _, malformed := range []string{"a", "a..b", "a.b.c.d"} {
		if _, _, _, ok := splitCanonical(malformed); ok {
			t.Fatalf("splitCanonical(%q) should reject malformed values", malformed)
		}
	}
	if partition, intent, asset, ok := splitCanonical("checkout.web.api"); !ok || partition != "checkout" || intent != "web" || asset != "api" {
		t.Fatalf("splitCanonical = %q %q %q %t", partition, intent, asset, ok)
	}
	values := url.Values{"partition": {"edge"}, "service": {"checkout.web.api"}}
	if got := QueryPartitionsFromValues(values); len(got) != 2 {
		t.Fatalf("QueryPartitionsFromValues = %#v", got)
	}
}

func TestTierAQueryCostAndClamp(t *testing.T) {
	if QueryCost(nil) != 1 {
		t.Fatal("nil request cost should be 1")
	}
	search := httptest.NewRequest(http.MethodGet, "/api/search?since=2h", nil)
	if got := QueryCost(search); got != 1 {
		t.Fatalf("search cost = %v", got)
	}
	loki := httptest.NewRequest(http.MethodGet, "/loki/api/v1/query_range?since=30m", nil)
	if got := QueryCost(loki); got != 1 {
		t.Fatalf("loki lookback cost = %v", got)
	}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(10000 * time.Second)
	rangeRequest := httptest.NewRequest(http.MethodGet, "/api/v1/query_range?start="+start.Format(time.RFC3339)+"&end="+end.Format(time.RFC3339)+"&step=1s", nil)
	if got := QueryCost(rangeRequest); got != 10 {
		t.Fatalf("range cost = %v", got)
	}
	if clampCost(0) != 1 || clampCost(1001) != 1000 || clampCost(5) != 5 {
		t.Fatal("clampCost failed")
	}
}

func TestTierAQueryWindowAndParsers(t *testing.T) {
	if _, _, ok := QueryWindow(nil); ok {
		t.Fatal("nil request should have no window")
	}
	if _, _, ok := QueryWindow(httptest.NewRequest(http.MethodGet, "/api/v1/query", nil)); ok {
		t.Fatal("instant query should have no window")
	}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	r := httptest.NewRequest(http.MethodGet, "/api/v1/query_range?start="+start.Format(time.RFC3339Nano)+"&end="+end.Format(time.RFC3339Nano)+"&interval=1m", nil)
	window, samples, ok := QueryWindow(r)
	if !ok || window != time.Hour || samples != 60 {
		t.Fatalf("interval window = %v, %v, %t", window, samples, ok)
	}
	r = httptest.NewRequest(http.MethodGet, "/api/v1/query_range?from="+start.Format(time.RFC3339)+"&to="+end.Format(time.RFC3339)+"&step=2.5", nil)
	if _, samples, ok := QueryWindow(r); !ok || samples != 1440 {
		t.Fatalf("float step samples = %v, %t", samples, ok)
	}
	r = httptest.NewRequest(http.MethodGet, "/api/v1/query_range?since=1h", nil)
	if window, samples, ok := QueryWindow(r); !ok || window != time.Hour || samples != 240 {
		t.Fatalf("since window = %v, %v, %t", window, samples, ok)
	}
	r = httptest.NewRequest(http.MethodGet, "/api/v1/query_range?start="+start.Format(time.RFC3339)+"&end="+start.Format(time.RFC3339)+"&since=1h", nil)
	if _, _, ok := QueryWindow(r); !ok {
		t.Fatal("zero window should fall back to since")
	}
	r = httptest.NewRequest(http.MethodGet, "/api/v1/query_range?start="+start.Format(time.RFC3339)+"&end="+end.Format(time.RFC3339)+"&step=bad", nil)
	if _, samples, ok := QueryWindow(r); !ok || samples != 240 {
		t.Fatalf("default step samples = %v, %t", samples, ok)
	}

	nanos := start.UnixNano()
	micros := start.UnixNano() / 1000
	millis := start.UnixNano() / 1e6
	for _, raw := range []string{
		start.Format(time.RFC3339),
		start.Format(time.RFC3339Nano),
		// seconds
		"1767225600",
		// milliseconds
		"1767225600000",
		// microseconds
		"1767225600000000",
		// nanoseconds
		"1767225600000000000",
		"1767225600.5",
	} {
		if _, ok := parseTimeParam(raw); !ok {
			t.Fatalf("parseTimeParam(%q) failed", raw)
		}
	}
	_ = nanos
	_ = micros
	_ = millis
	for _, raw := range []string{"", "not-a-time"} {
		if _, ok := parseTimeParam(raw); ok {
			t.Fatalf("parseTimeParam(%q) should fail", raw)
		}
	}
	for raw, want := range map[string]time.Duration{"1m": time.Minute, "2.5": 2500 * time.Millisecond} {
		if got, ok := parseStepParam(raw); !ok || got != want {
			t.Fatalf("parseStepParam(%q) = %v, %t", raw, got, ok)
		}
	}
	for _, raw := range []string{"", "bad"} {
		if _, ok := parseStepParam(raw); ok {
			t.Fatalf("parseStepParam(%q) should fail", raw)
		}
	}
	if got, ok := parseLookback("2h"); !ok || got != 2*time.Hour {
		t.Fatalf("parseLookback = %v, %t", got, ok)
	}
	if _, ok := parseLookback("bad"); ok {
		t.Fatal("parseLookback should reject invalid values")
	}
	if _, ok := parseLookback(""); ok {
		t.Fatal("parseLookback should reject empty values")
	}
	if firstPartition(nil) != "" || firstPartition([]string{"a"}) != "a" {
		t.Fatal("firstPartition failed")
	}
}

func TestTierAWriteLimitError(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteLimitError(rec, &LimitError{Key: "partition:x", Resource: "query.requests", Limit: 1, RetryAfter: 2 * time.Second})
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("X-RateLimit-Remaining") != "0" {
		t.Fatalf("WriteLimitError = %d %#v", rec.Code, rec.Header())
	}
	rec = httptest.NewRecorder()
	writeQuotaRejection(rec, &LimitError{Key: "partition:x", Resource: "query.requests", Limit: 1}, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("observe rejection = %d", rec.Code)
	}
}

type tierAStateBackend struct {
	entries  map[stateKey]int64
	loadErr  error
	addErr   error
	flushErr error
	closeErr error
	closed   bool
}

func (s *tierAStateBackend) load(context.Context) error { return s.loadErr }
func (s *tierAStateBackend) snapshot() map[stateKey]int64 {
	out := map[stateKey]int64{}
	for key, value := range s.entries {
		out[key] = value
	}
	return out
}
func (s *tierAStateBackend) add(_ context.Context, key stateKey, delta int64) error {
	if s.addErr != nil {
		return s.addErr
	}
	if s.entries == nil {
		s.entries = map[stateKey]int64{}
	}
	s.entries[key] += delta
	return nil
}
func (s *tierAStateBackend) flush(context.Context) error { return s.flushErr }
func (s *tierAStateBackend) close(context.Context) error {
	s.closed = true
	return s.closeErr
}
func (s *tierAStateBackend) describe() string { return "fake" }

func TestTierAStorageTrackerSurface(t *testing.T) {
	ctx := context.Background()
	var nilTracker *StorageTracker
	nilTracker.SetLogger(nil)
	if nilTracker.Mode() != "none" || nilTracker.Used(StorageKey{}, policy.StorageQuota{}) != 0 {
		t.Fatal("nil tracker accessors")
	}
	if nilTracker.Partitions() != nil || nilTracker.Flush(ctx) != nil || nilTracker.Close(ctx) != nil {
		t.Fatal("nil tracker methods")
	}
	nilTracker.Run(ctx, time.Second)
	if err := nilTracker.Check(ctx, "tenant", "partition", 1, policy.StorageQuota{MaxBytes: 1}); err != nil {
		t.Fatalf("nil tracker Check = %v", err)
	}

	if _, err := NewStorageTrackerWithState(ctx, nil); err == nil {
		t.Fatal("nil state should fail")
	}
	if _, err := NewFileStorageTracker(ctx, "", "replica"); err == nil {
		t.Fatal("empty state dir should fail")
	}

	tracker := NewStorageTracker()
	if tracker.Mode() != "memory" {
		t.Fatalf("Mode = %q", tracker.Mode())
	}
	tracker.SetLogger(log.New(&strings.Builder{}, "", 0))
	if err := tracker.Check(ctx, "tenant", "", 0, policy.StorageQuota{MaxBytes: 10}); err != nil {
		t.Fatalf("zero bytes Check = %v", err)
	}
	if err := tracker.Check(ctx, "tenant", "", 5, policy.StorageQuota{}); err != nil {
		t.Fatalf("zero quota Check = %v", err)
	}
	if used := tracker.Used(StorageKey{Tenant: "missing", Partition: "x"}, policy.StorageQuota{MaxBytes: 10}); used != 0 {
		t.Fatalf("Used = %d", used)
	}
	if err := tracker.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tracker.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tracker.Close(ctx); err != nil {
		t.Fatalf("second Close = %v", err)
	}

	loadFailure := &tierAStateBackend{loadErr: errors.New("load failed")}
	if _, err := NewStorageTrackerWithState(ctx, loadFailure); err == nil {
		t.Fatal("load error should fail")
	}

	flushFailure := &tierAStateBackend{flushErr: errors.New("flush failed")}
	flushTracker, err := NewStorageTrackerWithState(ctx, flushFailure)
	if err != nil {
		t.Fatal(err)
	}
	if err := flushTracker.Flush(ctx); err == nil {
		t.Fatal("Flush should surface backend errors")
	}
	if err := flushTracker.Close(ctx); err == nil {
		t.Fatal("Close should surface flush errors")
	}
	if !flushFailure.closed {
		t.Fatal("Close should close the backend after a flush failure")
	}

	logBuffer := &strings.Builder{}
	runCtx, cancel := context.WithCancel(context.Background())
	runTracker, err := NewStorageTrackerWithState(context.Background(), &tierAStateBackend{flushErr: errors.New("flush failed")})
	if err != nil {
		t.Fatal(err)
	}
	runTracker.SetLogger(log.New(logBuffer, "", 0))
	cancel()
	runTracker.Run(runCtx, 0)
	if !strings.Contains(logBuffer.String(), "flush storage state") {
		t.Fatalf("Run log = %q", logBuffer.String())
	}
}

func TestTierAStateHelpers(t *testing.T) {
	ctx := context.Background()
	memory := newMemoryState()
	if err := memory.load(ctx); err != nil {
		t.Fatal(err)
	}
	key := stateKey{Tenant: "tenant", Partition: "edge", Day: "2026-01-01"}
	if err := memory.add(ctx, key, 5); err != nil {
		t.Fatal(err)
	}
	if got := memory.snapshot()[key]; got != 5 {
		t.Fatalf("snapshot = %d", got)
	}
	if err := memory.flush(ctx); err != nil || memory.close(ctx) != nil {
		t.Fatal("memory flush/close")
	}
	if memory.describe() != "memory" {
		t.Fatalf("describe = %q", memory.describe())
	}

	if normalizeStoragePart("  ") != UnknownPartition || normalizeStoragePart(" edge ") != "edge" {
		t.Fatal("normalizeStoragePart failed")
	}
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	if dayOf(now) != "2026-01-01" {
		t.Fatalf("dayOf = %q", dayOf(now))
	}
	entries := map[stateKey]int64{
		{Tenant: "t", Partition: "p", Day: "2025-12-31"}:     10,
		{Tenant: "t", Partition: "p", Day: "2026-01-01"}:     20,
		{Tenant: "t", Partition: "p", Day: "bad"}:            30,
		{Tenant: "other", Partition: "p", Day: "2026-01-01"}: 40,
	}
	if total := totalFor(entries, "t", "p", now, 48*time.Hour); total != 30 {
		t.Fatalf("totalFor = %d", total)
	}
	keys := partitionKeys(entries)
	if len(keys) != 2 || keys[0].Tenant != "other" || keys[1].Tenant != "t" {
		t.Fatalf("partitionKeys = %#v", keys)
	}
	if got := storageRetention(policy.StorageQuota{}); got != 30*24*time.Hour {
		t.Fatalf("default retention = %v", got)
	}
	if got := storageRetention(policy.StorageQuota{RetentionTraces: "720h", RetentionLogs: "bad"}); got != 30*24*time.Hour {
		t.Fatalf("retention = %v", got)
	}
	if got := storageRetention(policy.StorageQuota{RetentionMetrics: "10000h"}); got != 400*24*time.Hour {
		t.Fatalf("capped retention = %v", got)
	}

	if _, err := newLocalState("", "replica"); err == nil {
		t.Fatal("empty local state dir should fail")
	}
	if safeStateName("") != "replica" || safeStateName("a b/c") != "a_b_c" {
		t.Fatalf("safeStateName = %q", safeStateName("a b/c"))
	}

	dir := t.TempDir()
	state, err := newLocalState(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if state.describe() != "file:"+dir {
		t.Fatalf("describe = %q", state.describe())
	}
	if err := state.flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := state.close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := state.flush(ctx); err != nil {
		t.Fatalf("flush after close = %v", err)
	}
	if err := state.close(ctx); err != nil {
		t.Fatalf("second close = %v", err)
	}

	corruptDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(corruptDir, "snapshot.json"), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := newLocalState(corruptDir, "replica"); err == nil {
		t.Fatal("corrupt snapshot should fail")
	}
}

func TestTierAFileStorageTrackerSurface(t *testing.T) {
	ctx := context.Background()
	q := storageQuota(1000, "720h")
	tracker, err := NewFileStorageTracker(ctx, t.TempDir(), "replica-a")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tracker.Mode(), "file:") {
		t.Fatalf("Mode = %q", tracker.Mode())
	}
	if err := tracker.Check(ctx, "tenant", "edge", 10, q); err != nil {
		t.Fatal(err)
	}
	if err := tracker.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tracker.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestTierASharedStateExtras(t *testing.T) {
	ctx := context.Background()
	state := newSharedState(newMemoryCASStore(), "", "replica", 0, "")
	if state.root != "/doctor/v1/quota/state" || state.reserve != 1<<20 {
		t.Fatalf("defaults = root %q reserve %d", state.root, state.reserve)
	}
	if !strings.HasPrefix(state.describe(), "shared:") {
		t.Fatalf("describe = %q", state.describe())
	}
	var nilState *sharedState
	if err := nilState.load(ctx); err == nil {
		t.Fatal("nil shared state load should fail")
	}
	if err := state.add(ctx, stateKey{Tenant: "t", Partition: "p", Day: "d"}, 0); err != nil {
		t.Fatalf("zero add = %v", err)
	}

	state.mu.Lock()
	state.reserved[stateKey{Tenant: "t", Partition: "p", Day: "d"}] = 10
	state.mu.Unlock()
	key := stateKey{Tenant: "t", Partition: "p", Day: "d"}
	if err := state.add(ctx, key, 5); err != nil {
		t.Fatal(err)
	}
	if state.reserved[key] != 5 {
		t.Fatalf("reserved = %d", state.reserved[key])
	}
	if err := state.add(ctx, key, 50); err != nil {
		t.Fatal(err)
	}
	if total := state.snapshot()[key]; total < 1<<20 {
		t.Fatalf("snapshot = %#v", state.snapshot())
	}

	if total, err := state.adjust(ctx, stateKey{Tenant: "t", Partition: "neg", Day: "d"}, -100); err != nil || total != 0 {
		t.Fatalf("negative adjust = %d, %v", total, err)
	}

	store := newMemoryCASStore()
	conflicting := newSharedState(store, "/state", "replica", 1, "closed")
	store.conflicts = 100
	if err := conflicting.add(ctx, stateKey{Tenant: "t", Partition: "p", Day: "d"}, 10); err == nil {
		t.Fatal("exhausted CAS retries should fail")
	}

	closer := &tierACloser{err: errors.New("close failed")}
	closing := newSharedState(newMemoryCASStore(), "/state", "replica", 10, "closed")
	closing.closer = closer
	if err := closing.close(ctx); err == nil {
		t.Fatal("close should surface closer errors")
	}

	loaded := newSharedState(newMemoryCASStore(), "/state", "replica", 10, "closed")
	if err := loaded.load(ctx); err != nil {
		t.Fatal(err)
	}
	// Non-JSON entries and incomplete documents are skipped.
	loadedStore := newMemoryCASStore()
	loadedStore.files["/state/t/p/notes.txt"] = memoryFile{content: []byte("ignored"), version: "v1"}
	loadedStore.files["/state/t/p/incomplete.json"] = memoryFile{content: []byte(`{"tenant":"t"}`), version: "v1"}
	skip := newSharedState(loadedStore, "/state", "replica", 10, "closed")
	if err := skip.load(ctx); err != nil {
		t.Fatal(err)
	}
	if len(skip.snapshot()) != 0 {
		t.Fatalf("skipped docs produced totals: %#v", skip.snapshot())
	}

	deep := newSharedState(&tierADeepCAS{}, "/state", "replica", 10, "closed")
	if err := deep.load(ctx); err != nil {
		t.Fatalf("deep walk = %v", err)
	}
}

type tierACloser struct {
	err error
}

func (c *tierACloser) Close() error { return c.err }

type tierADeepCAS struct{}

func (tierADeepCAS) ReadVersion(context.Context, string) ([]byte, string, error) {
	return nil, "", os.ErrNotExist
}
func (tierADeepCAS) WriteCAS(context.Context, string, []byte, string) error { return nil }
func (tierADeepCAS) ListDir(context.Context, string) ([]store.DirEntry, error) {
	return []store.DirEntry{{Name: "a", IsDir: true}}, nil
}

type tierAErrCAS struct {
	readErr  error
	writeErr error
	content  []byte
}

func (s tierAErrCAS) ReadVersion(context.Context, string) ([]byte, string, error) {
	if s.readErr != nil {
		return nil, "", s.readErr
	}
	return s.content, "v1", nil
}
func (s tierAErrCAS) WriteCAS(context.Context, string, []byte, string) error { return s.writeErr }
func (s tierAErrCAS) ListDir(context.Context, string) ([]store.DirEntry, error) {
	return nil, nil
}

func TestTierASharedStateErrors(t *testing.T) {
	ctx := context.Background()
	if _, err := newSharedState(tierAErrCAS{readErr: errors.New("read failed")}, "/state", "r", 10, "closed").adjust(ctx, stateKey{Tenant: "t", Partition: "p", Day: "d"}, 1); err == nil {
		t.Fatal("read error should fail adjust")
	}
	if _, err := newSharedState(tierAErrCAS{content: []byte("not json")}, "/state", "r", 10, "closed").adjust(ctx, stateKey{Tenant: "t", Partition: "p", Day: "d"}, 1); err == nil {
		t.Fatal("parse error should fail adjust")
	}
	if _, err := newSharedState(tierAErrCAS{writeErr: errors.New("write failed")}, "/state", "r", 10, "closed").adjust(ctx, stateKey{Tenant: "t", Partition: "p", Day: "d"}, 1); err == nil {
		t.Fatal("write error should fail adjust")
	}
}

func TestTierAMonoFSStorageTrackerErrors(t *testing.T) {
	ctx := context.Background()
	if _, err := NewMonoFSStorageTracker(ctx, "", "", "", "", 0, ""); err == nil {
		t.Fatal("missing router should fail")
	}
	if _, err := NewMonoFSStorageTracker(ctx, "127.0.0.1:1", "", "", "", 0, ""); err == nil {
		t.Fatal("missing token should fail")
	}
}

func TestTierAEngineStoragePlaceholders(t *testing.T) {
	// Ensure the exported authz.Identity type stays referenced for the
	// middleware helpers above.
	_ = authz.Identity{}
}
