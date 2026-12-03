package query

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	promlabels "github.com/prometheus/prometheus/model/labels"
	"github.com/radryc/doctor/internal/proxy"
	"github.com/radryc/doctor/internal/segment"
	awsstore "github.com/radryc/doctor/internal/store/aws"
	"github.com/radryc/monofs/pkg/authz"
)

func TestTraceDiscoveryCacheHelpers(t *testing.T) {
	var nilSvc *Service
	nilSvc.SetTraceDiscoveryCacheTTL(time.Minute)
	nilSvc.SetTraceDiscoveryWindow(time.Minute)
	if got := nilSvc.traceWindow(); got != time.Hour {
		t.Fatalf("nil traceWindow = %v", got)
	}
	if got := nilSvc.traceDiscoveryTTL(); got != defaultTraceDiscoveryCacheTTL {
		t.Fatalf("nil ttl = %v", got)
	}

	svc := &Service{}
	if got := svc.traceWindow(); got != time.Hour {
		t.Fatalf("default window = %v", got)
	}
	if got := svc.traceDiscoveryTTL(); got != defaultTraceDiscoveryCacheTTL {
		t.Fatalf("default ttl = %v", got)
	}
	svc.SetTraceDiscoveryCacheTTL(5 * time.Second)
	svc.SetTraceDiscoveryWindow(2 * time.Minute)
	if got := svc.traceDiscoveryTTL(); got != 5*time.Second {
		t.Fatalf("ttl = %v", got)
	}
	if got := svc.traceWindow(); got != 2*time.Minute {
		t.Fatalf("window = %v", got)
	}
	svc.SetTraceDiscoveryCacheTTL(-time.Second)
	svc.SetTraceDiscoveryWindow(-time.Second)
	if got := svc.traceDiscoveryTTL(); got != 5*time.Second {
		t.Fatalf("negative ttl changed value: %v", got)
	}
	if got := svc.traceWindow(); got != 2*time.Minute {
		t.Fatalf("negative window changed value: %v", got)
	}
}

func TestPruneTraceDiscoveryLocked(t *testing.T) {
	now := time.Now()
	under := &Service{
		traceTagValuesCache: map[string]traceTagValuesCacheEntry{"a": {expires: now.Add(-time.Hour)}},
		traceTagsCache:      map[string]traceTagsCacheEntry{"a": {expires: now.Add(-time.Hour)}},
		traceScopesCache:    map[string]traceScopesCacheEntry{"a": {expires: now.Add(-time.Hour)}},
	}
	under.pruneTraceDiscoveryLocked(now)
	if len(under.traceTagValuesCache) != 1 {
		t.Fatal("caches below the bound must not be pruned")
	}

	full := &Service{
		traceTagValuesCache: make(map[string]traceTagValuesCacheEntry),
		traceTagsCache:      make(map[string]traceTagsCacheEntry),
		traceScopesCache:    make(map[string]traceScopesCacheEntry),
	}
	for i := 0; i < maxTraceDiscoveryCacheEntries; i++ {
		key := string(rune('a'+i%26)) + time.Duration(i).String()
		expires := now.Add(time.Hour)
		if i%2 == 0 {
			expires = now.Add(-time.Hour)
		}
		full.traceTagValuesCache[key] = traceTagValuesCacheEntry{expires: expires}
		full.traceTagsCache[key] = traceTagsCacheEntry{expires: expires}
		full.traceScopesCache[key] = traceScopesCacheEntry{expires: expires}
	}
	full.pruneTraceDiscoveryLocked(now)
	// Expired entries are gone; a still-full cache is capped by one entry.
	if len(full.traceTagValuesCache) >= maxTraceDiscoveryCacheEntries {
		t.Fatalf("values cache size = %d", len(full.traceTagValuesCache))
	}
	if len(full.traceTagsCache) >= maxTraceDiscoveryCacheEntries {
		t.Fatalf("tags cache size = %d", len(full.traceTagsCache))
	}
	if len(full.traceScopesCache) >= maxTraceDiscoveryCacheEntries {
		t.Fatalf("scopes cache size = %d", len(full.traceScopesCache))
	}

	// Non-expiring full caches hit the arbitrary-eviction branch.
	live := &Service{
		traceTagValuesCache: make(map[string]traceTagValuesCacheEntry),
		traceTagsCache:      make(map[string]traceTagsCacheEntry),
		traceScopesCache:    make(map[string]traceScopesCacheEntry),
	}
	for i := 0; i < maxTraceDiscoveryCacheEntries; i++ {
		key := time.Duration(i).String()
		live.traceTagValuesCache[key] = traceTagValuesCacheEntry{expires: now.Add(time.Hour)}
		live.traceTagsCache[key] = traceTagsCacheEntry{expires: now.Add(time.Hour)}
		live.traceScopesCache[key] = traceScopesCacheEntry{expires: now.Add(time.Hour)}
	}
	live.pruneTraceDiscoveryLocked(now)
	if len(live.traceTagValuesCache) != maxTraceDiscoveryCacheEntries-1 {
		t.Fatalf("values cache size = %d", len(live.traceTagValuesCache))
	}
	if len(live.traceTagsCache) != maxTraceDiscoveryCacheEntries-1 {
		t.Fatalf("tags cache size = %d", len(live.traceTagsCache))
	}
	if len(live.traceScopesCache) != maxTraceDiscoveryCacheEntries-1 {
		t.Fatalf("scopes cache size = %d", len(live.traceScopesCache))
	}
}

func TestTraceDiscoveryIdentityAndCloneHelpers(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req = req.WithContext(authz.ContextWithIdentity(req.Context(), authz.Identity{
		Subject:  "sub",
		Email:    "e@example.com",
		ClientID: "client",
		Groups:   []string{"b", "a"},
	}))
	key := traceDiscoveryIdentityKey(req.Context())
	if !strings.Contains(key, "sub") || !strings.Contains(key, "a,b") {
		t.Fatalf("identity key = %q", key)
	}
	svc := &Service{}
	cacheKey := svc.traceDiscoveryCacheKey(req.Context(), "tenant", "services", "tag")
	if !strings.HasPrefix(cacheKey, "services\x00tenant\x00") {
		t.Fatalf("cache key = %q", cacheKey)
	}

	if got := cloneStringSet(nil); len(got) != 0 {
		t.Fatalf("nil set = %v", got)
	}
	if got := cloneStringSet(map[string]struct{}{"a": {}}); len(got) != 1 {
		t.Fatalf("set = %v", got)
	}
	warnings := []proxy.Warning{{Backend: "a"}}
	cloned := cloneWarnings(warnings)
	cloned[0].Backend = "b"
	if warnings[0].Backend != "a" {
		t.Fatal("warnings aliased")
	}
}

func TestTracePageCursorHelpers(t *testing.T) {
	if got := encodeTraceCursor(nil); got != "" {
		t.Fatalf("nil cursor = %q", got)
	}
	if got := encodeTraceCursor(&tracePageCursor{}); got != "" {
		t.Fatalf("zero cursor = %q", got)
	}
	now := time.Now().UTC().Truncate(time.Second)
	encoded := encodeTraceCursor(&tracePageCursor{MinTime: now, TraceID: "t1"})
	decoded, err := decodeTraceCursor(encoded)
	if err != nil || !decoded.MinTime.Equal(now) || decoded.TraceID != "t1" {
		t.Fatalf("decoded = %+v, %v", decoded, err)
	}
	if cursor, err := decodeTraceCursor(""); err != nil || cursor != nil {
		t.Fatalf("empty cursor = %v, %v", cursor, err)
	}
	if _, err := decodeTraceCursor("!!!"); err == nil {
		t.Fatal("expected invalid base64 error")
	}
	noTime := encodeTraceCursor(&tracePageCursor{TraceID: "t1"})
	if noTime != "" {
		if _, err := decodeTraceCursor(noTime); err == nil {
			t.Fatal("expected cursor without time to be rejected")
		}
	}

	older := &traceSummary{TraceID: "b", MinTime: now.Add(-time.Minute)}
	newer := &traceSummary{TraceID: "a", MinTime: now}
	if !traceBeforeCursor(older, &tracePageCursor{MinTime: now, TraceID: "a"}) {
		t.Fatal("older trace should be before cursor")
	}
	if traceBeforeCursor(newer, &tracePageCursor{MinTime: now, TraceID: "a"}) {
		t.Fatal("cursor row is exclusive")
	}
	if !traceBeforeCursor(newer, nil) {
		t.Fatal("nil cursor accepts everything")
	}

	summaries := []*traceSummary{older, newer}
	sortTraceSummaries(summaries)
	if summaries[0].TraceID != "a" {
		t.Fatalf("sorted = %+v", summaries)
	}
	copied := copyTraceSummarySlice([]*traceSummary{older, newer}, 1)
	if len(copied) != 1 || copied[0].TraceID != "b" {
		t.Fatalf("copied = %+v", copied)
	}
}

func TestQueryLocalTracePage(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	spans := []segment.TraceRecord{
		{TraceID: "t1", SpanID: "s1", Service: "checkout", Partition: "p1", StartTime: base, EndTime: base.Add(time.Millisecond)},
		{TraceID: "t1", SpanID: "s2", Service: "checkout", Partition: "p1", StartTime: base.Add(time.Millisecond), EndTime: base.Add(2 * time.Millisecond)},
		{TraceID: "t2", SpanID: "s3", Service: "payments", Partition: "p1", StartTime: base.Add(-time.Minute), EndTime: base.Add(-time.Minute + time.Millisecond)},
	}
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{traces: spans}}

	if out, next, more, err := svc.queryLocalTracePage(t.Context(), "default", "", signalIdentity{}, time.Time{}, base.Add(time.Hour), 0, nil); err != nil || out != nil || next != nil || more {
		t.Fatalf("limit 0 = %v, %v, %v, %v", out, next, more, err)
	}

	out, next, more, err := svc.queryLocalTracePage(t.Context(), "default", "", signalIdentity{}, time.Time{}, base.Add(time.Hour), 10, nil)
	if err != nil || len(out) != 2 || next != nil || more {
		t.Fatalf("page = %+v, %+v, %v, %v", out, next, more, err)
	}
	if out[0].TraceID != "t1" || out[0].SpanCount != 2 {
		t.Fatalf("page = %+v", out)
	}

	first, next, more, err := svc.queryLocalTracePage(t.Context(), "default", "", signalIdentity{}, time.Time{}, base.Add(time.Hour), 1, nil)
	if err != nil || len(first) != 1 || !more || next == nil {
		t.Fatalf("first page = %+v, %+v, %v, %v", first, next, more, err)
	}
	second, _, _, err := svc.queryLocalTracePage(t.Context(), "default", "", signalIdentity{}, time.Time{}, base.Add(time.Hour), 1, next)
	if err != nil || len(second) != 1 || second[0].TraceID != "t2" {
		t.Fatalf("second page = %+v, %v", second, err)
	}

	// Partition filter hides non-matching traces.
	out, _, _, err = svc.queryLocalTracePage(t.Context(), "default", "", signalIdentity{Partition: "p1"}, time.Time{}, base.Add(time.Hour), 10, nil)
	if err != nil || len(out) != 2 {
		t.Fatalf("partition page = %+v, %v", out, err)
	}

	// Store error propagates.
	errSvc := &Service{defaultTenant: "default", logEngine: errorTraceBackend{&fakeLogEngineBackend{}}}
	if _, _, _, err := errSvc.queryLocalTracePage(t.Context(), "default", "", signalIdentity{}, time.Time{}, base, 10, nil); err == nil {
		t.Fatal("expected query error")
	}
}

func TestQueryTraceBatchFallback(t *testing.T) {
	base := time.Now().UTC()
	svc := &Service{logEngine: &fakeLogEngineBackend{traces: []segment.TraceRecord{
		{TraceID: "t1", StartTime: base, EndTime: base},
	}}}
	spans, truncated, watermark, err := svc.queryTraceBatch(t.Context(), "t", "", base.Add(-time.Hour), base.Add(time.Hour), 10)
	if err != nil || len(spans) != 1 || truncated || watermark.IsZero() {
		t.Fatalf("batch = %v, %v, %v, %v", spans, truncated, watermark, err)
	}
	failing := &Service{logEngine: errorTraceBackend{&fakeLogEngineBackend{}}}
	if _, _, _, err := failing.queryTraceBatch(t.Context(), "t", "", base, base, 10); err == nil {
		t.Fatal("expected error")
	}
}

func TestQueryAWSTracePage(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	svc := &Service{aws: &fakeAWSBackend{traces: []awsstore.TraceSummary{
		{TraceID: "1-abc-def", Service: "xray-api", Region: "us-east-1", Account: "123", StartTime: base, EndTime: base.Add(time.Millisecond)},
		{TraceID: "2-abc-def", Service: "xray-api", Region: "us-east-1", Account: "123", StartTime: base.Add(-time.Minute), EndTime: base.Add(-time.Minute + time.Millisecond), SpanCount: 2},
	}}}
	out, more := svc.queryAWSTracePage(t.Context(), "", signalIdentity{}, time.Time{}, base.Add(time.Hour), 10, nil)
	if len(out) != 2 || more {
		t.Fatalf("aws page = %+v, %v", out, more)
	}
	if out[0].Partition == "" {
		t.Fatalf("missing partition: %+v", out[0])
	}

	// Cursor excludes newer rows.
	out, _ = svc.queryAWSTracePage(t.Context(), "", signalIdentity{}, time.Time{}, base.Add(time.Hour), 10, &tracePageCursor{MinTime: base.Add(-2 * time.Minute), TraceID: "\uffff"})
	if len(out) != 0 {
		t.Fatalf("cursor page = %+v", out)
	}

	if out, more := svc.queryAWSTracePage(t.Context(), "", signalIdentity{}, time.Time{}, base, 0, nil); out != nil || more {
		t.Fatalf("zero limit = %+v, %v", out, more)
	}
	noAWS := &Service{}
	if out, _ := noAWS.queryAWSTracePage(t.Context(), "", signalIdentity{}, time.Time{}, base, 10, nil); out != nil {
		t.Fatalf("no aws = %+v", out)
	}
}

func TestFilterTraceServiceValues(t *testing.T) {
	base := newDashboardRBACService(t)
	base.aws = &fakeAWSBackend{services: []awsstore.ServiceInfo{
		{Name: "xray-api", Region: "us-east-1", Account: "123"},
	}}

	viewerCtx := authz.ContextWithIdentity(context.Background(), authz.Identity{Email: "viewer@example.com"})
	values := map[string]struct{}{"xray-api": {}, "native": {}}
	base.filterTraceServiceValues(viewerCtx, values)
	if _, ok := values["xray-api"]; ok {
		t.Fatalf("viewer saw hidden aws service: %v", values)
	}
	if _, ok := values["native"]; !ok {
		t.Fatalf("viewer lost native service: %v", values)
	}

	// Nil/partial services are no-ops.
	(&Service{}).filterTraceServiceValues(context.Background(), values)
}

func TestLoadSeriesPresenceFallbacks(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	backend := &fakeLogEngineBackend{metrics: []segment.MetricPointRecord{{
		Tenant: "default", Service: "checkout", Partition: "p1", MetricName: "http_requests_total",
		Timestamp: base, HasValue: true, Value: 1,
		Attributes: map[string]string{"guardian.pusher": "prod", "guardian.partition": "p1"},
	}}}
	svc := &Service{defaultTenant: "default", logEngine: backend}
	plan := countByNamePlan{matchers: []*promlabels.Matcher{
		promlabels.MustNewMatcher(promlabels.MatchEqual, "__name__", "http_requests_total"),
	}, byName: true}

	groups, err := svc.loadSeriesPresence(t.Context(), "default", "", plan, base.Add(-time.Hour), base.Add(time.Hour))
	if err != nil || len(groups) != 1 {
		t.Fatalf("groups = %+v, %v", groups, err)
	}

	// Normalized matcher misses; the dotted rewrite finds the series.
	dottedPlan := countByNamePlan{matchers: []*promlabels.Matcher{
		promlabels.MustNewMatcher(promlabels.MatchEqual, "guardian_pusher", "prod"),
	}, byName: true}
	groups, err = svc.loadSeriesPresence(t.Context(), "default", "", dottedPlan, base.Add(-time.Hour), base.Add(time.Hour))
	if err != nil || len(groups) != 1 {
		t.Fatalf("dotted groups = %+v, %v", groups, err)
	}

	// Unknown matchers fall through to the client-side last resort and match
	// nothing.
	missingPlan := countByNamePlan{matchers: []*promlabels.Matcher{
		promlabels.MustNewMatcher(promlabels.MatchEqual, "missing_label", "x"),
	}, byName: true}
	groups, err = svc.loadSeriesPresence(t.Context(), "default", "", missingPlan, base.Add(-time.Hour), base.Add(time.Hour))
	if err != nil || len(groups) != 0 {
		t.Fatalf("missing groups = %+v, %v", groups, err)
	}

	// Partition scope is pushed into the matchers.
	groups, err = svc.loadSeriesPresence(t.Context(), "default", "p1", plan, base.Add(-time.Hour), base.Add(time.Hour))
	if err != nil || len(groups) != 1 {
		t.Fatalf("partition groups = %+v, %v", groups, err)
	}

	// Streaming errors are translated.
	errBackend := &fakeLogEngineBackend{}
	errSvc := &Service{defaultTenant: "default", logEngine: &seriesErrorBackend{fakeLogEngineBackend: errBackend}}
	if _, err := errSvc.loadSeriesPresence(t.Context(), "default", "", plan, base.Add(-time.Hour), base.Add(time.Hour)); err == nil {
		t.Fatal("expected stream error")
	}
}

type seriesErrorBackend struct {
	*fakeLogEngineBackend
}

func (s *seriesErrorBackend) StreamMetricSeries(context.Context, string, segment.MetricQuery, time.Time, time.Time, func(segment.MetricSeriesMeta) error) error {
	return errors.New("stream failed")
}

func TestDiscoveryCacheGetOrLoad(t *testing.T) {
	ctx := context.Background()
	loads := 0
	load := func(context.Context) ([]byte, error) {
		loads++
		return []byte("body"), nil
	}
	if body, status, err := (*discoveryCache)(nil).getOrLoad(ctx, "k", time.Second, load); err != nil || string(body) != "body" || status != "miss" {
		t.Fatalf("nil cache = %q, %q, %v", body, status, err)
	}

	cache := newDiscoveryCache(time.Minute)
	body, status, err := cache.getOrLoad(ctx, "k", time.Second, load)
	if err != nil || string(body) != "body" || status != "miss" || loads != 2 {
		t.Fatalf("first load = %q, %q, %v (loads %d)", body, status, err, loads)
	}
	body, status, err = cache.getOrLoad(ctx, "k", time.Second, load)
	if err != nil || string(body) != "body" || status != "hit" || loads != 2 {
		t.Fatalf("cached load = %q, %q, %v (loads %d)", body, status, err, loads)
	}

	// A stale entry is served when the refresh fails inside the grace window.
	cache.mu.Lock()
	entry := cache.entries["k"]
	entry.expiresAt = time.Now().Add(-time.Second)
	entry.storedAt = time.Now().Add(-time.Minute)
	cache.entries["k"] = entry
	cache.mu.Unlock()
	body, status, err = cache.getOrLoad(ctx, "k", time.Second, func(context.Context) ([]byte, error) {
		return nil, errors.New("refresh failed")
	})
	if err != nil || string(body) != "body" || status != "stale" {
		t.Fatalf("stale load = %q, %q, %v", body, status, err)
	}

	// Without a stale entry the load error is returned.
	if _, _, err := cache.getOrLoad(ctx, "missing", time.Second, func(context.Context) ([]byte, error) {
		return nil, errors.New("load failed")
	}); err == nil {
		t.Fatal("expected load error")
	}

	// Pruning drops expired entries once the cache exceeds its soft bound.
	cache.mu.Lock()
	for i := 0; i < 300; i++ {
		cache.entries[time.Duration(i).String()] = discoveryCacheEntry{expiresAt: time.Now().Add(-time.Hour)}
	}
	cache.mu.Unlock()
	cache.mu.Lock()
	cache.pruneLocked(time.Now())
	cache.mu.Unlock()
	if len(cache.entries) > 512 {
		t.Fatalf("cache size = %d", len(cache.entries))
	}
}

func TestBufferedResponse(t *testing.T) {
	buf := &bufferedResponse{}
	if buf.Header() == nil {
		t.Fatal("expected header map")
	}
	buf.WriteHeader(http.StatusCreated)
	buf.WriteHeader(http.StatusTeapot)
	if buf.status != http.StatusCreated {
		t.Fatalf("status = %d", buf.status)
	}
	if _, err := buf.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if buf.body.String() != "hello" {
		t.Fatalf("body = %q", buf.body.String())
	}
	empty := &bufferedResponse{}
	if _, err := empty.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if empty.status != http.StatusOK {
		t.Fatalf("implicit status = %d", empty.status)
	}
}
