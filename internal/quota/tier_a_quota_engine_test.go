package quota

import (
	"context"
	"errors"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/segment"
	"github.com/radryc/monofs/pkg/authz"
	"github.com/radryc/monofs/pkg/authz/policy"
)

func TestTierAProviderDefaults(t *testing.T) {
	def := Defaults()
	if def.Ingest == nil || def.Ingest.Traces == nil || def.Ingest.Logs == nil || def.Ingest.Metrics == nil {
		t.Fatalf("Defaults ingest = %#v", def.Ingest)
	}
	if def.Ingest.Traces.BytesPerSecond != 10<<20 || def.Ingest.Traces.RecordsPerSecond != 20000 {
		t.Fatalf("Defaults traces = %#v", def.Ingest.Traces)
	}
	if def.Query == nil || def.Query.RequestsPerSecond != 50 || def.Query.MaxPartitions != 8 {
		t.Fatalf("Defaults query = %#v", def.Query)
	}
	if def.Rules == nil || def.Storage == nil || def.Storage.MaxBytes != 500<<30 {
		t.Fatalf("Defaults rules/storage = %#v %#v", def.Rules, def.Storage)
	}
}

func TestTierAProviderWithoutPolicy(t *testing.T) {
	p := NewProvider(ProviderOptions{Defaults: Defaults(), Enforce: true})
	if p.Ready() {
		t.Fatal("provider without a loader should not be ready")
	}
	if p.Policy() != nil {
		t.Fatal("provider without a loader should have no policy")
	}
	if got := p.Defaults(); got.Ingest == nil || got.Ingest.Traces.BytesPerSecond != 10<<20 {
		t.Fatalf("Defaults = %#v", got)
	}
	if got := p.EffectiveDefaults(); got.Query == nil {
		t.Fatalf("EffectiveDefaults = %#v", got)
	}
	if got := p.PartitionQuota("x"); got.Storage == nil {
		t.Fatalf("PartitionQuota = %#v", got)
	}
	if p.SubjectQuotas(authz.Identity{Subject: "alice"}) != nil {
		t.Fatal("SubjectQuotas without policy should be nil")
	}
	if p.KnownPartitions() != nil {
		t.Fatal("KnownPartitions without policy should be nil")
	}
	if !p.IsKnownPartition("anything") {
		t.Fatal("empty catalog should allow any partition")
	}
	if !p.Enforce("x") {
		t.Fatal("provider Enforce should fall back to the deployment default")
	}
	if got := p.QueryQuota("x"); got.RequestsPerSecond != 50 {
		t.Fatalf("QueryQuota = %#v", got)
	}
	if got := p.IngestQuota("x"); got.Traces == nil {
		t.Fatalf("IngestQuota = %#v", got)
	}
	if got := p.RulesQuota("x"); got.MaxRules != 500 {
		t.Fatalf("RulesQuota = %#v", got)
	}
	if got := p.StorageQuota("x"); got.MaxBytes != 500<<30 {
		t.Fatalf("StorageQuota = %#v", got)
	}
	if p.Blocked("x") {
		t.Fatal("partition should not be blocked")
	}
	limits := p.QueryLimits(authz.Identity{}, []string{"x"})
	if limits.RequestsPerSecond != 50 || limits.MaxPartitions != 8 {
		t.Fatalf("QueryLimits = %#v", limits)
	}
	p.Run(context.Background())
}

func TestTierAProviderPolicyBranches(t *testing.T) {
	yes := true
	provider := testProvider(t, policy.Quota{
		Query:   &policy.QueryQuota{RequestsPerSecond: 10, BudgetPerSecond: 100, MaxConcurrent: 5, MaxRange: "2h", MaxPartitions: 2},
		Storage: &policy.StorageQuota{MaxBytes: 1000},
		Rules:   &policy.RulesQuota{MaxRules: 10},
	}, map[string]policy.Quota{
		"checkout": {Enforcement: "observe", Query: &policy.QueryQuota{RequestsPerSecond: 3}},
		"edge":     {Enforcement: "enforce"},
	}, map[string]policy.Quota{
		"user:alice": {Query: &policy.QueryQuota{RequestsPerSecond: 1, BudgetPerSecond: 20, MaxConcurrent: 2, MaxRange: "1h"}},
	}, []string{"checkout", "edge"}, true)
	_ = yes

	if !provider.Ready() {
		t.Fatal("provider with a policy should be ready")
	}
	if provider.Policy() == nil {
		t.Fatal("Policy should be non-nil")
	}
	if got := provider.EffectiveDefaults(); got.Query == nil || got.Query.RequestsPerSecond != 10 {
		t.Fatalf("EffectiveDefaults = %#v", got)
	}
	if !provider.Enforce("") {
		t.Fatal("deployment default should enforce")
	}
	if provider.Enforce("checkout") {
		t.Fatal("partition observe override should win")
	}
	if !provider.Enforce("edge") {
		t.Fatal("partition enforce override should win")
	}
	if !provider.IsKnownPartition("checkout") || provider.IsKnownPartition("ghost") {
		t.Fatal("known partition evaluation failed")
	}
	if provider.IsKnownPartition("") || provider.IsKnownPartition(UnknownPartition) {
		t.Fatal("empty and unknown partitions should not be known")
	}
	if got := provider.KnownPartitions(); len(got) != 2 {
		t.Fatalf("KnownPartitions = %#v", got)
	}
	quotas := provider.SubjectQuotas(authz.Identity{Subject: "alice"})
	if len(quotas) != 1 {
		t.Fatalf("SubjectQuotas = %#v", quotas)
	}
	if got := provider.QueryQuota("checkout"); got.RequestsPerSecond != 3 {
		t.Fatalf("QueryQuota(checkout) = %#v", got)
	}
	if got := provider.StorageQuota("other"); got.MaxBytes != 1000 {
		t.Fatalf("StorageQuota = %#v", got)
	}
	if got := provider.RulesQuota("other"); got.MaxRules != 10 {
		t.Fatalf("RulesQuota = %#v", got)
	}
	limits := provider.QueryLimits(authz.Identity{Subject: "alice"}, []string{"checkout", "edge"})
	if limits.RequestsPerSecond != 1 || limits.BudgetPerSecond != 20 || limits.MaxConcurrent != 2 || limits.MaxRange != "1h" {
		t.Fatalf("QueryLimits = %#v", limits)
	}
}

func TestTierAProviderPolicyURL(t *testing.T) {
	provider := NewProvider(ProviderOptions{PolicyURL: "http://127.0.0.1:1/policy", Interval: time.Millisecond})
	if provider.Ready() {
		t.Fatal("loader should not be ready before the first fetch")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	provider.Run(ctx)
}

func TestTierANilProvider(t *testing.T) {
	var p *Provider
	if p.Ready() {
		t.Fatal("nil provider ready")
	}
	if p.Policy() != nil || p.SubjectQuotas(authz.Identity{}) != nil || p.KnownPartitions() != nil {
		t.Fatal("nil provider lookups should be empty")
	}
	if !p.IsKnownPartition("x") {
		t.Fatal("nil provider should allow unknown partitions")
	}
	if p.Enforce("x") || p.Blocked("x") {
		t.Fatal("nil provider should not enforce or block")
	}
	if got := p.Defaults(); got.Ingest != nil {
		t.Fatalf("nil Defaults = %#v", got)
	}
	if got := p.EffectiveDefaults(); got.Ingest != nil {
		t.Fatalf("nil EffectiveDefaults = %#v", got)
	}
	if got := p.PartitionQuota("x"); got.Storage != nil {
		t.Fatalf("nil PartitionQuota = %#v", got)
	}
	if got := p.QueryQuota("x"); got.RequestsPerSecond != 0 {
		t.Fatalf("nil QueryQuota = %#v", got)
	}
	if got := p.IngestQuota("x"); got.Traces != nil {
		t.Fatalf("nil IngestQuota = %#v", got)
	}
	if got := p.RulesQuota("x"); got.MaxRules != 0 {
		t.Fatalf("nil RulesQuota = %#v", got)
	}
	if got := p.StorageQuota("x"); got.MaxBytes != 0 {
		t.Fatalf("nil StorageQuota = %#v", got)
	}
	p.Run(context.Background())
}

func TestTierAMinHelpers(t *testing.T) {
	if minPositiveFloat(0, 0) != 0 || minPositiveFloat(0, 2) != 2 || minPositiveFloat(3, 2) != 2 || minPositiveFloat(3, 0) != 3 || minPositiveFloat(3, 5) != 3 {
		t.Fatal("minPositiveFloat failed")
	}
	if minPositiveInt(0, 0) != 0 || minPositiveInt(0, 2) != 2 || minPositiveInt(3, 2) != 2 || minPositiveInt(3, 0) != 3 || minPositiveInt(3, 5) != 3 {
		t.Fatal("minPositiveInt failed")
	}
	if minPositiveInt64(0, 0) != 0 || minPositiveInt64(0, 2) != 2 || minPositiveInt64(3, 2) != 2 || minPositiveInt64(3, 0) != 3 || minPositiveInt64(3, 5) != 3 {
		t.Fatal("minPositiveInt64 failed")
	}
	if minDurationString("", "") != "" || minDurationString("", "1h") != "1h" || minDurationString("1h", "") != "1h" {
		t.Fatal("minDurationString empty cases failed")
	}
	if minDurationString("1h", "bad") != "1h" || minDurationString("1h", "2h") != "1h" || minDurationString("2h", "1h") != "1h" || minDurationString("bad", "1h") != "1h" {
		t.Fatal("minDurationString comparisons failed")
	}
}

func TestTierARequestBytesContext(t *testing.T) {
	ctx := context.Background()
	if got := RequestBytes(ctx); got != 0 {
		t.Fatalf("RequestBytes = %d", got)
	}
	if got := WithRequestBytes(ctx, 0); got != ctx {
		t.Fatal("zero size should return the original context")
	}
	ctx = WithRequestBytes(ctx, 42)
	if got := RequestBytes(ctx); got != 42 {
		t.Fatalf("RequestBytes = %d", got)
	}
	var nilCtx context.Context
	if got := RequestBytes(nilCtx); got != 0 {
		t.Fatalf("RequestBytes(nil) = %d", got)
	}
}

func TestTierALimitErrorAndStat(t *testing.T) {
	var nilErr *LimitError
	if nilErr.Error() != ErrQuotaExceeded.Error() {
		t.Fatalf("nil LimitError = %q", nilErr.Error())
	}
	observed := &LimitError{Key: "partition:x", Resource: "traces.bytes", Limit: 10, Observed: true}
	if !strings.Contains(observed.Error(), "observed") {
		t.Fatalf("observed error = %q", observed.Error())
	}
	if !errors.Is(observed, ErrQuotaExceeded) {
		t.Fatal("LimitError should match ErrQuotaExceeded")
	}
	enforced := &LimitError{Key: "partition:x", Resource: "traces.bytes", Limit: 10}
	if !strings.Contains(enforced.Error(), "exceeded") {
		t.Fatalf("enforced error = %q", enforced.Error())
	}
	st := stat{scope: "partition", resource: "traces.bytes", accepted: 2, rejected: 3}
	usage := st.clone("key")
	if usage.Key != "key" || usage.Scope != "partition" || usage.Resource != "traces.bytes" || usage.Accepted != 2 || usage.Rejected != 3 {
		t.Fatalf("clone = %+v", usage)
	}
}

func TestTierABucket(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	bucket := newBucket(10, 5, now)
	if bucket.burst != 10 {
		t.Fatalf("burst = %v", bucket.burst)
	}
	ok, remaining, wait := bucket.take(now, 3)
	if !ok || remaining != 7 || wait != 0 {
		t.Fatalf("take = %t, %v, %v", ok, remaining, wait)
	}
	bucket.refund(now, 2)
	if _, remaining = bucket.state(now); remaining != 9 {
		t.Fatalf("remaining after refund = %v", remaining)
	}
	if bucket.idle(now) {
		t.Fatal("fresh bucket should not be idle")
	}
	if !bucket.idle(now.Add(31 * time.Minute)) {
		t.Fatal("old bucket should be idle")
	}

	// Refill then lower the rate; tokens are clamped to the new burst.
	advance := now.Add(2 * time.Second)
	if _, remaining = bucket.state(advance); remaining != 10 {
		t.Fatalf("refilled remaining = %v", remaining)
	}
	bucket.configure(1, 1, advance)
	if _, remaining = bucket.state(advance); remaining != 1 {
		t.Fatalf("clamped remaining = %v", remaining)
	}

	// cost greater than the burst is always rejected.
	small := newBucket(1, 1, now)
	if ok, _, wait := small.take(now, 5); ok || wait <= 0 {
		t.Fatalf("oversized take = %t, %v", ok, wait)
	}
	if ok, _, _ := small.take(now, 0); !ok {
		t.Fatal("zero cost should pass")
	}
	if ok, _, _ := small.take(now, 1); !ok {
		t.Fatal("first token should pass")
	}
	if ok, _, wait := small.take(now, 1); ok || wait <= 0 {
		t.Fatalf("exhausted take = %t, %v", ok, wait)
	}

	unlimited := newBucket(0, 0, now)
	if ok, _, _ := unlimited.take(now, 1000); !ok {
		t.Fatal("unlimited bucket should always pass")
	}
	unlimited.refund(now, 10)
	if _, remaining = unlimited.state(now); remaining < 0 {
		t.Fatalf("unlimited remaining = %v", remaining)
	}
	unlimited.refund(now, 0)
	unlimited.refund(now, -1)

	fractional := newBucket(0.5, 0, now)
	if fractional.burst < 1 {
		t.Fatalf("fractional burst = %v", fractional.burst)
	}
}

func TestTierAInflight(t *testing.T) {
	limiter := &inflight{}
	if !limiter.acquire(0) || !limiter.acquire(0) {
		t.Fatal("unlimited acquire should pass")
	}
	if current, limit := limiter.state(); current != 2 || limit != 0 {
		t.Fatalf("state = %d, %d", current, limit)
	}
	limiter.release()
	limiter.release()
	if current, _ := limiter.state(); current != 0 {
		t.Fatalf("current = %d", current)
	}
	now := time.Now().UTC()
	limiter.mu.Lock()
	limiter.lastSeen = now.Add(-time.Hour)
	limiter.mu.Unlock()
	if !limiter.idle(now) {
		t.Fatal("idle limiter should report idle")
	}
	if !limiter.acquire(1) {
		t.Fatal("acquire within limit should pass")
	}
	if limiter.idle(now) {
		t.Fatal("limiter with inflight requests should not be idle")
	}
	if limiter.acquire(1) {
		t.Fatal("acquire over limit should fail")
	}
	limiter.release()
	limiter.release()
	limiter.release()
}

func TestTierAEngineBasics(t *testing.T) {
	engine := NewEngine(nil, 0, nil)
	if engine.replicas != 1 {
		t.Fatalf("replicas = %v", engine.replicas)
	}
	if engine.Provider() != nil {
		t.Fatal("Provider should be nil")
	}
	engine.SetStorageTracker(nil)
	var nilEngine *Engine
	nilEngine.SetStorageTracker(nil)
	if nilEngine.Provider() != nil || nilEngine.Snapshot("") != nil {
		t.Fatal("nil engine accessors should be empty")
	}
	if err := nilEngine.CheckIngest(context.Background(), IngestBatch{Signal: "traces", Records: map[string]int64{"x": 1}}); err != nil {
		t.Fatalf("nil engine CheckIngest = %v", err)
	}
	release, err := nilEngine.AcquireQuery(context.Background(), QueryRequest{})
	if err != nil {
		t.Fatalf("nil engine AcquireQuery = %v", err)
	}
	release()

	provider := testProvider(t, policy.Quota{}, nil, nil, nil, false)
	real := fixedEngine(t, provider, 1)
	if real.Provider() != provider {
		t.Fatal("Provider mismatch")
	}
	real.SetStorageTracker(NewStorageTracker())
}

func TestTierAEngineCheckIngestFilters(t *testing.T) {
	ctx := context.Background()
	engine := fixedEngine(t, testProvider(t, policy.Quota{}, nil, nil, nil, true), 1)
	for _, batch := range []IngestBatch{
		{Signal: "", Records: map[string]int64{"x": 1}},
		{Signal: "traces", Records: nil},
		{Signal: "traces", Records: map[string]int64{"x": 0}},
		{Signal: "events", Records: map[string]int64{"x": 1}},
	} {
		if err := engine.CheckIngest(ctx, batch); err != nil {
			t.Fatalf("CheckIngest(%+v) = %v", batch, err)
		}
	}
	var nilEngine *Engine
	if err := nilEngine.CheckIngest(ctx, IngestBatch{Signal: "traces", Records: map[string]int64{"x": 1}}); err != nil {
		t.Fatal(err)
	}
}

func TestTierAEngineObserveBranches(t *testing.T) {
	ctx := context.Background()

	// Observe mode logs cardinality breaches but admits the batch.
	seriesProvider := testProvider(t, policy.Quota{
		Ingest: &policy.IngestQuota{Metrics: &policy.MetricsIngestQuota{MaxActiveSeries: 1}},
	}, nil, nil, []string{"checkout"}, false)
	seriesEngine := fixedEngine(t, seriesProvider, 1)
	batch := func(label string) IngestBatch {
		return IngestBatch{
			Signal: "metrics", Bytes: 10, Tenant: "default",
			Records: map[string]int64{"checkout": 1},
			Metrics: []segment.MetricPointRecord{{
				Partition: "checkout", MetricName: "requests_total",
				Attributes: map[string]string{"route": label},
			}},
		}
	}
	if err := seriesEngine.CheckIngest(ctx, batch("a")); err != nil {
		t.Fatal(err)
	}
	if err := seriesEngine.CheckIngest(ctx, batch("b")); err != nil {
		t.Fatalf("observe cardinality breach should be admitted: %v", err)
	}

	// Observe mode on an unknown partition rewrites it to UnknownPartition.
	unknownProvider := testProvider(t, policy.Quota{
		Ingest: &policy.IngestQuota{Traces: &policy.SignalIngestQuota{BytesPerSecond: 1000}},
	}, nil, nil, []string{"checkout"}, false)
	unknownEngine := fixedEngine(t, unknownProvider, 1)
	if err := unknownEngine.CheckIngest(ctx, IngestBatch{Signal: "traces", Bytes: 10, Records: map[string]int64{"ghost": 1}}); err != nil {
		t.Fatalf("observe unknown partition = %v", err)
	}

	// Observe mode on the storage window logs but admits.
	storageProvider := testProvider(t, policy.Quota{Storage: &policy.StorageQuota{MaxBytes: 10}}, nil, nil, []string{"checkout"}, false)
	storageEngine := fixedEngine(t, storageProvider, 1)
	if err := storageEngine.CheckIngest(ctx, IngestBatch{Signal: "traces", Bytes: 100, Records: map[string]int64{"checkout": 1}}); err != nil {
		t.Fatalf("observe storage = %v", err)
	}

	// Observe mode on an over-batch-size partition logs but admits.
	batchProvider := testProvider(t, policy.Quota{
		Ingest: &policy.IngestQuota{Traces: &policy.SignalIngestQuota{MaxBatchBytes: 1}},
	}, nil, nil, []string{"checkout"}, false)
	batchEngine := fixedEngine(t, batchProvider, 1)
	if err := batchEngine.CheckIngest(ctx, IngestBatch{Signal: "traces", Bytes: 100, Records: map[string]int64{"checkout": 1}}); err != nil {
		t.Fatalf("observe batch limit = %v", err)
	}
}

func TestTierAEngineMetricsPartitionRewrite(t *testing.T) {
	ctx := context.Background()
	provider := testProvider(t, policy.Quota{
		Ingest: &policy.IngestQuota{Metrics: &policy.MetricsIngestQuota{MaxActiveSeries: 10}},
	}, nil, nil, []string{"checkout"}, false)
	engine := fixedEngine(t, provider, 1)
	records := []segment.MetricPointRecord{
		{Partition: "ghost", MetricName: "m", Attributes: map[string]string{"a": "1"}},
		{Partition: "", MetricName: "m", Attributes: map[string]string{"a": "2"}},
	}
	if err := engine.CheckIngest(ctx, IngestBatch{
		Signal:  "metrics",
		Bytes:   10,
		Records: map[string]int64{"ghost": 2},
		Metrics: records,
	}); err != nil {
		t.Fatalf("metrics rewrite = %v", err)
	}
}

func TestTierAEngineQueryBlocked(t *testing.T) {
	ctx := context.Background()

	global := fixedEngine(t, testProvider(t, policy.Quota{Blocked: true}, nil, nil, nil, true), 1)
	if _, err := global.AcquireQuery(ctx, QueryRequest{}); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("global blocked = %v", err)
	}

	partition := fixedEngine(t, testProvider(t, policy.Quota{}, map[string]policy.Quota{
		"checkout": {Blocked: true},
	}, nil, []string{"checkout"}, true), 1)
	if _, err := partition.AcquireQuery(ctx, QueryRequest{Partitions: []string{"checkout"}}); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("partition blocked = %v", err)
	}

	subject := fixedEngine(t, testProvider(t, policy.Quota{}, nil, map[string]policy.Quota{
		"user:alice": {Blocked: true},
	}, nil, true), 1)
	if _, err := subject.AcquireQuery(ctx, QueryRequest{Identity: authz.Identity{Subject: "alice"}}); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("subject blocked = %v", err)
	}

	noQuery := fixedEngine(t, testProvider(t, policy.Quota{}, nil, map[string]policy.Quota{
		"user:alice": {},
	}, nil, true), 1)
	release, err := noQuery.AcquireQuery(ctx, QueryRequest{Identity: authz.Identity{Subject: "alice"}})
	if err != nil {
		t.Fatalf("subject without query quota = %v", err)
	}
	release()
}

func TestTierAEngineQueryBudgetAndObserve(t *testing.T) {
	ctx := context.Background()
	provider := testProvider(t, policy.Quota{
		Query: &policy.QueryQuota{BudgetPerSecond: 100},
	}, nil, nil, nil, true)
	engine := fixedEngine(t, provider, 1)
	release, err := engine.AcquireQuery(ctx, QueryRequest{Cost: 10})
	if err != nil {
		t.Fatalf("budget acquire = %v", err)
	}
	release()
	if _, err := engine.AcquireQuery(ctx, QueryRequest{Cost: 1000}); err == nil {
		t.Fatal("oversized budget cost should be rejected")
	}

	observeProvider := testProvider(t, policy.Quota{
		Query: &policy.QueryQuota{RequestsPerSecond: 1},
	}, nil, map[string]policy.Quota{
		"user:alice": {Enforcement: "observe", Query: &policy.QueryQuota{RequestsPerSecond: 1000, MaxConcurrent: 5}},
	}, nil, false)
	observeEngine := fixedEngine(t, observeProvider, 1)
	release, err = observeEngine.AcquireQuery(ctx, QueryRequest{Identity: authz.Identity{Subject: "alice"}})
	if err != nil {
		t.Fatalf("observe subject acquire = %v", err)
	}
	release()
}

func TestTierAEngineScopeHelpers(t *testing.T) {
	for key, want := range map[string]string{
		"partition:x":              "partition",
		"user:alice":               "user",
		"group:g":                  "group",
		"client:c":                 "client",
		"global":                   "global",
		"partition:tenant/x:bytes": "partition",
	} {
		if got := scopeOf(key); got != want {
			t.Fatalf("scopeOf(%q) = %q, want %q", key, got, want)
		}
	}
	if partitionOf("  ") != UnknownPartition || partitionOf(" doctor ") != "doctor" {
		t.Fatal("partitionOf failed")
	}
	if got := cleanPartitions([]string{" b ", "a", "a", ""}); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("cleanPartitions = %#v", got)
	}
	_ = quotaSignalMetricsForTest()
}

func quotaSignalMetricsForTest() int {
	if policySignalQuotaFromMetrics(nil).maxBatchBytes != 0 {
		return 1
	}
	if policySignalQuotaFromSignal(nil).maxBatchBytes != 0 {
		return 1
	}
	return 0
}

func TestTierAEngineSnapshot(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	provider := testProvider(t, policy.Quota{
		Ingest:  &policy.IngestQuota{Traces: &policy.SignalIngestQuota{BytesPerSecond: 1000}},
		Query:   &policy.QueryQuota{MaxConcurrent: 2},
		Storage: &policy.StorageQuota{MaxBytes: 1000, RetentionTraces: "720h"},
	}, nil, nil, []string{"checkout"}, true)
	engine := fixedEngine(t, provider, 1)
	if err := engine.CheckIngest(ctx, IngestBatch{Signal: "traces", Bytes: 10, Tenant: "default", Records: map[string]int64{"checkout": 1}}); err != nil {
		t.Fatal(err)
	}
	tracker := NewStorageTracker()
	tracker.now = func() time.Time { return now }
	if err := tracker.Check(ctx, "tenant-a", "edge", 10, policy.StorageQuota{MaxBytes: 1000, RetentionTraces: "720h"}); err != nil {
		t.Fatal(err)
	}
	if err := tracker.Check(ctx, "default", "checkout", 10, policy.StorageQuota{MaxBytes: 1000, RetentionTraces: "720h"}); err != nil {
		t.Fatal(err)
	}
	engine.SetStorageTracker(tracker)

	engine.mu.Lock()
	engine.buckets["orphan:bucket"] = newBucket(10, 10, now)
	engine.stats["user:bob"] = &stat{scope: "user", resource: "query.requests", accepted: 1, lastSeen: now}
	engine.inflight["user:alice:query:concurrent"] = &inflight{current: 1, limit: 2, lastSeen: now}
	engine.mu.Unlock()

	snapshot := engine.Snapshot("")
	if len(snapshot) == 0 {
		t.Fatal("Snapshot returned no usage")
	}
	foundStorageTenant := false
	foundStorageDefault := false
	foundInflight := false
	for _, usage := range snapshot {
		switch usage.Key {
		case "partition:tenant-a/edge:storage:bytes":
			foundStorageTenant = usage.Tenant == "tenant-a" && usage.Limit == 1000
		case "partition:checkout:storage:bytes":
			foundStorageDefault = usage.Tenant == "default"
		case "user:alice:query:concurrent":
			foundInflight = usage.Inflight == 1 && usage.Limit == 2
		}
	}
	if !foundStorageTenant || !foundStorageDefault || !foundInflight {
		t.Fatalf("snapshot = %#v", snapshot)
	}
	filtered := engine.Snapshot("user:")
	for _, usage := range filtered {
		if !strings.HasPrefix(usage.Key, "user:") {
			t.Fatalf("filter leaked %q", usage.Key)
		}
	}
}

func TestTierAEngineSweep(t *testing.T) {
	engine := NewEngine(testProvider(t, policy.Quota{}, nil, nil, nil, true), 1, log.Default())
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	engine.mu.Lock()
	engine.buckets["old"] = &bucket{seen: now.Add(-time.Hour)}
	engine.buckets["new"] = &bucket{seen: now}
	engine.stats["old"] = &stat{lastSeen: now.Add(-time.Hour)}
	engine.stats["new"] = &stat{lastSeen: now}
	engine.inflight["old"] = &inflight{lastSeen: now.Add(-time.Hour)}
	engine.inflight["new"] = &inflight{lastSeen: now}
	engine.sweepLocked(now)
	_, oldBucket := engine.buckets["old"]
	_, newBucket := engine.buckets["new"]
	_, oldStat := engine.stats["old"]
	_, oldInflight := engine.inflight["old"]
	engine.mu.Unlock()
	if oldBucket || oldStat || oldInflight || !newBucket {
		t.Fatal("sweepLocked did not drop only idle state")
	}

	if bucket := engine.bucket("key", 10, now); bucket == nil {
		t.Fatal("engine.bucket returned nil")
	}
}

func TestTierASeriesTracker(t *testing.T) {
	tracker := NewSeriesTracker(0)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tracker.now = func() time.Time { return now }
	var nilTracker *SeriesTracker
	if err := nilTracker.Check("x", segment.MetricPointRecord{}, policy.MetricsIngestQuota{}); err != nil {
		t.Fatalf("nil tracker Check = %v", err)
	}
	if names, series := nilTracker.Counts("x"); names != 0 || series != 0 {
		t.Fatal("nil tracker Counts")
	}

	record := segment.MetricPointRecord{
		MetricName:         "requests_total",
		Attributes:         map[string]string{"route": "/a", "trace_id": "ignored"},
		ResourceAttributes: map[string]string{"service": "checkout", "span_id": "ignored"},
	}
	if err := tracker.Check("", record, policy.MetricsIngestQuota{}); err != nil {
		t.Fatalf("Check = %v", err)
	}
	if names, series := tracker.Counts(UnknownPartition); names != 1 || series != 1 {
		t.Fatalf("Counts = %d, %d", names, series)
	}
	// The same series is idempotent.
	if err := tracker.Check("", record, policy.MetricsIngestQuota{MaxActiveSeries: 1}); err != nil {
		t.Fatalf("repeat Check = %v", err)
	}
	other := record
	other.Attributes = map[string]string{"route": "/b"}
	if err := tracker.Check("", other, policy.MetricsIngestQuota{MaxActiveSeries: 1}); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("active series cap = %v", err)
	}
	if err := tracker.Check("edge", record, policy.MetricsIngestQuota{MaxMetricNames: 1}); err != nil {
		t.Fatal(err)
	}
	otherName := other
	otherName.MetricName = "another_metric"
	if err := tracker.Check("edge", otherName, policy.MetricsIngestQuota{MaxMetricNames: 1}); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("metric name cap = %v", err)
	}
	if err := tracker.Check("payments", record, policy.MetricsIngestQuota{MaxSeriesPerMetric: 1}); err != nil {
		t.Fatal(err)
	}
	if err := tracker.Check("payments", other, policy.MetricsIngestQuota{MaxSeriesPerMetric: 1}); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("per-metric cap = %v", err)
	}
	if err := tracker.Check("labels", record, policy.MetricsIngestQuota{MaxLabelsPerSeries: 1}); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("label cap = %v", err)
	}

	// Advance past the window and sweep so old series are released.
	now = now.Add(2 * time.Hour)
	tracker.now = func() time.Time { return now }
	fresh := segment.MetricPointRecord{MetricName: "new_metric"}
	if err := tracker.Check("sweep", fresh, policy.MetricsIngestQuota{}); err != nil {
		t.Fatal(err)
	}
	if err := tracker.Check("sweep", fresh, policy.MetricsIngestQuota{}); err != nil {
		t.Fatal(err)
	}
	if names, series := tracker.Counts("sweep"); names != 1 || series != 1 {
		t.Fatalf("swept Counts = %d, %d", names, series)
	}
	if NewSeriesTracker(-time.Minute).window <= 0 {
		t.Fatal("negative window should default")
	}
}
