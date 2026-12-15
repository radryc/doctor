package query

import (
	"context"
	"encoding/json"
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

const metricsACLHandlerPolicy = `
version: 1
defaults:
  partitions: deny
  metrics: deny
users:
  viewer@example.com:
    partitions: [payments]
    metrics: [payments]
  nom@example.com:
    partitions: [payments]
  admin@example.com:
    partitions: ["*"]
    metrics: ["*"]
    role: admin
`

func metricsACLHandlerGate(t *testing.T, enforce bool) *access.PolicyGate {
	t.Helper()
	file, err := policy.ParseFile([]byte(metricsACLHandlerPolicy))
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
		File:           path,
		MetricsEnforce: enforce,
		Logger:         log.New(io.Discard, "", 0),
	})
	if gate == nil {
		t.Fatal("expected a policy gate")
	}
	if err := gate.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh gate: %v", err)
	}
	return gate
}

func withTestIdentity(r *http.Request, id authz.Identity) *http.Request {
	return r.WithContext(authz.ContextWithIdentity(r.Context(), id))
}

func TestHandlePrometheusQueryMetricsACLDeniesWithoutGrant(t *testing.T) {
	gate := metricsACLHandlerGate(t, true)
	svc := &Service{policyGate: gate}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/query?query=up&tenant=default", nil)
	req = withTestIdentity(req, authz.Identity{Subject: "nom", Email: "nom@example.com"})
	req = withQueryAuditTelemetry(req)
	rec := httptest.NewRecorder()

	svc.handlePrometheusQuery(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}
	tel, _ := req.Context().Value(queryAuditTelemetryKey{}).(*queryAuditTelemetry)
	if tel == nil || tel.TemplateHash == "" {
		t.Fatal("expected denial audit telemetry with a query hash")
	}
}

func TestHandlePrometheusSeriesMetricsACLDeniesWithoutGrant(t *testing.T) {
	gate := metricsACLHandlerGate(t, true)
	svc := &Service{policyGate: gate}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/series?match[]=up&tenant=default", nil)
	req = withTestIdentity(req, authz.Identity{Subject: "nom", Email: "nom@example.com"})
	rec := httptest.NewRecorder()

	svc.handlePrometheusSeries(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}
}

func TestHandlePrometheusLabelValuesMetricsACLDeniesWithoutGrant(t *testing.T) {
	gate := metricsACLHandlerGate(t, true)
	svc := &Service{policyGate: gate}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/label/service/values?match[]=up&tenant=default", nil)
	req = withTestIdentity(req, authz.Identity{Subject: "nom", Email: "nom@example.com"})
	rec := httptest.NewRecorder()

	svc.handlePrometheusLabelValues(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}
}

func TestHandlePrometheusQueryRangeMetricsACLDeniesWithoutGrant(t *testing.T) {
	gate := metricsACLHandlerGate(t, true)
	svc := &Service{policyGate: gate}
	req := httptest.NewRequest(http.MethodGet,
		"/api/v1/query_range?query=up&tenant=default&start=2023-11-14T22:13:20Z&end=2023-11-14T22:14:20Z&step=15s", nil)
	req = withTestIdentity(req, authz.Identity{Subject: "nom", Email: "nom@example.com"})
	rec := httptest.NewRecorder()

	svc.handlePrometheusQueryRange(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}
}

func TestScopeMetricsRequestMatchersRewritesSelector(t *testing.T) {
	gate := metricsACLHandlerGate(t, true)
	svc := &Service{policyGate: gate}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/series?match[]=up&tenant=default", nil)
	req = withTestIdentity(req, authz.Identity{Subject: "viewer", Email: "viewer@example.com"})

	if err := svc.scopeMetricsRequestMatchers(req); err != nil {
		t.Fatalf("scope matchers: %v", err)
	}
	got := req.URL.Query().Get("match[]")
	if !strings.Contains(got, "guardian_partition") || !strings.Contains(got, "payments") {
		t.Fatalf("selector not scoped: %q", got)
	}
}

func TestScopeMetricsRequestMatchersInjectsDefault(t *testing.T) {
	gate := metricsACLHandlerGate(t, true)
	svc := &Service{policyGate: gate}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/series?tenant=default", nil)
	req = withTestIdentity(req, authz.Identity{Subject: "viewer", Email: "viewer@example.com"})

	if err := svc.scopeMetricsRequestMatchers(req); err != nil {
		t.Fatalf("scope matchers: %v", err)
	}
	got := req.URL.Query().Get("match[]")
	if !strings.Contains(got, "guardian_partition") || !strings.Contains(got, "payments") {
		t.Fatalf("default selector not injected: %q", got)
	}
}

func TestFilterMetricsByACL(t *testing.T) {
	gate := metricsACLHandlerGate(t, true)
	svc := &Service{policyGate: gate}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/query", nil)
	data := func() map[string]any {
		return map[string]any{
			"resultType": "vector",
			"result": []any{
				map[string]any{"metric": map[string]any{"guardian_partition": "payments"}},
				map[string]any{"metric": map[string]any{"guardian_partition": "other"}},
				map[string]any{"metric": map[string]any{}},
			},
		}
	}

	viewer := authz.Identity{Subject: "viewer", Email: "viewer@example.com"}
	out := svc.filterPrometheusDataForRequest(withTestIdentity(req, viewer), data())
	result, _ := out["result"].([]any)
	if len(result) != 2 {
		t.Fatalf("viewer kept %d series, want payments + unlabeled (2)", len(result))
	}

	admin := authz.Identity{Subject: "admin", Email: "admin@example.com"}
	out = svc.filterPrometheusDataForRequest(withTestIdentity(req, admin), data())
	result, _ = out["result"].([]any)
	if len(result) != 3 {
		t.Fatalf("admin kept %d series, want all 3", len(result))
	}
}

func TestHandleMetricsAccessPreview(t *testing.T) {
	gate := metricsACLHandlerGate(t, true)
	svc := &Service{policyGate: gate}
	req := httptest.NewRequest(http.MethodGet, "/v1/access/metrics/preview", nil)
	req = withTestIdentity(req, authz.Identity{Subject: "viewer", Email: "viewer@example.com"})
	rec := httptest.NewRecorder()

	svc.handleMetricsAccessPreview(rec, req)

	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["enforced"] != true || resp["restricted"] != true {
		t.Fatalf("enforce preview = %#v", resp)
	}
	parts, _ := resp["partitions"].([]any)
	if len(parts) != 1 || parts[0] != "payments" {
		t.Fatalf("partitions = %#v, want [payments]", resp["partitions"])
	}

	observe := &Service{policyGate: metricsACLHandlerGate(t, false)}
	rec = httptest.NewRecorder()
	observe.handleMetricsAccessPreview(rec, req)
	resp = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp["enforced"] != false || resp["unrestricted"] != true {
		t.Fatalf("observe preview = %#v", resp)
	}
}

func TestRequireMetricsACLDeniesLegacyPath(t *testing.T) {
	svc := &Service{metricsDenyAll: true}
	called := false
	handler := svc.requireMetricsACL(func(http.ResponseWriter, *http.Request) { called = true })
	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest(http.MethodGet, "/api/v1/query", nil))
	if rec.Code != http.StatusForbidden || called {
		t.Fatalf("code=%d called=%v", rec.Code, called)
	}

	svc.metricsDenyAll = false
	rec = httptest.NewRecorder()
	handler(rec, httptest.NewRequest(http.MethodGet, "/api/v1/query", nil))
	if rec.Code != http.StatusOK && rec.Code != http.StatusNoContent || !called {
		t.Fatalf("code=%d called=%v", rec.Code, called)
	}
}

func TestMetricsAccessPreviewDenyAll(t *testing.T) {
	svc := &Service{metricsDenyAll: true}
	rec := httptest.NewRecorder()
	svc.handleMetricsAccessPreview(rec, httptest.NewRequest(http.MethodGet, "/v1/access/metrics/preview", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"enforced":true`) || !strings.Contains(body, `"restricted":true`) {
		t.Fatalf("body=%s", body)
	}
}
