package query

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/proxy"
	"github.com/radryc/doctor/internal/segment"
	awsstore "github.com/radryc/doctor/internal/store/aws"
)

type scriptedTracePageBackend struct {
	*fakeLogEngineBackend
	pages      [][]segment.TraceRecord
	truncated  []bool
	watermarks []time.Time
	errs       []error
	calls      int
}

func (b *scriptedTracePageBackend) QueryTracesPage(context.Context, string, string, string, time.Time, time.Time, int) ([]segment.TraceRecord, bool, time.Time, error) {
	index := b.calls
	b.calls++
	if index >= len(b.pages) {
		return nil, false, time.Time{}, nil
	}
	var err error
	if index < len(b.errs) {
		err = b.errs[index]
	}
	truncated := false
	if index < len(b.truncated) {
		truncated = b.truncated[index]
	}
	var watermark time.Time
	if index < len(b.watermarks) {
		watermark = b.watermarks[index]
	}
	return b.pages[index], truncated, watermark, err
}

func TestQueryLocalTracePageBatches(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	newer := segment.TraceRecord{TraceID: "new", SpanID: "s1", Service: "checkout", StartTime: base, EndTime: base.Add(time.Millisecond)}
	older := segment.TraceRecord{TraceID: "old", SpanID: "s2", Service: "checkout", StartTime: base.Add(-time.Minute), EndTime: base.Add(-time.Minute + time.Millisecond)}

	backend := &scriptedTracePageBackend{
		fakeLogEngineBackend: &fakeLogEngineBackend{},
		pages: [][]segment.TraceRecord{
			{newer},
			{older},
		},
		truncated:  []bool{true, true},
		watermarks: []time.Time{base, base.Add(-time.Minute)},
	}
	svc := &Service{defaultTenant: "default", logEngine: backend}
	out, next, more, err := svc.queryLocalTracePage(t.Context(), "default", "", signalIdentity{}, base.Add(-time.Hour), base.Add(time.Hour), 2, nil)
	if err != nil || len(out) != 2 || !more || next == nil {
		t.Fatalf("first page = %+v, %+v, %v, %v", out, next, more, err)
	}
	if backend.calls < 2 {
		t.Fatalf("expected a second batch, calls = %d", backend.calls)
	}

	// A full raw batch whose spans are all filtered out advances past the
	// invisible region.
	hidden := segment.TraceRecord{TraceID: "hidden", SpanID: "s3", Service: "other", Partition: "p2", StartTime: base, EndTime: base}
	backend = &scriptedTracePageBackend{
		fakeLogEngineBackend: &fakeLogEngineBackend{},
		pages: [][]segment.TraceRecord{
			{hidden},
			{older},
		},
		truncated:  []bool{true, false},
		watermarks: []time.Time{base, base.Add(-time.Minute)},
	}
	svc = &Service{defaultTenant: "default", logEngine: backend}
	out, _, _, err = svc.queryLocalTracePage(t.Context(), "default", "", signalIdentity{Partition: "p1"}, base.Add(-time.Hour), base.Add(time.Hour), 1, nil)
	if err != nil || len(out) != 0 {
		t.Fatalf("filtered page = %+v, %v", out, err)
	}

	// Empty truncated batches stop once no watermark progress is possible.
	backend = &scriptedTracePageBackend{
		fakeLogEngineBackend: &fakeLogEngineBackend{},
		pages:                [][]segment.TraceRecord{{}},
		truncated:            []bool{true},
		watermarks:           []time.Time{base.Add(-time.Hour)},
	}
	svc = &Service{defaultTenant: "default", logEngine: backend}
	if _, _, _, err := svc.queryLocalTracePage(t.Context(), "default", "", signalIdentity{}, base.Add(-time.Hour), base.Add(time.Hour), 1, nil); err != nil {
		t.Fatalf("empty batch: %v", err)
	}

	// Batch errors propagate.
	backend = &scriptedTracePageBackend{
		fakeLogEngineBackend: &fakeLogEngineBackend{},
		pages:                [][]segment.TraceRecord{{}},
		errs:                 []error{context.DeadlineExceeded},
	}
	svc = &Service{defaultTenant: "default", logEngine: backend}
	if _, _, _, err := svc.queryLocalTracePage(t.Context(), "default", "", signalIdentity{}, base.Add(-time.Hour), base.Add(time.Hour), 1, nil); err == nil {
		t.Fatal("expected batch error")
	}
}

func TestHandleLogSearchViaRouter(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	fake := &fakeLogEngineBackend{logs: []segment.LogRecord{
		{Tenant: "default", Service: "checkout", Partition: "p1", Body: "hello", Timestamp: base},
	}}
	svc := &Service{defaultTenant: "default", logEngine: fake}
	svc.SetProxyRouter(newProxyTestRouter(t, svc))

	rec := httptest.NewRecorder()
	svc.handleLogSearch(rec, httptest.NewRequest(http.MethodGet, "/v1/logs/search?service=checkout", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Returned int                 `json:"returned"`
		Results  []segment.LogRecord `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Returned != 1 {
		t.Fatalf("payload = %+v", payload)
	}

	// A CloudWatch log group is queried directly when the router does not
	// already return AWS records.
	svc.aws = &fakeAWSBackend{
		logGroups: []string{"/aws/lambda/foo"},
		logs:      []awsstore.LogRecord{{Message: "aws line", Timestamp: base}},
	}
	rec = httptest.NewRecorder()
	svc.handleLogSearch(rec, httptest.NewRequest(http.MethodGet, "/v1/logs/search?log_group=/aws/lambda/foo", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestLoadFederatedTraceAWS(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	aws := &fakeAWSBackend{spans: []awsstore.Span{{
		TraceID: "t1", SpanID: "a1", Service: "xray", StartTime: base, EndTime: base.Add(time.Millisecond), Region: "us-east-1", Account: "123",
	}}}
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{traces: tempoFixture()}, aws: aws}
	records, _, found, err := svc.loadFederatedTrace(context.Background(), "default", "t1", base.Add(-time.Hour), base.Add(time.Hour))
	if err != nil || !found || len(records) == 0 {
		t.Fatalf("records = %v, found=%v err=%v", records, found, err)
	}
}

func TestHandleTempoSearchRouter(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	upstream := &fakeProxyTracesUpstream{
		records: tempoFixture(),
		summary: []proxy.TraceSummary{{
			TraceID: "t1", RootServiceName: "checkout", Service: "checkout",
			StartTime: base, Duration: 120 * time.Millisecond,
		}},
	}
	svc := newTraceRouterService(t, upstream)

	rec := httptest.NewRecorder()
	svc.handleTempoSearch(rec, httptest.NewRequest(http.MethodGet, "/api/search?tags=service.name%3Dcheckout&spss=2", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "t1") {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestLokiAWSLogGroupValues(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{logs: []segment.LogRecord{
		{Tenant: "default", Service: "checkout", Timestamp: base, Body: "hello"},
	}}}
	svc.aws = &fakeAWSBackend{logGroups: []string{"guardian/us-east-1/123/p1/app", "guardian/us-east-1/123/p2/app"}}

	values := url.Values{}
	values.Set("start", base.Add(-time.Hour).Format(time.RFC3339))
	values.Set("end", base.Add(time.Minute).Format(time.RFC3339))
	rec := httptest.NewRecorder()
	svc.handleLokiLabelValues(rec, httptest.NewRequest(http.MethodGet, "/loki/api/v1/label/aws_log_group/values?"+values.Encode(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data []string `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Data) != 2 {
		t.Fatalf("data = %v", resp.Data)
	}
}

func TestHandleLokiQueryEmptyAndBadSince(t *testing.T) {
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{}}
	rec := httptest.NewRecorder()
	svc.handleLokiQuery(rec, httptest.NewRequest(http.MethodGet, "/loki/api/v1/query", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	svc.handleLokiQuery(rec, httptest.NewRequest(http.MethodGet, "/loki/api/v1/query?query="+url.QueryEscape(`{service=~".+"}`)+"&since=0s", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}
