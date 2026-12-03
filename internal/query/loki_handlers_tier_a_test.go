package query

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/segment"
)

func lokiTierAService(t *testing.T) (*Service, time.Time) {
	t.Helper()
	base := time.Now().UTC().Add(-time.Minute)
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{logs: []segment.LogRecord{
		{
			Tenant: "default", Service: "checkout", Partition: "p1", Body: "hello world",
			Timestamp: base, SeverityText: "INFO", TraceID: "trace-1", SpanID: "span-1",
			Attributes: map[string]string{"level": "info"},
		},
		{
			Tenant: "default", Service: "payments", Partition: "p1", Body: "payment failed",
			Timestamp: base.Add(20 * time.Second), SeverityText: "ERROR",
		},
	}}}
	return svc, base
}

func lokiRangeParams(base time.Time) string {
	return "&start=" + strconv.FormatInt(base.Add(-time.Hour).UnixNano(), 10) +
		"&end=" + strconv.FormatInt(base.Add(time.Minute).UnixNano(), 10)
}

func TestHandleLokiReady(t *testing.T) {
	rec := httptest.NewRecorder()
	(&Service{}).handleLokiReady(rec, httptest.NewRequest(http.MethodGet, "/ready", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", rec.Code)
	}

	svc, _ := lokiTierAService(t)
	rec = httptest.NewRecorder()
	svc.handleLokiReady(rec, httptest.NewRequest(http.MethodGet, "/ready", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "ready" {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestHandleLokiQueryHealthcheckAndErrors(t *testing.T) {
	svc, _ := lokiTierAService(t)

	req := httptest.NewRequest(http.MethodGet, "/loki/api/v1/query?query="+url.QueryEscape("vector(1) + vector(1)")+"&time=1700000000000000000", nil)
	rec := httptest.NewRecorder()
	svc.handleLokiQuery(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"resultType":"vector"`) {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/loki/api/v1/query?query="+url.QueryEscape(`{service="checkout"}`)+"&time=not-a-time", nil)
	rec = httptest.NewRecorder()
	svc.handleLokiQuery(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/loki/api/v1/query?query="+url.QueryEscape("{bad"), nil)
	rec = httptest.NewRecorder()
	svc.handleLokiQuery(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/loki/api/v1/query?query="+url.QueryEscape(`{service="checkout"}`)+"&since=bogus", nil)
	rec = httptest.NewRecorder()
	svc.handleLokiQuery(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid since") {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestHandleLokiQueryMetric(t *testing.T) {
	svc, base := lokiTierAService(t)
	query := `sum(count_over_time({service="checkout"}[5m]))`
	req := httptest.NewRequest(http.MethodGet, "/loki/api/v1/query?query="+url.QueryEscape(query)+
		"&time="+url.QueryEscape(base.Format(time.RFC3339Nano)), nil)
	rec := httptest.NewRecorder()
	svc.handleLokiQuery(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"resultType":"vector"`) {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestHandleLokiQueryDelegatesRange(t *testing.T) {
	svc, base := lokiTierAService(t)
	req := httptest.NewRequest(http.MethodGet, "/loki/api/v1/query?query="+url.QueryEscape(`{service="checkout"}`)+
		"&time="+url.QueryEscape(base.Format(time.RFC3339Nano))+"&since=1h&limit=10", nil)
	rec := httptest.NewRecorder()
	svc.handleLokiQuery(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"resultType":"streams"`) {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestHandleLokiQueryRange(t *testing.T) {
	svc, base := lokiTierAService(t)

	req := httptest.NewRequest(http.MethodGet, "/loki/api/v1/query_range?query="+url.QueryEscape(`{service="checkout"}`)+lokiRangeParams(base), nil)
	rec := httptest.NewRecorder()
	svc.handleLokiQueryRange(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data struct {
			ResultType string `json:"resultType"`
			Result     []struct {
				Values [][]string `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Data.ResultType != "streams" || len(resp.Data.Result) < 1 {
		t.Fatalf("data = %+v", resp.Data)
	}

	// Forward direction and limit.
	req = httptest.NewRequest(http.MethodGet, "/loki/api/v1/query_range?query="+url.QueryEscape(`{service="checkout"}`)+lokiRangeParams(base)+"&direction=forward&limit=5", nil)
	rec = httptest.NewRecorder()
	svc.handleLokiQueryRange(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}

	// Metric range query.
	metricQuery := `sum(count_over_time({service="checkout"}[5m]))`
	req = httptest.NewRequest(http.MethodGet, "/loki/api/v1/query_range?query="+url.QueryEscape(metricQuery)+lokiRangeParams(base)+"&step=1m", nil)
	rec = httptest.NewRecorder()
	svc.handleLokiQueryRange(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"resultType":"matrix"`) {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Invalid start/end and query.
	req = httptest.NewRequest(http.MethodGet, "/loki/api/v1/query_range?query=%7Bservice%3D%22checkout%22%7D&end=bogus", nil)
	rec = httptest.NewRecorder()
	svc.handleLokiQueryRange(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/loki/api/v1/query_range?query=%7Bbad&start=10&end=1", nil)
	rec = httptest.NewRecorder()
	svc.handleLokiQueryRange(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/loki/api/v1/query_range?query="+url.QueryEscape(`{service="checkout"}`)+"&start=20&end=10", nil)
	rec = httptest.NewRecorder()
	svc.handleLokiQueryRange(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestHandleLokiLabelsAndValues(t *testing.T) {
	svc, base := lokiTierAService(t)

	req := httptest.NewRequest(http.MethodGet, "/loki/api/v1/labels"+strings.Replace(lokiRangeParams(base), "&", "?", 1), nil)
	rec := httptest.NewRecorder()
	svc.handleLokiLabels(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var labels struct {
		Data []string `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &labels); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, label := range labels.Data {
		if label == "service" {
			found = true
		}
	}
	if !found {
		t.Fatalf("labels = %v", labels.Data)
	}

	// Invalid range.
	req = httptest.NewRequest(http.MethodGet, "/loki/api/v1/labels?start=20&end=10", nil)
	rec = httptest.NewRecorder()
	svc.handleLokiLabels(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	// Label values.
	req = httptest.NewRequest(http.MethodGet, "/loki/api/v1/label/service/values"+strings.Replace(lokiRangeParams(base), "&", "?", 1), nil)
	rec = httptest.NewRecorder()
	svc.handleLokiLabelValues(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var values struct {
		Data []string `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &values); err != nil {
		t.Fatal(err)
	}
	if len(values.Data) == 0 {
		t.Fatalf("values = %v", values.Data)
	}

	// Path without /values.
	rec = httptest.NewRecorder()
	svc.handleLokiLabelValues(rec, httptest.NewRequest(http.MethodGet, "/loki/api/v1/label/service", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d", rec.Code)
	}

	// Empty label name.
	rec = httptest.NewRecorder()
	svc.handleLokiLabelValues(rec, httptest.NewRequest(http.MethodGet, "/loki/api/v1/label//values", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	// Invalid range.
	rec = httptest.NewRecorder()
	svc.handleLokiLabelValues(rec, httptest.NewRequest(http.MethodGet, "/loki/api/v1/label/service/values?start=20&end=10", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestHandleLokiSeries(t *testing.T) {
	svc, base := lokiTierAService(t)
	req := httptest.NewRequest(http.MethodGet, "/loki/api/v1/series?match%5B%5D="+url.QueryEscape(`{service="checkout"}`)+lokiRangeParams(base), nil)
	rec := httptest.NewRecorder()
	svc.handleLokiSeries(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var series struct {
		Data []map[string]string `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &series); err != nil {
		t.Fatal(err)
	}
	foundSeries := false
	for _, entry := range series.Data {
		if entry["service_alias"] == "checkout" {
			foundSeries = true
		}
	}
	if !foundSeries {
		t.Fatalf("series = %+v", series.Data)
	}

	// Empty query defaults to all services.
	req = httptest.NewRequest(http.MethodGet, "/loki/api/v1/series"+strings.Replace(lokiRangeParams(base), "&", "?", 1), nil)
	rec = httptest.NewRecorder()
	svc.handleLokiSeries(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}

	// Invalid range.
	req = httptest.NewRequest(http.MethodGet, "/loki/api/v1/series?start=20&end=10", nil)
	rec = httptest.NewRecorder()
	svc.handleLokiSeries(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}
}

type failingLogsBackend struct {
	*fakeLogEngineBackend
}

func (f failingLogsBackend) QueryLogs(context.Context, string, string, string, time.Time, time.Time, int) ([]segment.LogRecord, error) {
	return nil, errors.New("backend down")
}

func TestLokiBackendErrors(t *testing.T) {
	base := time.Now().UTC()
	svc := &Service{defaultTenant: "default", logEngine: logsOnlyBackend{LogEngineBackend: failingLogsBackend{&fakeLogEngineBackend{}}}}
	req := httptest.NewRequest(http.MethodGet, "/loki/api/v1/query_range?query="+url.QueryEscape(`{service="checkout"}`)+lokiRangeParams(base), nil)
	rec := httptest.NewRecorder()
	svc.handleLokiQueryRange(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
	// Internal cause is surfaced without leaking backend detail.
	if !strings.Contains(rec.Body.String(), `"status":"error"`) {
		t.Fatalf("body = %s", rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/loki/api/v1/labels"+strings.Replace(lokiRangeParams(base), "&", "?", 1), nil)
	rec = httptest.NewRecorder()
	svc.handleLokiLabels(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestLokiHelpers(t *testing.T) {
	record := segment.LogRecord{
		Service: "checkout", Tenant: "t", Partition: "p1", Intent: "web", Asset: "api",
		SeverityText: "WARN", TraceID: "tr", SpanID: "sp",
		Attributes: map[string]string{"custom": "x"},
	}
	labels := lokiLabelsFromRecord(record)
	if labels["level"] != "warn" || labels["trace_id"] != "tr" || labels["span_id"] != "sp" {
		t.Fatalf("labels = %v", labels)
	}
	if labels["service_alias"] != "checkout" {
		t.Fatalf("service_alias = %q", labels["service_alias"])
	}
	if labels["service_name"] != labels["service"] {
		t.Fatalf("service_name = %q, service = %q", labels["service_name"], labels["service"])
	}

	if !hasLogSource([]segment.LogRecord{{Attributes: map[string]string{"source": "aws"}}}, "aws") {
		t.Fatal("expected aws source")
	}
	if hasLogSource([]segment.LogRecord{{Attributes: map[string]string{"source": "gcp"}}}, "aws") {
		t.Fatal("unexpected aws source")
	}

	if got := lokiTargetLabels(httptest.NewRequest(http.MethodGet, "/?targetLabels=service,%20intent,", nil)); len(got) != 2 || got[0] != "service" || got[1] != "intent" {
		t.Fatalf("target labels = %v", got)
	}
	if got := lokiTargetLabels(httptest.NewRequest(http.MethodGet, "/", nil)); got != nil {
		t.Fatalf("target labels = %v", got)
	}

	streams := buildLokiStreams([]segment.LogRecord{
		{Service: "a", Timestamp: time.Unix(2, 0), Body: "second"},
		{Service: "a", Timestamp: time.Unix(1, 0), Body: "first"},
	}, "forward")
	if len(streams) != 1 || streams[0].Values[0][1] != "first" || streams[0].Values[1][1] != "second" {
		t.Fatalf("streams = %+v", streams)
	}
}

func TestLokiVolumeHandlers(t *testing.T) {
	svc, base := lokiTierAService(t)
	volRange := lokiRangeParams(base)

	// Index stats.
	rec := httptest.NewRecorder()
	svc.handleLokiIndexStats(rec, httptest.NewRequest(http.MethodGet, "/loki/api/v1/index/stats?query="+url.QueryEscape(`{service="checkout"}`)+strings.Replace(lokiRangeParams(base), "&", "&", -1), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("stats status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var stats struct {
		Streams int `json:"streams"`
		Entries int `json:"entries"`
		Bytes   int `json:"bytes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &stats); err != nil {
		t.Fatal(err)
	}
	if stats.Streams < 1 || stats.Entries < 1 || stats.Bytes < len("hello world") {
		t.Fatalf("stats = %+v", stats)
	}

	// Index volume grouped by service.
	rec = httptest.NewRecorder()
	svc.handleLokiIndexVolume(rec, httptest.NewRequest(http.MethodGet, "/loki/api/v1/index/volume?query="+url.QueryEscape(`{service=~".+"}`)+volRange+"&targetLabels=service", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("volume status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var volume struct {
		Data struct {
			Result []map[string]any `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &volume); err != nil {
		t.Fatal(err)
	}
	if len(volume.Data.Result) < 1 {
		t.Fatalf("volume result = %+v", volume.Data.Result)
	}

	// Volume range with explicit step.
	rec = httptest.NewRecorder()
	svc.handleLokiIndexVolumeRange(rec, httptest.NewRequest(http.MethodGet, "/loki/api/v1/index/volume_range?query="+url.QueryEscape(`{service=~".+"}`)+volRange+"&targetLabels=service&step=1m", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("volume range status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var matrix struct {
		Data struct {
			ResultType string           `json:"resultType"`
			Result     []map[string]any `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &matrix); err != nil {
		t.Fatal(err)
	}
	if matrix.Data.ResultType != "matrix" || len(matrix.Data.Result) < 1 {
		t.Fatalf("matrix = %+v", matrix.Data)
	}

	// Invalid requests for all three volume endpoints.
	bad := httptest.NewRequest(http.MethodGet, "/loki/api/v1/index/volume?start=20&end=10", nil)
	for _, fn := range []func(http.ResponseWriter, *http.Request){
		svc.handleLokiIndexStats,
		svc.handleLokiIndexVolume,
		svc.handleLokiIndexVolumeRange,
	} {
		rec = httptest.NewRecorder()
		fn(rec, bad.Clone(bad.Context()))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d", rec.Code)
		}
	}

	// Static compatibility endpoints.
	rec = httptest.NewRecorder()
	svc.handleLokiBuildInfo(rec, httptest.NewRequest(http.MethodGet, "/loki/api/v1/status/buildinfo", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), lokiBuildVersion) {
		t.Fatalf("buildinfo = %s", rec.Body.String())
	}
	for _, handler := range []struct {
		fn  func(http.ResponseWriter, *http.Request)
		url string
	}{
		{svc.handleLokiPatterns, "/loki/api/v1/patterns"},
		{svc.handleLokiDetectedFields, "/loki/api/v1/detected_fields?query=%7Bservice%3D%22a%22%7D"},
		{svc.handleLokiDetectedLabels, "/loki/api/v1/detected_labels"},
	} {
		rec = httptest.NewRecorder()
		handler.fn(rec, httptest.NewRequest(http.MethodGet, handler.url, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d", handler.url, rec.Code)
		}
	}
}

func TestGroupLogRecordsByLabels(t *testing.T) {
	records := []segment.LogRecord{
		{Service: "a", Timestamp: time.Unix(1, 0)},
		{Service: "a", Timestamp: time.Unix(2, 0)},
		{Service: "b", Timestamp: time.Unix(3, 0)},
	}
	groups, order := groupLogRecordsByLabels(records, []string{"service"})
	if len(order) != 2 || len(groups) != 2 {
		t.Fatalf("groups = %v order = %v", groups, order)
	}
	for _, key := range order {
		if groups[key].count == 0 {
			t.Fatalf("empty group %q", key)
		}
	}
	all, _ := groupLogRecordsByLabels(records, nil)
	if len(all) != 1 {
		t.Fatalf("nil target groups = %v", all)
	}
}
