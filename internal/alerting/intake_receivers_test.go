package alerting

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestGuardianIntakeAPI(t *testing.T) {
	api, _ := testAPI(t)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	api.Service.Now = func() time.Time { return now }

	payload := GuardianAlert{
		Event: "partition.failing", Partition: "payments", Status: "firing",
		Severity: "critical", Summary: "2 failing intents", FiredAt: now,
	}
	body, _ := json.Marshal(payload)

	req := httptest.NewRequest(http.MethodPost, "/v1/alerts/intake/guardian", bytes.NewReader(body))
	req.Header.Set("X-Doctor-Tenant", "acme")
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST = %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/alerts/intake/guardian", bytes.NewReader([]byte(`{`)))
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid JSON = %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/alerts/intake/guardian", nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d", rec.Code)
	}
}

func TestReceiversAPI(t *testing.T) {
	api, store := testAPI(t)
	if err := store.PutReceiverConfig(t.Context(), ReceiverConfig{Receivers: []Receiver{{Name: "ops", Type: "webhook", URL: "http://example"}}}); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/alerts/receivers", nil)
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d %s", rec.Code, rec.Body.String())
	}

	cfg := ReceiverConfig{Receivers: []Receiver{{Name: "ops", Type: "webhook", URL: "http://example"}, {Name: "pd", Type: "pagerduty"}}}
	body, _ := json.Marshal(cfg)
	req = httptest.NewRequest(http.MethodPut, "/v1/alerts/receivers", bytes.NewReader(body))
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body.String())
	}

	// Bad payload and unsupported method.
	req = httptest.NewRequest(http.MethodPut, "/v1/alerts/receivers", bytes.NewReader([]byte(`{`)))
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad PUT = %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodDelete, "/v1/alerts/receivers", nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE = %d", rec.Code)
	}

	// Partition-scoped view.
	req = httptest.NewRequest(http.MethodGet, "/v1/alerts/receivers?tenant=default&partition=payments", nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("partition GET = %d %s", rec.Code, rec.Body.String())
	}
}
