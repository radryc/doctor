package query

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/proxy"
	"github.com/radryc/doctor/internal/quota"
	"github.com/radryc/doctor/internal/segment"
	"github.com/radryc/monofs/pkg/authz"
)

func TestBackendSettersNilAndValues(t *testing.T) {
	svc := &Service{}
	aws := &fakeAWSBackend{}
	svc.SetAWSBackend(aws)
	if svc.aws == nil {
		t.Fatal("aws not installed")
	}
	svc.SetAWSBackend(nil)
	if svc.aws != nil {
		t.Fatal("aws not cleared")
	}
	svc.SetAWSViaRouter(true)
	if !svc.awsViaRouter {
		t.Fatal("aws via router not set")
	}

	gcp := &fakeGCPTraceClient{}
	svc.SetGCPBackend(gcp)
	if svc.gcp == nil {
		t.Fatal("gcp not installed")
	}
	svc.SetGCPBackend(nil)
	if svc.gcp != nil {
		t.Fatal("gcp not cleared")
	}
	svc.SetGCPViaRouter(true)
	if !svc.gcpViaRouter {
		t.Fatal("gcp via router not set")
	}
}

func TestFederationStatusFallbacks(t *testing.T) {
	gated := newDashboardRBACService(t)
	viewer := authz.ContextWithIdentity(context.Background(), authz.Identity{
		Subject: "viewer@example.com", Email: "viewer@example.com",
	})

	gated.aws = &statusOnlyProvider{fakeAWSBackend: &fakeAWSBackend{}}
	rec := httptest.NewRecorder()
	gated.handleFederationStatus(rec, httptest.NewRequest(http.MethodGet, "/v1/federation/status", nil).WithContext(viewer))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}

	gated.aws = &fakeAWSBackend{}
	rec = httptest.NewRecorder()
	gated.handleFederationStatus(rec, httptest.NewRequest(http.MethodGet, "/v1/federation/status", nil).WithContext(viewer))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}

	// A provider that does not implement the plan interface.
	rec = httptest.NewRecorder()
	gated.handleFederationPlan(rec, httptest.NewRequest(http.MethodGet, "/v1/federation/plan", nil).WithContext(viewer))
	if rec.Code != http.StatusOK {
		t.Fatalf("plan = %d", rec.Code)
	}
}

func TestParseWindowVariants(t *testing.T) {
	cases := map[string]time.Duration{
		"7d":  7 * 24 * time.Hour,
		"5h":  5 * time.Hour,
		"5m":  5 * time.Minute,
		"bad": time.Hour,
		"":    time.Hour,
	}
	for raw, want := range cases {
		if got := parseWindow(raw); got != want {
			t.Fatalf("parseWindow(%q) = %v, want %v", raw, got, want)
		}
	}
}

func TestFilterUsage(t *testing.T) {
	if got := filterUsage(nil, "x"); got != nil {
		t.Fatalf("nil usage = %v", got)
	}
	all := []quota.Usage{{Key: "partition:p1:logs"}, {Key: "partition:p2:logs"}}
	got := filterUsage(all, "partition:p1:")
	if len(got) != 1 || got[0].Key != "partition:p1:logs" {
		t.Fatalf("filtered = %+v", got)
	}
}

type erroringLogsUpstream struct {
	*fakeProxyLogsUpstream
	err error
}

func (u *erroringLogsUpstream) QueryLogs(context.Context, string, proxy.LogPushdown, time.Time, time.Time, int) ([]segment.LogRecord, error) {
	return nil, u.err
}

func TestHandleLogSearchRouterGenericError(t *testing.T) {
	router := proxy.NewRouter(proxy.RouterConfig{MaxInflight: 2, BackendTimeout: time.Second}, proxy.NewCompositeRegistry())
	if err := router.Register(proxy.Backend{Name: "logs", Kind: proxy.KindMonoFS, Signals: []proxy.Signal{proxy.SignalLogs}, Policy: proxy.PolicyAlways}, proxy.Upstreams{Logs: &erroringLogsUpstream{fakeProxyLogsUpstream: &fakeProxyLogsUpstream{name: "logs"}, err: context.DeadlineExceeded}}); err != nil {
		t.Fatal(err)
	}
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{}}
	svc.SetProxyRouter(router)
	rec := httptest.NewRecorder()
	svc.handleLogSearch(rec, httptest.NewRequest(http.MethodGet, "/v1/logs/search", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}
