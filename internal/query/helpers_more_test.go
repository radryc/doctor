package query

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/segment"
	"github.com/radryc/doctor/internal/telemetrylabels"
)

func series(labels map[string]string) map[string]any {
	return map[string]any{"metric": labels, "value": []any{float64(1), "1"}}
}

func TestFilterPrometheusData(t *testing.T) {
	t.Parallel()

	newData := func() map[string]any {
		return map[string]any{"result": []any{
			series(map[string]string{telemetrylabels.Partition: "p1", telemetrylabels.Intent: "api"}),
			series(map[string]string{telemetrylabels.Source: "aws", telemetrylabels.Partition: "p2"}),
			series(map[string]string{telemetrylabels.Source: "aws", telemetrylabels.AWSAccount: "123"}),
			"junk",
		}}
	}

	if got := filterPrometheusDataByPartition(newData(), ""); len(got["result"].([]any)) != 4 {
		t.Fatalf("empty partition changed data")
	}
	if got := filterPrometheusDataByPartition(newData(), "p1"); len(got["result"].([]any)) != 2 {
		t.Fatalf("p1 result = %+v", got["result"])
	}
	if got := filterPrometheusDataByPartition(newData(), "p2"); len(got["result"].([]any)) != 2 {
		t.Fatalf("p2 result = %+v", got["result"])
	}

	canonical := func(account, region, current string) string {
		if account == "123" {
			return "p1"
		}
		return ""
	}
	if got := filterPrometheusDataByPartitionWith(newData(), "p1", canonical); len(got["result"].([]any)) != 2 {
		t.Fatalf("canonical result = %+v", got["result"])
	}

	if got := filterPrometheusDataByLabel(newData(), "api", telemetrylabels.Intent); len(got["result"].([]any)) != 1 {
		t.Fatalf("label result = %+v", got["result"])
	}
	if got := filterPrometheusDataByLabel(newData(), "", telemetrylabels.Intent); len(got["result"].([]any)) != 4 {
		t.Fatalf("empty label changed data")
	}

	req := httptest.NewRequest(http.MethodGet, "/?partition=p1&intent=api&asset=", nil)
	if got := filterPrometheusDataByIdentity(req, newData()); len(got["result"].([]any)) != 1 {
		t.Fatalf("identity result = %+v", got["result"])
	}
}

func TestPrometheusSeriesHelpers(t *testing.T) {
	t.Parallel()

	labels, source := prometheusSeriesLabels(series(map[string]string{"source": "aws", "a": "b"}))
	if source != "aws" || labels["a"] != "b" {
		t.Fatalf("labels = %v, source = %q", labels, source)
	}
	labels, source = prometheusSeriesLabels(map[string]any{"metric": map[string]any{"source": "aws", "n": 1}})
	if source != "aws" || len(labels) != 1 {
		t.Fatalf("map labels = %v, source = %q", labels, source)
	}
	if labels, source := prometheusSeriesLabels(map[string]any{}); len(labels) != 0 || source != "" {
		t.Fatalf("missing labels = %v, %q", labels, source)
	}

	response := map[string]any{"data": map[string]any{"result": []any{}}}
	if extractPrometheusData(response) == nil {
		t.Fatal("extractPrometheusData = nil")
	}
	if extractPrometheusData(nil) != nil {
		t.Fatal("extractPrometheusData(nil) != nil")
	}
	list := extractPrometheusStringList(map[string]any{"data": []any{"a", 1, "b"}})
	if len(list) != 2 {
		t.Fatalf("string list = %v", list)
	}
	seriesOut := extractPrometheusSeries(map[string]any{"data": map[string]any{"result": []any{
		map[string]any{"metric": map[string]any{"a": "b"}},
	}}})
	if len(seriesOut) != 1 || seriesOut[0]["source"] != "aws" {
		t.Fatalf("series = %+v", seriesOut)
	}
	if !prometheusResultEmpty(map[string]any{"result": []any{}}) {
		t.Fatal("empty result not detected")
	}
	if prometheusResultEmpty(map[string]any{"result": []any{series(nil)}}) {
		t.Fatal("non-empty result detected as empty")
	}

	if got := sortedStrings(map[string]struct{}{"b": {}, "a": {}}); len(got) != 2 || got[0] != "a" {
		t.Fatalf("sortedStrings = %v", got)
	}
}

func TestResultCacheHelpers(t *testing.T) {
	t.Setenv("DOCTOR_QUERY_CACHE_TTL", "")
	if got := queryCacheTTLFromEnv(); got != 15*time.Second {
		t.Fatalf("default ttl = %v", got)
	}
	t.Setenv("DOCTOR_QUERY_CACHE_TTL", "2s")
	if got := queryCacheTTLFromEnv(); got != 2*time.Second {
		t.Fatalf("env ttl = %v", got)
	}
	t.Setenv("DOCTOR_QUERY_CACHE_TTL", "bad")
	if got := queryCacheTTLFromEnv(); got != 0 {
		t.Fatalf("bad ttl = %v", got)
	}
	t.Setenv("DOCTOR_QUERY_CACHE_TTL", "-1s")
	if got := queryCacheTTLFromEnv(); got != 0 {
		t.Fatalf("negative ttl = %v", got)
	}

	logs := []segment.LogRecord{{Attributes: map[string]string{"a": "b"}, ResourceAttributes: map[string]string{"r": "s"}}}
	clonedLogs := cloneLogRecords(logs)
	clonedLogs[0].Attributes["a"] = "mutated"
	if logs[0].Attributes["a"] != "b" {
		t.Fatal("cloneLogRecords aliased attributes")
	}
	if cloneLogRecords(nil) != nil {
		t.Fatal("cloneLogRecords(nil) != nil")
	}

	traces := []segment.TraceRecord{{
		Attributes:         map[string]string{"a": "b"},
		ResourceAttributes: map[string]string{"r": "s"},
		Events:             []segment.TraceEvent{{Attributes: map[string]string{"e": "f"}}},
	}}
	clonedTraces := cloneTraceRecords(traces)
	clonedTraces[0].Attributes["a"] = "mutated"
	clonedTraces[0].Events[0].Attributes["e"] = "mutated"
	if traces[0].Attributes["a"] != "b" || traces[0].Events[0].Attributes["e"] != "f" {
		t.Fatal("cloneTraceRecords aliased data")
	}

	if cloneStringMap(nil) != nil {
		t.Fatal("cloneStringMap(nil) != nil")
	}

	bucket := cacheBucket(time.Date(2026, 1, 1, 0, 0, 14, 0, time.UTC))
	if bucket != "2026-01-01T00:00:00Z" {
		t.Fatalf("cacheBucket = %q", bucket)
	}
	if got := scopeCacheKey([]string{"b", "a"}, true); got != "\x00scope=a,b" {
		t.Fatalf("scope key = %q", got)
	}
	if got := scopeCacheKey(nil, true); got != "\x00scope=none" {
		t.Fatalf("empty scope key = %q", got)
	}
	if got := scopeCacheKey([]string{"a"}, false); got != "\x00scope=all" {
		t.Fatalf("unrestricted key = %q", got)
	}
}

func TestResultCacheGetOrLoad(t *testing.T) {
	t.Parallel()

	cache := newResultCache(time.Minute)
	var loads atomic.Int32
	load := func(context.Context) (any, error) {
		loads.Add(1)
		return "value", nil
	}
	first, err := cache.getOrLoad(context.Background(), "k", load)
	if err != nil || first != "value" {
		t.Fatalf("first = %v, %v", first, err)
	}
	second, err := cache.getOrLoad(context.Background(), "k", load)
	if err != nil || second != "value" || loads.Load() != 1 {
		t.Fatalf("second = %v, %v, loads=%d", second, err, loads.Load())
	}

	if _, err := cache.getOrLoad(context.Background(), "err", func(context.Context) (any, error) {
		return nil, errors.New("boom")
	}); err == nil {
		t.Fatal("error was swallowed")
	}

	// A fresh error falls back to a stale value for up to two minutes.
	cache.mu.Lock()
	cache.entries["stale"] = resultCacheEntry{value: "old", storedAt: time.Now().Add(-time.Minute), expiresAt: time.Now().Add(-time.Second)}
	cache.mu.Unlock()
	if got, err := cache.getOrLoad(context.Background(), "stale", func(context.Context) (any, error) {
		return nil, errors.New("boom")
	}); err != nil || got != "old" {
		t.Fatalf("stale = %v, %v", got, err)
	}

	var nilCache *resultCache
	if got, err := nilCache.getOrLoad(context.Background(), "k", load); err != nil || got != "value" {
		t.Fatalf("nil cache = %v, %v", got, err)
	}

	small := newResultCacheWithLimit(time.Minute, 1)
	small.mu.Lock()
	small.entries["a"] = resultCacheEntry{expiresAt: time.Now().Add(time.Minute)}
	small.entries["b"] = resultCacheEntry{expiresAt: time.Now().Add(time.Minute)}
	small.pruneLocked(time.Now())
	if len(small.entries) != 1 {
		t.Fatalf("pruned entries = %d", len(small.entries))
	}
}

func TestSameOriginAndMutationGuard(t *testing.T) {
	t.Parallel()

	if !sameOrigin("https://example.com/path", "example.com") {
		t.Fatal("sameOrigin rejected a same origin")
	}
	if sameOrigin("https://other.com", "example.com") || sameOrigin("not a url", "example.com") {
		t.Fatal("sameOrigin accepted a different origin")
	}

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	guard := withMutationOriginCheck(next)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	guard.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/", nil)
	req.Host = "example.com"
	req.Header.Set("Origin", "https://example.com")
	rec = httptest.NewRecorder()
	guard.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("same-origin POST = %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/", nil)
	req.Host = "example.com"
	req.Header.Set("Origin", "https://evil.com")
	rec = httptest.NewRecorder()
	guard.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin POST = %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/", nil)
	req.Host = "example.com"
	req.Header.Set("Referer", "https://example.com/x")
	rec = httptest.NewRecorder()
	guard.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("referer POST = %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/", nil)
	req.Host = "example.com"
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec = httptest.NewRecorder()
	guard.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("sec-fetch POST = %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/", nil)
	req.Host = "example.com"
	req.AddCookie(&http.Cookie{Name: "session", Value: "x"})
	rec = httptest.NewRecorder()
	guard.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cookie POST without origin = %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/", nil)
	req.Host = "example.com"
	req.Header.Set("Authorization", "Bearer token")
	rec = httptest.NewRecorder()
	guard.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("bearer POST = %d", rec.Code)
	}
}

func TestBodyLimit(t *testing.T) {
	t.Parallel()

	handler := withBodyLimit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body == nil {
			t.Fatal("body is nil")
		}
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("body"))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST = %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d", rec.Code)
	}
}

func TestAWSMappingHelpers(t *testing.T) {
	t.Parallel()

	if got := awsPartition("us-east-1", "123"); got == "" {
		t.Fatal("awsPartition returned empty")
	}
	plan := lokiPlan{
		selector:    `{source="aws"}`,
		lineFilters: []lokiLineFilter{{op: "|=", value: "error"}, {op: "!=", value: "debug"}},
	}
	pushdown := logPushdown(plan)
	if pushdown.Selector != plan.selector || len(pushdown.LineFilters) != 2 {
		t.Fatalf("pushdown = %+v", pushdown)
	}
	if pushdown.LineFilters[0].Op != "|=" || pushdown.LineFilters[0].Value != "error" {
		t.Fatalf("pushdown filters = %+v", pushdown.LineFilters)
	}

	var nilService *Service
	nilService.filterTraceServiceValues(context.Background(), map[string]struct{}{"x": {}})

	svc := &Service{}
	if !svc.awsPartitionVisible(context.Background(), " ") {
		t.Fatal("empty partition should be visible")
	}
	if svc.awsPartitionVisible(context.Background(), "p1") {
		t.Fatal("partition visible without AWS discovery")
	}
}
