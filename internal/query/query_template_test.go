package query

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/radryc/monofs/pkg/authz"
)

func TestNormalizePromQLTemplate(t *testing.T) {
	t.Run("sorts label matchers and normalizes whitespace", func(t *testing.T) {
		q1 := `  sum( rate( http_requests_total{service="checkout", env="prod", method="GET"}[5m] ) ) `
		q2 := `sum(rate(http_requests_total{method="GET",env="prod",service="checkout"}[5m]))`
		t1 := normalizePromQLTemplate(q1)
		t2 := normalizePromQLTemplate(q2)
		if t1 == "" || t1 != t2 {
			t.Fatalf("expected identical normalized templates, got %q vs %q", t1, t2)
		}
	})

	t.Run("replaces uuid hex and sensitive literals", func(t *testing.T) {
		raw := `http_requests_total{trace_id="123e4567-e89b-12d3-a456-426614174000",session="0123456789abcdef0123",owner="alice@example.com",auth="Bearer secret_abc123"}`
		got := normalizePromQLTemplate(raw)
		for _, forbidden := range []string{"123e4567", "0123456789abcdef", "alice@example.com", "secret_abc123"} {
			if strings.Contains(got, forbidden) {
				t.Fatalf("normalized template leaked %q: %s", forbidden, got)
			}
		}
		if !strings.Contains(got, "<ID>") || !strings.Contains(got, "<EMAIL>") || !strings.Contains(got, "<REDACTED>") {
			t.Fatalf("expected <ID>, <EMAIL>, <REDACTED> placeholders in %s", got)
		}
	})

	t.Run("non-PromQL fallback collapses whitespace and redacts", func(t *testing.T) {
		raw := "  custom.metric.token=supersecret   123e4567-e89b-12d3-a456-426614174000  "
		got := normalizePromQLTemplate(raw)
		if strings.Contains(got, "supersecret") || strings.Contains(got, "123e4567") {
			t.Fatalf("fallback normalization leaked literal: %s", got)
		}
		if got != "custom.metric.token=<REDACTED> <ID>" {
			t.Fatalf("unexpected fallback normalization: %q", got)
		}
	})

	t.Run("empty input returns empty string", func(t *testing.T) {
		if got := normalizePromQLTemplate("   "); got != "" {
			t.Fatalf("expected empty string, got %q", got)
		}
	})
}

func TestSnapWindowSecAndBuckets(t *testing.T) {
	cases := []struct {
		dur        time.Duration
		wantSec    int64
		wantBucket time.Duration
		wantTTL    time.Duration
	}{
		{0, 0, 15 * time.Second, 30 * time.Second},
		{-5 * time.Minute, 0, 15 * time.Second, 30 * time.Second},
		{45 * time.Second, 60, 15 * time.Second, 30 * time.Second},
		{4 * time.Minute, 300, 15 * time.Second, 30 * time.Second},
		{15 * time.Minute, 900, 15 * time.Second, 30 * time.Second},
		{55 * time.Minute, 3600, 15 * time.Second, 30 * time.Second},
		{6 * time.Hour, 21600, 60 * time.Second, 120 * time.Second},
		{24 * time.Hour, 86400, 60 * time.Second, 120 * time.Second},
		{7 * 24 * time.Hour, 604800, 300 * time.Second, 300 * time.Second},
	}
	for _, tc := range cases {
		gotSec := snapWindowSec(tc.dur)
		if gotSec != tc.wantSec {
			t.Fatalf("snapWindowSec(%v) = %d, want %d", tc.dur, gotSec, tc.wantSec)
		}
		bucket, ttl := metricBucketAndTTL(gotSec)
		if bucket != tc.wantBucket || ttl != tc.wantTTL {
			t.Fatalf("metricBucketAndTTL(%d) = (%v, %v), want (%v, %v)", gotSec, bucket, ttl, tc.wantBucket, tc.wantTTL)
		}
	}
}

func TestComputeTemplateHash(t *testing.T) {
	h1 := computeTemplateHash("/api/v1/query_range", `rate(cpu_seconds_total[5m])`, 3600, 60)
	h2 := computeTemplateHash("/api/v1/query_range", `rate(cpu_seconds_total[5m])`, 3600, 60)
	h3 := computeTemplateHash("/api/v1/query_range", `rate(cpu_seconds_total[5m])`, 86400, 60)
	h4 := computeTemplateHash("/api/v1/query", `rate(cpu_seconds_total[5m])`, 3600, 60)

	if len(h1) != 16 || h1 != h2 {
		t.Fatalf("expected stable 16-char hash, got %q vs %q", h1, h2)
	}
	if h1 == h3 || h1 == h4 {
		t.Fatalf("expected distinct hashes across window/endpoint: h1=%s h3=%s h4=%s", h1, h3, h4)
	}
}

func TestMetricScopeInfoAndCacheKey(t *testing.T) {
	gate := newAuditTestPolicyGate(t, true)

	ctxViewer := authz.ContextWithIdentity(context.Background(), authz.Identity{Subject: "viewer", Email: "viewer@example.com"})
	ctxAdmin := authz.ContextWithIdentity(context.Background(), authz.Identity{Subject: "admin", Email: "admin@example.com"})

	scopeA, hashA := metricScopeInfo(ctxViewer, gate, "tenant-1", signalIdentity{})
	scopeB, hashB := metricScopeInfo(ctxAdmin, gate, "tenant-1", signalIdentity{})
	scopeTenant2, _ := metricScopeInfo(ctxViewer, gate, "tenant-2", signalIdentity{})
	scopePart, _ := metricScopeInfo(ctxViewer, gate, "tenant-1", signalIdentity{Partition: "aws-x", Intent: "api"})

	if scopeA == scopeB || hashA == hashB {
		t.Fatalf("expected distinct scope for viewer vs admin: %q vs %q", scopeA, scopeB)
	}
	if scopeA == scopeTenant2 || scopeA == scopePart {
		t.Fatalf("expected distinct scope across tenant/identity: %q vs %q vs %q", scopeA, scopeTenant2, scopePart)
	}

	t1 := time.Date(2026, 11, 29, 9, 0, 2, 0, time.UTC)
	t2 := time.Date(2026, 11, 29, 9, 0, 11, 0, time.UTC)
	k1 := buildMetricCacheKey("tenant-1", "/api/v1/query_range", "abcd1234", t1, t1.Add(time.Hour), 3600, 60, scopeA)
	k2 := buildMetricCacheKey("tenant-1", "/api/v1/query_range", "abcd1234", t2, t2.Add(time.Hour), 3600, 60, scopeA)
	if k1 != k2 {
		t.Fatalf("expected 15s bucket alignment to produce identical cache keys: %q vs %q", k1, k2)
	}
}
