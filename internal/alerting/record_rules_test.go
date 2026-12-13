package alerting

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/segment"
)

func TestEvaluateLogRuleCreatesAlert(t *testing.T) {
	ctx := context.Background()
	store := NewStore(NewMemoryStore(), "token", "/doctor/v1/alerts")
	fake := &fakeCountQuerier{logs: 7}
	svc := &Service{Store: store, DefaultTenant: "default", CountQuerier: fake, Now: func() time.Time {
		return time.Unix(1700000000, 0).UTC()
	}}
	group := RuleGroup{Name: "logs", Tenant: "default", Partition: "api", Rules: []AlertRule{{
		Kind:  string(KindLog),
		Alert: "LogBurst",
		Log: &LogRuleSpec{
			Selector:  `{service="api"}`,
			Condition: RecordCondition{Type: CondCount, Operator: ">", Threshold: 5},
		},
	}}}

	results := svc.EvaluateRuleGroup(ctx, group)
	if len(results) != 1 || results[0].Error != "" || results[0].State != StatusFiring {
		t.Fatalf("results = %+v", results)
	}
	alerts, err := store.ListAlerts(ctx, "default", "api")
	if err != nil || len(alerts) != 1 {
		t.Fatalf("alerts = %+v, %v", alerts, err)
	}
	if alerts[0].Labels["rule"] != "LogBurst" || alerts[0].Value != "7" {
		t.Fatalf("alert = %+v", alerts[0])
	}
}

func TestEvaluateLogRuleResolvesWhenQuiet(t *testing.T) {
	ctx := context.Background()
	store := NewStore(NewMemoryStore(), "token", "/doctor/v1/alerts")
	fake := &fakeCountQuerier{logs: 9}
	svc := &Service{Store: store, DefaultTenant: "default", CountQuerier: fake}
	group := RuleGroup{Name: "logs", Tenant: "default", Partition: "api", Rules: []AlertRule{{
		Kind:  string(KindLog),
		Alert: "LogBurst",
		Log: &LogRuleSpec{
			Selector:  `{service="api"}`,
			Condition: RecordCondition{Type: CondCount, Operator: ">", Threshold: 5},
		},
	}}}
	svc.EvaluateRuleGroup(ctx, group)
	fake.logs = 1
	results := svc.EvaluateRuleGroup(ctx, group)
	if len(results) != 1 || results[0].State != "" {
		t.Fatalf("quiet results = %+v", results)
	}
	alerts, _ := store.ListAlerts(ctx, "default", "api")
	if len(alerts) != 1 || alerts[0].Status != StatusResolved {
		t.Fatalf("alerts = %+v", alerts)
	}
}

func TestAlertRulePrepareRecordKinds(t *testing.T) {
	if err := (&AlertRule{Kind: string(KindLog), Alert: "a"}).Prepare(); err == nil {
		t.Fatal("log rule without spec accepted")
	}
	if err := (&AlertRule{Kind: string(KindTrace), Alert: "a", Trace: &TraceRuleSpec{Query: "q", Condition: RecordCondition{Type: CondCount, Operator: ">", Threshold: 0}}}).Prepare(); err != nil {
		t.Fatalf("valid trace rule rejected: %v", err)
	}
}

func TestHTTPCountQuerier(t *testing.T) {
	var got struct {
		Tenant    string `json:"tenant"`
		Partition string `json:"partition"`
		Selector  string `json:"selector"`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/logs/count" || r.Method != http.MethodPost {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &got)
		_ = json.NewEncoder(w).Encode(map[string]any{"count": 3, "truncated": false})
	}))
	defer server.Close()

	q := NewHTTPCountQuerier(server.URL, "token", server.Client())
	count, err := q.CountLogs(context.Background(), "tenant-a", "api", `{service="api"}`, time.Unix(1700000000, 0), time.Unix(1700000300, 0))
	if err != nil || count != 3 {
		t.Fatalf("count = %d, %v", count, err)
	}
	if got.Tenant != "tenant-a" || got.Partition != "api" || got.Selector == "" {
		t.Fatalf("request body = %+v", got)
	}
}

func TestHTTPCountQuerierTruncated(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"count": 5000, "truncated": true})
	}))
	defer server.Close()
	q := NewHTTPCountQuerier(server.URL, "", server.Client())
	if _, err := q.CountLogs(context.Background(), "t", "p", "s", time.Now(), time.Now()); err == nil {
		t.Fatal("truncated count should error")
	}
}

func TestRecordRuleAnnotationTemplates(t *testing.T) {
	ctx := context.Background()
	store := NewStore(NewMemoryStore(), "token", "/doctor/v1/alerts")
	svc := &Service{Store: store, DefaultTenant: "default", CountQuerier: &fakeCountQuerier{logs: 12}, Now: func() time.Time {
		return time.Unix(1700000000, 0).UTC()
	}}
	group := RuleGroup{Name: "logs", Tenant: "default", Partition: "api", Rules: []AlertRule{{
		Kind:  string(KindLog),
		Alert: "LogBurst",
		Log: &LogRuleSpec{
			Selector:  `{service="api"}`,
			Condition: RecordCondition{Type: CondCount, Operator: ">", Threshold: 5},
		},
		Annotations: map[string]string{
			"summary": "{{ $value }} events on {{ $partition }}",
			"details": "rule group {{ $labels.rule_group }} / {{ $labels.missing }}",
		},
	}}}
	results := svc.EvaluateRuleGroup(ctx, group)
	if len(results) != 1 || results[0].Error != "" {
		t.Fatalf("results = %+v", results)
	}
	alerts, _ := store.ListAlerts(ctx, "default", "api")
	if len(alerts) != 1 {
		t.Fatalf("alerts = %+v", alerts)
	}
	annotations := alerts[0].Annotations
	if annotations["summary"] != "12 events on api" {
		t.Fatalf("summary = %q", annotations["summary"])
	}
	if annotations["details"] != "rule group logs / " {
		t.Fatalf("details = %q", annotations["details"])
	}
	if !strings.HasPrefix(annotations["log_view"], "/logs?") || !strings.Contains(annotations["log_view"], "partition=api") {
		t.Fatalf("log_view = %q", annotations["log_view"])
	}
}

func TestTraceRuleAnnotationLink(t *testing.T) {
	ctx := context.Background()
	store := NewStore(NewMemoryStore(), "token", "/doctor/v1/alerts")
	svc := &Service{Store: store, DefaultTenant: "default", CountQuerier: &fakeCountQuerier{traces: 12}, Now: func() time.Time {
		return time.Unix(1700000000, 0).UTC()
	}}
	group := RuleGroup{Name: "traces", Tenant: "default", Partition: "api", Rules: []AlertRule{{
		Kind:  string(KindTrace),
		Alert: "SlowTraces",
		Trace: &TraceRuleSpec{
			Query:     `{ service.name = "api" }`,
			Condition: RecordCondition{Type: CondCount, Operator: ">", Threshold: 5},
		},
	}}}
	results := svc.EvaluateRuleGroup(ctx, group)
	if len(results) != 1 || results[0].Error != "" {
		t.Fatalf("results = %+v", results)
	}
	alerts, _ := store.ListAlerts(ctx, "default", "api")
	if len(alerts) != 1 {
		t.Fatalf("alerts = %+v", alerts)
	}
	link := alerts[0].Annotations["trace_view"]
	if !strings.HasPrefix(link, "/traces?") || !strings.Contains(link, "partition=api") {
		t.Fatalf("trace_view = %q", link)
	}
}

func TestRecordRuleNoData(t *testing.T) {
	ctx := context.Background()
	store := NewStore(NewMemoryStore(), "token", "/doctor/v1/alerts")
	svc := &Service{Store: store, DefaultTenant: "default", CountQuerier: &fakeCountQuerier{err: ErrNoData}}
	group := RuleGroup{Name: "logs", Tenant: "default", Partition: "api", Rules: []AlertRule{{
		Kind:  string(KindLog),
		Alert: "LogBurst",
		Log: &LogRuleSpec{
			Selector:  `{service="api"}`,
			Condition: RecordCondition{Type: CondCount, Operator: ">", Threshold: 5},
		},
	}}}
	results := svc.EvaluateRuleGroup(ctx, group)
	if len(results) != 1 || results[0].Error != "" || results[0].State != StatusNoData {
		t.Fatalf("results = %+v", results)
	}
	alerts, _ := store.ListAlerts(ctx, "default", "api")
	if len(alerts) != 1 || alerts[0].Status != StatusNoData || alerts[0].Severity != "info" {
		t.Fatalf("alerts = %+v", alerts)
	}
	if alerts[0].Labels["reason"] != "no_data" {
		t.Fatalf("labels = %+v", alerts[0].Labels)
	}
}

type captureWriter struct{ records []segment.MetricPointRecord }

func (c *captureWriter) WriteMetrics(_ context.Context, records []segment.MetricPointRecord) error {
	c.records = append(c.records, records...)
	return nil
}

func TestLogRecordingRuleWritesMetric(t *testing.T) {
	ctx := context.Background()
	store := NewStore(NewMemoryStore(), "token", "/doctor/v1/alerts")
	writer := &captureWriter{}
	svc := &Service{Store: store, DefaultTenant: "default", CountQuerier: &fakeCountQuerier{logs: 42}, RecordWriter: writer}
	group := RuleGroup{Name: "logs", Tenant: "default", Partition: "api", Rules: []AlertRule{{
		Kind:  string(KindLog),
		Alert: "ApiLogsPerWindow",
		Log: &LogRuleSpec{
			Selector:  `{service="api"}`,
			Condition: RecordCondition{Type: CondCount, Operator: ">", Threshold: 10000},
			Record:    "api_logs_per_window",
		},
	}}}
	results := svc.EvaluateRuleGroup(ctx, group)
	if len(results) != 1 || results[0].Error != "" || results[0].State != "recorded" {
		t.Fatalf("results = %+v", results)
	}
	if len(writer.records) != 1 {
		t.Fatalf("records = %+v", writer.records)
	}
	record := writer.records[0]
	if record.MetricName != "api_logs_per_window" || record.Value != 42 || record.Partition != "api" {
		t.Fatalf("record = %+v", record)
	}
	alerts, _ := store.ListAlerts(ctx, "default", "api")
	if len(alerts) != 0 {
		t.Fatalf("recording rule created alerts: %+v", alerts)
	}

	if err := (LogRuleSpec{Selector: "x", Condition: RecordCondition{Type: CondCount}, Record: "bad name"}).Validate(); err == nil {
		t.Fatal("invalid metric name should fail validation")
	}
	svc.RecordWriter = nil
	if results := svc.EvaluateRuleGroup(ctx, group); results[0].Error == "" {
		t.Fatal("missing writer should surface an error")
	}
}
