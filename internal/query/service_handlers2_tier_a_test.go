package query

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/proxy"
	"github.com/radryc/doctor/internal/segment"
	awsstore "github.com/radryc/doctor/internal/store/aws"
	"github.com/radryc/monofs/pkg/authz"
)

func TestBuildLogServices(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	backend := &fakeLogEngineBackend{
		logs: []segment.LogRecord{
			{Tenant: "default", Service: "checkout", Partition: "p1", Intent: "web", Asset: "api", Timestamp: base},
			{Tenant: "default", Service: "worker", Partition: "p2", Timestamp: base},
		},
		traces: []segment.TraceRecord{
			{Tenant: "default", Service: "search", Partition: "p3", Intent: "search", StartTime: base, EndTime: base.Add(time.Millisecond)},
		},
	}
	svc := &Service{defaultTenant: "default", logEngine: backend}

	body, err := svc.buildLogServices(t.Context(), "default", "", "")
	if err != nil {
		t.Fatalf("buildLogServices: %v", err)
	}
	var payload struct {
		Services   []string          `json:"services"`
		Partitions []string          `json:"partitions"`
		Identities []logIdentityInfo `json:"identities"`
		LogGroups  []string          `json:"log_groups"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Services) != 2 || payload.Services[0] != "checkout" {
		t.Fatalf("services = %v", payload.Services)
	}
	if len(payload.Partitions) != 2 {
		t.Fatalf("partitions = %v", payload.Partitions)
	}
	if len(payload.Identities) != 2 {
		t.Fatalf("identities = %+v", payload.Identities)
	}

	// Partition filter excludes other services.
	body, err = svc.buildLogServices(t.Context(), "default", "p2", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Services) != 1 || payload.Services[0] != "worker" {
		t.Fatalf("filtered services = %v", payload.Services)
	}

	// include=traces adds trace-only services.
	body, err = svc.buildLogServices(t.Context(), "default", "", "traces")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatal(err)
	}
	foundSearch := false
	for _, service := range payload.Services {
		if service == "search" {
			foundSearch = true
		}
	}
	if !foundSearch {
		t.Fatalf("services = %v, want search", payload.Services)
	}
}

func TestBuildLogServicesFederated(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	backend := &fakeLogEngineBackend{logs: []segment.LogRecord{
		{Tenant: "default", Service: "checkout", Partition: "p1", Timestamp: base},
	}}
	aws := &fakeAWSBackend{
		services:  []awsstore.ServiceInfo{{Name: "xray-api", Region: "us-east-1", Account: "123456789012"}},
		logGroups: []string{"guardian/us-east-1/123456789012/p1/app"},
	}
	gcp := &fakeGCPLogClient{names: []string{"projects/p/logs/run.googleapis.com%2Frequests"}}
	svc := &Service{defaultTenant: "default", logEngine: backend, aws: aws, gcp: gcp}

	body, err := svc.buildLogServices(t.Context(), "default", "", "aws,gcp")
	if err != nil {
		t.Fatalf("buildLogServices: %v", err)
	}
	var payload struct {
		Services  []string `json:"services"`
		LogGroups []string `json:"log_groups"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatal(err)
	}
	foundXRay := false
	for _, service := range payload.Services {
		if service == "xray-api" {
			foundXRay = true
		}
	}
	if !foundXRay {
		t.Fatalf("services = %v, want xray-api", payload.Services)
	}
	if len(payload.LogGroups) < 2 {
		t.Fatalf("log groups = %v", payload.LogGroups)
	}
}

func TestBuildLogServicesErrors(t *testing.T) {
	// Store failure still returns an empty catalog rather than an error.
	svc := &Service{defaultTenant: "default", logEngine: logsOnlyBackend{LogEngineBackend: failingLogsBackend{&fakeLogEngineBackend{}}}}
	body, err := svc.buildLogServices(t.Context(), "default", "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(string(body), `"tenant":"default"`) {
		t.Fatalf("body = %s", body)
	}

	// A cancelled context is surfaced.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := svc.buildLogServices(ctx, "default", "", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

type fakeGCPLogClient struct {
	proxy.GCPClient
	names []string
	err   error
}

func (f *fakeGCPLogClient) Enabled() bool { return true }

func (f *fakeGCPLogClient) ListLogNames(context.Context) ([]string, error) {
	return f.names, f.err
}

func TestHandleServiceSuggest(t *testing.T) {
	svc := &Service{defaultTenant: "default"}
	rec := httptest.NewRecorder()
	svc.handleServiceSuggest(rec, httptest.NewRequest(http.MethodGet, "/v1/services/suggest", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	svc.handleServiceSuggest(rec, httptest.NewRequest(http.MethodGet, "/v1/services/suggest?service=checkout&window=1h", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var payload struct {
		Service     string `json:"service"`
		Window      string `json:"window"`
		Suggestions []struct {
			Label string `json:"label"`
			Query string `json:"query"`
		} `json:"suggestions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Service != "checkout" || payload.Window != "1h" || len(payload.Suggestions) == 0 {
		t.Fatalf("payload = %+v", payload)
	}
	if !strings.Contains(payload.Suggestions[0].Query, `service=~"checkout"`) {
		t.Fatalf("query = %q", payload.Suggestions[0].Query)
	}
}

func TestHandleRulesProxy(t *testing.T) {
	rec := httptest.NewRecorder()
	(&Service{}).handleRulesProxy(rec, httptest.NewRequest(http.MethodGet, "/v1/rules", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", rec.Code)
	}

	called := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called++
		writeJSON(w, http.StatusOK, map[string]string{"path": r.URL.Path})
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{rulesProxy: httputil.NewSingleHostReverseProxy(upstreamURL)}

	rec = httptest.NewRecorder()
	svc.handleRulesProxy(rec, httptest.NewRequest(http.MethodGet, "/v1/rules/p1/group", nil))
	if rec.Code != http.StatusOK || called != 1 {
		t.Fatalf("status=%d called=%d", rec.Code, called)
	}

	rec = httptest.NewRecorder()
	svc.handleRulesProxy(rec, httptest.NewRequest(http.MethodPost, "/v1/rules/evaluate", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	svc.handleRulesProxy(rec, httptest.NewRequest(http.MethodPost, "/v1/rules/p1/group", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	svc.handleRulesProxy(rec, httptest.NewRequest(http.MethodPut, "/v1/rules/onlypartition", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	svc.handleRulesProxy(rec, httptest.NewRequest(http.MethodDelete, "/v1/rules/p1/group", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	svc.handleRulesProxy(rec, httptest.NewRequest(http.MethodPatch, "/v1/rules", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d", rec.Code)
	}

	if _, ok := rulesProxyPartition("/v1/rules/evaluate"); ok {
		t.Fatal("evaluate must not be a partition")
	}
	if _, ok := rulesProxyPartition("/v1/rules/status"); ok {
		t.Fatal("status must not be a partition")
	}
}

func TestHandleSentinelProxy(t *testing.T) {
	rec := httptest.NewRecorder()
	(&Service{}).handleSentinelProxy(rec, httptest.NewRequest(http.MethodGet, "/v1/alerts", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", rec.Code)
	}

	var captured http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured = r.Header.Clone()
		writeJSON(w, http.StatusOK, map[string]string{"ok": "true"})
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{sentinelProxy: httputil.NewSingleHostReverseProxy(upstreamURL)}
	req := httptest.NewRequest(http.MethodGet, "/v1/alerts/rules/p1/group", nil)
	req = req.WithContext(authz.ContextWithIdentity(req.Context(), authz.Identity{
		Email:  "alice@example.com",
		Groups: []string{"platform"},
	}))
	rec = httptest.NewRecorder()
	svc.handleSentinelProxy(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if got := captured.Get("X-Doctor-User"); got != "alice@example.com" {
		t.Fatalf("user header = %q", got)
	}
	if got := captured.Get("X-Doctor-Groups"); got != "platform" {
		t.Fatalf("groups header = %q", got)
	}
}

func TestSentinelRequestPartition(t *testing.T) {
	cases := map[string]string{
		"/v1/alerts?partition=p1":   "p1",
		"/v1/alerts/rules/p2/group": "p2",
		"/v1/alerts/silences/p3/x":  "p3",
		"/v1/alerts/subspace/p4/x":  "p4",
		"/v1/alert-sets/name":       "",
		"/v1/alerts":                "",
	}
	for path, want := range cases {
		if got := sentinelRequestPartition(httptest.NewRequest(http.MethodGet, path, nil)); got != want {
			t.Fatalf("%s = %q, want %q", path, got, want)
		}
	}
}

func TestHandleGuardianOverview(t *testing.T) {
	rec := httptest.NewRecorder()
	(&Service{}).handleGuardianOverview(rec, httptest.NewRequest(http.MethodGet, "/v1/guardian/overview", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", rec.Code)
	}

	svc := guardianTestService(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/overview" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"partitions":2}`))
	})
	rec = httptest.NewRecorder()
	svc.handleGuardianOverview(rec, httptest.NewRequest(http.MethodGet, "/v1/guardian/overview", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "partitions") {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}

	failing := guardianTestService(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	rec = httptest.NewRecorder()
	failing.handleGuardianOverview(rec, httptest.NewRequest(http.MethodGet, "/v1/guardian/overview", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}

	unreachable := &Service{guardianURL: "http://127.0.0.1:1", guardianClient: &http.Client{Timeout: time.Second}}
	rec = httptest.NewRecorder()
	unreachable.handleGuardianOverview(rec, httptest.NewRequest(http.MethodGet, "/v1/guardian/overview", nil))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestHandleMetricRange(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{metrics: []segment.MetricPointRecord{
		{Tenant: "default", MetricName: "cpu", Timestamp: base, Value: 1, HasValue: true},
	}}}

	rec := httptest.NewRecorder()
	svc.handleMetricRange(rec, httptest.NewRequest(http.MethodGet, "/v1/metrics/range", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	svc.handleMetricRange(rec, httptest.NewRequest(http.MethodGet, "/v1/metrics/range?metric=cpu", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Metric string `json:"metric"`
		Points []any  `json:"points"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Metric != "cpu" || len(payload.Points) != 1 {
		t.Fatalf("payload = %+v", payload)
	}
}

func TestHandleHealthAndBuildInfo(t *testing.T) {
	rec := httptest.NewRecorder()
	(&Service{}).handleHealth(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ok") {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}
