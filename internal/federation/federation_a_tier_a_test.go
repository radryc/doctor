package federation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/proxy"
	awsstore "github.com/radryc/doctor/internal/store/aws"
	gcpstore "github.com/radryc/doctor/internal/store/gcp"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestHealthSummary(t *testing.T) {
	var nilManager *Manager
	if summary := nilManager.HealthSummary(); summary.Total != 0 {
		t.Fatalf("nil summary = %#v", summary)
	}
	if summary := (&Manager{}).HealthSummary(); summary.Total != 0 {
		t.Fatalf("empty summary = %#v", summary)
	}
	manager := NewManager(managerTestCatalog(t), Options{})
	summary := manager.HealthSummary()
	if summary.Total != 2 || summary.Healthy != 2 || summary.Open != 0 {
		t.Fatalf("summary = %#v", summary)
	}
	if summary.Provider == "" {
		t.Fatal("provider missing")
	}

	// Open one circuit.
	for i := 0; i < 5; i++ {
		manager.noteTargetFailure("aws-a", errors.New("backend down"))
	}
	summary = manager.HealthSummary()
	if summary.Open != 1 || summary.Healthy != 1 {
		t.Fatalf("open summary = %#v", summary)
	}

	// Catalog without targets falls back to the generic provider.
	manager.state.Store(&managerState{catalog: &Catalog{}})
	if summary := manager.HealthSummary(); summary.Provider != "federation" || summary.Total != 0 {
		t.Fatalf("empty catalog summary = %#v", summary)
	}
}

func TestProbeFailedTargets(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(managerTestCatalog(t), Options{
		BreakerThreshold: 100,
		ClientFactory: func(Target) (proxy.AWSClient, error) {
			return &fakeAWSClient{}, nil
		},
	})
	// Healthy targets are skipped.
	manager.probeFailedTargets(ctx)

	// A failure below the breaker threshold makes the target probe-eligible.
	manager.noteTargetFailure("aws-a", errors.New("transient"))
	manager.probeFailedTargets(ctx)
	if snapshot := manager.breakerFor("aws-a").snapshot("aws-a", time.Now().UTC()); snapshot.Failures != 0 {
		t.Fatalf("probe did not clear failures: %#v", snapshot)
	}

	// Factory errors are recorded as failures on a manager with a cold pool.
	failingManager := NewManager(managerTestCatalog(t), Options{
		BreakerThreshold: 100,
		ClientFactory: func(Target) (proxy.AWSClient, error) {
			return nil, errors.New("factory failed")
		},
	})
	failingManager.noteTargetFailure("aws-a", errors.New("transient"))
	failingManager.probeFailedTargets(ctx)
	if snapshot := failingManager.breakerFor("aws-a").snapshot("aws-a", time.Now().UTC()); snapshot.Failures == 0 {
		t.Fatalf("factory failure not recorded: %#v", snapshot)
	}

	// A cancelled context exits the probe goroutine.
	manager.factory = func(Target) (proxy.AWSClient, error) { return &fakeAWSClient{}, nil }
	manager.maxConcurrentTargets = 0
	manager.noteTargetFailure("aws-b", errors.New("transient"))
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	manager.probeFailedTargets(cancelled)

	// Nil and empty states are no-ops.
	var nilManager *Manager
	nilManager.probeFailedTargets(ctx)
	(&Manager{}).probeFailedTargets(ctx)
}

func TestDebugPlan(t *testing.T) {
	var nilManager *Manager
	if plan := nilManager.DebugPlan(context.Background(), "up", SignalMetrics, "", "", ""); plan["enabled"] != false {
		t.Fatalf("nil plan = %#v", plan)
	}
	manager := NewManager(managerTestCatalog(t), Options{})
	plan := manager.DebugPlan(context.Background(), "up", "", "", "", "")
	if plan["enabled"] != true || plan["signal"] != string(SignalMetrics) {
		t.Fatalf("plan = %#v", plan)
	}
	plan = manager.DebugPlan(context.Background(), "up", SignalLogs, "111111111111", "us-east-1", "div-a")
	if plan["enabled"] != true || plan["signal"] != string(SignalLogs) {
		t.Fatalf("logs plan = %#v", plan)
	}

	manager.state.Store(&managerState{})
	if plan := manager.DebugPlan(context.Background(), "up", SignalMetrics, "", "", ""); plan["enabled"] != false {
		t.Fatalf("empty state plan = %#v", plan)
	}
}

func TestRequestMeta(t *testing.T) {
	if RequestMetaFromContext(nil) != nil {
		t.Fatal("nil context meta")
	}
	if RequestMetaFromContext(context.Background()) != nil {
		t.Fatal("background meta")
	}
	ctx, meta := WithRequestMeta(context.Background())
	if RequestMetaFromContext(ctx) != meta {
		t.Fatal("meta not attached")
	}
	var nilMeta *RequestMeta
	nilMeta.SetPlan("v1", 1, 1)
	if version, matched, selected := nilMeta.HeaderValues(); version != "" || matched != "" || selected != "" {
		t.Fatal("nil meta values")
	}

	meta.SetPlan("", 2, 1)
	meta.SetPlan("v2", 1, 3)
	meta.SetPlan("v3", 4, 2)
	version, matched, selected := meta.HeaderValues()
	if version != "v3" || matched != "4" || selected != "3" {
		t.Fatalf("meta = %q %q %q", version, matched, selected)
	}
	if version, matched, selected := (&RequestMeta{}).HeaderValues(); version != "" || matched != "" || selected != "" {
		t.Fatal("empty meta values")
	}
}

func TestScopeErrorsAndInvalidTarget(t *testing.T) {
	var nilErr *ScopeError
	if nilErr.Error() != "" || nilErr.Unwrap() != nil {
		t.Fatal("nil scope error")
	}
	if got := (&ScopeError{}).Error(); got != "scope error" {
		t.Fatalf("empty scope error = %q", got)
	}
	underlying := errors.New("too broad")
	scope := &ScopeError{Err: underlying, Matched: 3, MaxFanout: 2}
	if scope.Error() != underlying.Error() || !errors.Is(scope, underlying) {
		t.Fatalf("scope = %v", scope)
	}
	if got := invalidTarget("id", "endpoint"); !strings.Contains(got.Error(), "endpoint") {
		t.Fatalf("invalid target = %v", got)
	}
}

type tierACacheResolver struct {
	token string
	err   error
}

func (r *tierACacheResolver) Resolve(context.Context, Target) (string, error) { return r.token, r.err }
func (r *tierACacheResolver) Invalidate(Target)                               {}
func (r *tierACacheResolver) CacheSize() int                                  { return 7 }

func TestCatalogMetricsLifecycle(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	t.Cleanup(func() {
		_ = provider.Shutdown(context.Background())
		otel.SetMeterProvider(previous)
	})

	if metrics, err := RegisterCatalogMetrics(nil); err == nil || metrics != nil {
		t.Fatalf("nil manager metrics = %#v %v", metrics, err)
	}

	manager := NewManager(managerTestCatalog(t), Options{StaleAfter: time.Millisecond})
	manager.tokenResolver = &tierACacheResolver{token: "token"}
	manager.state.Store(&managerState{
		catalog:  managerTestCatalog(t),
		planner:  NewPlanner(managerTestCatalog(t), 4),
		loadedAt: time.Now().Add(-time.Hour),
		source:   "test",
	})
	for i := 0; i < 5; i++ {
		manager.noteTargetFailure("aws-a", errors.New("down"))
	}

	metrics, err := RegisterCatalogMetrics(manager)
	if err != nil || metrics == nil {
		t.Fatalf("metrics = %#v %v", metrics, err)
	}
	metrics.RecordReload("success", time.Millisecond)
	metrics.RecordReload("error", time.Millisecond)
	metrics.RecordPlan(string(SignalMetrics), string(PlanPull), 2, 1, time.Millisecond)
	metrics.RecordFanout(string(SignalMetrics), "success", time.Millisecond)
	metrics.RecordFanout(string(SignalMetrics), "error", time.Millisecond)
	metrics.RecordPartial()
	metrics.RecordRangeRejected("aws-a", "range_too_long")
	metrics.RecordTokenResolve("success")
	metrics.RecordTokenResolve("error")
	metrics.RecordTokenInvalidate()

	var collected metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &collected); err != nil {
		t.Fatal(err)
	}
	if err := metrics.Unregister(); err != nil {
		t.Fatal(err)
	}

	// Nil and empty metrics are safe.
	var nilMetrics *CatalogMetrics
	nilMetrics.RecordReload("x", 0)
	nilMetrics.RecordPlan("", "", 0, 0, 0)
	nilMetrics.RecordFanout("", "", 0)
	nilMetrics.RecordPartial()
	nilMetrics.RecordRangeRejected("", "")
	nilMetrics.RecordTokenResolve("")
	nilMetrics.RecordTokenInvalidate()
	if err := nilMetrics.Unregister(); err != nil {
		t.Fatal(err)
	}
	empty := &CatalogMetrics{}
	empty.RecordReload("x", 0)
	empty.RecordPlan("", "", 0, 0, 0)
	empty.RecordFanout("", "", 0)
	empty.RecordPartial()
	empty.RecordRangeRejected("", "")
	empty.RecordTokenResolve("")
	empty.RecordTokenInvalidate()
	if err := empty.Unregister(); err != nil {
		t.Fatal(err)
	}
}

func TestGCPAsAWSAdapter(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/v1/gcp/promql"):
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "success"})
		case r.URL.Path == "/v1/gcp/metrics":
			_ = json.NewEncoder(w).Encode(map[string]any{"metrics": []map[string]any{{"namespace": "ns", "metric_name": "m", "dimensions": []string{"d"}, "region": "r", "project": "p"}}})
		case r.URL.Path == "/v1/gcp/services":
			_ = json.NewEncoder(w).Encode(map[string]any{"services": []map[string]any{{"name": "svc", "region": "r", "project": "p"}}})
		case r.URL.Path == "/v1/gcp/log-names":
			_ = json.NewEncoder(w).Encode(map[string]any{"logNames": []string{"log"}})
		case r.URL.Path == "/v1/gcp/logs/query":
			_ = json.NewEncoder(w).Encode(map[string]any{"records": []map[string]any{{"log_group": "g", "message": "m", "project": "p"}}})
		case r.URL.Path == "/v1/gcp/traces/tid":
			_ = json.NewEncoder(w).Encode(map[string]any{"spans": []map[string]any{{"trace_id": "tid", "span_id": "sid", "name": "n", "service": "s", "project": "p"}}})
		case r.URL.Path == "/v1/gcp/traces":
			_ = json.NewEncoder(w).Encode(map[string]any{"traces": []map[string]any{{"trace_id": "tid", "service": "s", "project": "p"}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := newGCPAsAWS(gcpstore.NewClient(server.URL, "token"))
	if !client.Enabled() {
		t.Fatal("adapter should be enabled")
	}
	ctx := context.Background()
	if metrics, err := client.ListMetrics(ctx, "ns", "m"); err != nil || len(metrics) != 1 || metrics[0].Account != "p" {
		t.Fatalf("metrics = %#v err=%v", metrics, err)
	}
	if services, err := client.ListServices(ctx); err != nil || len(services) != 1 || services[0].Account != "p" {
		t.Fatalf("services = %#v err=%v", services, err)
	}
	if logs, err := client.ListLogGroups(ctx); err != nil || len(logs) != 1 {
		t.Fatalf("log groups = %#v err=%v", logs, err)
	}
	if records, err := client.QueryLogs(ctx, awsstore.LogQuery{LogGroups: []string{"g"}, Query: "q"}); err != nil || len(records) != 1 || records[0].Account != "p" {
		t.Fatalf("logs = %#v err=%v", records, err)
	}
	if traces, err := client.QueryTraces(ctx, awsstore.TraceQuery{Service: "s"}); err != nil || len(traces) != 1 || traces[0].Account != "p" {
		t.Fatalf("traces = %#v err=%v", traces, err)
	}
	if spans, err := client.GetTrace(ctx, "tid"); err != nil || len(spans) != 1 || spans[0].Account != "p" {
		t.Fatalf("spans = %#v err=%v", spans, err)
	}
	if _, err := client.PrometheusQuery(ctx, "up", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := client.PrometheusQueryRange(ctx, "up", time.Now(), time.Now(), time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := client.PrometheusSeries(ctx, nil, time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := client.PrometheusLabels(ctx, nil, time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := client.PrometheusLabelValues(ctx, "l", nil, time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if newGCPAsAWS(nil).Enabled() {
		t.Fatal("nil gcp client should be disabled")
	}

	// Error branch for every conversion.
	failing := newGCPAsAWS(gcpstore.NewClient(server.URL+"/broken", "token"))
	if _, err := failing.ListMetrics(ctx, "", ""); err == nil {
		t.Fatal("expected metrics error")
	}
	if _, err := failing.ListServices(ctx); err == nil {
		t.Fatal("expected services error")
	}
	if _, err := failing.ListLogGroups(ctx); err == nil {
		t.Fatal("expected log names error")
	}
	if _, err := failing.QueryLogs(ctx, awsstore.LogQuery{}); err == nil {
		t.Fatal("expected logs error")
	}
	if _, err := failing.QueryTraces(ctx, awsstore.TraceQuery{}); err == nil {
		t.Fatal("expected traces error")
	}
	if _, err := failing.GetTrace(ctx, "tid"); err == nil {
		t.Fatal("expected trace error")
	}
}

func TestGCPClientAdapter(t *testing.T) {
	fake := &fakeAWSClient{
		metricData: vectorResponse("m"),
		logs:       []awsstore.LogRecord{{LogGroup: "g", Message: "m", Account: "p"}},
		traces:     []awsstore.TraceSummary{{TraceID: "tid", Account: "p"}},
		spans:      []awsstore.Span{{TraceID: "tid", Account: "p"}},
	}
	adapter := NewGCPClientAdapter(fake)
	if !adapter.Enabled() {
		t.Fatal("adapter should be enabled")
	}
	ctx := context.Background()
	if metrics, err := adapter.ListMetrics(ctx, "", ""); err != nil || len(metrics) != 1 {
		t.Fatalf("metrics = %#v err=%v", metrics, err)
	}
	if services, err := adapter.ListServices(ctx); err != nil || len(services) != 1 || services[0].Project != "111111111111" {
		t.Fatalf("services = %#v err=%v", services, err)
	}
	if logs, err := adapter.ListLogNames(ctx); err != nil || len(logs) != 1 {
		t.Fatalf("logs = %#v err=%v", logs, err)
	}
	if records, err := adapter.QueryLogs(ctx, gcpstore.LogQuery{LogName: "g"}); err != nil || len(records) != 1 || records[0].Project != "p" {
		t.Fatalf("records = %#v err=%v", records, err)
	}
	if traces, err := adapter.QueryTraces(ctx, gcpstore.TraceQuery{Service: "s"}); err != nil || len(traces) != 1 || traces[0].Project != "p" {
		t.Fatalf("traces = %#v err=%v", traces, err)
	}
	if spans, err := adapter.GetTrace(ctx, "tid"); err != nil || len(spans) != 1 || spans[0].Project != "p" {
		t.Fatalf("spans = %#v err=%v", spans, err)
	}
	if series, err := adapter.QueryMetric(ctx, gcpstore.MetricQuery{}); err != nil || series != nil {
		t.Fatalf("metric query = %#v err=%v", series, err)
	}
	if _, err := adapter.PrometheusQuery(ctx, "up", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.PrometheusQueryRange(ctx, "up", time.Now(), time.Now(), time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.PrometheusSeries(ctx, nil, time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.PrometheusLabels(ctx, nil, time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.PrometheusLabelValues(ctx, "l", nil, time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if NewGCPClientAdapter(nil).Enabled() {
		t.Fatal("nil adapter should be disabled")
	}

	failing := NewGCPClientAdapter(&fakeAWSClient{err: errors.New("boom")})
	if _, err := failing.ListMetrics(ctx, "", ""); err == nil {
		t.Fatal("expected ListMetrics error")
	}
	if _, err := failing.ListServices(ctx); err == nil {
		t.Fatal("expected ListServices error")
	}
	if _, err := failing.ListLogNames(ctx); err == nil {
		t.Fatal("expected ListLogNames error")
	}
	if _, err := failing.QueryLogs(ctx, gcpstore.LogQuery{}); err == nil {
		t.Fatal("expected QueryLogs error")
	}
	if _, err := failing.QueryTraces(ctx, gcpstore.TraceQuery{}); err == nil {
		t.Fatal("expected QueryTraces error")
	}
	if _, err := failing.GetTrace(ctx, "tid"); err == nil {
		t.Fatal("expected GetTrace error")
	}
}

func TestGCPTokenSources(t *testing.T) {
	resolver := &tierACacheResolver{token: "tok"}
	source := gcpTargetTokenSource{resolver: resolver, target: Target{ID: "t"}}
	if token, err := source.Token(context.Background()); err != nil || token != "tok" {
		t.Fatalf("token = %q %v", token, err)
	}
	source.Invalidate()

	failing := gcpTargetTokenSource{resolver: &tierACacheResolver{err: errors.New("boom")}, target: Target{ID: "t"}}
	if _, err := failing.Token(context.Background()); err == nil {
		t.Fatal("expected token error")
	}
}
