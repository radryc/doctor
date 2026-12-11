package access

import (
	"strings"
	"testing"

	"github.com/prometheus/prometheus/model/labels"
	promparser "github.com/prometheus/prometheus/promql/parser"
)

// hasVectorSelector reports whether the parsed expression reads any series.
func hasVectorSelector(expr promparser.Expr) bool {
	found := false
	promparser.Inspect(expr, func(node promparser.Node, _ []promparser.Node) error {
		if _, ok := node.(*promparser.VectorSelector); ok {
			found = true
		}
		return nil
	})
	return found
}

func parseExpr(t *testing.T, query string) promparser.Expr {
	t.Helper()
	expr, err := promparser.NewParser(promparser.Options{}).ParseExpr(query)
	if err != nil {
		t.Fatalf("parse %q: %v", query, err)
	}
	return expr
}

func partitionMatcherFromExpr(t *testing.T, query string) *labels.Matcher {
	t.Helper()
	var found *labels.Matcher
	promparser.Inspect(parseExpr(t, query), func(node promparser.Node, _ []promparser.Node) error {
		if vs, ok := node.(*promparser.VectorSelector); ok {
			for _, m := range vs.LabelMatchers {
				if m.Name == partitionLabel {
					found = m
				}
			}
		}
		return nil
	})
	if found == nil {
		t.Fatalf("no %s matcher in %q", partitionLabel, query)
	}
	return found
}

// TestRewritePartitionNamesMatchLiterally guards against regex injection: a
// partition name containing regex metacharacters must match itself and not a
// sibling.
func TestRewritePartitionNamesMatchLiterally(t *testing.T) {
	names := []string{"a.b", "a|b", "a(b", `a\b`, "a?b", "a*b", "a[b]", "a{1}"}
	for _, name := range names {
		out, err := RewritePromQLPartitions("up", []string{name})
		if err != nil {
			t.Fatalf("%q: rewrite: %v", name, err)
		}
		matcher := partitionMatcherFromExpr(t, out)
		if !matcher.Matches(name) {
			t.Fatalf("%q: matcher does not match the literal name: %s", name, matcher.String())
		}
		if matcher.Matches(name + "x") {
			t.Fatalf("%q: matcher over-matches %q: %s", name, name+"x", matcher.String())
		}
	}
}

func FuzzRewritePromQLPartitions(f *testing.F) {
	for _, seed := range []string{
		"up",
		"sum(rate(http_requests_total[5m]))",
		`{__name__=~".+"}`,
		"absent(up)",
		`label_replace(up, "x", "$1", "y", "(.*)")`,
		`topk(3, up) or up`,
		"vector(1)",
		"1",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, query string) {
		expr, err := promparser.NewParser(promparser.Options{}).ParseExpr(query)
		if err != nil {
			return // invalid input: the rewriter must accept the same parse errors
		}
		out, err := RewritePromQLPartitions(query, []string{"a", "b"})
		if err != nil {
			// Only a label_replace/label_join targeting the partition label may
			// be rejected; anything else is a bug.
			if !strings.Contains(err.Error(), partitionLabel) {
				t.Fatalf("unexpected rejection for %q: %v", query, err)
			}
			return
		}
		if _, perr := promparser.NewParser(promparser.Options{}).ParseExpr(out); perr != nil {
			t.Fatalf("rewritten query does not parse: %q -> %q: %v", query, out, perr)
		}
		if hasVectorSelector(expr) && !strings.Contains(out, partitionLabel) {
			t.Fatalf("rewritten query lost the partition matcher: %q -> %q", query, out)
		}
	})
}

func FuzzRewriteMetricSelectorPartitions(f *testing.F) {
	for _, seed := range []string{`{service="api"}`, `up{job="x"}`, `{__name__=~".+"}`} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, selector string) {
		out, err := RewriteMetricSelectorPartitions(selector, []string{"a.b", "c"})
		if err != nil {
			return
		}
		matchers, perr := promparser.NewParser(promparser.Options{}).ParseMetricSelector(out)
		if perr != nil {
			t.Fatalf("rewritten selector does not parse: %q -> %q: %v", selector, out, perr)
		}
		found := false
		for _, m := range matchers {
			if m.Name == partitionLabel {
				found = true
				if !m.Matches("a.b") || !m.Matches("c") || m.Matches("other") {
					t.Fatalf("partition matcher wrong: %s", m.String())
				}
			}
		}
		if !found {
			t.Fatalf("selector missing matcher: %q -> %q", selector, out)
		}
	})
}
