package query

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/alerting"
	"github.com/radryc/doctor/internal/rum"
)

func rumTestService(limit int) *Service {
	return &Service{
		defaultTenant: "default",
		rumStore:      rum.NewStore(alerting.NewMemoryStore(), "tok", ""),
		rumPolicy:     rum.Policy{AllowedOrigins: []string{"https://app.example.com"}},
		rumLimiter:    rum.NewLimiter(limit, time.Minute),
	}
}

func TestRUMIngestAndSummary(t *testing.T) {
	svc := rumTestService(10)
	body, _ := json.Marshal(map[string]any{
		"tenant": "default",
		"events": []map[string]any{
			{"type": "page", "url": "https://app.example.com/a?token=x", "sessionId": "s1"},
			{"type": "vital", "name": "LCP", "value": 1000, "sessionId": "s1"},
			{"type": "error", "message": "boom", "sessionId": "s1"},
		},
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/rum/ingest", bytes.NewReader(body))
	req.Header.Set("Origin", "https://app.example.com")
	rec := httptest.NewRecorder()
	svc.handleRUMIngest(rec, req)
	if rec.Code != http.StatusAccepted || rec.Header().Get("Access-Control-Allow-Origin") != "https://app.example.com" {
		t.Fatalf("ingest = %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	svc.handleRUMSummary(rec, httptest.NewRequest(http.MethodGet, "/v1/rum/summary", nil))
	var out struct {
		Summary rum.Summary `json:"summary"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Summary.PageViews != 1 || out.Summary.ErrorCount != 1 || out.Summary.Vitals["LCP"].P75 != 1000 {
		t.Fatalf("summary = %+v", out.Summary)
	}

	// Disallowed origin.
	req = httptest.NewRequest(http.MethodPost, "/v1/rum/ingest", bytes.NewReader(body))
	req.Header.Set("Origin", "https://evil.example.com")
	rec = httptest.NewRecorder()
	svc.handleRUMIngest(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("evil origin = %d", rec.Code)
	}
}

func TestRUMRateLimitAndSDK(t *testing.T) {
	svc := rumTestService(1)
	body := []byte(`{"events":[{"type":"page","url":"/a"}]}`)
	for i, want := range []int{http.StatusAccepted, http.StatusTooManyRequests} {
		req := httptest.NewRequest(http.MethodPost, "/v1/rum/ingest", bytes.NewReader(body))
		req.Header.Set("Origin", "https://app.example.com")
		rec := httptest.NewRecorder()
		svc.handleRUMIngest(rec, req)
		if rec.Code != want {
			t.Fatalf("attempt %d = %d, want %d", i, rec.Code, want)
		}
	}
	rec := httptest.NewRecorder()
	svc.handleRUMSDK(rec, httptest.NewRequest(http.MethodGet, "/rum.js", nil))
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("sendBeacon")) {
		t.Fatalf("sdk = %d", rec.Code)
	}
	if rec := httptest.NewRecorder(); func() int {
		(&Service{}).handleRUMIngest(rec, httptest.NewRequest(http.MethodPost, "/v1/rum/ingest", bytes.NewReader(body)))
		return rec.Code
	}() != http.StatusServiceUnavailable {
		t.Fatal("missing store should return 503")
	}
}
