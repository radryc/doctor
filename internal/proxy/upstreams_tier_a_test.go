package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/segment"
	awsstore "github.com/radryc/doctor/internal/store/aws"
	gcpstore "github.com/radryc/doctor/internal/store/gcp"
	"github.com/radryc/doctor/internal/tempo"
)

func jsonServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	return httptest.NewServer(handler)
}

func writeJSONBody(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, body)
}

type tierARoundTripper func(*http.Request) (*http.Response, error)

func (f tierARoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func failingHTTPClient() *http.Client {
	return &http.Client{Transport: tierARoundTripper(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("dial failed")
	})}
}

// ---- Prometheus HTTP upstream ----

func TestPromHTTPUpstreamSuccess(t *testing.T) {
	server := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/query"):
			writeJSONBody(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
		case r.URL.Path == "/api/v1/series":
			writeJSONBody(w, `{"status":"success","data":[{"__name__":"up","job":"api"}]}`)
		case r.URL.Path == "/api/v1/labels":
			writeJSONBody(w, `{"status":"success","data":["__name__","job"]}`)
		case strings.HasPrefix(r.URL.Path, "/api/v1/label/"):
			writeJSONBody(w, `{"status":"success","data":["up","api"]}`)
		default:
			http.NotFound(w, r)
		}
	})
	defer server.Close()

	upstream := NewPromHTTPUpstream(Backend{Name: "prom", BaseURL: server.URL + "/", Token: "tok", Tenant: "tenant"}, server.Client())
	now := time.Now()
	if _, err := upstream.PromInstant(context.Background(), "t", "up", now); err != nil {
		t.Fatalf("PromInstant: %v", err)
	}
	if _, err := upstream.PromRange(context.Background(), "t", "up", now, now.Add(time.Minute), time.Second); err != nil {
		t.Fatalf("PromRange: %v", err)
	}
	if series, err := upstream.PromSeries(context.Background(), "t", []string{"up"}, now, now.Add(time.Minute)); err != nil || len(series) != 1 {
		t.Fatalf("PromSeries = %#v %v", series, err)
	}
	if labels, err := upstream.PromLabels(context.Background(), "t", []string{"up"}, now, now.Add(time.Minute)); err != nil || len(labels) != 2 {
		t.Fatalf("PromLabels = %#v %v", labels, err)
	}
	if values, err := upstream.PromLabelValues(context.Background(), "t", "job", []string{"up"}, now, now.Add(time.Minute)); err != nil || len(values) != 2 {
		t.Fatalf("PromLabelValues = %#v %v", values, err)
	}
	if upstream.Name() != "prom" {
		t.Fatalf("Name = %q", upstream.Name())
	}
	if got := NewPromHTTPUpstream(Backend{Name: "p"}, nil); got.client == nil {
		t.Fatal("expected a default client")
	}
}

func TestPromHTTPUpstreamErrors(t *testing.T) {
	server := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "series") || strings.Contains(r.URL.Path, "labels") || strings.Contains(r.URL.Path, "values") {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "boom")
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "boom")
	})
	defer server.Close()
	upstream := NewPromHTTPUpstream(Backend{Name: "prom", BaseURL: server.URL}, server.Client())
	now := time.Now()
	if _, err := upstream.PromInstant(context.Background(), "t", "up", now); err == nil {
		t.Fatal("expected instant HTTP error")
	}
	if _, err := upstream.PromRange(context.Background(), "t", "up", now, now, 0); err == nil {
		t.Fatal("expected range HTTP error")
	}
	if _, err := upstream.PromSeries(context.Background(), "t", nil, time.Time{}, time.Time{}); err == nil {
		t.Fatal("expected series HTTP error")
	}
	if _, err := upstream.PromLabels(context.Background(), "t", nil, time.Time{}, time.Time{}); err == nil {
		t.Fatal("expected labels HTTP error")
	}
	if _, err := upstream.PromLabelValues(context.Background(), "t", "job", nil, time.Time{}, time.Time{}); err == nil {
		t.Fatal("expected label values HTTP error")
	}

	badJSON := jsonServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSONBody(w, "not-json")
	})
	defer badJSON.Close()
	bad := NewPromHTTPUpstream(Backend{Name: "prom", BaseURL: badJSON.URL}, badJSON.Client())
	if _, err := bad.PromInstant(context.Background(), "t", "up", now); err == nil {
		t.Fatal("expected instant decode error")
	}
	if _, err := bad.PromSeries(context.Background(), "t", nil, time.Time{}, time.Time{}); err == nil {
		t.Fatal("expected series decode error")
	}

	transport := NewPromHTTPUpstream(Backend{Name: "prom", BaseURL: "http://prom"}, failingHTTPClient())
	if _, err := transport.PromInstant(context.Background(), "t", "up", now); err == nil {
		t.Fatal("expected instant transport error")
	}
	if _, err := transport.PromSeries(context.Background(), "t", nil, time.Time{}, time.Time{}); err == nil {
		t.Fatal("expected series transport error")
	}

	invalid := NewPromHTTPUpstream(Backend{Name: "prom", BaseURL: "http://bad host"}, nil)
	if _, err := invalid.PromInstant(context.Background(), "t", "up", now); err == nil {
		t.Fatal("expected instant request error")
	}
	if _, err := invalid.PromLabels(context.Background(), "t", nil, time.Time{}, time.Time{}); err == nil {
		t.Fatal("expected labels request error")
	}
}

// ---- Loki upstream ----

func TestLokiUpstreamSuccessAndConversion(t *testing.T) {
	server := jsonServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSONBody(w, `{"status":"success","data":{"resultType":"streams","result":[{"stream":{"service":"api","pod":"p"},"values":[["1700000000000000000","hello"],["bad","skipped"],["1700000000000000000"]]}]}}`)
	})
	defer server.Close()
	upstream := NewLokiHTTPUpstream(Backend{Name: "loki", BaseURL: server.URL, Token: "tok", Tenant: "tenant"}, server.Client())
	records, err := upstream.QueryLogs(context.Background(), "tenant", LogPushdown{Selector: `{job="api"}`, LineFilters: []LogLineFilter{{Op: "|=", Value: "x"}}}, time.Now(), time.Now(), 10)
	if err != nil || len(records) != 1 {
		t.Fatalf("QueryLogs = %#v %v", records, err)
	}
	if records[0].Service != "api" || records[0].Attributes["pod"] != "p" {
		t.Fatalf("record = %#v", records[0])
	}
	if upstream.Name() != "loki" {
		t.Fatalf("Name = %q", upstream.Name())
	}
	if got := NewLokiHTTPUpstream(Backend{Name: "l"}, nil); got.client == nil {
		t.Fatal("expected a default client")
	}
}

func TestLokiUpstreamErrors(t *testing.T) {
	errorServer := jsonServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, "down")
	})
	defer errorServer.Close()
	upstream := NewLokiHTTPUpstream(Backend{Name: "loki", BaseURL: errorServer.URL}, errorServer.Client())
	if _, err := upstream.QueryLogs(context.Background(), "t", LogPushdown{}, time.Time{}, time.Time{}, 1); err == nil {
		t.Fatal("expected HTTP error")
	}

	badJSON := jsonServer(t, func(w http.ResponseWriter, _ *http.Request) { writeJSONBody(w, "not-json") })
	defer badJSON.Close()
	if _, err := NewLokiHTTPUpstream(Backend{Name: "loki", BaseURL: badJSON.URL}, badJSON.Client()).QueryLogs(context.Background(), "t", LogPushdown{}, time.Time{}, time.Time{}, 1); err == nil {
		t.Fatal("expected decode error")
	}

	if _, err := NewLokiHTTPUpstream(Backend{Name: "loki", BaseURL: "http://bad host"}, nil).QueryLogs(context.Background(), "t", LogPushdown{}, time.Time{}, time.Time{}, 1); err == nil {
		t.Fatal("expected request error")
	}
	transport := NewLokiHTTPUpstream(Backend{Name: "loki", BaseURL: "http://loki"}, failingHTTPClient())
	if _, err := transport.QueryLogs(context.Background(), "t", LogPushdown{}, time.Time{}, time.Time{}, 1); err == nil {
		t.Fatal("expected transport error")
	}
}

func TestLogPushdownQueryTierA(t *testing.T) {
	got := LogPushdown{Selector: ` {job="api"} `, LineFilters: []LogLineFilter{{Op: "|=", Value: "a b"}}}.Query()
	if got != `{job="api"} |= "a b"` {
		t.Fatalf("Query = %q", got)
	}
}

// ---- Tempo upstream ----

func TestTempoUpstreamSuccess(t *testing.T) {
	server := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/traces/"):
			writeJSONBody(w, `{"batches":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"api"}}]},"scopeSpans":[{"spans":[{"traceId":"t1","spanId":"s1","name":"op","startTimeUnixNano":"1700000000000000000","endTimeUnixNano":"1700000001000000000","status":{"code":"STATUS_CODE_OK","message":"ok"},"events":[{"name":"e","timeUnixNano":"1700000000500000000","attributes":[{"key":"k","value":{"stringValue":"v"}}]}]}]}]}]}`)
		case strings.HasSuffix(r.URL.Path, "/tags"):
			writeJSONBody(w, `{"tagNames":["service.name"]}`)
		case strings.HasSuffix(r.URL.Path, "/values"):
			writeJSONBody(w, `{"tagValues":[{"type":"string","value":"api"},{"value":""}]}`)
		default:
			writeJSONBody(w, `{"traces":[{"traceID":"t1","rootServiceName":"api","startTimeUnixNano":"1700000000000000000","durationMs":5}]}`)
		}
	})
	defer server.Close()
	upstream := NewTempoHTTPUpstream(Backend{Name: "tempo", BaseURL: server.URL, Token: "tok", Tenant: "tenant"}, server.Client())

	services, err := upstream.ListServices(context.Background(), "tenant")
	if err != nil || len(services) != 1 || services[0] != "api" {
		t.Fatalf("ListServices = %#v %v", services, err)
	}
	summaries, err := upstream.SearchTraces(context.Background(), "tenant", TraceSearch{
		Service: "api", Tags: []TraceTag{{Key: "k", Value: "v"}}, From: time.Now(), To: time.Now().Add(time.Hour), Limit: 5, MinDuration: time.Second, MaxDuration: time.Minute,
	})
	if err != nil || len(summaries) != 1 || summaries[0].TraceID != "t1" {
		t.Fatalf("SearchTraces = %#v %v", summaries, err)
	}
	summaries, err = upstream.SearchTraceQL(context.Background(), "tenant", `{name="x"}`, time.Now(), time.Now(), 5)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("SearchTraceQL = %#v %v", summaries, err)
	}
	records, found, err := upstream.GetTrace(context.Background(), "tenant", "t1")
	if err != nil || !found || len(records) != 1 {
		t.Fatalf("GetTrace = %#v %v %v", records, found, err)
	}
	if records[0].StatusCode != "STATUS_CODE_OK" || len(records[0].Events) != 1 || records[0].Events[0].Attributes["k"] != "v" {
		t.Fatalf("record = %#v", records[0])
	}
	tags, err := upstream.TraceTags(context.Background(), "tenant")
	if err != nil || len(tags) != 1 {
		t.Fatalf("TraceTags = %#v %v", tags, err)
	}
	values, err := upstream.TraceTagValues(context.Background(), "tenant", "service.name")
	if err != nil || len(values) != 1 || values[0] != "api" {
		t.Fatalf("TraceTagValues = %#v %v", values, err)
	}
	if upstream.Name() != "tempo" {
		t.Fatalf("Name = %q", upstream.Name())
	}
	if got := NewTempoHTTPUpstream(Backend{Name: "t"}, nil); got.client == nil {
		t.Fatal("expected a default client")
	}
}

func TestTempoUpstreamErrorsAndNotFound(t *testing.T) {
	notFound := jsonServer(t, func(w http.ResponseWriter, _ *http.Request) { http.NotFound(w, nil) })
	defer notFound.Close()
	upstream := NewTempoHTTPUpstream(Backend{Name: "tempo", BaseURL: notFound.URL}, notFound.Client())
	records, found, err := upstream.GetTrace(context.Background(), "t", "missing")
	if err != nil || found || records != nil {
		t.Fatalf("GetTrace not found = %#v %v %v", records, found, err)
	}
	if _, err := upstream.SearchTraces(context.Background(), "t", TraceSearch{}); err == nil {
		t.Fatal("expected not-found error from search")
	}
	if isNotFound(errors.New("other")) {
		t.Fatal("isNotFound misclassified")
	}
	if (&notFoundError{backend: "b", path: "/p"}).Error() == "" {
		t.Fatal("notFoundError message")
	}

	errorServer := jsonServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "boom")
	})
	defer errorServer.Close()
	failing := NewTempoHTTPUpstream(Backend{Name: "tempo", BaseURL: errorServer.URL}, errorServer.Client())
	if _, _, err := failing.GetTrace(context.Background(), "t", "x"); err == nil {
		t.Fatal("expected HTTP error")
	}

	badJSON := jsonServer(t, func(w http.ResponseWriter, _ *http.Request) { writeJSONBody(w, "not-json") })
	defer badJSON.Close()
	if _, err := NewTempoHTTPUpstream(Backend{Name: "tempo", BaseURL: badJSON.URL}, badJSON.Client()).TraceTags(context.Background(), "t"); err == nil {
		t.Fatal("expected decode error")
	}
	if _, err := NewTempoHTTPUpstream(Backend{Name: "tempo", BaseURL: "http://bad host"}, nil).TraceTags(context.Background(), "t"); err == nil {
		t.Fatal("expected request error")
	}
	if _, err := NewTempoHTTPUpstream(Backend{Name: "tempo", BaseURL: "http://tempo"}, failingHTTPClient()).TraceTags(context.Background(), "t"); err == nil {
		t.Fatal("expected transport error")
	}
}

func TestTempoConversionHelpers(t *testing.T) {
	summaries := summariesFromTempo([]tempo.SearchTrace{{TraceID: "t", StartTimeUnixNano: "bad"}, {TraceID: "u", StartTimeUnixNano: "1700000000000000000"}})
	if len(summaries) != 2 || !summaries[0].StartTime.IsZero() || summaries[1].StartTime.IsZero() {
		t.Fatalf("summaries = %#v", summaries)
	}
	if got := keyValuesToMap(nil); got != nil {
		t.Fatalf("keyValuesToMap(nil) = %#v", got)
	}
	records := recordsFromTempo(tempo.Trace{Batches: []tempo.Batch{{
		Resource: tempo.Resource{Attributes: []tempo.KeyValue{{Key: "service.name", Value: tempo.Value{StringValue: "api"}}}},
		ScopeSpans: []tempo.ScopeSpans{{Spans: []tempo.Span{{
			TraceID: "t", SpanID: "s", Name: "op",
			StartTimeUnixNano: "bad", EndTimeUnixNano: "bad",
		}}}},
	}}})
	if len(records) != 1 || !records[0].StartTime.IsZero() {
		t.Fatalf("records = %#v", records)
	}
}

// ---- Elasticsearch upstream ----

func TestElasticsearchUpstreamSuccess(t *testing.T) {
	server := jsonServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSONBody(w, `{"columns":[{"name":"@timestamp","type":"date"},{"name":"body.text","type":"text"},{"name":"resource.attributes.service.name","type":"text"},{"name":"severity_text","type":"keyword"},{"name":"trace.id","type":"keyword"},{"name":"span.id","type":"keyword"},{"name":"attributes.custom","type":"keyword"}],"values":[["2026-06-01T00:00:00Z","hello","api","info","t","s","c"],[1700000000000,123,false,null,1.5,"x","y"]]}`)
	})
	defer server.Close()
	upstream := NewElasticsearchUpstream(Backend{Name: "es", BaseURL: server.URL, Token: "tok", Index: "logs-*", Schema: map[string]string{"service": "resource.attributes.service.name"}}, server.Client())
	records, err := upstream.QueryLogs(context.Background(), "tenant", LogPushdown{Selector: `{service="api"}`, LineFilters: []LogLineFilter{{Op: "|=", Value: "x"}}}, time.Time{}, time.Time{}, 10)
	if err != nil || len(records) != 2 {
		t.Fatalf("QueryLogs = %#v %v", records, err)
	}
	if records[0].Service != "api" || records[0].SeverityText != "info" || records[0].Attributes["attributes.custom"] != "c" {
		t.Fatalf("record = %#v", records[0])
	}
	if records[1].Body != "123" {
		t.Fatalf("numeric body = %q", records[1].Body)
	}
	if upstream.Name() != "es" {
		t.Fatalf("Name = %q", upstream.Name())
	}
	if got := NewElasticsearchUpstream(Backend{Name: "e"}, nil); got.client == nil {
		t.Fatal("expected a default client")
	}
}

func TestElasticsearchUpstreamErrors(t *testing.T) {
	upstream := NewElasticsearchUpstream(Backend{Name: "es", BaseURL: "http://es", Index: "logs-*"}, nil)
	if _, err := upstream.QueryLogs(context.Background(), "t", LogPushdown{Selector: `not-a-selector`}, time.Time{}, time.Time{}, 1); err == nil {
		t.Fatal("expected a translate error")
	}

	errorServer := jsonServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "boom")
	})
	defer errorServer.Close()
	if _, err := NewElasticsearchUpstream(Backend{Name: "es", BaseURL: errorServer.URL, Index: "logs-*"}, errorServer.Client()).QueryLogs(context.Background(), "t", LogPushdown{Selector: `{}`}, time.Time{}, time.Time{}, 1); err == nil {
		t.Fatal("expected HTTP error")
	}

	badJSON := jsonServer(t, func(w http.ResponseWriter, _ *http.Request) { writeJSONBody(w, "not-json") })
	defer badJSON.Close()
	if _, err := NewElasticsearchUpstream(Backend{Name: "es", BaseURL: badJSON.URL, Index: "logs-*"}, badJSON.Client()).QueryLogs(context.Background(), "t", LogPushdown{Selector: `{}`}, time.Time{}, time.Time{}, 1); err == nil {
		t.Fatal("expected decode error")
	}

	if _, err := NewElasticsearchUpstream(Backend{Name: "es", BaseURL: "http://bad host", Index: "logs-*"}, nil).QueryLogs(context.Background(), "t", LogPushdown{Selector: `{}`}, time.Time{}, time.Time{}, 1); err == nil {
		t.Fatal("expected request error")
	}
	if _, err := NewElasticsearchUpstream(Backend{Name: "es", BaseURL: "http://es", Index: "logs-*"}, failingHTTPClient()).QueryLogs(context.Background(), "t", LogPushdown{Selector: `{}`}, time.Time{}, time.Time{}, 1); err == nil {
		t.Fatal("expected transport error")
	}
}

func TestESQLConversionHelpers(t *testing.T) {
	if got := recordsFromESQL(esqlResponse{}, "t", "es", nil); got != nil {
		t.Fatalf("empty columns = %#v", got)
	}
	response := esqlResponse{Values: [][]any{{"2026-06-01T00:00:00Z", "body", map[string]any{"a": 1}}}}
	response.Columns = []struct {
		Name string `json:"name"`
		Type string `json:"type"`
	}{{Name: "@timestamp"}, {Name: "body.text"}, {Name: "custom"}}
	if got := recordsFromESQL(response, "t", "es", nil); len(got) != 1 || got[0].Attributes["custom"] != `{"a":1}` {
		t.Fatalf("records = %#v", got)
	}
	short := esqlResponse{Columns: response.Columns, Values: [][]any{{"2026-06-01T00:00:00Z"}}}
	if got := recordsFromESQL(short, "t", "es", nil); len(got) != 0 {
		t.Fatalf("short row should be skipped, got %#v", got)
	}

	if got := esStringValue(map[string]any{"a": 1}); got != `{"a":1}` {
		t.Fatalf("esStringValue map = %q", got)
	}
	if got := esStringValue(true); got != "true" {
		t.Fatalf("esStringValue bool = %q", got)
	}
	if got := esStringValue(nil); got != "" {
		t.Fatalf("esStringValue nil = %q", got)
	}
	if got := esTime("2026-06-01T00:00:00Z"); got.IsZero() {
		t.Fatal("esTime RFC3339")
	}
	if got := esTime("1700000000000"); got.IsZero() {
		t.Fatal("esTime millis")
	}
	if got := esTime(float64(1700000000000)); got.IsZero() {
		t.Fatal("esTime float")
	}
	if got := esTime("bad"); !got.IsZero() {
		t.Fatal("esTime invalid")
	}
	if got := esTime(nil); !got.IsZero() {
		t.Fatal("esTime nil")
	}
	filters := lineFiltersToTranslate([]LogLineFilter{{Op: "|=", Value: "x"}})
	if len(filters) != 1 || filters[0].Value != "x" {
		t.Fatalf("lineFiltersToTranslate = %#v", filters)
	}
}

// ---- BigQuery upstream ----

func bqBody(rows, fields string, pageToken, jobID string) string {
	return `{"jobComplete":true,"jobReference":{"jobId":"` + jobID + `"},"schema":{"fields":` + fields + `},"rows":` + rows + `,"pageToken":"` + pageToken + `"}`
}

func TestBigQueryUpstreamSuccessAndPaging(t *testing.T) {
	pages := 0
	server := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			pages++
			writeJSONBody(w, bqBody(`[{"f":[{"v":1700000001},{"v":"second"}]}]`,
				`[{"name":"timestamp"},{"name":"body"},{"name":"service"},{"name":"severity"},{"name":"trace_id"},{"name":"span_id"},{"name":"custom"}]`, "", "job"))
			return
		}
		writeJSONBody(w, bqBody(`[{"f":[{"v":"1700000000.5"},{"v":"hello"},{"v":"api"},{"v":"info"},{"v":"t"},{"v":"s"},{"v":{"x":1}}]}]`,
			`[{"name":"timestamp"},{"name":"body"},{"name":"service"},{"name":"severity"},{"name":"trace_id"},{"name":"span_id"},{"name":"custom"}]`, "p1", "job"))
	})
	defer server.Close()
	upstream := NewBigQueryUpstream(Backend{Name: "bq", BaseURL: server.URL, Token: "tok", Project: "proj", Dataset: "obs", Table: "logs"}, server.Client())
	records, err := upstream.QueryLogs(context.Background(), "tenant", LogPushdown{Selector: `{service="api"}`, LineFilters: []LogLineFilter{{Op: "|=", Value: "x"}}}, time.Now(), time.Now(), 10)
	if err != nil || len(records) != 2 || pages != 1 {
		t.Fatalf("QueryLogs = %#v %v pages=%d", records, err, pages)
	}
	if records[0].Service != "api" || records[0].Body != "hello" || records[0].Attributes["custom"] == "" {
		t.Fatalf("record = %#v", records[0])
	}
	if records[1].Body != "second" {
		t.Fatalf("page record = %#v", records[1])
	}
	if upstream.Name() != "bq" {
		t.Fatalf("Name = %q", upstream.Name())
	}
	if got := NewBigQueryUpstream(Backend{Name: "b"}, nil); got.client == nil || got.baseURL == "" {
		t.Fatal("expected defaults")
	}
}

func TestBigQueryUpstreamErrors(t *testing.T) {
	upstream := NewBigQueryUpstream(Backend{Name: "bq", BaseURL: "http://bq", Project: ""}, nil)
	if _, err := upstream.QueryLogs(context.Background(), "t", LogPushdown{}, time.Time{}, time.Time{}, 1); err == nil {
		t.Fatal("expected missing project error")
	}
	upstream = NewBigQueryUpstream(Backend{Name: "bq", BaseURL: "http://bq", Project: "p"}, nil)
	if _, err := upstream.QueryLogs(context.Background(), "t", LogPushdown{Selector: `not-a-selector`}, time.Time{}, time.Time{}, 1); err == nil {
		t.Fatal("expected translate error")
	}

	errorServer := jsonServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "boom")
	})
	defer errorServer.Close()
	if _, err := NewBigQueryUpstream(Backend{Name: "bq", BaseURL: errorServer.URL, Project: "p", Table: "t"}, errorServer.Client()).QueryLogs(context.Background(), "t", LogPushdown{Selector: `{}`}, time.Time{}, time.Time{}, 1); err == nil {
		t.Fatal("expected HTTP error")
	}

	badJSON := jsonServer(t, func(w http.ResponseWriter, _ *http.Request) { writeJSONBody(w, "not-json") })
	defer badJSON.Close()
	if _, err := NewBigQueryUpstream(Backend{Name: "bq", BaseURL: badJSON.URL, Project: "p", Table: "t"}, badJSON.Client()).QueryLogs(context.Background(), "t", LogPushdown{Selector: `{}`}, time.Time{}, time.Time{}, 1); err == nil {
		t.Fatal("expected decode error")
	}

	if _, err := NewBigQueryUpstream(Backend{Name: "bq", BaseURL: "http://bad host", Project: "p", Table: "t"}, nil).QueryLogs(context.Background(), "t", LogPushdown{Selector: `{}`}, time.Time{}, time.Time{}, 1); err == nil {
		t.Fatal("expected request error")
	}
	if _, err := NewBigQueryUpstream(Backend{Name: "bq", BaseURL: "http://bq", Project: "p", Table: "t"}, failingHTTPClient()).QueryLogs(context.Background(), "t", LogPushdown{Selector: `{}`}, time.Time{}, time.Time{}, 1); err == nil {
		t.Fatal("expected transport error")
	}

	// First page has a token, second page fails.
	pageCalls := 0
	pageServer := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			pageCalls++
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "page boom")
			return
		}
		writeJSONBody(w, bqBody(`[]`, `[{"name":"timestamp"},{"name":"body"}]`, "p1", "job"))
	})
	defer pageServer.Close()
	if _, err := NewBigQueryUpstream(Backend{Name: "bq", BaseURL: pageServer.URL, Project: "p", Table: "t"}, pageServer.Client()).QueryLogs(context.Background(), "t", LogPushdown{Selector: `{}`}, time.Time{}, time.Time{}, 1); err == nil {
		t.Fatal("expected page error")
	}
	if pageCalls != 1 {
		t.Fatalf("page calls = %d", pageCalls)
	}

	// Pagination stops when the job id is missing.
	noJob := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSONBody(w, bqBody(`[]`, `[{"name":"timestamp"},{"name":"body"}]`, "p1", ""))
	})
	defer noJob.Close()
	if _, err := NewBigQueryUpstream(Backend{Name: "bq", BaseURL: noJob.URL, Project: "p", Table: "t"}, noJob.Client()).QueryLogs(context.Background(), "t", LogPushdown{Selector: `{}`}, time.Time{}, time.Time{}, 1); err != nil {
		t.Fatalf("no-job paging: %v", err)
	}
}

func TestBigQueryConversionHelpers(t *testing.T) {
	if got := recordsFromBigQuery(nil, nil, "t", nil); got != nil {
		t.Fatalf("no fields = %#v", got)
	}
	fields := []struct {
		Name string `json:"name"`
		Type string `json:"type"`
	}{{Name: "timestamp"}, {Name: "body"}, {Name: "custom"}}
	rows := []struct {
		F []struct {
			V any `json:"v"`
		} `json:"f"`
	}{{F: []struct {
		V any `json:"v"`
	}{{V: 1700000000}, {V: true}, {V: map[string]any{"a": 1}}}}}
	records := recordsFromBigQuery(rows, fields, "t", nil)
	if len(records) != 1 || records[0].Body != "true" || records[0].Attributes["custom"] != `{"a":1}` {
		t.Fatalf("records = %#v", records)
	}
	if got := bqStringValue(nil); got != "" {
		t.Fatalf("bqStringValue nil = %q", got)
	}
	if got := bqStringValue(1.5); got != "1.5" {
		t.Fatalf("bqStringValue float = %q", got)
	}
	if got := bqTime("1700000000.5"); got.IsZero() {
		t.Fatal("bqTime seconds")
	}
	if got := bqTime("2026-06-01T00:00:00Z"); got.IsZero() {
		t.Fatal("bqTime RFC3339")
	}
	if got := bqTime(float64(1700000000)); got.IsZero() {
		t.Fatal("bqTime float")
	}
	if got := bqTime("bad"); !got.IsZero() {
		t.Fatal("bqTime invalid")
	}
	if _, err := (&BigQueryUpstream{name: "bq", baseURL: "http://bad host"}).fetchPage(context.Background(), "job", "p1"); err == nil {
		t.Fatal("expected fetchPage request error")
	}
}

// ---- AWS ----

type tierAAWSClient struct {
	enabled   bool
	err       error
	promErr   error
	logs      []awsstore.LogRecord
	lastLog   awsstore.LogQuery
	metrics   []awsstore.MetricDescriptor
	services  []awsstore.ServiceInfo
	logGroups []string
	traces    []awsstore.TraceSummary
	spans     []awsstore.Span
}

func (f *tierAAWSClient) Enabled() bool { return f.enabled }
func (f *tierAAWSClient) ListMetrics(context.Context, string, string) ([]awsstore.MetricDescriptor, error) {
	return f.metrics, f.err
}
func (f *tierAAWSClient) ListServices(context.Context) ([]awsstore.ServiceInfo, error) {
	return f.services, f.err
}
func (f *tierAAWSClient) ListLogGroups(context.Context) ([]string, error) {
	return f.logGroups, f.err
}
func (f *tierAAWSClient) QueryLogs(_ context.Context, q awsstore.LogQuery) ([]awsstore.LogRecord, error) {
	f.lastLog = q
	return f.logs, f.err
}
func (f *tierAAWSClient) QueryTraces(context.Context, awsstore.TraceQuery) ([]awsstore.TraceSummary, error) {
	return f.traces, f.err
}
func (f *tierAAWSClient) GetTrace(context.Context, string) ([]awsstore.Span, error) {
	return f.spans, f.err
}
func (f *tierAAWSClient) PrometheusQuery(context.Context, string, time.Time) (map[string]any, error) {
	return nil, f.promErr
}
func (f *tierAAWSClient) PrometheusQueryRange(context.Context, string, time.Time, time.Time, time.Duration) (map[string]any, error) {
	return nil, f.promErr
}
func (f *tierAAWSClient) PrometheusSeries(context.Context, []string, time.Time, time.Time) (map[string]any, error) {
	return nil, f.promErr
}
func (f *tierAAWSClient) PrometheusLabels(context.Context, []string, time.Time, time.Time) (map[string]any, error) {
	return nil, f.promErr
}
func (f *tierAAWSClient) PrometheusLabelValues(context.Context, string, []string, time.Time, time.Time) (map[string]any, error) {
	return nil, f.promErr
}

type resolvingAWSClient struct {
	*tierAAWSClient
	groups     []string
	resolveErr error
}

func (r *resolvingAWSClient) ResolveLogGroups(context.Context, string) ([]string, error) {
	return r.groups, r.resolveErr
}

func TestAWSQueryHelpers(t *testing.T) {
	if _, mode := AWSQueryMode(`rate(foo{source=~"aws|doctor"}[5m])`); mode != AWSQueryMixed {
		t.Fatalf("mixed mode = %d", mode)
	}
	if _, mode := AWSQueryMode(`foo{job="api"}`); mode != AWSQueryNone {
		t.Fatalf("none mode = %d", mode)
	}
	hasAWS, forwarded := AWSMatches([]string{`{source="aws"}`, `{job="api"}`})
	if !hasAWS || len(forwarded) != 2 {
		t.Fatalf("AWSMatches = %v %#v", hasAWS, forwarded)
	}
	if got := AWSPartition("", "123"); got != "123" {
		t.Fatalf("account partition = %q", got)
	}
	if got := AWSPartition("", ""); got != SourceAWS {
		t.Fatalf("default partition = %q", got)
	}
	attrs := map[string]string{AWSPartitionLabel: "explicit"}
	ApplyAWSPartition(attrs, "us-east-1", "123")
	if attrs[AWSPartitionLabel] != "explicit" || attrs[AttrAWSRegion] != "us-east-1" || attrs[AttrAWSAccount] != "123" {
		t.Fatalf("attrs = %#v", attrs)
	}
	if got := LogGroupPartition("222:guardian/123/us-east-1/web/api"); got != "web" {
		t.Fatalf("LogGroupPartition = %q", got)
	}
	if got := awsLogGroupPartition("not-guardian"); got != "" {
		t.Fatalf("invalid log group = %q", got)
	}
}

func TestAWSLogsForLoki(t *testing.T) {
	base := tierAAWSClient{enabled: true, logs: []awsstore.LogRecord{{Message: "hello"}}}
	client := &base
	pushdown := LogPushdown{
		Selector:    `{source="aws", aws_log_group="guardian/1/us-east-1/web/api"}`,
		LineFilters: []LogLineFilter{{Op: "|=", Value: "a"}, {Op: "|~", Value: "b.*"}, {Op: "!=", Value: "c"}, {Op: "!~", Value: "d.*"}},
	}
	records, err := AWSLogsForLoki(context.Background(), client, "tenant", pushdown, time.Now(), time.Now(), 5)
	if err != nil || len(records) != 1 {
		t.Fatalf("AWSLogsForLoki = %#v %v", records, err)
	}
	if len(client.lastLog.LogGroups) != 1 || !strings.Contains(client.lastLog.Query, "not like") {
		t.Fatalf("log query = %#v", client.lastLog)
	}

	// Exact and pipe-separated groups.
	client.lastLog = awsstore.LogQuery{}
	pushdown.Selector = `{source="aws", aws_log_group="a|b"}`
	if _, err := AWSLogsForLoki(context.Background(), client, "t", pushdown, time.Now(), time.Now(), 5); err != nil {
		t.Fatalf("pipe groups: %v", err)
	}
	if len(client.lastLog.LogGroups) != 2 {
		t.Fatalf("pipe groups = %#v", client.lastLog.LogGroups)
	}

	// Regex log groups resolved through the optional resolver.
	resolver := &resolvingAWSClient{tierAAWSClient: &tierAAWSClient{enabled: true}, groups: []string{"guardian/1/us-east-1/web/api"}}
	pushdown.Selector = `{source="aws", aws_log_group=~"guardian/.*"}`
	if _, err := AWSLogsForLoki(context.Background(), resolver, "t", pushdown, time.Now(), time.Now(), 5); err != nil {
		t.Fatalf("resolver groups: %v", err)
	}
	resolver.resolveErr = errors.New("resolve")
	if _, err := AWSLogsForLoki(context.Background(), resolver, "t", pushdown, time.Now(), time.Now(), 5); err == nil {
		t.Fatal("expected resolver error")
	}

	// Regex groups fall back to ListLogGroups when no resolver is available.
	base.logGroups = []string{"guardian/1/us-east-1/web/api", "other"}
	if _, err := AWSLogsForLoki(context.Background(), client, "t", pushdown, time.Now(), time.Now(), 5); err != nil {
		t.Fatalf("list groups: %v", err)
	}
	base.logGroups = nil
	if records, err := AWSLogsForLoki(context.Background(), client, "t", pushdown, time.Now(), time.Now(), 5); err != nil || records != nil {
		t.Fatalf("no matching groups = %#v %v", records, err)
	}

	// All-ignored regex patterns return nothing.
	pushdown.Selector = `{source="aws", aws_log_group=~" | "}`
	if records, err := AWSLogsForLoki(context.Background(), client, "t", pushdown, time.Now(), time.Now(), 5); err != nil || records != nil {
		t.Fatalf("invalid patterns = %#v %v", records, err)
	}

	// Disabled and mismatched selectors are no-ops.
	if records, err := AWSLogsForLoki(context.Background(), nil, "t", pushdown, time.Time{}, time.Time{}, 1); err != nil || records != nil {
		t.Fatalf("nil client = %#v %v", records, err)
	}
	base.enabled = false
	if records, err := AWSLogsForLoki(context.Background(), client, "t", pushdown, time.Time{}, time.Time{}, 1); err != nil || records != nil {
		t.Fatalf("disabled client = %#v %v", records, err)
	}
	base.enabled = true
	if records, err := AWSLogsForLoki(context.Background(), client, "t", LogPushdown{Selector: `{job="api"}`}, time.Time{}, time.Time{}, 1); err != nil || records != nil {
		t.Fatalf("mismatched selector = %#v %v", records, err)
	}

	// Query errors propagate.
	base.err = errors.New("query failed")
	pushdown.Selector = `{source="aws", aws_log_group="a"}`
	if _, err := AWSLogsForLoki(context.Background(), client, "t", pushdown, time.Time{}, time.Time{}, 1); err == nil {
		t.Fatal("expected query error")
	}
}

func TestAWSDiscoveryHelpers(t *testing.T) {
	client := &tierAAWSClient{enabled: true,
		metrics:   []awsstore.MetricDescriptor{{MetricName: "b"}, {MetricName: "a"}, {MetricName: "a"}, {MetricName: " "}},
		logGroups: []string{"b", "a", "a", " "},
		services:  []awsstore.ServiceInfo{{Name: "b"}, {Name: "a"}, {Name: "a"}, {Name: ""}},
	}
	if names := AWSMetricNames(context.Background(), client); len(names) != 2 || names[0] != "a" {
		t.Fatalf("metric names = %#v", names)
	}
	if groups := AWSLogGroups(context.Background(), client); len(groups) != 2 || groups[0] != "a" {
		t.Fatalf("log groups = %#v", groups)
	}
	services, err := AWSServices(context.Background(), client)
	if err != nil || len(services) != 2 || services[0] != "a" {
		t.Fatalf("services = %#v %v", services, err)
	}
	if AWSMetricNames(context.Background(), nil) != nil || AWSLogGroups(context.Background(), nil) != nil {
		t.Fatal("nil client should produce no discovery data")
	}
	if services, err := AWSServices(context.Background(), nil); err != nil || services != nil {
		t.Fatalf("nil services = %#v %v", services, err)
	}
	client.err = errors.New("boom")
	if AWSMetricNames(context.Background(), client) != nil || AWSLogGroups(context.Background(), client) != nil {
		t.Fatal("errors should produce no discovery data")
	}
	if _, err := AWSServices(context.Background(), client); err == nil {
		t.Fatal("expected services error")
	}
}

func TestAWSLogRecordsDefaults(t *testing.T) {
	records := AWSLogRecords([]awsstore.LogRecord{{Message: "x"}}, "t", "default", "acct", "reg")
	if len(records) != 1 {
		t.Fatalf("records = %#v", records)
	}
	record := records[0]
	if record.Partition != "reg" || record.Service != SourceAWS {
		t.Fatalf("record = %#v", record)
	}
	if record.Attributes["aws_log_group"] != "default" || record.Attributes[AttrAWSAccount] != "acct" {
		t.Fatalf("attributes = %#v", record.Attributes)
	}
}

func TestAWSUpstreamMethods(t *testing.T) {
	now := time.Now()
	client := &tierAAWSClient{enabled: true,
		spans: []awsstore.Span{{
			TraceID: "1-4bf92f3577b34da6a3ce929d0e0e4736", SpanID: "s", Name: "op", Service: "api",
			StartTime: now, EndTime: now.Add(time.Second), StatusCode: "OK", Region: "us-east-1", Account: "1", Partition: "p",
			Attributes: map[string]string{"k": "v", "empty": ""},
		}},
		traces: []awsstore.TraceSummary{{
			TraceID: "1-4bf92f3577b34da6a3ce929d0e0e4736", Service: "api", StartTime: now, Duration: time.Second, Region: "us-east-1", Account: "1", Partition: "p",
		}},
		services: []awsstore.ServiceInfo{{Name: "api"}},
	}
	upstream := &AWSUpstream{Client: client}
	if upstream.Name() != SourceAWS {
		t.Fatalf("Name = %q", upstream.Name())
	}
	if _, err := upstream.PromInstant(context.Background(), "t", "up", now); err != nil {
		t.Fatalf("PromInstant: %v", err)
	}
	if _, err := upstream.PromRange(context.Background(), "t", "up", now, now, time.Second); err != nil {
		t.Fatalf("PromRange: %v", err)
	}
	if _, err := upstream.PromSeries(context.Background(), "t", nil, now, now); err != nil {
		t.Fatalf("PromSeries: %v", err)
	}
	if _, err := upstream.PromLabels(context.Background(), "t", nil, now, now); err != nil {
		t.Fatalf("PromLabels: %v", err)
	}
	if _, err := upstream.PromLabelValues(context.Background(), "t", "__name__", nil, now, now); err != nil {
		t.Fatalf("PromLabelValues name: %v", err)
	}
	client.promErr = errors.New("prom")
	if _, err := upstream.PromLabelValues(context.Background(), "t", "job", nil, now, now); err == nil {
		t.Fatal("expected label values error")
	}
	client.promErr = nil

	records, found, err := upstream.GetTrace(context.Background(), "t", "4bf92f3577b34da6a3ce929d0e0e4736")
	if err != nil || !found || len(records) != 1 {
		t.Fatalf("GetTrace = %#v %v %v", records, found, err)
	}
	if records[0].Attributes["k"] != "v" || records[0].Attributes["empty"] != "" {
		t.Fatalf("attributes = %#v", records[0].Attributes)
	}
	if records[0].Attributes[AWSPartitionLabel] != "p" {
		t.Fatalf("partition attr = %#v", records[0].Attributes)
	}

	summaries, err := upstream.SearchTraces(context.Background(), "t", TraceSearch{
		Service: "api",
		Tags:    []TraceTag{{Key: "region", Value: "us-east-1"}, {Key: "unknown", Value: "x"}},
		NotTags: []TraceTag{{Key: "service", Value: "other"}},
	})
	if err != nil || len(summaries) != 1 {
		t.Fatalf("SearchTraces = %#v %v", summaries, err)
	}
	if _, err := upstream.SearchTraces(context.Background(), "t", TraceSearch{Tags: []TraceTag{{Key: "region", Value: "eu"}}}); err != nil {
		t.Fatalf("mismatched search: %v", err)
	}

	services, err := upstream.ListServices(context.Background(), "t")
	if err != nil || len(services) != 1 {
		t.Fatalf("ListServices = %#v %v", services, err)
	}
	if tags, _ := upstream.TraceTags(context.Background(), "t"); len(tags) != 3 {
		t.Fatalf("TraceTags = %#v", tags)
	}
	if values, _ := upstream.TraceTagValues(context.Background(), "t", "service.name"); len(values) != 1 {
		t.Fatalf("TraceTagValues = %#v", values)
	}
	if values, _ := upstream.TraceTagValues(context.Background(), "t", "unknown"); values != nil {
		t.Fatalf("unknown tag values = %#v", values)
	}

	// Filters apply to records and summaries.
	filtered := &AWSUpstream{Client: client, FilterSpans: func(context.Context, []segment.TraceRecord) []segment.TraceRecord { return nil }}
	if records, found, err := filtered.GetTrace(context.Background(), "t", "4bf92f3577b34da6a3ce929d0e0e4736"); err != nil || found || records != nil {
		t.Fatalf("filtered GetTrace = %#v %v %v", records, found, err)
	}
	filtered = &AWSUpstream{Client: client, FilterSummaries: func(context.Context, []TraceSummary) []TraceSummary { return nil }}
	if summaries, err := filtered.SearchTraces(context.Background(), "t", TraceSearch{}); err != nil || summaries != nil {
		t.Fatalf("filtered SearchTraces = %#v %v", summaries, err)
	}

	// Disabled / nil clients.
	disabled := &AWSUpstream{Client: &tierAAWSClient{}}
	if summaries, err := disabled.SearchTraces(context.Background(), "t", TraceSearch{}); err != nil || summaries != nil {
		t.Fatalf("disabled search = %#v %v", summaries, err)
	}
	if records, found, err := disabled.GetTraceRaw(context.Background(), "t", "x"); err != nil || found || records != nil {
		t.Fatalf("disabled raw trace = %#v %v %v", records, found, err)
	}
}

func TestAWSUpstreamErrors(t *testing.T) {
	now := time.Now()
	client := &tierAAWSClient{enabled: true, err: errors.New("boom"), promErr: errors.New("prom")}
	upstream := &AWSUpstream{Client: client}
	if _, err := upstream.PromInstant(context.Background(), "t", "up", now); err == nil {
		t.Fatal("expected instant error")
	}
	if _, err := upstream.PromRange(context.Background(), "t", "up", now, now, time.Second); err == nil {
		t.Fatal("expected range error")
	}
	if _, err := upstream.PromSeries(context.Background(), "t", nil, now, now); err == nil {
		t.Fatal("expected series error")
	}
	if _, err := upstream.PromLabels(context.Background(), "t", nil, now, now); err == nil {
		t.Fatal("expected labels error")
	}
	if _, _, err := upstream.GetTraceRaw(context.Background(), "t", "x"); err == nil {
		t.Fatal("expected trace error")
	}
	if _, err := upstream.SearchTraces(context.Background(), "t", TraceSearch{}); err == nil {
		t.Fatal("expected search error")
	}
	if _, err := upstream.ListServices(context.Background(), "t"); err == nil {
		t.Fatal("expected services error")
	}
	if _, err := upstream.QueryLogs(context.Background(), "t", LogPushdown{Selector: `{source="aws", aws_log_group="a"}`}, now, now, 1); err == nil {
		t.Fatal("expected logs error")
	}
	if records, err := AWSLogsForLoki(context.Background(), &tierAAWSClient{enabled: true, logs: []awsstore.LogRecord{{Message: "x"}}, err: nil}, "t", LogPushdown{Selector: `{source="aws"}`}, now, now, 1); err != nil || records != nil {
		t.Fatalf("no groups = %#v %v", records, err)
	}
}

func TestAWSSummaryMatchesSearch(t *testing.T) {
	summary := awsstore.TraceSummary{Service: "api", Region: "us-east-1", Account: "1"}
	if !awsSummaryMatchesSearch(summary, TraceSearch{Tags: []TraceTag{{Key: "service", Value: "api"}}}) {
		t.Fatal("matching tag rejected")
	}
	if awsSummaryMatchesSearch(summary, TraceSearch{Tags: []TraceTag{{Key: "region", Value: "eu"}}}) {
		t.Fatal("mismatched tag accepted")
	}
	if awsSummaryMatchesSearch(summary, TraceSearch{NotTags: []TraceTag{{Key: "region", Value: "us-east-1"}}}) {
		t.Fatal("negative tag accepted")
	}
	if !awsSummaryMatchesSearch(summary, TraceSearch{NotTags: []TraceTag{{Key: "region", Value: "eu"}}}) {
		t.Fatal("non-matching negative tag rejected")
	}
}

// ---- GCP ----

type tierAGCPClient struct {
	enabled    bool
	err        error
	promErr    error
	promResp   map[string]any
	rangeResp  map[string]any
	seriesResp map[string]any
	labelResp  map[string]any
	valueResp  map[string]any
	services   []gcpstore.ServiceInfo
	logs       []gcpstore.LogRecord
	traces     []gcpstore.TraceSummary
	spans      []gcpstore.Span
}

func (f *tierAGCPClient) Enabled() bool { return f.enabled }
func (f *tierAGCPClient) ListMetrics(context.Context, string, string) ([]gcpstore.MetricDescriptor, error) {
	return nil, f.err
}
func (f *tierAGCPClient) QueryMetric(context.Context, gcpstore.MetricQuery) ([]gcpstore.MetricSeries, error) {
	return nil, f.err
}
func (f *tierAGCPClient) ListServices(context.Context) ([]gcpstore.ServiceInfo, error) {
	return f.services, f.err
}
func (f *tierAGCPClient) ListLogNames(context.Context) ([]string, error) { return nil, f.err }
func (f *tierAGCPClient) QueryLogs(context.Context, gcpstore.LogQuery) ([]gcpstore.LogRecord, error) {
	return f.logs, f.err
}
func (f *tierAGCPClient) QueryTraces(context.Context, gcpstore.TraceQuery) ([]gcpstore.TraceSummary, error) {
	return f.traces, f.err
}
func (f *tierAGCPClient) GetTrace(context.Context, string) ([]gcpstore.Span, error) {
	return f.spans, f.err
}
func (f *tierAGCPClient) PrometheusQuery(context.Context, string, time.Time) (map[string]any, error) {
	return f.promResp, f.promErr
}
func (f *tierAGCPClient) PrometheusQueryRange(context.Context, string, time.Time, time.Time, time.Duration) (map[string]any, error) {
	return f.rangeResp, f.promErr
}
func (f *tierAGCPClient) PrometheusSeries(context.Context, []string, time.Time, time.Time) (map[string]any, error) {
	return f.seriesResp, f.promErr
}
func (f *tierAGCPClient) PrometheusLabels(context.Context, []string, time.Time, time.Time) (map[string]any, error) {
	return f.labelResp, f.promErr
}
func (f *tierAGCPClient) PrometheusLabelValues(context.Context, string, []string, time.Time, time.Time) (map[string]any, error) {
	return f.valueResp, f.promErr
}

func TestGCPUpstreamMetricsMethods(t *testing.T) {
	now := time.Now()
	client := &tierAGCPClient{enabled: true,
		promResp:   map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": []any{}}},
		rangeResp:  map[string]any{"status": "success", "data": map[string]any{"resultType": "matrix", "result": []any{}}},
		seriesResp: map[string]any{"status": "success", "data": []any{map[string]any{"__name__": "up"}}},
		labelResp:  map[string]any{"status": "success", "data": []any{"job"}},
		valueResp:  map[string]any{"status": "success", "data": []any{"up", "down"}},
	}
	upstream := &GCPUpstream{Client: client}
	if upstream.Name() != SourceGCP {
		t.Fatalf("Name = %q", upstream.Name())
	}
	if _, err := upstream.PromInstant(context.Background(), "t", "up", now); err != nil {
		t.Fatalf("PromInstant: %v", err)
	}
	if _, err := upstream.PromRange(context.Background(), "t", "up", now, now, time.Second); err != nil {
		t.Fatalf("PromRange: %v", err)
	}
	if series, err := upstream.PromSeries(context.Background(), "t", nil, now, now); err != nil || len(series) != 1 {
		t.Fatalf("PromSeries = %#v %v", series, err)
	}
	if labels, err := upstream.PromLabels(context.Background(), "t", nil, now, now); err != nil || len(labels) != 1 {
		t.Fatalf("PromLabels = %#v %v", labels, err)
	}
	if values, err := upstream.PromLabelValues(context.Background(), "t", "__name__", nil, now, now); err != nil || len(values) != 2 {
		t.Fatalf("PromLabelValues = %#v %v", values, err)
	}
	// The second call is served from the metric-name cache.
	if values, err := upstream.PromLabelValues(context.Background(), "t", "__name__", nil, now, now); err != nil || len(values) != 2 {
		t.Fatalf("cached label values = %#v %v", values, err)
	}
	if values, ok := upstream.cachedMetricNames(); !ok || len(values) != 2 {
		t.Fatalf("cachedMetricNames = %#v %v", values, ok)
	}
	upstream.names = nil
	if _, ok := upstream.cachedMetricNames(); ok {
		t.Fatal("empty cache should miss")
	}

	client.promErr = errors.New("prom")
	for name, err := range map[string]error{
		"instant": func() error { _, err := upstream.PromInstant(context.Background(), "t", "up", now); return err }(),
		"range": func() error {
			_, err := upstream.PromRange(context.Background(), "t", "up", now, now, time.Second)
			return err
		}(),
		"series": func() error { _, err := upstream.PromSeries(context.Background(), "t", nil, now, now); return err }(),
		"labels": func() error { _, err := upstream.PromLabels(context.Background(), "t", nil, now, now); return err }(),
		"values": func() error {
			_, err := upstream.PromLabelValues(context.Background(), "t", "job", nil, now, now)
			return err
		}(),
	} {
		if err == nil {
			t.Fatalf("%s: expected an error", name)
		}
	}
}

type retryGCPClient struct {
	calls atomic.Int64
}

func (r *retryGCPClient) Enabled() bool { return true }
func (r *retryGCPClient) ListMetrics(context.Context, string, string) ([]gcpstore.MetricDescriptor, error) {
	return nil, nil
}
func (r *retryGCPClient) QueryMetric(context.Context, gcpstore.MetricQuery) ([]gcpstore.MetricSeries, error) {
	return nil, nil
}
func (r *retryGCPClient) ListServices(context.Context) ([]gcpstore.ServiceInfo, error) {
	return nil, nil
}
func (r *retryGCPClient) ListLogNames(context.Context) ([]string, error) { return nil, nil }
func (r *retryGCPClient) QueryLogs(context.Context, gcpstore.LogQuery) ([]gcpstore.LogRecord, error) {
	return nil, nil
}
func (r *retryGCPClient) QueryTraces(context.Context, gcpstore.TraceQuery) ([]gcpstore.TraceSummary, error) {
	return nil, nil
}
func (r *retryGCPClient) GetTrace(context.Context, string) ([]gcpstore.Span, error) { return nil, nil }
func (r *retryGCPClient) PrometheusQuery(context.Context, string, time.Time) (map[string]any, error) {
	if r.calls.Add(1) == 1 {
		return nil, &gcpstore.HTTPError{StatusCode: 400, Body: `multiple monitored resource types [cloud_run_revision cloud_run_job] are possible`}
	}
	return map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": []any{}}}, nil
}
func (r *retryGCPClient) PrometheusQueryRange(context.Context, string, time.Time, time.Time, time.Duration) (map[string]any, error) {
	return r.PrometheusQuery(context.Background(), "", time.Time{})
}
func (r *retryGCPClient) PrometheusSeries(context.Context, []string, time.Time, time.Time) (map[string]any, error) {
	return nil, nil
}
func (r *retryGCPClient) PrometheusLabels(context.Context, []string, time.Time, time.Time) (map[string]any, error) {
	return nil, nil
}
func (r *retryGCPClient) PrometheusLabelValues(context.Context, string, []string, time.Time, time.Time) (map[string]any, error) {
	return nil, nil
}

func TestGCPUpstreamRetriesResourceTypes(t *testing.T) {
	client := &retryGCPClient{}
	upstream := &GCPUpstream{Client: client}
	if _, err := upstream.PromInstant(context.Background(), "t", `{__name__="x"}`, time.Now()); err != nil {
		t.Fatalf("PromInstant retry: %v", err)
	}
	if client.calls.Load() < 3 {
		t.Fatalf("calls = %d, want at least 3", client.calls.Load())
	}

	// All resource-type retries failing returns the last error.
	if _, err := upstream.gcpPrometheusDataForResourceTypes("q", []string{"a", "b"}, errors.New("original"), func(string) (map[string]any, error) {
		return nil, errors.New("retry")
	}); err == nil {
		t.Fatal("expected retry error")
	}
	// No data and no error falls back to the original error.
	if _, err := upstream.gcpPrometheusDataForResourceTypes("q", []string{"a"}, errors.New("original"), func(string) (map[string]any, error) {
		return nil, nil
	}); err == nil {
		t.Fatal("expected the original error")
	}
}

func TestGCPUpstreamLogsAndTraces(t *testing.T) {
	now := time.Now()
	client := &tierAGCPClient{enabled: true,
		logs: []gcpstore.LogRecord{{
			Timestamp: now, LogGroup: "app", Message: "hello", Severity: "ERROR", Region: "europe-west1", Project: "demo", LogStream: "stream",
			Fields: map[string]string{"service.name": "demo-api", "trace": "projects/demo/traces/abc", "spanId": "s1"},
		}, {
			Message: "minimal",
		}},
		traces: []gcpstore.TraceSummary{{
			TraceID: "t1", Service: "demo-api", StartTime: now, Duration: time.Second, Region: "europe-west1", Project: "demo",
			Attributes: map[string]string{"guardian_partition": "payments"},
		}},
		spans: []gcpstore.Span{{
			TraceID: "t1", SpanID: "123", ParentSpanID: "456", Name: "op", Service: "demo-api",
			StartTime: now, EndTime: now.Add(time.Second), StatusCode: "OK", Region: "europe-west1", Project: "demo",
			Attributes: map[string]string{"k": "v", "empty": ""},
		}},
		services: []gcpstore.ServiceInfo{{Name: "b", Region: "r2", Project: "p2"}, {Name: "a", Region: "r1", Project: "p1"}, {Name: "a"}},
	}
	upstream := &GCPUpstream{Client: client}
	records, err := upstream.QueryLogs(context.Background(), "t", LogPushdown{
		Selector:    `{source="gcp", gcp_log_name="app"}`,
		LineFilters: []LogLineFilter{{Op: "|=", Value: "a"}, {Op: "!=", Value: "b"}, {Op: "|~", Value: "c.*"}, {Op: "!~", Value: "d.*"}},
	}, now, now, 10)
	if err != nil || len(records) != 2 {
		t.Fatalf("QueryLogs = %#v %v", records, err)
	}
	if records[0].TraceID != "abc" || records[0].SpanID != "s1" || records[0].Partition != "europe-west1" {
		t.Fatalf("record = %#v", records[0])
	}

	services, err := upstream.ListServices(context.Background(), "t")
	if err != nil || len(services) != 2 || services[0] != "a" {
		t.Fatalf("ListServices = %#v %v", services, err)
	}
	summaries, err := upstream.SearchTraces(context.Background(), "t", TraceSearch{Tags: []TraceTag{{Key: "service", Value: "demo-api"}}})
	if err != nil || len(summaries) != 1 || summaries[0].Partition != "payments" {
		t.Fatalf("SearchTraces = %#v %v", summaries, err)
	}
	if summaries, _ := upstream.SearchTraces(context.Background(), "t", TraceSearch{NotTags: []TraceTag{{Key: "region", Value: "europe-west1"}}}); len(summaries) != 0 {
		t.Fatalf("negative search = %#v", summaries)
	}

	spans, found, err := upstream.GetTrace(context.Background(), "t", "t1")
	if err != nil || !found || len(spans) != 1 {
		t.Fatalf("GetTrace = %#v %v %v", spans, found, err)
	}
	if spans[0].SpanID != "000000000000007b" || spans[0].Attributes["k"] != "v" {
		t.Fatalf("span = %#v", spans[0])
	}
	if tags, _ := upstream.TraceTags(context.Background(), "t"); len(tags) != 3 {
		t.Fatalf("TraceTags = %#v", tags)
	}
	for tag, want := range map[string]int{"service": 2, "project": 2, "region": 2, "unknown": 0} {
		values, err := upstream.TraceTagValues(context.Background(), "t", tag)
		if err != nil || len(values) != want {
			t.Fatalf("TraceTagValues(%q) = %#v %v, want %d", tag, values, err, want)
		}
	}
	if values := upstream.gcpTagValues(context.Background(), func(gcpstore.ServiceInfo) string { return "" }); len(values) != 0 {
		t.Fatalf("empty tag values = %#v", values)
	}

	// Filters and disabled clients.
	upstream.FilterLogs = func(context.Context, []segment.LogRecord) []segment.LogRecord { return nil }
	if records, _ := upstream.QueryLogs(context.Background(), "t", LogPushdown{Selector: `{source="gcp"}`}, now, now, 1); records != nil {
		t.Fatalf("filtered logs = %#v", records)
	}
	upstream.FilterLogs = nil
	upstream.FilterSpans = func(context.Context, []segment.TraceRecord) []segment.TraceRecord { return nil }
	if spans, found, _ := upstream.GetTrace(context.Background(), "t", "t1"); found || spans != nil {
		t.Fatalf("filtered spans = %#v %v", spans, found)
	}

	disabled := &GCPUpstream{Client: &tierAGCPClient{}}
	if records, err := disabled.QueryLogs(context.Background(), "t", LogPushdown{}, now, now, 1); err != nil || records != nil {
		t.Fatalf("disabled logs = %#v %v", records, err)
	}
	if services, err := disabled.ListServices(context.Background(), "t"); err != nil || services != nil {
		t.Fatalf("disabled services = %#v %v", services, err)
	}
	if summaries, err := disabled.SearchTraces(context.Background(), "t", TraceSearch{}); err != nil || summaries != nil {
		t.Fatalf("disabled search = %#v %v", summaries, err)
	}
	if spans, found, err := disabled.GetTraceRaw(context.Background(), "t", "t1"); err != nil || found || spans != nil {
		t.Fatalf("disabled raw trace = %#v %v %v", spans, found, err)
	}
	if disabled.gcpTagValues(context.Background(), func(gcpstore.ServiceInfo) string { return "x" }) != nil {
		t.Fatal("disabled gcpTagValues should be nil")
	}
}

func TestGCPUpstreamErrors(t *testing.T) {
	now := time.Now()
	client := &tierAGCPClient{enabled: true, err: errors.New("boom")}
	upstream := &GCPUpstream{Client: client}
	if _, err := upstream.QueryLogs(context.Background(), "t", LogPushdown{}, now, now, 1); err == nil {
		t.Fatal("expected logs error")
	}
	if _, err := upstream.ListServices(context.Background(), "t"); err == nil {
		t.Fatal("expected services error")
	}
	if _, err := upstream.SearchTraces(context.Background(), "t", TraceSearch{}); err == nil {
		t.Fatal("expected traces error")
	}
	if _, _, err := upstream.GetTrace(context.Background(), "t", "x"); err == nil {
		t.Fatal("expected trace error")
	}
	upstream.GetTraceRaw(context.Background(), "t", "x")
}

func TestGCPIdentityHelpers(t *testing.T) {
	if _, got := GCPQueryMode(`foo{source=~"gcp|doctor"}`); got != AWSQueryMixed {
		t.Fatalf("mixed gcp mode = %d", got)
	}
	if stripped, mode := GCPQueryMode(`up{source="gcp"}`); mode != AWSQueryOnly || strings.Contains(stripped, "source") {
		t.Fatalf("gcp only = %q %d", stripped, mode)
	}
	if stripped, kind, ok := ProviderSelectorMode(`{source="aws", job="a"}`); !ok || kind != KindAWS || strings.Contains(stripped, "source") {
		t.Fatalf("provider aws = %q %q %v", stripped, kind, ok)
	}
	if _, kind, ok := ProviderSelectorMode(`{job="a"}`); ok || kind != "" {
		t.Fatal("unscoped selector")
	}
	if got := GCPPartition("", "proj"); got != "proj" {
		t.Fatalf("project partition = %q", got)
	}
	if got := GCPPartition("", ""); got != SourceGCP {
		t.Fatalf("default gcp partition = %q", got)
	}
	attrs := map[string]string{AWSPartitionLabel: "explicit"}
	ApplyGCPLabels(attrs, "europe-west1", "demo")
	if attrs[AWSPartitionLabel] != "explicit" || attrs[AttrGCPRegion] != "europe-west1" || attrs[AttrGCPProject] != "demo" {
		t.Fatalf("attrs = %#v", attrs)
	}
	if got := normalizeGCPSpanID("123"); got != "000000000000007b" {
		t.Fatalf("normalizeGCPSpanID = %q", got)
	}
	if got := normalizeGCPSpanID("ABC"); got != "abc" {
		t.Fatalf("normalizeGCPSpanID hex = %q", got)
	}
	if got := normalizeGCPSpanID("  "); got != "" {
		t.Fatalf("normalizeGCPSpanID blank = %q", got)
	}
	if got := gcpPartitionFromName("guardian-payments-gcp-app-rev"); got != "payments" {
		t.Fatalf("gcpPartitionFromName = %q", got)
	}
	if got := gcpPartitionFromName("other"); got != "" {
		t.Fatalf("gcpPartitionFromName other = %q", got)
	}
	if got := gcpIdentityPartition(map[string]string{"guardian_partition": "explicit"}, "r", "p"); got != "explicit" {
		t.Fatalf("identity explicit = %q", got)
	}
	if got := gcpIdentityPartition(map[string]string{"service.name": "guardian-payments-gcp-app"}, "r", "p"); got != "payments" {
		t.Fatalf("identity service = %q", got)
	}
	if got := gcpIdentityPartition(map[string]string{}, "r", "p"); got != "r" {
		t.Fatalf("identity fallback = %q", got)
	}
	if got := gcpIdentityPartition(map[string]string{}, "", "p"); got != "p" {
		t.Fatalf("identity project fallback = %q", got)
	}
	if got := GCPTracePartition(gcpstore.TraceSummary{Region: "r", Project: "p"}); got != "r" {
		t.Fatalf("GCPTracePartition = %q", got)
	}
}

func TestGCPTraceReference(t *testing.T) {
	cases := map[string]struct {
		trace string
		span  string
	}{
		"":                      {"", ""},
		"projects/p/traces/abc": {"abc", ""},
		"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01": {"4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7"},
		"rawtrace": {"rawtrace", ""},
	}
	for input, want := range cases {
		traceID, spanID := normalizeGCPTraceReference(input)
		if traceID != want.trace || spanID != want.span {
			t.Fatalf("normalizeGCPTraceReference(%q) = %q %q", input, traceID, spanID)
		}
	}
	attrs := map[string]string{"trace": "projects/p/traces/abc", "spanId": "s1"}
	if traceID, spanID := gcpTraceSpan(attrs); traceID != "abc" || spanID != "s1" {
		t.Fatalf("gcpTraceSpan = %q %q", traceID, spanID)
	}
	if traceID, spanID := gcpTraceSpan(map[string]string{}); traceID != "" || spanID != "" {
		t.Fatalf("empty gcpTraceSpan = %q %q", traceID, spanID)
	}
}

func TestAnnotateGCPMetricDataBranches(t *testing.T) {
	if got := annotateGCPMetricData(nil); got != nil {
		t.Fatalf("nil data = %#v", got)
	}
	if got := annotateGCPMetricData(map[string]any{"result": "nope"}); got["result"] != "nope" {
		t.Fatalf("non-result data = %#v", got)
	}
	data := map[string]any{"result": []any{
		"skip",
		map[string]any{"metric": map[string]any{"location": "us-central1", "project_id": "demo"}},
		map[string]any{"metric": map[string]string{"location": "eu", "project_id": "demo2"}},
	}}
	annotated := annotateGCPMetricData(data)
	result := annotated["result"].([]any)
	for _, item := range result {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		switch metric := entry["metric"].(type) {
		case map[string]any:
			if metric["source"] != SourceGCP || metric["gcp_region"] == nil {
				t.Fatalf("metric = %#v", metric)
			}
		case map[string]string:
			if metric["source"] != SourceGCP || metric["gcp_region"] == "" {
				t.Fatalf("string metric = %#v", metric)
			}
		}
	}
	if got := mergeGCPPrometheusData(nil); got != nil {
		t.Fatalf("empty merge = %#v", got)
	}
	merged := mergeGCPPrometheusData([]map[string]any{
		{"resultType": "vector", "result": []any{map[string]any{"a": 1}}},
		{"result": []map[string]any{{"b": 2}}},
		nil,
	})
	if merged["resultType"] != "vector" || len(merged["result"].([]any)) != 2 {
		t.Fatalf("merged = %#v", merged)
	}
}

// ---- trace search matching ----

func TestApplyTraceQLAndMatching(t *testing.T) {
	search := TraceSearch{TraceQL: `{resource.service.name="api" && status=error}`}
	if err := search.ApplyTraceQL(); err != nil {
		t.Fatalf("ApplyTraceQL: %v", err)
	}
	if search.Service != "api" || len(search.Tags) != 1 || search.Tags[0].Value != "STATUS_CODE_ERROR" {
		t.Fatalf("search = %#v", search)
	}
	empty := TraceSearch{}
	if err := empty.ApplyTraceQL(); err != nil {
		t.Fatalf("empty ApplyTraceQL: %v", err)
	}
	if err := (&TraceSearch{TraceQL: `not-a-brace`}).ApplyTraceQL(); err == nil {
		t.Fatal("expected a translate error")
	}

	record := segment.TraceRecord{
		Service: "api", Name: "op", Kind: "SPAN_KIND_SERVER", StatusCode: "STATUS_CODE_ERROR",
		Partition: "p", Intent: "i", Asset: "a", ParentSpanID: "",
		StartTime: time.Now(), EndTime: time.Now().Add(time.Second),
		Attributes:         map[string]string{"http.method": "GET", "flat": "value"},
		ResourceAttributes: map[string]string{"k8s.pod.name": "pod", "resource.only": "r"},
	}
	if !MatchTraceRecord(record, TraceSearch{}) {
		t.Fatal("empty search should match")
	}
	if MatchTraceRecord(record, TraceSearch{MatchNone: true}) {
		t.Fatal("MatchNone should reject")
	}
	if MatchTraceRecord(record, TraceSearch{Service: "other"}) {
		t.Fatal("service mismatch should reject")
	}
	if !MatchTraceRecord(record, TraceSearch{RootOnly: true}) {
		t.Fatal("root span rejected")
	}
	nonRoot := record
	nonRoot.ParentSpanID = "abc"
	if MatchTraceRecord(nonRoot, TraceSearch{RootOnly: true}) {
		t.Fatal("non-root span accepted")
	}
	if MatchTraceRecord(record, TraceSearch{MinSpanDuration: 2 * time.Second}) {
		t.Fatal("min duration should reject")
	}
	if MatchTraceRecord(record, TraceSearch{MaxSpanDuration: time.Millisecond}) {
		t.Fatal("max duration should reject")
	}
	if MatchTraceRecord(record, TraceSearch{Tags: []TraceTag{{Key: "missing", Value: "x"}}}) {
		t.Fatal("missing tag accepted")
	}
	if MatchTraceRecord(record, TraceSearch{NotTags: []TraceTag{{Key: "http.method", Value: "GET"}}}) {
		t.Fatal("negative tag accepted")
	}
	if !MatchTraceRecord(record, TraceSearch{Exists: []string{"http.method"}}) {
		t.Fatal("existing attribute rejected")
	}
	if MatchTraceRecord(record, TraceSearch{Exists: []string{"missing"}}) {
		t.Fatal("missing attribute accepted")
	}
	if MatchTraceRecord(record, TraceSearch{Absent: []string{"http.method"}}) {
		t.Fatal("present attribute accepted for Absent")
	}
	if !MatchTraceRecord(record, TraceSearch{Absent: []string{"missing"}}) {
		t.Fatal("missing attribute rejected for Absent")
	}

	values := map[string]struct {
		value string
		found bool
	}{
		"resource.k8s.pod.name":  {"pod", true},
		"resource.resource.only": {"r", true},
		"resource.missing":       {"", false},
		"span.http.method":       {"GET", true},
		"span.missing":           {"", false},
		"service.name":           {"api", true},
		"service":                {"api", true},
		"name":                   {"op", true},
		"kind":                   {"SPAN_KIND_SERVER", true},
		"status":                 {"STATUS_CODE_ERROR", true},
		"status.code":            {"STATUS_CODE_ERROR", true},
		"guardian_partition":     {"p", true},
		"guardian_intent":        {"i", true},
		"guardian_asset":         {"a", true},
		"flat":                   {"value", true},
		"resource.only":          {"", false},
		"missing":                {"", false},
	}
	for key, want := range values {
		value, found := TraceRecordValue(record, key)
		if value != want.value || found != want.found {
			t.Fatalf("TraceRecordValue(%q) = %q %v, want %q %v", key, value, found, want.value, want.found)
		}
	}
	if !isRootSpan(segment.TraceRecord{ParentSpanID: "0000000000000000"}) {
		t.Fatal("zero parent should be root")
	}
	if isRootSpan(segment.TraceRecord{ParentSpanID: "abc"}) {
		t.Fatal("non-zero parent should not be root")
	}
	if spanDuration(segment.TraceRecord{}) != 0 {
		t.Fatal("zero timestamps should have zero duration")
	}
	if spanDuration(segment.TraceRecord{StartTime: time.Now(), EndTime: time.Now().Add(-time.Second)}) != 0 {
		t.Fatal("negative duration should clamp to zero")
	}
}

func TestGCPAndAWSProviderTagScopes(t *testing.T) {
	if got := TraceSearchProviderKind(TraceSearch{Tags: []TraceTag{{Key: "source", Value: "gcp"}}}); got != KindGCP {
		t.Fatalf("gcp provider kind = %q", got)
	}
	if got := TraceSearchProviderKind(TraceSearch{Tags: []TraceTag{{Key: "source", Value: "aws"}}}); got != KindAWS {
		t.Fatalf("aws provider kind = %q", got)
	}
	if got := TraceSearchProviderKind(TraceSearch{Tags: []TraceTag{{Key: "name", Value: "x"}}}); got != "" {
		t.Fatalf("unrelated provider kind = %q", got)
	}
}
