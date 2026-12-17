package query

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/access"
	"github.com/radryc/monofs/pkg/authz"
	"github.com/radryc/monofs/pkg/authz/policy"
)

func operatorTestRequest(method, target string, body string, id authz.Identity) *http.Request {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, reader)
	req.Host = "doctor.example.com"
	if method != http.MethodGet && method != http.MethodHead {
		req.Header.Set("Origin", "http://doctor.example.com")
	}
	if !id.IsAnonymous() {
		req = req.WithContext(authz.ContextWithIdentity(req.Context(), id))
	}
	return req
}

func TestOperationalAPIRejectsGroupLessUserAndFailsClosed(t *testing.T) {
	svc := &Service{}
	handler := svc.Handler()
	groupLess := authz.Identity{Subject: "qa-user", Email: "qa-user@example.test", Groups: nil}

	cases := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/v1/atlas/keys", `{"tenant":"default","partition":"doctor"}`},
		{http.MethodPut, "/v1/atlas/pools/qa-pool", `{}`},
		{http.MethodPut, "/v1/atlas/poolsets/qa-set", `{}`},
		{http.MethodDelete, "/v1/atlas/pools/qa-pool", ""},
		{http.MethodPut, "/v1/alerts/receivers?tenant=default&partition=doctor", `{"receivers":[]}`},
		{http.MethodPut, "/v1/alerts/rules/default/doctor/qa-rule", `{"version":1,"groups":[]}`},
		{http.MethodPost, "/v1/alerts/rules/test?tenant=default&partition=doctor&group=qa-rule", ""},
		{http.MethodGet, "/v1/logs/search?tenant=default&limit=1000", ""},
		{http.MethodGet, "/v1/services/discover?tenant=default", ""},
		{http.MethodGet, "/v1/guardian/topology?tenant=default", ""},
		{http.MethodGet, "/v1/slos?tenant=default&partition=doctor", ""},
		{http.MethodGet, "/v1/metrics/range?tenant=default&metric=cpu_usage", ""},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, operatorTestRequest(tc.method, tc.path, tc.body, groupLess))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s as group-less user = %d, want 403 (body=%s)", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
}

func TestOperationalAPIFailsClosedWhenPolicyMissingOrObserve(t *testing.T) {
	// A gate configured with no loaded policy must deny group-less users.
	missingGate := access.NewPolicyGate(access.PolicyOptions{
		File:           filepath.Join(t.TempDir(), "missing-policy.json"),
		Enforce:        true,
		MetricsEnforce: true,
		Logger:         log.New(io.Discard, "", 0),
	})
	svc := &Service{policyGate: missingGate}
	handler := svc.Handler()
	groupLess := authz.Identity{Subject: "qa-user", Groups: nil}
	for _, path := range []string{"/v1/logs/search?tenant=default", "/v1/guardian/topology"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, operatorTestRequest(http.MethodGet, path, "", groupLess))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("GET %s with unavailable policy = %d, want 403", path, rec.Code)
		}
	}

	// Observe mode is not an authorization bypass either.
	observeGate := policyGateForOperationalTest(t, false, false)
	svcObserve := &Service{policyGate: observeGate}
	rec := httptest.NewRecorder()
	svcObserve.Handler().ServeHTTP(rec, operatorTestRequest(http.MethodGet, "/v1/logs/search?tenant=default", "", groupLess))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("observe mode group-less telemetry = %d, want 403", rec.Code)
	}
}

func TestOperationalAPIAllowsAdminGroupAndExplicitUnrestricted(t *testing.T) {
	admin := authz.Identity{Subject: "admin", Email: "admin@example.test", Groups: []string{"doctor-admin"}}
	svc := &Service{}
	handler := svc.Handler()
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorTestRequest(http.MethodGet, "/v1/guardian/topology?tenant=default", "", admin))
	if rec.Code != http.StatusOK {
		t.Fatalf("admin telemetry status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}

	// Atlas mutation passes authorization (handler returns 503 because atlasd
	// is not configured rather than 403).
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorTestRequest(http.MethodPost, "/v1/atlas/keys", `{}`, admin))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("admin atlas mutation = %d, want 503 from handler (body=%s)", rec.Code, rec.Body.String())
	}

	// Explicit development opt-in allows anonymous/group-less calls.
	dev := &Service{}
	dev.SetOperationalAuthorizer(access.NewOperationalAuthorizer(access.OperationalOptions{AllowUnrestricted: true}))
	rec = httptest.NewRecorder()
	dev.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/guardian/topology", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("unrestricted dev handler status = %d, want 200", rec.Code)
	}
}

func TestOperationalAPIPolicyRoleEnforcement(t *testing.T) {
	gate := policyGateForOperationalTest(t, true, true)
	svc := &Service{policyGate: gate}
	handler := svc.Handler()

	viewer := authz.Identity{Subject: "viewer", Email: "viewer@example.com", Groups: []string{"devs"}}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorTestRequest(http.MethodGet, "/v1/guardian/topology?tenant=default", "", viewer))
	if rec.Code != http.StatusOK {
		t.Fatalf("viewer partition read status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorTestRequest(http.MethodPut, "/v1/alerts/receivers?tenant=default&partition=payments", `{}`, viewer))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer alert mutation status = %d, want 403", rec.Code)
	}

	groupLess := authz.Identity{Subject: "nobody", Groups: nil}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorTestRequest(http.MethodGet, "/v1/guardian/topology?tenant=default", "", groupLess))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("group-less policy read status = %d, want 403", rec.Code)
	}

	maintainer := authz.Identity{Subject: "maintainer", Email: "maintainer@example.com"}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorTestRequest(http.MethodPut, "/v1/alerts/receivers?tenant=default&partition=payments", `{}`, maintainer))
	// Authorization passes and the proxy is attempted; sentinel is not
	// configured in this test so the handler returns 503.
	if rec.Code == http.StatusForbidden || rec.Code == http.StatusUnauthorized {
		t.Fatalf("maintainer alert mutation was not authorized: %d %s", rec.Code, rec.Body.String())
	}
}

func policyGateForOperationalTest(t *testing.T, enforce, metricsEnforce bool) *access.PolicyGate {
	t.Helper()
	const yamlPolicy = `
version: 1
defaults:
  partitions: deny
  logs: deny
  traces: deny
  metrics: deny
users:
  viewer@example.com:
    partitions: [payments]
    logs: [payments]
    traces: [payments]
    metrics: [payments]
    role: viewer
  maintainer@example.com:
    partitions: [payments]
    role: maintainer
`
	file, err := policy.ParseFile([]byte(yamlPolicy))
	if err != nil {
		t.Fatalf("parse policy: %v", err)
	}
	bundle, _, err := policy.Compile(file, nil, time.Unix(0, 0))
	if err != nil {
		t.Fatalf("compile policy: %v", err)
	}
	data, err := policy.MarshalBundle(*bundle)
	if err != nil {
		t.Fatalf("marshal policy: %v", err)
	}
	path := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	gate := access.NewPolicyGate(access.PolicyOptions{
		File:           path,
		Enforce:        enforce,
		MetricsEnforce: metricsEnforce,
		Logger:         log.New(io.Discard, "", 0),
	})
	if err := gate.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh policy: %v", err)
	}
	return gate
}

func TestDebugPprofNotExposedOnQueryMux(t *testing.T) {
	handler := (&Service{}).Handler()
	for _, path := range []string{"/debug/pprof/", "/debug/pprof/goroutine?debug=2", "/debug/pprof/heap"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want 404", path, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "goroutine") || strings.Contains(rec.Body.String(), "/debug/pprof/") {
			t.Fatalf("GET %s leaked pprof content: %s", path, rec.Body.String())
		}
	}
}

func TestMetricsEndpointRequiresScrapeTokenOrAdmin(t *testing.T) {
	ordinary := authz.Identity{Subject: "user", Email: "user@example.test", Groups: []string{"devs"}}
	admin := authz.Identity{Subject: "admin", Email: "admin@example.test", Groups: []string{"doctor-admin"}}

	svc := &Service{}
	handler := svc.Handler()

	// Unauthenticated -> 401, ordinary authenticated user -> 403.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous /metrics status = %d, want 401", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorTestRequest(http.MethodGet, "/metrics", "", ordinary))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("ordinary /metrics status = %d, want 403", rec.Code)
	}

	// Configured scrape token is accepted.
	svc.SetMetricsToken("scrape-secret")
	handler = svc.Handler()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Authorization", "Bearer scrape-secret")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "# HELP") {
		t.Fatalf("scrape-token /metrics status = %d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("X-Doctor-Metrics-Token", "scrape-secret")
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics-token-header /metrics status = %d", rec.Code)
	}

	// Wrong token is still rejected.
	req = httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong metrics token status = %d, want 401", rec.Code)
	}

	// Authenticated admin group is accepted even without the token.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, operatorTestRequest(http.MethodGet, "/metrics", "", admin))
	if rec.Code != http.StatusOK {
		t.Fatalf("admin /metrics status = %d, want 200", rec.Code)
	}

	// Ensure body did not panic or return an error JSON on success.
	if strings.Contains(rec.Body.String(), `"error"`) {
		t.Fatalf("admin /metrics returned error body: %s", rec.Body.String())
	}
}
