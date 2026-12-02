package alerting

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestRuleAPILifecycle(t *testing.T) {
	api, _ := testAPI(t)
	api.Service.Querier = &fakeQuerier{data: ruleVector("1")}

	spec := testSpec(SignalErrors)
	spec.Summary = "checkout failing"
	rule := AlertRule{Alert: "CheckoutErrors", Mode: ModeGuided, Spec: spec}
	file := RuleFile{Version: 1, Groups: []RuleGroup{{
		Name: "checkout", Tenant: "default", Partition: "payments", Interval: Duration(time.Minute),
		Rules: []AlertRule{rule},
	}}}
	body, _ := json.Marshal(file)
	req := httptest.NewRequest(http.MethodPut, "/v1/alerts/rules/default/payments/checkout?tenant=default&partition=payments", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body.String())
	}

	// List groups.
	req = httptest.NewRequest(http.MethodGet, "/v1/alerts/rules?tenant=default&partition=payments", nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("LIST = %d %s", rec.Code, rec.Body.String())
	}

	// YAML and JSON detail.
	req = httptest.NewRequest(http.MethodGet, "/v1/alerts/rules/default/payments/checkout?tenant=default&partition=payments", nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/yaml" {
		t.Fatalf("YAML = %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	req = httptest.NewRequest(http.MethodGet, "/v1/alerts/rules/default/payments/checkout?tenant=default&partition=payments", nil)
	req.Header.Set("Accept", "application/json")
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("JSON = %d", rec.Code)
	}

	// Preview and test.
	previewBody, _ := json.Marshal(map[string]any{"spec": spec})
	req = httptest.NewRequest(http.MethodPost, "/v1/alerts/rules/preview?tenant=default&partition=payments", bytes.NewReader(previewBody))
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PREVIEW = %d %s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodPost, "/v1/alerts/rules/test?tenant=default&partition=payments&group=checkout", nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("TEST = %d %s", rec.Code, rec.Body.String())
	}

	// Bad requests.
	req = httptest.NewRequest(http.MethodPost, "/v1/alerts/rules/preview?tenant=default&partition=payments", bytes.NewReader([]byte(`{}`)))
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty preview = %d", rec.Code)
	}

	// Delete.
	req = httptest.NewRequest(http.MethodDelete, "/v1/alerts/rules/default/payments/checkout?tenant=default&partition=payments", nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE = %d %s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodGet, "/v1/alerts/rules/default/payments/checkout?tenant=default&partition=payments", nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET after DELETE = %d", rec.Code)
	}
}

func TestAlertDetailAndAckAPI(t *testing.T) {
	api, _ := testAPI(t)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	api.Service.Now = func() time.Time { return now }

	alert, err := api.Service.IngestGuardian(context.Background(), "default", GuardianAlert{
		Event: "partition.failing", Partition: "payments", Status: "firing",
		Severity: "critical", Summary: "2 failing intents", FiredAt: now,
	}, "")
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}

	base := "/v1/alerts/" + alert.Fingerprint
	query := "?tenant=default&partition=payments"
	req := httptest.NewRequest(http.MethodGet, base+query, nil)
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET detail = %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, base+"/ack"+query, nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("ACK = %d %s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodDelete, base+"/ack"+query, nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("UNACK = %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/alerts/missing?tenant=default&partition=payments", nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing detail = %d", rec.Code)
	}
}

func TestSilenceAPILifecycle(t *testing.T) {
	api, _ := testAPI(t)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	api.Service.Now = func() time.Time { return now }
	api.Now = func() time.Time { return now }

	body := map[string]any{
		"matchers": []map[string]string{{"name": "alertname", "operator": "=", "value": "partition.failing"}},
		"startsAt": now.Add(-time.Hour),
		"endsAt":   now.Add(time.Hour),
		"scope":    "rule",
	}
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/v1/alerts/silences?tenant=default&partition=payments", bytes.NewReader(raw))
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST silence = %d %s", rec.Code, rec.Body.String())
	}
	var created Silence
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.ID == "" {
		t.Fatal("created silence has no id")
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/alerts/silences?tenant=default&partition=payments", nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET silences = %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodDelete, "/v1/alerts/silences/default/payments/"+created.ID, nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE silence = %d %s", rec.Code, rec.Body.String())
	}

	// Bad payload and bad path.
	req = httptest.NewRequest(http.MethodPost, "/v1/alerts/silences?tenant=default&partition=payments", bytes.NewReader([]byte(`{`)))
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad silence = %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodDelete, "/v1/alerts/silences/bad", nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad path = %d", rec.Code)
	}
}
