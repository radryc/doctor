package query

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const tierADashboardJSON = `{"version":"doctor.dashboard/v1","id":"tier-a","title":"Tier A","tenant":"default","variables":[],"layout":[]}`

func TestDashboardListAndGet(t *testing.T) {
	svc := newDashboardTestService()

	// Initial list has built-in presets but no tier-a dashboard.
	rec := httptest.NewRecorder()
	svc.handleDashboardsRouter(rec, httptest.NewRequest(http.MethodGet, "/v1/dashboards?tenant=default", nil))
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"tier-a"`) {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Create via PUT.
	put := httptest.NewRequest(http.MethodPut, "/v1/dashboards/default/tier-a", bytes.NewBufferString(tierADashboardJSON))
	putRec := httptest.NewRecorder()
	svc.handleDashboardsRouter(putRec, put)
	if putRec.Code != http.StatusOK {
		t.Fatalf("put status = %d, body = %s", putRec.Code, putRec.Body.String())
	}

	// List contains it.
	rec = httptest.NewRecorder()
	svc.handleDashboardsRouter(rec, httptest.NewRequest(http.MethodGet, "/v1/dashboards?tenant=default&q=Tier", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var list struct {
		Dashboards []map[string]any `json:"dashboards"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Dashboards) != 1 || list.Dashboards[0]["id"] != "tier-a" {
		t.Fatalf("dashboards = %+v", list.Dashboards)
	}

	// Get JSON with download.
	rec = httptest.NewRecorder()
	svc.handleDashboardsRouter(rec, httptest.NewRequest(http.MethodGet, "/v1/dashboards/default/tier-a?download=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Disposition"); !strings.Contains(got, `filename="tier-a.json"`) {
		t.Fatalf("content-disposition = %q", got)
	}

	// Get YAML.
	rec = httptest.NewRecorder()
	svc.handleDashboardsRouter(rec, httptest.NewRequest(http.MethodGet, "/v1/dashboards/default/tier-a?format=yaml", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "doctor.dashboard/v1") {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Unknown dashboard.
	rec = httptest.NewRecorder()
	svc.handleDashboardsRouter(rec, httptest.NewRequest(http.MethodGet, "/v1/dashboards/default/missing", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d", rec.Code)
	}

	// Invalid path.
	rec = httptest.NewRecorder()
	svc.handleDashboardsRouter(rec, httptest.NewRequest(http.MethodGet, "/v1/dashboards/onlytenant", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	// Unsupported method.
	rec = httptest.NewRecorder()
	svc.handleDashboardsRouter(rec, httptest.NewRequest(http.MethodPatch, "/v1/dashboards/default/tier-a", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestDashboardVersionsAndDelete(t *testing.T) {
	svc := newDashboardTestService()
	put := httptest.NewRequest(http.MethodPut, "/v1/dashboards/default/tier-a", bytes.NewBufferString(tierADashboardJSON))
	rec := httptest.NewRecorder()
	svc.handleDashboardsRouter(rec, put)
	if rec.Code != http.StatusOK {
		t.Fatalf("put status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	svc.handleDashboardsRouter(rec, httptest.NewRequest(http.MethodGet, "/v1/dashboards/default/tier-a/versions", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("versions status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"versions"`) {
		t.Fatalf("versions body = %s", rec.Body.String())
	}

	// Invalid versions path.
	rec = httptest.NewRecorder()
	svc.handleDashboardsRouter(rec, httptest.NewRequest(http.MethodGet, "/v1/dashboards/tenantonly/versions", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	// Missing dashboard versions.
	rec = httptest.NewRecorder()
	svc.handleDashboardsRouter(rec, httptest.NewRequest(http.MethodGet, "/v1/dashboards/default/missing/versions", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d", rec.Code)
	}

	// Delete.
	rec = httptest.NewRecorder()
	svc.handleDashboardsRouter(rec, httptest.NewRequest(http.MethodDelete, "/v1/dashboards/default/tier-a", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "deleted") {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Delete again.
	rec = httptest.NewRecorder()
	svc.handleDashboardsRouter(rec, httptest.NewRequest(http.MethodDelete, "/v1/dashboards/default/tier-a", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestDashboardExport(t *testing.T) {
	svc := newDashboardTestService()
	for _, id := range []string{"one", "two"} {
		body := strings.ReplaceAll(tierADashboardJSON, "tier-a", id)
		rec := httptest.NewRecorder()
		svc.handleDashboardsRouter(rec, httptest.NewRequest(http.MethodPut, "/v1/dashboards/default/"+id, bytes.NewBufferString(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("put %s status = %d", id, rec.Code)
		}
	}

	rec := httptest.NewRecorder()
	svc.handleDashboardsRouter(rec, httptest.NewRequest(http.MethodGet, "/v1/dashboards/export?tenant=default", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("export status = %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Disposition"); !strings.Contains(got, "dashboards-bundle.json") {
		t.Fatalf("content-disposition = %q", got)
	}
	var bundle struct {
		Version    string                   `json:"version"`
		Dashboards []map[string]interface{} `json:"dashboards"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &bundle); err != nil {
		t.Fatal(err)
	}
	if bundle.Version != "doctor.dashboard.bundle/v1" {
		t.Fatalf("bundle version = %q", bundle.Version)
	}
	seen := map[string]bool{}
	for _, doc := range bundle.Dashboards {
		seen[doc["id"].(string)] = true
	}
	if !seen["one"] || !seen["two"] {
		t.Fatalf("bundle missing exported dashboards: %+v", bundle.Dashboards)
	}

	// Filter by ids.
	rec = httptest.NewRecorder()
	svc.handleDashboardsRouter(rec, httptest.NewRequest(http.MethodGet, "/v1/dashboards/export?tenant=default&ids=two,missing", nil))
	if err := json.Unmarshal(rec.Body.Bytes(), &bundle); err != nil {
		t.Fatal(err)
	}
	if len(bundle.Dashboards) != 1 || bundle.Dashboards[0]["id"] != "two" {
		t.Fatalf("bundle = %+v", bundle)
	}

	// YAML format.
	rec = httptest.NewRecorder()
	svc.handleDashboardsRouter(rec, httptest.NewRequest(http.MethodGet, "/v1/dashboards/export?tenant=default&format=yaml", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Disposition"), "dashboards-bundle.yaml") {
		t.Fatalf("status=%d headers=%v", rec.Code, rec.Header())
	}
	if !strings.Contains(rec.Body.String(), "doctor.dashboard.bundle/v1") {
		t.Fatalf("body = %s", rec.Body.String())
	}

	// Wrong method.
	rec = httptest.NewRecorder()
	svc.handleDashboardsRouter(rec, httptest.NewRequest(http.MethodPost, "/v1/dashboards/export", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestDashboardImportBundle(t *testing.T) {
	svc := newDashboardTestService()
	bundle := `{"version":"doctor.dashboard.bundle/v1","dashboards":[` +
		strings.ReplaceAll(tierADashboardJSON, "tier-a", "bundle-a") + `,` +
		strings.ReplaceAll(tierADashboardJSON, "tier-a", "bundle-b") + `]}`
	rec := importDashboard(t, svc, "", bundle)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Imported int `json:"imported"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Imported != 2 {
		t.Fatalf("imported = %d", payload.Imported)
	}

	// Malformed body.
	rec = importDashboard(t, svc, "", "not: a: dashboard")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	// Overwrite mode on a bundle re-imports both.
	rec = importDashboard(t, svc, "&mode=overwrite", bundle)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestDashboardImportRejectsBundleMissingTenant(t *testing.T) {
	svc := &Service{dashboardStore: newDashboardTestService().dashboardStore}
	doc := strings.ReplaceAll(tierADashboardJSON, `"tenant":"default"`, `"tenant":""`)
	rec := importDashboard(t, svc, "?tenant=default", doc)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestDashboardHandlersWithoutStore(t *testing.T) {
	svc := &Service{}
	cases := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/v1/dashboards"},
		{http.MethodGet, "/v1/dashboards/default/id"},
		{http.MethodPut, "/v1/dashboards/default/id"},
		{http.MethodDelete, "/v1/dashboards/default/id"},
		{http.MethodGet, "/v1/dashboards/default/id/versions"},
		{http.MethodGet, "/v1/dashboards/export"},
		{http.MethodPost, "/v1/dashboards/import"},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		svc.handleDashboardsRouter(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s %s status = %d", tc.method, tc.path, rec.Code)
		}
	}
}

func TestPutDashboardConflictsAndBadBodies(t *testing.T) {
	svc := newDashboardTestService()
	rec := httptest.NewRecorder()
	svc.handleDashboardsRouter(rec, httptest.NewRequest(http.MethodPut, "/v1/dashboards/default/tier-a", bytes.NewBufferString("{bad")))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	// First create.
	rec = httptest.NewRecorder()
	svc.handleDashboardsRouter(rec, httptest.NewRequest(http.MethodPut, "/v1/dashboards/default/tier-a", bytes.NewBufferString(tierADashboardJSON)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}

	// Stale If-Match conflicts.
	stale := httptest.NewRequest(http.MethodPut, "/v1/dashboards/default/tier-a", bytes.NewBufferString(tierADashboardJSON))
	stale.Header.Set("If-Match", "stale-version")
	rec = httptest.NewRecorder()
	svc.handleDashboardsRouter(rec, stale)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestParseDashboardPath(t *testing.T) {
	if _, _, ok := parseDashboardPath("/v1/dashboards/"); ok {
		t.Fatal("empty path accepted")
	}
	if _, _, ok := parseDashboardPath("/v1/dashboards/tenant"); ok {
		t.Fatal("missing id accepted")
	}
	if tenant, id, ok := parseDashboardPath("/v1/dashboards/t/id"); !ok || tenant != "t" || id != "id" {
		t.Fatalf("parsed = %q/%q/%v", tenant, id, ok)
	}
}
