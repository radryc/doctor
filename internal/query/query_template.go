package query

import (
	"context"
	"sort"
	"strings"
	"time"

	promlabels "github.com/prometheus/prometheus/model/labels"
	promparser "github.com/prometheus/prometheus/promql/parser"
	"github.com/radryc/doctor/internal/access"
	"github.com/radryc/monofs/pkg/authz/policy"
	"github.com/radryc/prefetcher"
)

// normalizePromQLTemplate canonicalizes a metric query into a stable template
// string using PromQL AST matcher sorting + prefetcher literal scrubbing.
func normalizePromQLTemplate(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	expr, err := promparser.NewParser(promparser.Options{}).ParseExpr(trimmed)
	if err != nil {
		return prefetcher.CollapseAndRedact(trimmed)
	}

	promparser.Inspect(expr, func(node promparser.Node, _ []promparser.Node) error {
		switch n := node.(type) {
		case *promparser.VectorSelector:
			sortAndSanitizeMatchers(n.LabelMatchers)
		case *promparser.MatrixSelector:
			if vs, ok := n.VectorSelector.(*promparser.VectorSelector); ok {
				sortAndSanitizeMatchers(vs.LabelMatchers)
			}
		}
		return nil
	})
	return prefetcher.RedactLiterals(expr.String())
}

func sortAndSanitizeMatchers(matchers []*promlabels.Matcher) {
	for _, m := range matchers {
		if m == nil {
			continue
		}
		m.Value = prefetcher.RedactLiterals(m.Value)
	}
	sort.Slice(matchers, func(i, j int) bool {
		if matchers[i] == nil || matchers[j] == nil {
			return matchers[j] != nil
		}
		if matchers[i].Name != matchers[j].Name {
			return matchers[i].Name < matchers[j].Name
		}
		if matchers[i].Type != matchers[j].Type {
			return matchers[i].Type < matchers[j].Type
		}
		return matchers[i].Value < matchers[j].Value
	})
}

func snapWindowSec(d time.Duration) int64 {
	return prefetcher.SnapWindowSec(d)
}

func metricBucketAndTTL(windowSec int64) (bucket time.Duration, ttl time.Duration) {
	return prefetcher.BucketAndTTL(windowSec)
}

func computeTemplateHash(endpoint, template string, windowSec, stepSec int64) string {
	return prefetcher.ComputeTemplateHash(endpoint, template, windowSec, stepSec)
}

// metricScopeInfo returns the canonical cache scope key and a 16-hex-character
// scope hash covering tenant, signal identity filters, and enforced partition
// visibility.
func metricScopeInfo(ctx context.Context, gate *access.PolicyGate, tenant string, id signalIdentity) (scopeKey string, scopeHash string) {
	var visKey string
	if gate != nil && gate.Enforced() {
		visible, restricted := gate.VisiblePartitions(identityFromContext(ctx), policy.SignalMetrics)
		if !restricted {
			visible, restricted = gate.VisiblePartitions(identityFromContext(ctx), policy.SignalLogs)
		}
		visKey = scopeCacheKey(visible, restricted)
	} else {
		visKey = scopeCacheKey(nil, false)
	}
	scopeKey = tenant + "\x00" + id.Partition + "\x00" + id.Intent + "\x00" + id.Asset + visKey
	return scopeKey, prefetcher.HashScope(scopeKey)
}

func buildMetricCacheKey(tenant, endpoint, templateHash string, from, to time.Time, windowSec, stepSec int64, scopeKey string) string {
	return prefetcher.BuildCacheKey("metrics", tenant, endpoint, templateHash, from, to, windowSec, stepSec, scopeKey)
}
