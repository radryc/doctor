package access

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/prometheus/prometheus/model/labels"
	promparser "github.com/prometheus/prometheus/promql/parser"
	"github.com/radryc/monofs/pkg/authz"
)

// ErrMetricsQueryDenied reports a metric query that cannot be safely scoped to
// the caller's allowed partitions. Callers should fail closed (HTTP 403).
var ErrMetricsQueryDenied = errors.New("access: metrics query denied")

// partitionLabel is the canonical metric label for the owning partition.
const partitionLabel = "guardian_partition"

// ScopeMetricsQuery rewrites a PromQL query so every vector selector only reads
// partitions the caller may see. It is a no-op unless metrics enforcement is on.
// It fails closed when the policy is unavailable or a construct cannot be
// scoped safely.
func (g *PolicyGate) ScopeMetricsQuery(id authz.Identity, query string) (string, error) {
	if g == nil || !g.metricsEnforce {
		return query, nil
	}
	allowed, unrestricted, err := g.metricsPartitions(id)
	if err != nil {
		return "", err
	}
	if unrestricted {
		return query, nil
	}
	rewritten, err := RewritePromQLPartitions(query, allowed)
	if err != nil {
		metricsACLDenied.WithLabelValues("").Inc()
		return "", fmt.Errorf("%w: %v", ErrMetricsQueryDenied, err)
	}
	return rewritten, nil
}

// ScopeMetricsSelector rewrites a single Prometheus metric selector (the
// `match[]` parameter used by series and label discovery).
func (g *PolicyGate) ScopeMetricsSelector(id authz.Identity, selector string) (string, error) {
	if g == nil || !g.metricsEnforce {
		return selector, nil
	}
	allowed, unrestricted, err := g.metricsPartitions(id)
	if err != nil {
		return "", err
	}
	if unrestricted {
		return selector, nil
	}
	rewritten, err := RewriteMetricSelectorPartitions(selector, allowed)
	if err != nil {
		metricsACLDenied.WithLabelValues("").Inc()
		return "", fmt.Errorf("%w: %v", ErrMetricsQueryDenied, err)
	}
	return rewritten, nil
}

// MetricsSelectorScope returns a selector that restricts a discovery query to
// the caller's allowed metrics partitions. restricted is false when no
// restriction applies (observe mode, admin, wildcard, or no policy).
func (g *PolicyGate) MetricsSelectorScope(id authz.Identity) (selector string, restricted bool, err error) {
	if g == nil || !g.metricsEnforce {
		return "", false, nil
	}
	allowed, unrestricted, err := g.metricsPartitions(id)
	if err != nil {
		return "", false, err
	}
	if unrestricted {
		return "", false, nil
	}
	return "{" + partitionMatcher(allowed).String() + "}", true, nil
}

func (g *PolicyGate) metricsPartitions(id authz.Identity) (allowed []string, unrestricted bool, err error) {
	if g.IsAdmin(id) {
		return nil, true, nil
	}
	p := g.policy()
	if p == nil {
		metricsACLDenied.WithLabelValues("").Inc()
		return nil, false, fmt.Errorf("%w: access policy unavailable", ErrMetricsQueryDenied)
	}
	names, all := p.VisibleMetricsPartitions(id)
	if all {
		return nil, true, nil
	}
	if len(names) == 0 {
		metricsACLDenied.WithLabelValues("").Inc()
		return nil, false, fmt.Errorf("%w: no metrics partitions granted", ErrMetricsQueryDenied)
	}
	return names, false, nil
}

// RewritePromQLPartitions injects a `guardian_partition=~"<allowed>"` matcher
// into every vector selector of a PromQL expression. It rejects constructs that
// could rewrite the partition label and therefore bypass the matcher.
func RewritePromQLPartitions(query string, allowed []string) (string, error) {
	expr, err := promparser.NewParser(promparser.Options{}).ParseExpr(query)
	if err != nil {
		return "", err
	}
	matcher := partitionMatcher(allowed)
	var rewriteErr error
	promparser.Inspect(expr, func(node promparser.Node, _ []promparser.Node) error {
		switch n := node.(type) {
		case *promparser.VectorSelector:
			n.LabelMatchers = append(n.LabelMatchers, matcher)
		case *promparser.Call:
			if n.Func == nil {
				return nil
			}
			switch n.Func.Name {
			case "label_replace", "label_join":
				if callRewritesLabel(n, partitionLabel) {
					rewriteErr = fmt.Errorf("function %s rewrites %s", n.Func.Name, partitionLabel)
					return rewriteErr
				}
			}
		}
		return nil
	})
	if rewriteErr != nil {
		return "", rewriteErr
	}
	return expr.String(), nil
}

// RewriteMetricSelectorPartitions injects the matcher into one metric selector.
func RewriteMetricSelectorPartitions(selector string, allowed []string) (string, error) {
	matchers, err := promparser.NewParser(promparser.Options{}).ParseMetricSelector(selector)
	if err != nil {
		return "", err
	}
	matchers = append(matchers, partitionMatcher(allowed))
	parts := make([]string, 0, len(matchers))
	for _, m := range matchers {
		parts = append(parts, m.String())
	}
	return "{" + strings.Join(parts, ",") + "}", nil
}

func partitionMatcher(allowed []string) *labels.Matcher {
	return labels.MustNewMatcher(labels.MatchRegexp, partitionLabel, partitionRegex(allowed))
}

// partitionRegex builds an alternation of the allowed partitions. Prometheus
// regex matchers are fully anchored, so the result is escaped and alternated;
// an empty set yields a matcher that never matches.
func partitionRegex(allowed []string) string {
	parts := make([]string, 0, len(allowed))
	for _, p := range allowed {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if p == "*" {
			return ".*"
		}
		parts = append(parts, regexp.QuoteMeta(p))
	}
	if len(parts) == 0 {
		return "$^"
	}
	return strings.Join(parts, "|")
}

// callRewritesLabel reports whether a label_replace/label_join call targets the
// protected label. The destination label is argument index 1 for both.
func callRewritesLabel(call *promparser.Call, label string) bool {
	const dstIndex = 1
	if dstIndex >= len(call.Args) {
		return true // unknown shape: fail closed
	}
	lit, ok := call.Args[dstIndex].(*promparser.StringLiteral)
	if !ok {
		return true // dynamic destination: fail closed
	}
	return lit.Val == label
}
