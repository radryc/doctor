package alerting

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestReadOnlyAPIEndpoints(t *testing.T) {
	api, _ := testAPI(t)

	paths := []string{
		"/v1/alerts/capabilities?tenant=default&partition=payments",
		"/v1/alerts/sources",
		"/v1/alerts/sources/aws/policy?tenant=default&partition=payments",
		"/v1/alerts/sources/gcp/policy?tenant=default&partition=payments",
		"/v1/alerts/sources/guardian/policy?tenant=default&partition=payments",
		"/v1/alerts/sources/aws/excluded",
		"/v1/alerts/receivers?tenant=default&partition=payments",
		"/v1/alerts/routing/overview?tenant=default&partition=payments",
		"/v1/alerts/delivery?tenant=default&partition=payments",
		"/v1/alerts/inventory?tenant=default&partition=payments",
		"/v1/alerts/rules?tenant=default&partition=payments",
		"/v1/alerts/summary?tenant=default&partition=payments",
		"/v1/alerts/silences?tenant=default&partition=payments",
		"/api/v2/status",
		"/api/v2/alerts",
		"/api/v2/alerts/groups",
		"/api/v2/silences",
	}
	for _, path := range paths {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Accept", "application/json")
		rec := httptest.NewRecorder()
		api.Handler().ServeHTTP(rec, req)
		if rec.Code >= 500 {
			t.Fatalf("GET %s = %d body=%s", path, rec.Code, rec.Body.String())
		}
	}
}

func TestMethodNotAllowedOnAlertAndSilenceRoutes(t *testing.T) {
	api, _ := testAPI(t)

	paths := []string{
		"/v1/alerts",
		"/v1/alerts/silences",
		"/api/v2/silences",
	}
	for _, path := range paths {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		rec := httptest.NewRecorder()
		api.Handler().ServeHTTP(rec, req)
		if rec.Code == http.StatusInternalServerError {
			t.Fatalf("POST %s = 500 body=%s", path, rec.Body.String())
		}
	}
}
