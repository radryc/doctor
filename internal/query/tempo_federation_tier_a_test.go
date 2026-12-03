package query

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/access"
	"github.com/radryc/doctor/internal/federation"
	"github.com/radryc/doctor/internal/proxy"
	awsstore "github.com/radryc/doctor/internal/store/aws"
	"github.com/radryc/monofs/pkg/authz"
)

func TestServeTempoTraceByIDResolution(t *testing.T) {
	failing := &Service{defaultTenant: "default", logEngine: errorTraceBackend{&fakeLogEngineBackend{}}}
	rec := httptest.NewRecorder()
	failing.handleTempoTraceByID(rec, httptest.NewRequest(http.MethodGet, "/api/traces/latest", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("latest resolve status = %d", rec.Code)
	}

	empty := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{}}
	rec = httptest.NewRecorder()
	empty.handleTempoTraceByID(rec, httptest.NewRequest(http.MethodGet, "/api/traces/latest-service:missing", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("empty latest status = %d", rec.Code)
	}

	// A store failure while loading the trace is a 500.
	rec = httptest.NewRecorder()
	failing.handleTempoTraceByID(rec, httptest.NewRequest(http.MethodGet, "/api/traces/t1", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("load status = %d", rec.Code)
	}
}

func TestHandleTempoSearchMatchNone(t *testing.T) {
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{traces: tempoFixture()}}
	rec := httptest.NewRecorder()
	svc.handleTempoSearch(rec, httptest.NewRequest(http.MethodGet, "/api/search?q="+url.QueryEscape("{false}"), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestHandleTempoSearchRouterErrors(t *testing.T) {
	cases := []struct {
		name string
		err  error
		code int
	}{
		{"unsupported", proxy.ErrUnsupported, http.StatusBadRequest},
		{"denied", access.ErrAccessDenied, http.StatusForbidden},
		{"generic", context.DeadlineExceeded, http.StatusInternalServerError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := newTraceRouterService(t, &fakeProxyTracesUpstream{err: tc.err})
			rec := httptest.NewRecorder()
			svc.handleTempoSearch(rec, httptest.NewRequest(http.MethodGet, "/api/search", nil))
			if rec.Code != tc.code {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestLoadFederatedTraceAWSPartial(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	svc := newDashboardRBACService(t)
	svc.logEngine = &fakeLogEngineBackend{traces: tempoFixture()}
	svc.aws = &fakeAWSBackend{spans: []awsstore.Span{
		{TraceID: "t1", SpanID: "a1", Service: "xray", StartTime: base, EndTime: base.Add(time.Millisecond), Region: "us-east-1", Account: "123"},
	}}
	viewer := authz.ContextWithIdentity(context.Background(), authz.Identity{
		Subject: "viewer@example.com", Email: "viewer@example.com",
	})
	records, warnings, found, err := svc.loadFederatedTrace(viewer, "default", "t1", base.Add(-time.Hour), base.Add(time.Hour))
	if err != nil || !found {
		t.Fatalf("records=%v warnings=%v found=%v err=%v", records, warnings, found, err)
	}
	partial := false
	for _, warning := range warnings {
		if warning.Message == "partial trace: some spans are not visible" {
			partial = true
		}
	}
	if !partial {
		t.Fatalf("warnings = %+v", warnings)
	}
}

type federationFake struct {
	*fakeAWSBackend
}

func (f *federationFake) Status() map[string]any { return map[string]any{"enabled": true} }

func (f *federationFake) StatusFor(visible func(string) bool) map[string]any {
	return map[string]any{"enabled": true, "scoped": visible != nil}
}

func (f *federationFake) TargetsPage(_ context.Context, _, _, _, _, _ string, _ int) federation.TargetPage {
	return federation.TargetPage{Targets: []map[string]any{{"name": "target"}}, Total: 1}
}

func (f *federationFake) TargetsPageFor(_ context.Context, opts federation.TargetPageOptions) federation.TargetPage {
	return federation.TargetPage{Targets: []map[string]any{{"name": "scoped"}}, Total: 1}
}

func (f *federationFake) DebugPlan(_ context.Context, _ string, signal federation.Signal, _, _, _ string) map[string]any {
	return map[string]any{"signal": string(signal)}
}

func TestFederationHandlers(t *testing.T) {
	svc := &Service{aws: &federationFake{fakeAWSBackend: &fakeAWSBackend{}}}

	rec := httptest.NewRecorder()
	svc.handleFederationStatus(rec, httptest.NewRequest(http.MethodGet, "/v1/federation/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	svc.handleFederationTargets(rec, httptest.NewRequest(http.MethodGet, "/v1/federation/targets", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("targets status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	svc.handleFederationPlan(rec, httptest.NewRequest(http.MethodGet, "/v1/federation/plan?signal=logs", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("plan status = %d", rec.Code)
	}

	// A policy gate scopes status and targets and gates the plan endpoint.
	gated := newDashboardRBACService(t)
	gated.aws = &federationFake{fakeAWSBackend: &fakeAWSBackend{}}
	viewer := authz.ContextWithIdentity(context.Background(), authz.Identity{
		Subject: "viewer@example.com", Email: "viewer@example.com",
	})
	rec = httptest.NewRecorder()
	gated.handleFederationStatus(rec, httptest.NewRequest(http.MethodGet, "/v1/federation/status", nil).WithContext(viewer))
	if rec.Code != http.StatusOK {
		t.Fatalf("scoped status = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	gated.handleFederationTargets(rec, httptest.NewRequest(http.MethodGet, "/v1/federation/targets", nil).WithContext(viewer))
	if rec.Code != http.StatusOK {
		t.Fatalf("scoped targets = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	gated.handleFederationPlan(rec, httptest.NewRequest(http.MethodGet, "/v1/federation/plan", nil).WithContext(viewer))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer plan = %d", rec.Code)
	}
	admin := authz.ContextWithIdentity(context.Background(), authz.Identity{
		Subject: "admin@example.com", Email: "admin@example.com",
	})
	rec = httptest.NewRecorder()
	gated.handleFederationPlan(rec, httptest.NewRequest(http.MethodGet, "/v1/federation/plan", nil).WithContext(admin))
	if rec.Code != http.StatusOK {
		t.Fatalf("admin plan = %d", rec.Code)
	}
}
