package federation

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/proxy"
	awsstore "github.com/radryc/doctor/internal/store/aws"
)

func tierAFakeManager(t *testing.T, catalog *Catalog, fakes map[string]*fakeAWSClient) *Manager {
	t.Helper()
	if catalog == nil {
		catalog = managerTestCatalog(t)
	}
	return NewManager(catalog, Options{
		ClientFactory: func(target Target) (proxy.AWSClient, error) {
			if client, ok := fakes[target.ID]; ok {
				return client, nil
			}
			return &fakeAWSClient{}, nil
		},
	})
}

func TestManagerDisabledAndMetadata(t *testing.T) {
	ctx := context.Background()
	if manager := (&Manager{}); manager.Enabled() || manager.Version() != "" {
		t.Fatal("empty manager should be disabled")
	}
	if _, err := (&Manager{}).ListMetrics(ctx, "", ""); err == nil {
		t.Fatal("expected disabled metrics error")
	}
	if _, err := (&Manager{}).ListServices(ctx); err == nil {
		t.Fatal("expected disabled services error")
	}
	if _, err := (&Manager{}).ListLogGroups(ctx); err == nil {
		t.Fatal("expected disabled log groups error")
	}
	if _, err := (&Manager{}).ResolveLogGroups(ctx, "x"); err == nil {
		t.Fatal("expected disabled resolve error")
	}
	if err := (&Manager{}).CheckScope(ctx, Query{Signal: SignalMetrics}); err == nil {
		t.Fatal("expected unconfigured scope error")
	}
	if manager := (&Manager{}); manager.Planner() != nil {
		t.Fatal("empty planner")
	}

	manager := NewManager(managerTestCatalog(t), Options{Source: "test"})
	if !manager.Enabled() || manager.Version() == "" || manager.Planner() == nil {
		t.Fatal("manager should be enabled")
	}
	manager.SetMetrics(nil)
	var nilManager *Manager
	nilManager.SetMetrics(nil)
	nilManager.Run(ctx)

	// Run exits on a cancelled context.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	manager.Run(cancelled)
}

func TestManagerReloadAndStatus(t *testing.T) {
	manager := tierAFakeManager(t, nil, nil)
	for i := 0; i < 5; i++ {
		manager.noteTargetFailure("aws-a", errors.New("down"))
	}
	status := manager.Status()
	if status["enabled"] != true || status["targets"] != 2 {
		t.Fatalf("status = %#v", status)
	}
	if status["open_circuits"] != 1 {
		t.Fatalf("open circuits = %#v", status["open_circuits"])
	}
	if recent, _ := status["recent_errors"].([]string); len(recent) == 0 {
		t.Fatalf("recent errors = %#v", status["recent_errors"])
	}

	filtered := manager.StatusFor(func(partition string) bool { return partition == "div-a" })
	if filtered["targets"] != 1 {
		t.Fatalf("filtered status = %#v", filtered)
	}
	if manager.StatusFor(func(string) bool { return false })["targets"] != 0 {
		t.Fatal("empty visibility should hide targets")
	}
	manager.state.Store(&managerState{})
	if status := manager.Status(); status["enabled"] != false {
		t.Fatalf("empty status = %#v", status)
	}

	if err := manager.Reload(nil, "x"); err == nil {
		t.Fatal("nil catalog reload should fail")
	}
	if err := nilManagerReload(); err == nil {
		t.Fatal("nil manager reload should fail")
	}
	next := managerTestCatalog(t)
	if err := manager.Reload(next, "reloaded"); err != nil {
		t.Fatal(err)
	}
	if manager.Version() != next.Version() {
		t.Fatalf("version = %q", manager.Version())
	}
	if manager.Status()["source"] != "reloaded" {
		t.Fatalf("source = %#v", manager.Status()["source"])
	}
}

func nilManagerReload() error {
	var manager *Manager
	return manager.Reload(&Catalog{}, "x")
}

func TestManagerPlanAndScope(t *testing.T) {
	ctx := context.Background()
	manager := tierAFakeManager(t, nil, nil)

	targets, err := manager.plan(ctx, Query{Signal: SignalMetrics, Account: "111111111111"})
	if err != nil || len(targets) != 1 || targets[0].ID != "aws-a" {
		t.Fatalf("plan = %#v err=%v", targets, err)
	}
	if _, err := manager.plan(ctx, Query{Signal: SignalMetrics}); err == nil {
		t.Fatal("expected unscoped plan error")
	}
	if _, err := manager.planWith(nil, ctx, Query{Signal: SignalMetrics}); err == nil {
		t.Fatal("expected unconfigured plan error")
	}
	if _, err := manager.planWith(&managerState{}, ctx, Query{Signal: SignalMetrics}); err == nil {
		t.Fatal("expected planner error")
	}

	if err := manager.CheckScope(ctx, Query{Signal: SignalMetrics, Account: "111111111111"}); err != nil {
		t.Fatalf("scoped check = %v", err)
	}
	if err := manager.CheckScope(ctx, Query{Signal: SignalMetrics}); err == nil {
		t.Fatal("expected unscoped check error")
	}

	// Request metadata is populated from the plan.
	metaCtx, meta := WithRequestMeta(ctx)
	if _, err := manager.plan(metaCtx, Query{Signal: SignalMetrics, Account: "111111111111"}); err != nil {
		t.Fatal(err)
	}
	if version, matched, selected := meta.HeaderValues(); version == "" || matched == "" || selected == "" {
		t.Fatalf("meta = %q %q %q", version, matched, selected)
	}
}

func TestManagerListMetrics(t *testing.T) {
	ctx := context.Background()
	fakeA := &fakeAWSClient{}
	fakeB := &fakeAWSClient{}
	manager := tierAFakeManager(t, nil, map[string]*fakeAWSClient{"aws-a": fakeA, "aws-b": fakeB})

	descriptors, err := manager.ListMetrics(ctx, "", "")
	if err != nil || len(descriptors) == 0 {
		t.Fatalf("metrics = %#v err=%v", descriptors, err)
	}
	if descriptors[0].Account == "" || descriptors[0].Region == "" {
		t.Fatalf("descriptor stamps = %#v", descriptors)
	}
	if filtered, err := manager.ListMetrics(ctx, "", ""); err != nil || len(filtered) == 0 {
		t.Fatalf("metrics repeat = %#v err=%v", filtered, err)
	}

	// Precomputed index filters without fan-out.
	indexed := NewManager(&Catalog{}, Options{})
	indexed.state.Store(&managerState{
		catalog: managerTestCatalog(t),
		planner: NewPlanner(managerTestCatalog(t), 4),
		metricIndex: []awsstore.MetricDescriptor{
			{Namespace: "ns", MetricName: "m", Account: "a", Region: "r"},
			{Namespace: "other", MetricName: "n", Account: "a", Region: "r"},
		},
	})
	if out, err := indexed.ListMetrics(ctx, "ns", "m"); err != nil || len(out) != 1 {
		t.Fatalf("indexed = %#v err=%v", out, err)
	}

	// All targets failing surfaces an error.
	manager = tierAFakeManager(t, nil, map[string]*fakeAWSClient{
		"aws-a": {err: errors.New("a")},
		"aws-b": {err: errors.New("b")},
	})
	if _, err := manager.ListMetrics(ctx, "", ""); err == nil {
		t.Fatal("expected all-failed error")
	}

	// Discovery cap truncates.
	capped := tierAFakeManager(t, nil, map[string]*fakeAWSClient{
		"aws-a": {metricData: vectorResponse("m")},
		"aws-b": {},
	})
	capped.discoveryLimit = 0
	if out, err := capped.ListMetrics(ctx, "", ""); err != nil || len(out) == 0 {
		t.Fatalf("capped = %#v err=%v", out, err)
	}
	capped.discoveryLimit = 1
	descriptors, _ = capped.ListMetrics(ctx, "", "")
	if len(descriptors) != 1 {
		t.Fatalf("cap = %d", len(descriptors))
	}

	// Empty catalog is disabled.
	empty := NewManager(&Catalog{}, Options{})
	if _, err := empty.ListMetrics(ctx, "", ""); err == nil {
		t.Fatal("expected empty catalog error")
	}
}

func TestManagerListServicesAndLogGroups(t *testing.T) {
	ctx := context.Background()
	fakeA := &fakeAWSClient{}
	fakeB := &fakeAWSClient{}
	manager := tierAFakeManager(t, nil, map[string]*fakeAWSClient{"aws-a": fakeA, "aws-b": fakeB})

	services, err := manager.ListServices(ctx)
	if err != nil || len(services) != 1 {
		t.Fatalf("services = %#v err=%v", services, err)
	}
	// Second call is served from cache.
	cached, err := manager.ListServices(ctx)
	if err != nil || len(cached) != 1 {
		t.Fatalf("cached services = %#v err=%v", cached, err)
	}
	manager.metadataTTL = time.Nanosecond
	time.Sleep(time.Millisecond)
	if _, err := manager.ListServices(ctx); err != nil {
		t.Fatal(err)
	}

	// All targets failing surfaces an error.
	failing := tierAFakeManager(t, nil, map[string]*fakeAWSClient{
		"aws-a": {err: errors.New("a")},
		"aws-b": {err: errors.New("b")},
	})
	if _, err := failing.ListServices(ctx); err == nil {
		t.Fatal("expected services error")
	}

	// Fresh metadata avoids fan-out.
	freshTargets := managerTestCatalog(t).Targets()
	for i := range freshTargets {
		freshTargets[i].MetadataFetchedAt = time.Now()
		freshTargets[i].XrayServices = []string{"svc-" + freshTargets[i].ID}
	}
	fresh, err := NewCatalog(freshTargets, "fresh")
	if err != nil {
		t.Fatal(err)
	}
	freshManager := tierAFakeManager(t, fresh, nil)
	if services, err := freshManager.ListServices(ctx); err != nil || len(services) != 2 {
		t.Fatalf("fresh services = %#v err=%v", services, err)
	}

	// Log groups come from the catalog when present.
	groups, err := manager.ListLogGroups(ctx)
	if err != nil || len(groups) != 1 {
		t.Fatalf("groups = %#v err=%v", groups, err)
	}

	// Without cached groups the manager fans out.
	noGroups := NewManager(tierACatalogWithoutLogGroups(t), Options{
		ClientFactory: func(Target) (proxy.AWSClient, error) { return &fakeAWSClient{}, nil },
	})
	groups, err = noGroups.ListLogGroups(ctx)
	if err != nil || len(groups) != 1 {
		t.Fatalf("fanout groups = %#v err=%v", groups, err)
	}
	failingGroups := NewManager(tierACatalogWithoutLogGroups(t), Options{
		ClientFactory: func(Target) (proxy.AWSClient, error) {
			return &fakeAWSClient{err: errors.New("boom")}, nil
		},
	})
	if _, err := failingGroups.ListLogGroups(ctx); err == nil {
		t.Fatal("expected log group error")
	}

	// ResolveLogGroups.
	if groups, err := manager.ResolveLogGroups(ctx, "  "); err != nil || groups != nil {
		t.Fatalf("blank resolve = %#v err=%v", groups, err)
	}
	if groups, err := manager.ResolveLogGroups(ctx, "guardian/.*"); err != nil || len(groups) == 0 {
		t.Fatalf("resolve = %#v err=%v", groups, err)
	}
	if _, err := manager.ResolveLogGroups(ctx, "["); err == nil {
		t.Fatal("expected invalid regex error")
	}
}

func tierACatalogWithoutLogGroups(t *testing.T) *Catalog {
	t.Helper()
	catalog, err := NewCatalog([]Target{
		{ID: "aws-a", Account: "111111111111", Region: "us-east-1", Partitions: []string{"div-a"}, Endpoint: "http://a", Token: "a"},
		{ID: "aws-b", Account: "222222222222", Region: "us-east-1", Partitions: []string{"div-b"}, Endpoint: "http://b", Token: "b"},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}

func TestManagerSeriesAndLabels(t *testing.T) {
	ctx := context.Background()
	fakeA := &fakeAWSClient{metricData: vectorResponse("Invocations")}
	fakeB := &fakeAWSClient{}
	manager := tierAFakeManager(t, nil, map[string]*fakeAWSClient{"aws-a": fakeA, "aws-b": fakeB})
	match := []string{`Invocations{account="111111111111"}`}
	start := time.Now().Add(-time.Hour)

	if resp, err := manager.PrometheusSeries(ctx, match, start, time.Now()); err != nil || resp["status"] != "success" {
		t.Fatalf("series = %#v err=%v", resp, err)
	}
	if resp, err := manager.PrometheusLabels(ctx, match, start, time.Now()); err != nil || resp["status"] != "success" {
		t.Fatalf("labels = %#v err=%v", resp, err)
	}
	if resp, err := manager.PrometheusLabelValues(ctx, "service", match, start, time.Now()); err != nil || resp["status"] != "success" {
		t.Fatalf("label values = %#v err=%v", resp, err)
	}

	// All targets failing propagate the first error.
	failing := NewManager(managerTestCatalog(t), Options{
		ClientFactory: func(Target) (proxy.AWSClient, error) {
			return &tierAErrPromClient{fakeAWSClient: &fakeAWSClient{}}, nil
		},
	})
	if _, err := failing.PrometheusSeries(ctx, match, start, time.Now()); err == nil {
		t.Fatal("expected series error")
	}
	if _, err := failing.PrometheusLabels(ctx, match, start, time.Now()); err == nil {
		t.Fatal("expected labels error")
	}
	if _, err := failing.PrometheusLabelValues(ctx, "service", match, start, time.Now()); err == nil {
		t.Fatal("expected label values error")
	}

	if key := seriesKey(map[string]string{"b": "2", "a": "1"}); key != seriesKey(map[string]string{"a": "1", "b": "2"}) {
		t.Fatal("series key ordering unstable")
	}
	if resp := emptyPrometheusResponse("vector"); resp["status"] != "success" {
		t.Fatalf("empty response = %#v", resp)
	}
}

func TestManagerQueryLogsAndTraces(t *testing.T) {
	ctx := context.Background()
	fakeA := &fakeAWSClient{logs: []awsstore.LogRecord{{LogGroup: "g", Message: "m"}}}
	fakeB := &fakeAWSClient{traces: []awsstore.TraceSummary{{TraceID: "t1", Service: "svc", SpanCount: 2}}}
	manager := tierAFakeManager(t, nil, map[string]*fakeAWSClient{"aws-a": fakeA, "aws-b": fakeB})

	if _, err := manager.QueryLogs(ctx, awsstore.LogQuery{}); err == nil {
		t.Fatal("expected unscoped logs error")
	}
	if records, err := manager.QueryLogs(ctx, awsstore.LogQuery{LogGroups: []string{"guardian/111111111111/us-east-1/div-a/app"}, Limit: 1}); err != nil {
		t.Fatalf("logs = %#v err=%v", records, err)
	}
	failing := tierAFakeManager(t, nil, map[string]*fakeAWSClient{
		"aws-a": {err: errors.New("a")},
		"aws-b": {err: errors.New("b")},
	})
	if _, err := failing.QueryLogs(ctx, awsstore.LogQuery{LogGroups: []string{"guardian/111111111111/us-east-1/div-a/app"}}); err == nil {
		t.Fatal("expected logs error")
	}

	traceCatalog, err := NewCatalog([]Target{
		{ID: "aws-a", Account: "111111111111", Region: "us-east-1", Endpoint: "http://a", Token: "a", XrayServices: []string{"svc"}},
	}, "trace")
	if err != nil {
		t.Fatal(err)
	}
	fakeB.spans = []awsstore.Span{{TraceID: "t1", SpanID: "s1", Service: "svc"}}
	traceManager := tierAFakeManager(t, traceCatalog, map[string]*fakeAWSClient{"aws-a": fakeB})
	if traces, err := traceManager.QueryTraces(ctx, awsstore.TraceQuery{Service: "svc", Limit: 1}); err != nil || len(traces) != 1 {
		t.Fatalf("traces = %#v err=%v", traces, err)
	}
	traceFailing := tierAFakeManager(t, traceCatalog, map[string]*fakeAWSClient{"aws-a": {err: errors.New("boom")}})
	if _, err := traceFailing.QueryTraces(ctx, awsstore.TraceQuery{Service: "svc"}); err == nil {
		t.Fatal("expected traces error")
	}

	if spans, err := traceManager.GetTrace(ctx, "t1"); err != nil || spans == nil {
		t.Fatalf("spans = %#v err=%v", spans, err)
	}
	if _, err := traceFailing.GetTrace(ctx, "t1"); err == nil {
		t.Fatal("expected trace error")
	}
}

func TestManagerGetTraceMergeAndPartitions(t *testing.T) {
	ctx := context.Background()
	catalog, err := NewCatalog([]Target{
		{
			ID: "aws-a", Account: "111111111111", Region: "us-east-1", Endpoint: "http://a", Token: "a",
			Partitions: []string{"checkout"}, XrayServices: []string{"svc"},
		},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	fake := &fakeAWSClient{spans: []awsstore.Span{
		{TraceID: "t1", SpanID: "s1", Service: "svc", StartTime: now, EndTime: now},
		{TraceID: "t1", SpanID: "s1", Service: "svc", StartTime: now, EndTime: now},
	}}
	manager := tierAFakeManager(t, catalog, map[string]*fakeAWSClient{"aws-a": fake})
	spans, err := manager.GetTrace(ctx, "t1")
	if err != nil || len(spans) != 1 {
		t.Fatalf("spans = %#v err=%v", spans, err)
	}
	if spans[0].Partition != "checkout" || spans[0].Attributes["guardian_partition"] != "checkout" {
		t.Fatalf("span partition = %#v", spans[0])
	}

	// No spans and no error yields ErrNoTargets.
	empty := tierAFakeManager(t, catalog, map[string]*fakeAWSClient{"aws-a": {}})
	if _, err := empty.GetTrace(ctx, "missing"); !errors.Is(err, ErrNoTargets) {
		t.Fatalf("empty trace err = %v", err)
	}
}

func TestManagerLogGroupsForTarget(t *testing.T) {
	catalog := managerTestCatalog(t)
	target := catalog.Targets()[0]
	if groups := logGroupsForTarget(target, nil, catalog); groups != nil {
		t.Fatalf("empty groups = %#v", groups)
	}
	parsed := "guardian/111111111111/us-east-1/div-a/app"
	if groups := logGroupsForTarget(target, []string{parsed, "other/group"}, catalog); len(groups) != 2 {
		t.Fatalf("groups = %#v", groups)
	}
	if groups := logGroupsForTarget(Target{ID: "other", Account: "222222222222"}, []string{parsed}, catalog); len(groups) != 0 {
		t.Fatalf("mismatched groups = %#v", groups)
	}
}

type tierAErrPromClient struct {
	*fakeAWSClient
}

func (c *tierAErrPromClient) PrometheusSeries(context.Context, []string, time.Time, time.Time) (map[string]any, error) {
	return nil, errors.New("series failed")
}

func (c *tierAErrPromClient) PrometheusLabels(context.Context, []string, time.Time, time.Time) (map[string]any, error) {
	return nil, errors.New("labels failed")
}

func (c *tierAErrPromClient) PrometheusLabelValues(context.Context, string, []string, time.Time, time.Time) (map[string]any, error) {
	return nil, errors.New("label values failed")
}
