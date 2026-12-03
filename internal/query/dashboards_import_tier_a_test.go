package query

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/radryc/monofs/pkg/authz"
)

func TestDashboardImportBundleSkipExistingAndAlias(t *testing.T) {
	svc := newDashboardTestService()
	bundle := `{"version":"doctor.dashboard.bundle/v1","dashboards":[` +
		strings.ReplaceAll(tierADashboardJSON, "tier-a", "skip-a") + `,` +
		strings.ReplaceAll(tierADashboardJSON, "tier-a", "skip-b") + `]}`
	if rec := importDashboard(t, svc, "", bundle); rec.Code != http.StatusOK {
		t.Fatalf("import status = %d, body = %s", rec.Code, rec.Body.String())
	}

	// skip-existing counts every already-present document.
	rec := importDashboard(t, svc, "&mode=skip-existing", bundle)
	var payload struct {
		Imported int `json:"imported"`
		Skipped  int `json:"skipped"`
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Skipped != 2 || payload.Imported != 0 {
		t.Fatalf("payload = %+v", payload)
	}

	// on_conflict is the legacy alias for mode.
	rec = importDashboard(t, svc, "&on_conflict=fail-on-conflict", bundle)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var conflict struct {
		Conflicts []map[string]string `json:"conflicts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &conflict); err != nil {
		t.Fatal(err)
	}
	if len(conflict.Conflicts) != 2 {
		t.Fatalf("conflicts = %+v", conflict.Conflicts)
	}
}

func TestDashboardImportWildcardTenant(t *testing.T) {
	svc := newDashboardTestService()
	doc := strings.ReplaceAll(tierADashboardJSON, "tier-a", "wildcard")
	doc = strings.ReplaceAll(doc, `"tenant":"default"`, `"tenant":"*"`)
	rec := importDashboard(t, svc, "", doc)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	svc.handleDashboardsRouter(rec, httptest.NewRequest(http.MethodGet, "/v1/dashboards/default/wildcard", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("get status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestDashboardImportForbiddenPartition(t *testing.T) {
	svc := newDashboardRBACService(t)
	doc := dashboardDocJSON("restricted", "Restricted", []string{"monofs"})
	viewer := authz.ContextWithIdentity(context.Background(), authz.Identity{
		Subject: "viewer@example.com", Email: "viewer@example.com",
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/dashboards/import?tenant=default", bytes.NewBufferString(doc)).WithContext(viewer)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	svc.handleDashboardsRouter(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestDashboardExportFiltersVisibleDocuments(t *testing.T) {
	svc := newDashboardRBACService(t)
	allowed := dashboardDocJSON("allowed", "Allowed", []string{"agent"})
	denied := dashboardDocJSON("denied", "Denied", []string{"monofs"})

	admin := authz.ContextWithIdentity(context.Background(), authz.Identity{
		Subject: "admin@example.com", Email: "admin@example.com",
	})
	for _, doc := range []string{allowed, denied} {
		req := httptest.NewRequest(http.MethodPost, "/v1/dashboards/import?tenant=default", bytes.NewBufferString(doc)).WithContext(admin)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		svc.handleDashboardsRouter(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("import status = %d, body = %s", rec.Code, rec.Body.String())
		}
	}

	viewer := authz.ContextWithIdentity(context.Background(), authz.Identity{
		Subject: "viewer@example.com", Email: "viewer@example.com",
	})
	req := httptest.NewRequest(http.MethodGet, "/v1/dashboards/export?tenant=default", nil).WithContext(viewer)
	rec := httptest.NewRecorder()
	svc.handleDashboardsRouter(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("export status = %d", rec.Code)
	}
	var bundle struct {
		Dashboards []map[string]any `json:"dashboards"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &bundle); err != nil {
		t.Fatal(err)
	}
	foundAllowed := false
	for _, doc := range bundle.Dashboards {
		if doc["id"] == "allowed" {
			foundAllowed = true
		}
		if doc["id"] == "denied" {
			t.Fatalf("viewer exported forbidden dashboard: %+v", doc)
		}
	}
	if !foundAllowed {
		t.Fatalf("allowed dashboard missing from export: %+v", bundle.Dashboards)
	}
}
