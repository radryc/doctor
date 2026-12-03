package alerting

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func tierAPost(t *testing.T, api *API, path string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	return rec
}

func TestGenericIntakeEnvelopeAndSingle(t *testing.T) {
	api, store := testAPI(t)
	now := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	api.Service.Now = func() time.Time { return now }
	api.Now = func() time.Time { return now }
	t.Cleanup(func() { api.Service.Now = nil })

	starts := now.Add(-time.Hour)
	payload := map[string]any{
		"alerts": []map[string]any{
			{
				"status": "firing", "labels": map[string]string{"alertname": "A", "partition": "payments"},
				"annotations": map[string]string{"summary": "sum"}, "startsAt": starts,
				"fingerprint": "fp-a", "delivery": DeliverySentinel,
			},
			{
				"status": "resolved", "tenant": "acme", "partition": "search",
				"labels":  map[string]string{"alertname": "B"},
				"endsAt":  now,
			},
			{
				"status": "pending", "labels": map[string]string{"guardian_partition": "edge"},
				"severity": "critical",
			},
			{
				"status": "no_data", "partition": "analytics",
				"labels": map[string]string{"alertname": "D"},
			},
			{
				"status": "error", "partition": "analytics",
				"labels": map[string]string{"alertname": "E"},
			},
			// Dropped: no tenant and no partition information.
			{"status": "firing", "labels": map[string]string{"alertname": "orphan"}},
		},
	}
	body, _ := json.Marshal(payload)
	rec := tierAPost(t, api, "/v1/alerts/intake/generic?tenant=default", body)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Status   string `json:"status"`
		Accepted int    `json:"accepted"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Accepted != 5 {
		t.Fatalf("accepted = %d body=%s", out.Accepted, rec.Body.String())
	}

	alerts, err := store.ListAlerts(t.Context(), "default", "payments")
	if err != nil || len(alerts) != 1 {
		t.Fatalf("payments alerts = %+v err=%v", alerts, err)
	}
	if alerts[0].Status != StatusFiring || alerts[0].Severity != "warning" {
		t.Fatalf("alert = %+v", alerts[0])
	}
	if alerts[0].Annotations["summary"] != "sum" || alerts[0].Delivery != DeliverySentinel {
		t.Fatalf("alert metadata = %+v", alerts[0])
	}

	edge, err := store.ListAlerts(t.Context(), "default", "edge")
	if err != nil || len(edge) != 1 {
		t.Fatalf("edge alerts = %+v err=%v", edge, err)
	}
	if edge[0].Severity != "critical" {
		t.Fatalf("severity = %q", edge[0].Severity)
	}

	for _, partition := range []string{"analytics"} {
		list, err := store.ListAlerts(t.Context(), "default", partition)
		if err != nil || len(list) != 2 {
			t.Fatalf("%s alerts = %+v err=%v", partition, list, err)
		}
	}

	resolved, err := store.ListAlerts(t.Context(), "acme", "search")
	if err != nil || len(resolved) != 1 {
		t.Fatalf("resolved alerts = %+v err=%v", resolved, err)
	}
	if resolved[0].Status != StatusResolved || resolved[0].EndsAt == nil {
		t.Fatalf("resolved alert = %+v", resolved[0])
	}

	// Single-alert payloads are accepted too.
	single := []byte(`{"status":"firing","partition":"single","labels":{"alertname":"S"}}`)
	rec = tierAPost(t, api, "/v1/alerts/intake/single?tenant=default", single)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("single status = %d body=%s", rec.Code, rec.Body.String())
	}

	// Resolved single alert gets a synthesized EndsAt.
	resolvedSingle := []byte(`{"status":"resolved","partition":"single2","labels":{"alertname":"R"}}`)
	rec = tierAPost(t, api, "/v1/alerts/intake/single?tenant=default", resolvedSingle)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("resolved status = %d body=%s", rec.Code, rec.Body.String())
	}
	list, err := store.ListAlerts(t.Context(), "default", "single2")
	if err != nil || len(list) != 1 || list[0].EndsAt == nil {
		t.Fatalf("synthesized endsAt = %+v err=%v", list, err)
	}
}

func TestGenericIntakeErrors(t *testing.T) {
	api, _ := testAPI(t)

	cases := []struct {
		name string
		path string
		body string
		code int
	}{
		{"empty", "/v1/alerts/intake/generic?tenant=default", `{}`, http.StatusBadRequest},
		{"invalid", "/v1/alerts/intake/generic?tenant=default", `{`, http.StatusBadRequest},
		{"rejected status", "/v1/alerts/intake/generic?tenant=default", `{"status":"bogus"}`, http.StatusAccepted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := tierAPost(t, api, tc.path, []byte(tc.body))
			if rec.Code != tc.code {
				t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
			}
		})
	}

	// Tenant falls back to the service default.
	api.Service.DefaultTenant = "service-default"
	rec := tierAPost(t, api, "/v1/alerts/intake/generic", []byte(`{"status":"firing","partition":"p","labels":{}}`))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("default tenant status = %d body=%s", rec.Code, rec.Body.String())
	}

	// Method is enforced.
	req := httptest.NewRequest(http.MethodGet, "/v1/alerts/intake/generic", nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d", rec.Code)
	}
}

func TestGenericPreview(t *testing.T) {
	api, _ := testAPI(t)
	api.Service.DefaultTenant = "default"
	body := []byte(`{"alerts":[
		{"status":"firing","partition":"payments","labels":{"alertname":"A"}},
		{"status":"firing","labels":{"alertname":"orphan"}},
		{"status":"resolved","partition":"search","labels":{"alertname":"B"},"endsAt":"2026-01-01T00:00:00Z"}
	]}`)
	rec := tierAPost(t, api, "/v1/alerts/intake/preview/generic", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview status = %d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Alerts []Alert `json:"alerts"`
		Count  int     `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Count != 2 || len(out.Alerts) != 2 {
		t.Fatalf("preview = %+v", out)
	}

	// Invalid body.
	rec = tierAPost(t, api, "/v1/alerts/intake/preview/generic", []byte(`{`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad preview status = %d", rec.Code)
	}

	// Method is enforced.
	req := httptest.NewRequest(http.MethodGet, "/v1/alerts/intake/preview/generic", nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET preview status = %d", rec.Code)
	}
}

func TestGenericAlertSourceAndFingerprint(t *testing.T) {
	api, _ := testAPI(t)
	alert, ok := api.genericAlert("aws", "tenant-a", "", GenericAlert{
		Partition: "payments",
		Labels:    map[string]string{"alertname": "CPU"},
		Delivery:  DeliveryNative,
	})
	if !ok {
		t.Fatal("expected alert")
	}
	if alert.Source != "aws" || alert.Tenant != "tenant-a" || alert.Delivery != DeliveryNative {
		t.Fatalf("alert = %+v", alert)
	}
	if alert.Fingerprint == "" || alert.ID != alert.Fingerprint {
		t.Fatalf("fingerprint = %+v", alert)
	}
	if _, ok := api.genericAlert("aws", "", "", GenericAlert{}); ok {
		t.Fatal("missing tenant/partition should be rejected")
	}
}

func TestGenericDecodeGeneratesDefaultName(t *testing.T) {
	api, _ := testAPI(t)
	alert, ok := api.genericAlert("gcp", "t", "p", GenericAlert{Fingerprint: "fp"})
	if !ok {
		t.Fatal("expected alert")
	}
	if alert.Labels["alertname"] != "fp" {
		t.Fatalf("alertname = %q", alert.Labels["alertname"])
	}
	if alert.Annotations["summary"] != "fp" {
		t.Fatalf("summary = %q", alert.Annotations["summary"])
	}
	alert, ok = api.genericAlert("gcp", "t", "p", GenericAlert{})
	if !ok || alert.Labels["alertname"] != "Alert" {
		t.Fatalf("default alertname = %+v", alert)
	}
}
