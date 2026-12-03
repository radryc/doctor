package federation

import (
	"context"
	"errors"
	"testing"
)

func tierAPlannerCatalog(t *testing.T) *Catalog {
	t.Helper()
	catalog, err := NewCatalog([]Target{
		{
			ID: "aws-a", Account: "111111111111", Region: "us-east-1", Partitions: []string{"div-a"},
			Endpoint: "http://a", Token: "a",
			LogGroups:    []string{"guardian/111111111111/us-east-1/div-a/app"},
			MetricNames:  []string{"Invocations"},
			XrayServices: []string{"svc-a"},
		},
		{
			ID: "aws-b", Account: "222222222222", Region: "us-west-2", Partitions: []string{"div-b"},
			Endpoint: "http://b", Token: "b",
			LogGroups:    []string{"guardian/222222222222/us-west-2/div-b/app"},
			MetricNames:  []string{"Other"},
			XrayServices: []string{"svc-b"},
		},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}

func TestPlannerPlanModes(t *testing.T) {
	ctx := context.Background()
	var nilPlanner *Planner
	if plan, err := nilPlanner.Plan(ctx, Query{Signal: SignalMetrics}); err != nil || plan.Mode != PlanReject {
		t.Fatalf("nil plan = %#v err=%v", plan, err)
	}
	if _, err := NewPlanner(nil, 0).Plan(ctx, Query{Signal: SignalMetrics}); err != nil {
		t.Fatal(err)
	}
	if plan, _ := NewPlanner(&Catalog{}, 0).Plan(ctx, Query{Signal: SignalMetrics}); plan.Mode != PlanReject {
		t.Fatalf("empty plan = %#v", plan)
	}

	planner := NewPlanner(tierAPlannerCatalog(t), 2)
	if planner.MaxFanout() != 2 {
		t.Fatalf("max fanout = %d", planner.MaxFanout())
	}
	if NewPlanner(nil, 0).MaxFanout() != 32 {
		t.Fatal("default max fanout")
	}

	cases := []struct {
		name   string
		query  Query
		mode   PlanMode
		target int
	}{
		{"unscoped metrics", Query{Signal: SignalMetrics}, PlanReject, 0},
		{"exact account", Query{Signal: SignalMetrics, Account: "111111111111"}, PlanPull, 1},
		{"account alternative", Query{Signal: SignalMetrics, Expr: `{account=~"111111111111|222222222222"}`}, PlanPull, 2},
		{"account regex", Query{Signal: SignalMetrics, Expr: `Invocations{account=~"111.*"}`}, PlanPull, 1},
		{"region regex", Query{Signal: SignalMetrics, Expr: `{region=~"us-west.*"}`}, PlanPull, 1},
		{"partition regex", Query{Signal: SignalMetrics, Expr: `{partition=~"div-a"}`}, PlanPull, 1},
		{"service", Query{Signal: SignalMetrics, Service: "svc-a"}, PlanPull, 1},
		{"metric index", Query{Signal: SignalMetrics, Expr: `Invocations`}, PlanPull, 1},
		{"logs scope", Query{Signal: SignalLogs, LogGroups: []string{"guardian/111111111111/us-east-1/div-a/app"}}, PlanPull, 1},
		{"logs unscoped", Query{Signal: SignalLogs}, PlanReject, 0},
		{"traces service", Query{Signal: SignalTraces, Service: "svc-a"}, PlanPull, 1},
		{"traces unscoped small", Query{Signal: SignalTraces}, PlanPull, 2},
		{"traces id", Query{Signal: SignalTraces, TraceID: "t1"}, PlanPull, 2},
		{"no targets", Query{Signal: SignalMetrics, Account: "999"}, PlanReject, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := planner.Plan(ctx, tc.query)
			if err != nil {
				t.Fatal(err)
			}
			if plan.Mode != tc.mode || len(plan.Targets) != tc.target {
				t.Fatalf("plan = %#v", plan)
			}
		})
	}

	// Too-broad scoped queries are rejected with a structured error.
	small := NewPlanner(tierAPlannerCatalog(t), 1)
	plan, err := small.Plan(ctx, Query{Signal: SignalMetrics, Expr: `{account=~"111111111111|222222222222"}`})
	if err != nil || plan.Mode != PlanReject || plan.Matched != 2 {
		t.Fatalf("too broad = %#v err=%v", plan, err)
	}
	if err := small.CheckScope(ctx, Query{Signal: SignalMetrics, Expr: `{account=~"111111111111|222222222222"}`}); !errors.Is(err, ErrTooBroad) {
		t.Fatalf("scope err = %v", err)
	}
	if err := small.CheckScope(ctx, Query{Signal: SignalMetrics, Account: "111111111111"}); err != nil {
		t.Fatal(err)
	}

	// Large catalogs require a scope for trace IDs.
	largeTargets := make([]Target, 0, 3)
	for i, id := range []string{"a", "b", "c"} {
		largeTargets = append(largeTargets, Target{
			ID: id, Account: id, Region: "us-east-1", Endpoint: "http://" + id, Token: id,
		})
		_ = i
	}
	large, err := NewCatalog(largeTargets, "large")
	if err != nil {
		t.Fatal(err)
	}
	largePlanner := NewPlanner(large, 2)
	if plan, _ := largePlanner.Plan(ctx, Query{Signal: SignalTraces, TraceID: "t"}); plan.Mode != PlanReject {
		t.Fatalf("large trace plan = %#v", plan)
	}
	if plan, _ := largePlanner.Plan(ctx, Query{Signal: SignalTraces}); plan.Mode != PlanReject {
		t.Fatalf("large trace plan = %#v", plan)
	}
	if plan, _ := largePlanner.Plan(ctx, Query{Signal: SignalMetrics, Expr: "MissingMetric"}); plan.Mode != PlanReject {
		t.Fatalf("metric fallback = %#v", plan)
	}
}

func TestPlannerLogGroupFallback(t *testing.T) {
	ctx := context.Background()
	// A catalog without log-group metadata parses guardian/account/region/partition.
	catalog, err := NewCatalog([]Target{
		{ID: "aws-a", Account: "111111111111", Region: "us-east-1", Partitions: []string{"div-a"}, Endpoint: "http://a", Token: "a"},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	planner := NewPlanner(catalog, 4)
	plan, err := planner.Plan(ctx, Query{Signal: SignalLogs, LogGroups: []string{"guardian/111111111111/us-east-1/div-a/app"}})
	if err != nil || plan.Mode != PlanPull || len(plan.Targets) != 1 {
		t.Fatalf("fallback plan = %#v err=%v", plan, err)
	}
	if plan, _ := planner.Plan(ctx, Query{Signal: SignalLogs, LogGroups: []string{"unparseable"}}); plan.Mode != PlanReject {
		t.Fatalf("unparseable plan = %#v", plan)
	}
}

func TestPlannerHelpers(t *testing.T) {
	ctx := context.Background()
	catalog := tierAPlannerCatalog(t)
	planner := NewPlanner(catalog, 4)

	pred := Predicates{}
	prometheusPredicates(`Invocations{account!="x",region=~".*",partition="div-a"}`, &pred)
	if len(pred.Partitions) != 1 || len(pred.Accounts) != 0 || len(pred.RegionRE) != 0 {
		t.Fatalf("predicates = %#v", pred)
	}
	pred = Predicates{}
	addMatcher(&pred, nil)
	if !pred.empty() {
		t.Fatalf("nil matcher = %#v", pred)
	}
	addExactPredicate(&pred, "account", "")
	if !pred.empty() {
		t.Fatalf("empty exact = %#v", pred)
	}
	addRegexPredicate(&pred, "unknown", "x")
	if !pred.empty() {
		t.Fatalf("unknown regex = %#v", pred)
	}

	// Wildcard log group regex remains a scope.
	pred = Predicates{}
	addRegexPredicate(&pred, "log_group", ".*")
	if len(pred.LogGroupRE) != 1 {
		t.Fatalf("wildcard = %#v", pred)
	}

	// Alternations with wildcards are not simple.
	if _, ok := simpleAlternation("a.*|b"); ok {
		t.Fatal("wildcard alternation should not be simple")
	}
	if _, ok := simpleAlternation("plain"); ok {
		t.Fatal("no alternation should not be simple")
	}
	if items, ok := simpleAlternation("a|b"); !ok || len(items) != 2 {
		t.Fatalf("simple alternation = %#v %v", items, ok)
	}

	// Trace and log matchers.
	pred = Predicates{}
	traceQLPredicates(`trace_id="t1" service="svc-a"`, &pred)
	if pred.TraceID != "t1" || len(pred.Services) != 1 {
		t.Fatalf("trace pred = %#v", pred)
	}
	pred = Predicates{}
	logQLPredicates(`{service=~"svc-.*",partition=~"div-a|div-b"}`, &pred)
	if len(pred.ServiceRE) != 1 || len(pred.Partitions) != 2 {
		t.Fatalf("log pred = %#v", pred)
	}
	pred = Predicates{}
	logQLPredicates(`{account!="x",region!~"y"}`, &pred)
	if !pred.empty() {
		t.Fatalf("negative log pred = %#v", pred)
	}

	// Plan by trace expression on a small catalog.
	if plan, _ := planner.Plan(ctx, Query{Signal: SignalTraces, Expr: `trace_id="t1"`}); plan.Mode != PlanPull {
		t.Fatalf("trace expr plan = %#v", plan)
	}

	// Scope error classification.
	if !errors.Is(scopeError(ErrTooBroad.Error()), ErrTooBroad) {
		t.Fatal("too broad classification")
	}
	if !errors.Is(scopeError(ErrNoTargets.Error()), ErrNoTargets) {
		t.Fatal("no targets classification")
	}
	if !errors.Is(scopeError("other"), ErrScopeRequired) {
		t.Fatal("scope required classification")
	}

	if got := intersectTargets(nil, catalog.Targets()); got != nil {
		t.Fatalf("empty intersect = %#v", got)
	}
	left := catalog.Targets()
	if got := intersectTargets(left, nil); len(got) != len(left) {
		t.Fatalf("nil intersect = %#v", got)
	}
	if got := intersectTargets(left, []Target{left[0]}); len(got) != 1 {
		t.Fatalf("intersect = %#v", got)
	}

	if account, region, partition, ok := parseGuardianLogGroup("x/guardian/1/us-east-1/div-a/app"); !ok || account != "1" || region != "us-east-1" || partition != "div-a" {
		t.Fatalf("parse = %q %q %q %v", account, region, partition, ok)
	}
	if _, _, _, ok := parseGuardianLogGroup("not-guardian"); ok {
		t.Fatal("invalid log group parsed")
	}
	if normalizeLabelName("unknown") != "" {
		t.Fatal("unknown label normalized")
	}
}
