package access

import (
	"errors"
	"strings"
	"testing"

	"github.com/radryc/monofs/pkg/authz"
)

func TestRewritePromQLPartitionsInjectsMatcher(t *testing.T) {
	cases := []string{
		"up",
		"sum(rate(http_requests_total[5m]))",
		`{__name__=~".+"}`,
		"absent(up)",
		"topk(3, up) or up",
	}
	for _, q := range cases {
		out, err := RewritePromQLPartitions(q, []string{"part-a", "part-b"})
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if !strings.Contains(out, "guardian_partition=~") {
			t.Fatalf("%s: rewritten query missing matcher: %s", q, out)
		}
		if !strings.Contains(out, "part-a") || !strings.Contains(out, "part-b") {
			t.Fatalf("%s: rewritten query missing partitions: %s", q, out)
		}
	}
}

func TestRewritePromQLPartitionsRejectsPartitionRewrite(t *testing.T) {
	_, err := RewritePromQLPartitions(`label_replace(up, "guardian_partition", "$1", "instance", "(.*)")`, []string{"part-a"})
	if err == nil {
		t.Fatal("expected rejection of label_replace targeting guardian_partition")
	}
	if _, err := RewritePromQLPartitions(`label_replace(up, "host", "$1", "instance", "(.*)")`, []string{"part-a"}); err != nil {
		t.Fatalf("label_replace on another label should be allowed: %v", err)
	}
	if _, err := RewritePromQLPartitions(`label_join(up, "guardian_partition", "-", "a", "b")`, []string{"part-a"}); err == nil {
		t.Fatal("expected rejection of label_join targeting guardian_partition")
	}
}

func TestRewriteMetricSelectorPartitions(t *testing.T) {
	out, err := RewriteMetricSelectorPartitions(`{service="api"}`, []string{"part-a"})
	if err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	if !strings.Contains(out, "guardian_partition") || !strings.Contains(out, "part-a") {
		t.Fatalf("selector missing matcher: %s", out)
	}
}

func TestRewriteEscapesPartitionNames(t *testing.T) {
	out, err := RewritePromQLPartitions("up", []string{"a.b"})
	if err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	if !strings.Contains(out, `a\\.b`) {
		t.Fatalf("partition name not escaped: %s", out)
	}
}

func TestRewriteRejectsInvalidQuery(t *testing.T) {
	if _, err := RewritePromQLPartitions("sum(", []string{"part-a"}); err == nil {
		t.Fatal("expected parse error for invalid query")
	}
}

func TestScopeMetricsQueryEnforce(t *testing.T) {
	gate := newMetricsGate(t, true)
	viewer := authz.Identity{Subject: "viewer", Email: "viewer@example.com"}
	out, err := gate.ScopeMetricsQuery(viewer, "up")
	if err != nil {
		t.Fatalf("scope: %v", err)
	}
	if !strings.Contains(out, "part-a") {
		t.Fatalf("expected part-a scope: %s", out)
	}

	admin := authz.Identity{Subject: "admin", Email: "admin@example.com"}
	out, err = gate.ScopeMetricsQuery(admin, "up")
	if err != nil || out != "up" {
		t.Fatalf("admin should be unchanged: %q %v", out, err)
	}
}

func TestScopeMetricsQueryObserveNoop(t *testing.T) {
	gate := newMetricsGate(t, false)
	viewer := authz.Identity{Subject: "viewer", Email: "viewer@example.com"}
	out, err := gate.ScopeMetricsQuery(viewer, "up")
	if err != nil || out != "up" {
		t.Fatalf("observe mode must not rewrite: %q %v", out, err)
	}
}

func TestScopeMetricsQueryNoAccess(t *testing.T) {
	gate := newMetricsGate(t, true)
	none := authz.Identity{Subject: "nom", Email: "nom@example.com"} // no metrics scope
	if _, err := gate.ScopeMetricsQuery(none, "up"); !errors.Is(err, ErrMetricsQueryDenied) {
		t.Fatalf("got %v, want ErrMetricsQueryDenied", err)
	}
}

func TestScopeMetricsSelectorDefault(t *testing.T) {
	gate := newMetricsGate(t, true)
	viewer := authz.Identity{Subject: "viewer", Email: "viewer@example.com"}
	selector, restricted, err := gate.MetricsSelectorScope(viewer)
	if err != nil {
		t.Fatalf("scope: %v", err)
	}
	if !restricted || !strings.Contains(selector, "part-a") {
		t.Fatalf("expected restricted selector with part-a, got %q restricted=%v", selector, restricted)
	}
}
