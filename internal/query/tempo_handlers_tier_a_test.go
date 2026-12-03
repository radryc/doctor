package query

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/proxy"
	"github.com/radryc/doctor/internal/segment"
)

func tempoFixture() []segment.TraceRecord {
	base := time.Now().UTC().Add(-time.Minute)
	return []segment.TraceRecord{
		{
			Tenant: "default", TraceID: "t1", SpanID: "s1", Service: "checkout", Name: "GET /cart",
			StartTime: base, EndTime: base.Add(120 * time.Millisecond),
			ResourceAttributes: map[string]string{"service.name": "checkout"},
		},
		{
			Tenant: "default", TraceID: "t1", SpanID: "s2", ParentSpanID: "s1", Service: "payments", Name: "charge",
			StartTime: base.Add(10 * time.Millisecond), EndTime: base.Add(80 * time.Millisecond),
		},
	}
}

func TestNormalizeLatestMagic(t *testing.T) {
	cases := map[string]struct {
		kind    string
		service string
		ok      bool
	}{
		"latest":                  {"all", "", true},
		magicLatestTraceID:        {"all", "", true},
		"latest-aws":              {"aws", "", true},
		magicLatestAWSTraceID:     {"aws", "", true},
		"latest-doctor":           {"doctor", "", true},
		magicLatestDoctorTraceID:  {"doctor", "", true},
		"latest-service:checkout": {"service", "checkout", true},
		"latest-service: ":        {"", "", false},
		"t1":                      {"", "", false},
		"":                        {"", "", false},
	}
	for raw, want := range cases {
		kind, service, ok := normalizeLatestMagic(raw)
		if kind != want.kind || service != want.service || ok != want.ok {
			t.Fatalf("normalizeLatestMagic(%q) = %q, %q, %v", raw, kind, service, ok)
		}
	}

	if _, ok := decodeLatestServiceMagic("ad00"); ok {
		t.Fatal("short magic decoded")
	}
	if _, ok := decodeLatestServiceMagic("ffffffffffffffffffffffffffffffff"); ok {
		t.Fatal("non-prefixed magic decoded")
	}
	if _, ok := decodeLatestServiceMagic("ad00zz"); ok {
		t.Fatal("invalid hex decoded")
	}
	// "ad00" + hex("checkout").
	encoded := "ad00" + "636865636b6f7574" + "000000000000"
	service, ok := decodeLatestServiceMagic(encoded)
	if !ok || service != "checkout" {
		t.Fatalf("decoded service = %q, %v", service, ok)
	}
}

func TestTraceLatestWindow(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/traces/latest?start=bad&end=bad", nil)
	start, end := traceLatestWindow(req)
	if !end.After(start) || end.Sub(start) != time.Hour {
		t.Fatalf("window = %v, %v", start, end)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/traces/latest", nil)
	start, end = traceLatestWindow(req)
	if !end.After(start) {
		t.Fatalf("window = %v, %v", start, end)
	}
}

func TestResolveTraceID(t *testing.T) {
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{traces: tempoFixture()}}
	ctx := context.Background()
	now := time.Now().UTC()
	from := now.Add(-time.Hour)

	if got, err := svc.resolveTraceID(ctx, "default", "plain-id", from, now); err != nil || got != "plain-id" {
		t.Fatalf("passthrough = %q, %v", got, err)
	}
	for _, magic := range []string{"latest", "latest-doctor", magicLatestTraceID} {
		got, err := svc.resolveTraceID(ctx, "default", magic, from, now)
		if err != nil || got == "" {
			t.Fatalf("%s = %q, %v", magic, got, err)
		}
	}
	if got, err := svc.resolveTraceID(ctx, "default", "latest-aws", from, now); err != nil || got != "" {
		t.Fatalf("latest-aws without aws = %q, %v", got, err)
	}
	if got, err := svc.resolveTraceID(ctx, "default", "latest-service:checkout", from, now); err != nil || got != "t1" {
		t.Fatalf("latest-service = %q, %v", got, err)
	}
	if got, err := svc.resolveTraceID(ctx, "default", "latest-service:missing", from, now); err != nil || got != "" {
		t.Fatalf("latest-service missing = %q, %v", got, err)
	}

	// Router-backed latest resolves through the router.
	routerSvc := newTraceRouterService(t, &fakeProxyTracesUpstream{
		records: tempoFixture(),
		summary: []proxy.TraceSummary{{TraceID: "t1", StartTime: now.Add(-time.Minute)}},
	})
	if got, err := routerSvc.resolveTraceID(ctx, "default", "latest", from, now); err != nil || got != "t1" {
		t.Fatalf("router latest = %q, %v", got, err)
	}

	// Backend failures propagate.
	failing := &Service{defaultTenant: "default", logEngine: errorTraceBackend{&fakeLogEngineBackend{}}}
	if _, err := failing.resolveTraceID(ctx, "default", "latest", from, now); err == nil {
		t.Fatal("expected search error")
	}
}

func TestServeTempoTraceByID(t *testing.T) {
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{traces: tempoFixture()}}

	rec := httptest.NewRecorder()
	svc.handleTempoTraceByID(rec, httptest.NewRequest(http.MethodGet, "/api/traces/", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	svc.handleTempoTraceByID(rec, httptest.NewRequest(http.MethodGet, "/api/traces/missing", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	svc.handleTempoTraceByID(rec, httptest.NewRequest(http.MethodGet, "/api/traces/t1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "t1") {
		t.Fatalf("body = %s", rec.Body.String())
	}

	// Tempo v2 JSON wrapper.
	rec = httptest.NewRecorder()
	svc.handleTempoTraceByIDV2(rec, httptest.NewRequest(http.MethodGet, "/api/v2/traces/t1", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"trace"`) {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}

	// Protobuf responses for both versions.
	for _, target := range []struct {
		path    string
		handler func(http.ResponseWriter, *http.Request)
	}{
		{"/api/traces/t1", svc.handleTempoTraceByID},
		{"/api/v2/traces/t1", svc.handleTempoTraceByIDV2},
	} {
		req := httptest.NewRequest(http.MethodGet, target.path, nil)
		req.Header.Set("Accept", "application/protobuf")
		rec = httptest.NewRecorder()
		target.handler(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d", target.path, rec.Code)
		}
		if got := rec.Header().Get("Content-Type"); got != "application/protobuf" {
			t.Fatalf("%s content-type = %q", target.path, got)
		}
		if rec.Body.Len() == 0 {
			t.Fatalf("%s empty protobuf body", target.path)
		}
	}
}

func TestServeTempoTraceByIDErrors(t *testing.T) {
	failing := &Service{defaultTenant: "default", logEngine: errorTraceBackend{&fakeLogEngineBackend{}}}
	rec := httptest.NewRecorder()
	failing.handleTempoTraceByID(rec, httptest.NewRequest(http.MethodGet, "/api/traces/t1", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestLoadFederatedTraceLocalAndRouter(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{traces: tempoFixture()}}
	records, _, found, err := svc.loadFederatedTrace(context.Background(), "default", "t1", base.Add(-time.Hour), base.Add(time.Hour))
	if err != nil || !found || len(records) != 2 {
		t.Fatalf("records = %v, %v, %v", records, found, err)
	}

	routerSvc := newTraceRouterService(t, &fakeProxyTracesUpstream{records: tempoFixture()})
	records, _, found, err = routerSvc.loadFederatedTrace(context.Background(), "default", "t1", base.Add(-time.Hour), base.Add(time.Hour))
	if err != nil || !found || len(records) != 2 {
		t.Fatalf("router records = %v, %v, %v", records, found, err)
	}
}

func TestTraceLookupWindow(t *testing.T) {
	from := time.Now().Add(-time.Hour)
	to := time.Now()
	if gotFrom, gotTo := traceLookupWindow(nil, from, to); !gotFrom.Equal(from) || !gotTo.Equal(to) {
		t.Fatalf("empty window = %v, %v", gotFrom, gotTo)
	}
	base := time.Now().UTC()
	records := []segment.TraceRecord{
		{StartTime: base, EndTime: base.Add(time.Second)},
		{StartTime: base.Add(-time.Minute), EndTime: base.Add(2 * time.Second)},
	}
	gotFrom, gotTo := traceLookupWindow(records, from, to)
	if gotFrom.After(base.Add(-time.Minute)) || gotTo.Before(base.Add(2*time.Second)) {
		t.Fatalf("window = %v, %v", gotFrom, gotTo)
	}
	zeroFrom, zeroTo := traceLookupWindow([]segment.TraceRecord{{}}, from, to)
	if !zeroFrom.Equal(from) || !zeroTo.Equal(to) {
		t.Fatalf("zero window = %v, %v", zeroFrom, zeroTo)
	}
}

func TestTempoSearchFromRequest(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/search?start=bad", nil)
	if _, err := tempoSearchFromRequest(req); err == nil {
		t.Fatal("expected bad start error")
	}
	req = httptest.NewRequest(http.MethodGet, "/api/search?end=bad", nil)
	if _, err := tempoSearchFromRequest(req); err == nil {
		t.Fatal("expected bad end error")
	}
	req = httptest.NewRequest(http.MethodGet, "/api/search?start=20&end=10", nil)
	if _, err := tempoSearchFromRequest(req); err == nil {
		t.Fatal("expected reversed range error")
	}

	now := time.Now().UTC()
	values := url.Values{}
	values.Set("start", now.Add(-time.Hour).Format(time.RFC3339))
	values.Set("end", now.Format(time.RFC3339))
	values.Set("limit", "5")
	values.Add("tags", "service.name=checkout")
	values.Add("tags", "http.method=GET")
	values.Add("tags", "invalid")
	values.Set("minDuration", "100ms")
	values.Set("maxDuration", "2")
	search, err := tempoSearchFromRequest(httptest.NewRequest(http.MethodGet, "/api/search?"+values.Encode(), nil))
	if err != nil {
		t.Fatal(err)
	}
	if search.Service != "checkout" || len(search.Tags) != 1 || search.Tags[0].Key != "http.method" {
		t.Fatalf("search = %+v", search)
	}
	if search.Limit != 5 || search.MinDuration != 100*time.Millisecond || search.MaxDuration != 2*time.Second {
		t.Fatalf("search = %+v", search)
	}

	values.Set("minDuration", "bad")
	if _, err := tempoSearchFromRequest(httptest.NewRequest(http.MethodGet, "/api/search?"+values.Encode(), nil)); err == nil {
		t.Fatal("expected bad minDuration error")
	}
	values.Del("minDuration")
	values.Set("maxDuration", "bad")
	if _, err := tempoSearchFromRequest(httptest.NewRequest(http.MethodGet, "/api/search?"+values.Encode(), nil)); err == nil {
		t.Fatal("expected bad maxDuration error")
	}
}

func TestParseTempoDuration(t *testing.T) {
	if got, err := parseTempoDuration("1500ms"); err != nil || got != 1500*time.Millisecond {
		t.Fatalf("parse = %v, %v", got, err)
	}
	if got, err := parseTempoDuration("2.5"); err != nil || got != 2500*time.Millisecond {
		t.Fatalf("seconds = %v, %v", got, err)
	}
	for _, raw := range []string{"", "-1", "bad"} {
		if _, err := parseTempoDuration(raw); err == nil {
			t.Fatalf("%q accepted", raw)
		}
	}
}

func TestHandleTempoSearch(t *testing.T) {
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{traces: tempoFixture()}}

	rec := httptest.NewRecorder()
	svc.handleTempoSearch(rec, httptest.NewRequest(http.MethodGet, "/api/search?start=bad", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	svc.handleTempoSearch(rec, httptest.NewRequest(http.MethodGet, "/api/search?limit=10", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "t1") {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}

	// spss requests enrich the response with span sets.
	rec = httptest.NewRecorder()
	svc.handleTempoSearch(rec, httptest.NewRequest(http.MethodGet, "/api/search?limit=10&spss=5", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	// Unsupported TraceQL is a 400.
	rec = httptest.NewRecorder()
	svc.handleTempoSearch(rec, httptest.NewRequest(http.MethodGet, "/api/search?q="+url.QueryEscape("{ bad"), nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	failing := &Service{defaultTenant: "default", logEngine: errorTraceBackend{&fakeLogEngineBackend{}}}
	rec = httptest.NewRecorder()
	failing.handleTempoSearch(rec, httptest.NewRequest(http.MethodGet, "/api/search", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestHandleTempoTagsAndValues(t *testing.T) {
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{traces: tempoFixture()}}

	for _, handler := range []struct {
		name string
		fn   func(http.ResponseWriter, *http.Request)
		url  string
	}{
		{"tags v1", svc.handleTempoTags, "/api/search/tags"},
		{"tags v2", svc.handleTempoTagsV2, "/api/v2/search/tags"},
		{"values v1", svc.handleTempoTagValues, "/api/search/tag/service.name/values"},
		{"values v2", svc.handleTempoTagValuesV2, "/api/v2/search/tag/service.name/values"},
	} {
		rec := httptest.NewRecorder()
		handler.fn(rec, httptest.NewRequest(http.MethodGet, handler.url, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d, body = %s", handler.name, rec.Code, rec.Body.String())
		}
	}

	// Missing /values suffix is a 404.
	rec := httptest.NewRecorder()
	svc.handleTempoTagValues(rec, httptest.NewRequest(http.MethodGet, "/api/search/tag/service.name", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d", rec.Code)
	}

	failing := &Service{defaultTenant: "default", logEngine: errorTraceBackend{&fakeLogEngineBackend{}}}
	rec = httptest.NewRecorder()
	failing.handleTempoTags(rec, httptest.NewRequest(http.MethodGet, "/api/search/tags", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	failing.handleTempoTagValues(rec, httptest.NewRequest(http.MethodGet, "/api/search/tag/service/values", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestHandleTempoMetricsHandlers(t *testing.T) {
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{traces: tempoFixture()}}
	now := time.Now().UTC()
	values := url.Values{}
	values.Set("q", `{ resource.service.name = "checkout" } | rate()`)
	values.Set("start", now.Add(-time.Hour).Format(time.RFC3339))
	values.Set("end", now.Format(time.RFC3339))
	values.Set("step", "1m")

	rec := httptest.NewRecorder()
	svc.handleTempoMetricsQueryRange(rec, httptest.NewRequest(http.MethodGet, "/api/metrics/query_range?"+values.Encode(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("range status = %d, body = %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	svc.handleTempoMetricsQuery(rec, httptest.NewRequest(http.MethodGet, "/api/metrics/query?"+values.Encode(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("instant status = %d, body = %s", rec.Code, rec.Body.String())
	}

	// Invalid query, step and range are client errors.
	bad := url.Values{}
	bad.Set("q", "not-a-query")
	rec = httptest.NewRecorder()
	svc.handleTempoMetricsQueryRange(rec, httptest.NewRequest(http.MethodGet, "/api/metrics/query_range?"+bad.Encode(), nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	bad.Set("q", values.Get("q"))
	bad.Set("step", "bad")
	rec = httptest.NewRecorder()
	svc.handleTempoMetricsQueryRange(rec, httptest.NewRequest(http.MethodGet, "/api/metrics/query_range?"+bad.Encode(), nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	reversed := url.Values{}
	reversed.Set("q", values.Get("q"))
	reversed.Set("start", now.Format(time.RFC3339))
	reversed.Set("end", now.Add(-time.Hour).Format(time.RFC3339))
	rec = httptest.NewRecorder()
	svc.handleTempoMetricsQuery(rec, httptest.NewRequest(http.MethodGet, "/api/metrics/query?"+reversed.Encode(), nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestWriteTempoError(t *testing.T) {
	rec := httptest.NewRecorder()
	writeTempoError(rec, http.StatusInternalServerError, "boom")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["status"] != "error" {
		t.Fatalf("payload = %+v", payload)
	}

	rec = httptest.NewRecorder()
	writeTempoMetricsError(rec, errors.New("generic"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestTempoSearchResponse(t *testing.T) {
	summary := proxy.TraceSummary{TraceID: "t1", RootServiceName: "svc", Duration: 1500 * time.Millisecond}
	response := tempoSearchResponse([]proxy.TraceSummary{summary}, nil)
	if len(response.Traces) != 1 || response.Traces[0].DurationMs != 1500 {
		t.Fatalf("response = %+v", response)
	}
}
