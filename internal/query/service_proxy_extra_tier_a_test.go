package query

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/auth"
	"github.com/radryc/doctor/internal/proxy"
	"github.com/radryc/doctor/internal/segment"
	"github.com/radryc/monofs/pkg/authz"
)

func recordingReverseProxy(t *testing.T, capture func(*http.Request), status int, body string) (*httputil.ReverseProxy, func()) {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if capture != nil {
			capture(r)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	return httputil.NewSingleHostReverseProxy(target), upstream.Close
}

func TestHandleRulesProxyAuthorization(t *testing.T) {
	var lastHeader http.Header
	proxy, closeUpstream := recordingReverseProxy(t, func(r *http.Request) {
		lastHeader = r.Header.Clone()
	}, http.StatusOK, `{"ok":true}`)
	defer closeUpstream()

	svc := newDashboardRBACService(t)
	svc.rulesProxy = proxy
	svc.rulesIdentitySecret = "test-secret"

	// Viewers cannot mutate partition rules.
	viewer := authz.ContextWithIdentity(context.Background(), authz.Identity{Subject: "viewer@example.com", Email: "viewer@example.com"})
	req := httptest.NewRequest(http.MethodPut, "/v1/rules/agent/group", bytes.NewBufferString("{}")).WithContext(viewer)
	rec := httptest.NewRecorder()
	svc.handleRulesProxy(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer status = %d, body = %s", rec.Code, rec.Body.String())
	}

	// Maintainers of the partition may mutate and their identity is signed.
	maintainer := authz.ContextWithIdentity(context.Background(), authz.Identity{Subject: "maintainer@example.com", Email: "maintainer@example.com"})
	req = httptest.NewRequest(http.MethodPut, "/v1/rules/agent/group", bytes.NewBufferString("{}")).WithContext(maintainer)
	rec = httptest.NewRecorder()
	svc.handleRulesProxy(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("maintainer status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if lastHeader.Get(auth.InternalIdentityHeader) == "" {
		t.Fatalf("missing signed identity header: %v", lastHeader)
	}
}

func TestHandleSentinelProxyPartitionScoping(t *testing.T) {
	var captured http.Header
	proxy, closeUpstream := recordingReverseProxy(t, func(r *http.Request) {
		captured = r.Header.Clone()
	}, http.StatusOK, `{"ok":true}`)
	defer closeUpstream()

	svc := newDashboardRBACService(t)
	svc.sentinelProxy = proxy

	// Admin receives the global wildcard.
	admin := authz.ContextWithIdentity(context.Background(), authz.Identity{Subject: "admin@example.com", Email: "admin@example.com"})
	req := httptest.NewRequest(http.MethodGet, "/v1/alerts/rules/agent/group", nil).WithContext(admin)
	rec := httptest.NewRecorder()
	svc.handleSentinelProxy(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin status = %d", rec.Code)
	}
	if captured.Get("X-Doctor-Admin") != "true" || captured.Get("X-Doctor-Partition-Access") != "*" {
		t.Fatalf("admin headers = %v", captured)
	}

	// A viewer sees only their partition.
	viewer := authz.ContextWithIdentity(context.Background(), authz.Identity{Subject: "viewer@example.com", Email: "viewer@example.com"})
	req = httptest.NewRequest(http.MethodGet, "/v1/alerts/rules/agent/group", nil).WithContext(viewer)
	rec = httptest.NewRecorder()
	svc.handleSentinelProxy(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("viewer status = %d", rec.Code)
	}
	if captured.Get("X-Doctor-Partition-Access") != "agent" {
		t.Fatalf("viewer headers = %v", captured)
	}
	if captured.Get("X-Doctor-Admin") != "" {
		t.Fatalf("viewer admin header = %q", captured.Get("X-Doctor-Admin"))
	}

	// A partition the viewer cannot see is a 404.
	req = httptest.NewRequest(http.MethodGet, "/v1/alerts/rules/monofs/group", nil).WithContext(viewer)
	rec = httptest.NewRecorder()
	svc.handleSentinelProxy(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("hidden partition status = %d", rec.Code)
	}

	// Tenant-wide summaries advertise the visible partition list.
	req = httptest.NewRequest(http.MethodGet, "/v1/alerts", nil).WithContext(viewer)
	rec = httptest.NewRecorder()
	svc.handleSentinelProxy(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("summary status = %d", rec.Code)
	}
	if captured.Get("X-Doctor-Partition-Access") == "" {
		t.Fatalf("summary headers = %v", captured)
	}
}

func TestMergeServiceIdentity(t *testing.T) {
	mergeServiceIdentity(nil, nil, nil, "", "", "")

	info := &svcInfo{}
	primary := map[string]string{
		"guardian.service.full_name": "p1.web.api",
		"service.alias":              "checkout",
		"guardian.asset.type":        "container",
		"guardian.identity.kind":     "runtime",
		"guardian.cluster":           "c1",
		"guardian.pusher":            "pusher-a",
		"guardian.service.truncated": "true",
	}
	mergeServiceIdentity(info, primary, map[string]string{"guardian.partition": "ignored"}, "p1", "web", "api")
	if info.partition != "p1" || info.intent != "web" || info.asset != "api" {
		t.Fatalf("identity = %+v", info)
	}
	if info.fullName != "p1.web.api" || info.alias != "checkout" || info.assetType != "container" {
		t.Fatalf("info = %+v", info)
	}
	if info.identityKind != "runtime" || info.cluster != "c1" || info.pusher != "pusher-a" || !info.truncated {
		t.Fatalf("info = %+v", info)
	}

	// Fallback full name is derived from partition/intent/asset.
	fallback := &svcInfo{}
	mergeServiceIdentity(fallback, nil, nil, "p2", "db", "postgres")
	if fallback.fullName != "p2.db.postgres" {
		t.Fatalf("fallback full name = %q", fallback.fullName)
	}

	// Secondary map supplies values when primary is empty.
	secondary := &svcInfo{}
	mergeServiceIdentity(secondary, map[string]string{"service.alias": " "}, map[string]string{"service_alias": "alias-2"}, "", "", "")
	if secondary.alias != "alias-2" {
		t.Fatalf("secondary alias = %q", secondary.alias)
	}
}

func TestHandleTraceByIDViaRouter(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	upstream := &fakeProxyTracesUpstream{records: []segment.TraceRecord{
		{TraceID: "t1", SpanID: "s1", Service: "checkout", StartTime: base, EndTime: base.Add(time.Millisecond)},
		{TraceID: "t1", SpanID: "s2", Service: "checkout", StartTime: base.Add(time.Millisecond), EndTime: base.Add(2 * time.Millisecond)},
	}}
	svc := newTraceRouterService(t, upstream)

	rec := httptest.NewRecorder()
	svc.handleTraceByID(rec, httptest.NewRequest(http.MethodGet, "/v1/traces/t1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		TraceID string                `json:"trace_id"`
		Spans   []segment.TraceRecord `json:"spans"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.TraceID != "t1" || len(payload.Spans) != 2 {
		t.Fatalf("payload = %+v", payload)
	}

	rec = httptest.NewRecorder()
	svc.handleTraceByID(rec, httptest.NewRequest(http.MethodGet, "/v1/traces/missing", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestNewServiceLogEngineNilClient(t *testing.T) {
	for _, key := range []string{
		"DOCTOR_AUDIT_CH_URL",
		"DOCTOR_DISPLAY_BUNDLE_URL",
		"DOCTOR_DISPLAY_BUNDLE_FILE",
	} {
		t.Setenv(key, "")
	}
	svc := NewServiceLogEngine(nil, "default")
	if svc == nil || svc.defaultTenant != "default" || svc.guardianClient == nil {
		t.Fatalf("svc = %+v", svc)
	}
}

func TestPolicyUpstreamFiltersWithGate(t *testing.T) {
	svc := newDashboardRBACService(t)
	svc.aws = &fakeAWSBackend{}
	svc.gcp = &fakeGCPTraceClient{}

	admin := authz.ContextWithIdentity(context.Background(), authz.Identity{Subject: "admin@example.com", Email: "admin@example.com"})
	records := []segment.LogRecord{{Service: "a", Partition: "agent"}}
	spans := []segment.TraceRecord{{TraceID: "t", Partition: "agent"}}
	summaries := []proxy.TraceSummary{{TraceID: "t", Account: "123", Region: "agent"}}

	awsUp := svc.AWSUpstream()
	if awsUp.FilterLogs == nil || awsUp.FilterSpans == nil || awsUp.FilterSummaries == nil {
		t.Fatalf("aws filters not installed: %+v", awsUp)
	}
	if got := awsUp.FilterLogs(admin, records); len(got) != 1 {
		t.Fatalf("aws logs = %v", got)
	}
	if got := awsUp.FilterSpans(admin, spans); len(got) != 1 {
		t.Fatalf("aws spans = %v", got)
	}
	if got := awsUp.FilterSummaries(admin, summaries); len(got) != 1 {
		t.Fatalf("aws summaries = %v", got)
	}

	gcpUp := svc.GCPUpstream()
	if gcpUp.FilterLogs == nil || gcpUp.FilterSpans == nil || gcpUp.FilterSummaries == nil {
		t.Fatalf("gcp filters not installed: %+v", gcpUp)
	}
	if got := gcpUp.FilterLogs(admin, records); len(got) != 1 {
		t.Fatalf("gcp logs = %v", got)
	}
	if got := gcpUp.FilterSpans(admin, spans); len(got) != 1 {
		t.Fatalf("gcp spans = %v", got)
	}
	if got := gcpUp.FilterSummaries(admin, summaries); len(got) != 1 {
		t.Fatalf("gcp summaries = %v", got)
	}
}
