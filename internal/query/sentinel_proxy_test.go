package query

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/access"
	"github.com/radryc/doctor/internal/alerting"
	"github.com/radryc/monofs/pkg/authz"
	"github.com/radryc/monofs/pkg/authz/policy"
)

func TestSentinelProxyForwardsAlertsRequest(t *testing.T) {
	var gotPath, gotQuery string
	sentinel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"alerts":[],"returned":0}`))
	}))
	defer sentinel.Close()

	svc := &Service{}
	svc.SetSentinelURL(sentinel.URL)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/alerts?tenant=default&partition=payments", nil)
	svc.handleSentinelProxy(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if gotPath != "/v1/alerts" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotQuery != "tenant=default&partition=payments" {
		t.Fatalf("query = %q", gotQuery)
	}
}

func TestSentinelProxyUnconfigured(t *testing.T) {
	svc := &Service{}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/alerts", nil)
	svc.handleSentinelProxy(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

func TestSentinelProxyRoutesAlertmanagerAPI(t *testing.T) {
	var gotPath string
	sentinel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer sentinel.Close()

	svc := allowOperationalForTest(&Service{})
	svc.SetSentinelURL(sentinel.URL)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v2/alerts", nil)
	svc.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if gotPath != "/api/v2/alerts" {
		t.Fatalf("path = %q", gotPath)
	}
}

func TestSentinelProxySignsForwardedIdentity(t *testing.T) {
	var got http.Header
	sentinel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"alerts":[]}`))
	}))
	defer sentinel.Close()

	svc := &Service{}
	svc.SetSentinelURL(sentinel.URL)
	svc.SetSentinelToken("sentinel-service-token")
	svc.SetSentinelIdentitySecret("sentinel-identity-secret")

	req := httptest.NewRequest(http.MethodGet, "/v1/alerts?tenant=default&partition=payments", nil)
	identity := authz.Identity{Subject: "alice", Email: "alice@example.com", Groups: []string{"oncall"}}
	req = req.WithContext(authz.ContextWithIdentity(req.Context(), identity))
	rec := httptest.NewRecorder()
	svc.handleSentinelProxy(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if gotAuth := got.Get("Authorization"); gotAuth != "Bearer sentinel-service-token" {
		t.Fatalf("Authorization = %q", gotAuth)
	}
	if got.Get("X-Doctor-Identity-Sig") == "" {
		t.Fatal("identity signature was not forwarded")
	}
	verify := httptest.NewRequest(http.MethodGet, "/v1/alerts", nil)
	for _, key := range []string{"X-Doctor-User", "X-Doctor-Admin", "X-Doctor-Groups", "X-Doctor-Partition-Access", "X-Doctor-Identity-Sig"} {
		if value := got.Get(key); value != "" {
			verify.Header.Set(key, value)
		}
	}
	parsed := alerting.IdentityFromRequestWithAuth(verify, false, "sentinel-identity-secret", "sentinel-service-token")
	if parsed.User != "alice@example.com" || len(parsed.Groups) != 1 || parsed.Groups[0] != "oncall" {
		t.Fatalf("signed identity rejected: %+v", parsed)
	}
}

func TestSentinelProxyStripsUnsignedIdentityWithoutSecret(t *testing.T) {
	var got http.Header
	sentinel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"alerts":[]}`))
	}))
	defer sentinel.Close()

	svc := &Service{}
	svc.SetSentinelURL(sentinel.URL)
	svc.SetSentinelToken("sentinel-service-token")

	req := httptest.NewRequest(http.MethodGet, "/v1/alerts?tenant=default&partition=payments", nil)
	identity := authz.Identity{Subject: "alice", Email: "alice@example.com", Groups: []string{"oncall"}}
	req = req.WithContext(authz.ContextWithIdentity(req.Context(), identity))
	rec := httptest.NewRecorder()
	svc.handleSentinelProxy(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	for _, key := range []string{"Authorization", "X-Doctor-User", "X-Doctor-Admin", "X-Doctor-Groups", "X-Doctor-Partition-Access", "X-Doctor-Identity-Sig"} {
		if value := got.Get(key); value != "" {
			t.Fatalf("%s leaked to sentinel without a signing secret: %q", key, value)
		}
	}
}

func TestSentinelProxyRoutesSLOs(t *testing.T) {
	var gotPath, gotQuery string
	sentinel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"slos":[],"returned":0}`))
	}))
	defer sentinel.Close()

	svc := allowOperationalForTest(&Service{})
	svc.SetSentinelURL(sentinel.URL)
	req := httptest.NewRequest(http.MethodGet, "/v1/slos?tenant=default&partition=payments", nil)
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if gotPath != "/v1/slos" || gotQuery != "tenant=default&partition=payments" {
		t.Fatalf("proxied path=%q query=%q", gotPath, gotQuery)
	}
}

func scopedSentinelGate(t *testing.T) *access.PolicyGate {
	t.Helper()
	const yaml = `
version: 1
defaults:
  partitions: deny
users:
  maintainer@example.com:
    partitions: [payments]
    role: maintainer
  viewer@example.com:
    partitions: [payments]
    role: viewer
`
	file, err := policy.ParseFile([]byte(yaml))
	if err != nil {
		t.Fatalf("parse policy: %v", err)
	}
	bundle, _, err := policy.Compile(file, nil, time.Unix(0, 0))
	if err != nil {
		t.Fatalf("compile policy: %v", err)
	}
	data, err := policy.MarshalBundle(*bundle)
	if err != nil {
		t.Fatalf("marshal bundle: %v", err)
	}
	path := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	gate := access.NewPolicyGate(access.PolicyOptions{
		File:    path,
		Enforce: true,
		Logger:  log.New(io.Discard, "", 0),
	})
	if gate == nil {
		t.Fatal("expected a policy gate")
	}
	if err := gate.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	return gate
}

func TestSentinelProxyGrantsScopedMaintainerWrite(t *testing.T) {
	var got http.Header
	sentinel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"slos":[],"returned":0}`))
	}))
	defer sentinel.Close()

	svc := &Service{}
	svc.SetSentinelURL(sentinel.URL)
	svc.SetSentinelToken("sentinel-service-token")
	svc.SetSentinelIdentitySecret("sentinel-identity-secret")
	svc.SetPolicyGate(scopedSentinelGate(t))

	req := httptest.NewRequest(http.MethodPost, "/v1/slos?tenant=default&partition=payments", nil)
	identity := authz.Identity{Subject: "maintainer", Email: "maintainer@example.com"}
	req = req.WithContext(authz.ContextWithIdentity(req.Context(), identity))
	rec := httptest.NewRecorder()
	svc.handleSentinelProxy(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if got.Get("X-Doctor-Admin") != "true" {
		t.Fatalf("X-Doctor-Admin = %q, want true", got.Get("X-Doctor-Admin"))
	}
	if got.Get("X-Doctor-Partition-Access") != "payments" {
		t.Fatalf("X-Doctor-Partition-Access = %q", got.Get("X-Doctor-Partition-Access"))
	}
}

func TestSentinelProxyDoesNotGrantViewerWrite(t *testing.T) {
	var got http.Header
	sentinel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"slos":[],"returned":0}`))
	}))
	defer sentinel.Close()

	svc := &Service{}
	svc.SetSentinelURL(sentinel.URL)
	svc.SetSentinelToken("sentinel-service-token")
	svc.SetSentinelIdentitySecret("sentinel-identity-secret")
	svc.SetPolicyGate(scopedSentinelGate(t))

	req := httptest.NewRequest(http.MethodPost, "/v1/slos?tenant=default&partition=payments", nil)
	identity := authz.Identity{Subject: "viewer", Email: "viewer@example.com"}
	req = req.WithContext(authz.ContextWithIdentity(req.Context(), identity))
	rec := httptest.NewRecorder()
	svc.handleSentinelProxy(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if got.Get("X-Doctor-Admin") != "" {
		t.Fatalf("X-Doctor-Admin leaked for viewer: %q", got.Get("X-Doctor-Admin"))
	}
}
