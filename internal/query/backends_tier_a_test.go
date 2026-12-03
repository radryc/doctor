package query

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/segment"
	"github.com/radryc/monofs/pkg/authz/policy"
)

func TestPolicyBackendPassThrough(t *testing.T) {
	base := time.Now().UTC()
	fake := &fakeLogEngineBackend{
		logs:    []segment.LogRecord{{Service: "checkout", Partition: "p1", Timestamp: base}},
		metrics: []segment.MetricPointRecord{{MetricName: "up", Timestamp: base, Value: 1, HasValue: true}},
		traces:  []segment.TraceRecord{{TraceID: "t1", SpanID: "s1", Service: "checkout", StartTime: base}},
	}
	backend := &policyBackend{inner: fake}

	logs, err := backend.QueryLogs(context.Background(), "t", "", "", base.Add(-time.Minute), base.Add(time.Minute), 10)
	if err != nil || len(logs) != 1 {
		t.Fatalf("logs = %v, %v", logs, err)
	}
	raw, err := backend.QueryLogsRaw(context.Background(), "t", `{service="checkout"}`, base.Add(-time.Minute), base.Add(time.Minute), 10)
	if err != nil || len(raw) != 1 {
		t.Fatalf("raw logs = %v, %v", raw, err)
	}
	metrics, err := backend.QueryMetrics(context.Background(), "t", segment.MetricQuery{MetricName: "up"}, base.Add(-time.Minute), base.Add(time.Minute))
	if err != nil || len(metrics) != 1 {
		t.Fatalf("metrics = %v, %v", metrics, err)
	}

	streamed := 0
	if err := backend.StreamMetrics(context.Background(), "t", segment.MetricQuery{}, base.Add(-time.Minute), base.Add(time.Minute), func(segment.MetricPointRecord) error {
		streamed++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	series := 0
	if err := backend.StreamMetricSeries(context.Background(), "t", segment.MetricQuery{}, base.Add(-time.Minute), base.Add(time.Minute), func(segment.MetricSeriesMeta) error {
		series++
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := backend.QueryLogsPartition(context.Background(), "t", "", "", "p1", base.Add(-time.Minute), base.Add(time.Minute), 10); err != nil {
		t.Fatalf("partition logs: %v", err)
	}
	if _, err := backend.QueryTracesPartition(context.Background(), "t", "t1", "", "p1", time.Time{}, time.Time{}, 10); err != nil {
		t.Fatalf("partition traces: %v", err)
	}
	traces, err := backend.QueryTraces(context.Background(), "t", "t1", "", time.Time{}, time.Time{}, 10)
	if err != nil || len(traces) != 1 {
		t.Fatalf("traces = %v, %v", traces, err)
	}
	if _, _, _, err := backend.QueryTracesPage(context.Background(), "t", "t1", "", time.Time{}, time.Time{}, 10); err != nil {
		t.Fatalf("traces page: %v", err)
	}

	if _, err := backend.QueryDuckDBSQL(context.Background(), "t", "logs", "select 1", base.Add(-time.Minute), base, 10, nil, false); err != nil {
		t.Fatalf("sql logs: %v", err)
	}
	for _, dataset := range []string{"traces", "metrics", "LOGS"} {
		if _, err := backend.QueryDuckDBSQL(context.Background(), "t", dataset, "select 1", base.Add(-time.Minute), base, 10, nil, false); err != nil {
			t.Fatalf("sql %s: %v", dataset, err)
		}
	}
	if _, err := backend.QueryDuckDBSQL(context.Background(), "t", "unknown", "select 1", base.Add(-time.Minute), base, 10, nil, false); err == nil {
		t.Fatal("expected unsupported dataset error")
	}
}

func TestAWSAndGCPUpstreamWithoutGate(t *testing.T) {
	svc := &Service{}
	awsUp := svc.AWSUpstream()
	if awsUp == nil || awsUp.Client != nil {
		t.Fatalf("aws upstream = %+v", awsUp)
	}
	if awsUp.FilterLogs != nil {
		t.Fatal("expected no log filter without a gate")
	}
	gcpUp := svc.GCPUpstream()
	if gcpUp == nil || gcpUp.Client != nil {
		t.Fatalf("gcp upstream = %+v", gcpUp)
	}
	if gcpUp.FilterSpans != nil {
		t.Fatal("expected no span filter without a gate")
	}

	if got, allowed := svc.policyPartitionAllowed(context.Background(), "acct", "us-east-1", "p1", policy.SignalLogs); got != "p1" || !allowed {
		t.Fatalf("policy partition = %q, %v", got, allowed)
	}
}

func TestCachingBackendScopedReads(t *testing.T) {
	base := time.Now().UTC()
	fake := &fakeLogEngineBackend{
		logs:    []segment.LogRecord{{Service: "checkout", Partition: "p1", Body: "hello", Timestamp: base}},
		metrics: []segment.MetricPointRecord{{MetricName: "up", Timestamp: base, Value: 1, HasValue: true}},
		traces:  []segment.TraceRecord{{TraceID: "t1", SpanID: "s1", Service: "checkout", Partition: "p1", StartTime: base}},
	}
	backend := newCachingBackend(fake, time.Minute)
	ctx := context.Background()

	logs, err := backend.QueryLogsScoped(ctx, "t", "", "", base.Add(-time.Minute), base.Add(time.Minute), 10, []string{"p1"}, true)
	if err != nil || len(logs) != 1 {
		t.Fatalf("scoped logs = %v, %v", logs, err)
	}
	// Second read is served from the cache and returns a deep copy.
	logs[0].Attributes = map[string]string{"mutated": "yes"}
	again, err := backend.QueryLogsScoped(ctx, "t", "", "", base.Add(-time.Minute), base.Add(time.Minute), 10, []string{"p1"}, true)
	if err != nil || again[0].Attributes != nil {
		t.Fatalf("cached log mutated = %+v, %v", again, err)
	}

	raw, err := backend.QueryLogsRawScoped(ctx, "t", `{service="checkout"}`, base.Add(-time.Minute), base.Add(time.Minute), 10, []string{"p1"}, true)
	if err != nil || len(raw) != 1 {
		t.Fatalf("scoped raw = %v, %v", raw, err)
	}
	if _, err := backend.QueryLogsRaw(ctx, "t", `{service="checkout"}`, base.Add(-time.Minute), base.Add(time.Minute), 0); err != nil {
		t.Fatalf("raw uncached: %v", err)
	}

	traces, err := backend.QueryTracesScoped(ctx, "t", "t1", "", time.Time{}, time.Time{}, 10, []string{"p1"}, true)
	if err != nil || len(traces) != 1 {
		t.Fatalf("scoped traces = %v, %v", traces, err)
	}
	if _, err := backend.QueryTraces(ctx, "t", "", "", time.Time{}, time.Time{}, 1000); err != nil {
		t.Fatalf("large-cache traces: %v", err)
	}
	if _, err := backend.QueryTraces(ctx, "t", "", "", time.Time{}, time.Time{}, 0); err != nil {
		t.Fatalf("uncached traces: %v", err)
	}

	if _, err := backend.QueryMetrics(ctx, "t", segment.MetricQuery{}, time.Time{}, time.Time{}); err != nil {
		t.Fatalf("metrics: %v", err)
	}
	if err := backend.StreamMetrics(ctx, "t", segment.MetricQuery{}, time.Time{}, time.Time{}, func(segment.MetricPointRecord) error { return nil }); err != nil {
		t.Fatalf("stream metrics: %v", err)
	}
	if err := backend.StreamMetricSeries(ctx, "t", segment.MetricQuery{}, time.Time{}, time.Time{}, func(segment.MetricSeriesMeta) error { return nil }); err != nil {
		t.Fatalf("stream series: %v", err)
	}
	if _, err := backend.QueryDuckDBSQL(ctx, "t", "logs", "select 1", time.Time{}, time.Time{}, 1, nil, false); err != nil {
		t.Fatalf("sql: %v", err)
	}
	if _, err := backend.QueryTraceDiscovery(ctx, "t", "services", "", time.Time{}, time.Time{}); err == nil {
		t.Fatal("expected unsupported discovery error")
	}
}

func TestCachingBackendErrors(t *testing.T) {
	base := time.Now().UTC()
	backend := newCachingBackend(logsOnlyBackend{LogEngineBackend: failingLogsBackend{&fakeLogEngineBackend{}}}, time.Minute)
	if _, err := backend.QueryLogsScoped(context.Background(), "t", "", "", base, base, 10, nil, false); err == nil {
		t.Fatal("expected scoped log error")
	}
	if _, err := backend.QueryLogsRaw(context.Background(), "t", "", base, base, 10); err == nil {
		t.Fatal("expected raw log error")
	}
}

func TestCloneRecordHelpers(t *testing.T) {
	if got := cloneLogRecords(nil); got != nil {
		t.Fatalf("cloneLogRecords(nil) = %v", got)
	}
	if got := cloneTraceRecords(nil); got != nil {
		t.Fatalf("cloneTraceRecords(nil) = %v", got)
	}
	if got := cloneStringMap(nil); got != nil {
		t.Fatalf("cloneStringMap(nil) = %v", got)
	}
	src := []segment.TraceRecord{{
		Attributes:         map[string]string{"a": "b"},
		ResourceAttributes: map[string]string{"c": "d"},
		Events:             []segment.TraceEvent{{Name: "e", Attributes: map[string]string{"x": "y"}}},
	}}
	copied := cloneTraceRecords(src)
	copied[0].Attributes["a"] = "changed"
	copied[0].ResourceAttributes["c"] = "changed"
	copied[0].Events[0].Attributes["x"] = "changed"
	if src[0].Attributes["a"] != "b" || src[0].ResourceAttributes["c"] != "d" || src[0].Events[0].Attributes["x"] != "y" {
		t.Fatal("cloneTraceRecords aliased maps")
	}

	errorBackend := &errorCachingBackend{}
	if _, err := errorBackend.QueryLogs(context.Background(), "t", "", "", time.Time{}, time.Time{}, 10); err == nil {
		t.Fatal("expected error")
	}
}

// errorCachingBackend is a minimal backend whose reads fail so the cache error
// path can be exercised without a fake clock.
type errorCachingBackend struct {
	*fakeLogEngineBackend
}

func (e *errorCachingBackend) QueryLogs(context.Context, string, string, string, time.Time, time.Time, int) ([]segment.LogRecord, error) {
	return nil, errors.New("cache load failed")
}
