package ruler

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/segment"
)

type capturingQuerier struct {
	query string
	data  map[string]any
	calls int
}

func (c *capturingQuerier) PromInstant(_ context.Context, query string, _ time.Time) (map[string]any, bool, error) {
	c.query = query
	c.calls++
	return c.data, false, nil
}

type discardWriter struct{}

func (discardWriter) WriteMetrics(context.Context, []segment.MetricPointRecord) error { return nil }

func TestEvaluatorScopesRuleToPartition(t *testing.T) {
	q := &capturingQuerier{data: vector(sample(map[string]string{"service": "api"}, "1"))}
	e := &Evaluator{Querier: q, Writer: &fakeWriter{}, ScopePartition: true}
	group := Group{Name: "g", Partition: "payments", Rules: []Rule{{Record: "r", Expr: "up"}}}

	res := e.EvaluateRuleAt(context.Background(), group, group.Rules[0], time.Unix(1700000000, 0))
	if res.Error != "" {
		t.Fatalf("eval error: %s", res.Error)
	}
	if !strings.Contains(q.query, "guardian_partition") || !strings.Contains(q.query, "payments") {
		t.Fatalf("query not scoped to partition: %q", q.query)
	}
}

func TestEvaluatorDoesNotScopeWhenDisabled(t *testing.T) {
	q := &capturingQuerier{}
	e := &Evaluator{Querier: q, Writer: &fakeWriter{}}
	group := Group{Name: "g", Partition: "payments", Rules: []Rule{{Record: "r", Expr: "up"}}}

	e.EvaluateRuleAt(context.Background(), group, group.Rules[0], time.Unix(1700000000, 0))
	if q.query != "up" {
		t.Fatalf("query = %q, want the unscoped expression", q.query)
	}
}

func TestEvaluatorRejectsUnscopableRule(t *testing.T) {
	q := &capturingQuerier{}
	e := &Evaluator{Querier: q, Writer: &fakeWriter{}, ScopePartition: true}
	group := Group{Name: "g", Partition: "payments", Rules: []Rule{{
		Record: "r",
		Expr:   `label_replace(up, "guardian_partition", "$1", "x", "(.*)")`,
	}}}

	res := e.EvaluateRuleAt(context.Background(), group, group.Rules[0], time.Unix(1700000000, 0))
	if res.Error == "" {
		t.Fatal("expected a scope error for a rule that rewrites guardian_partition")
	}
	if q.calls != 0 {
		t.Fatalf("querier must not be called, got %d calls (%q)", q.calls, q.query)
	}
}

func TestEvaluatorEmptyPartitionIsUnscoped(t *testing.T) {
	q := &capturingQuerier{}
	e := &Evaluator{Querier: q, Writer: &fakeWriter{}, ScopePartition: true}
	group := Group{Name: "g", Rules: []Rule{{Record: "r", Expr: "up"}}}

	e.EvaluateRuleAt(context.Background(), group, group.Rules[0], time.Unix(1700000000, 0))
	if q.query != "up" {
		t.Fatalf("empty partition must not scope: %q", q.query)
	}
}

func BenchmarkEvaluateRuleScoped(b *testing.B) {
	q := &capturingQuerier{data: vector(sample(map[string]string{"service": "api"}, "1"))}
	e := &Evaluator{Querier: q, Writer: discardWriter{}, ScopePartition: true}
	group := Group{Name: "g", Partition: "payments", Rules: []Rule{{
		Record: "r",
		Expr:   "sum(rate(http_requests_total[5m]))",
	}}}
	at := time.Unix(1700000000, 0)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = e.EvaluateRuleAt(context.Background(), group, group.Rules[0], at)
	}
}

func BenchmarkScopeRuleExpression(b *testing.B) {
	expr := "sum by (service) (rate(http_requests_total{service=~\".*\"}[5m]))"
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := rewriteRuleToPartition(expr, "payments"); err != nil {
			b.Fatal(err)
		}
	}
}
