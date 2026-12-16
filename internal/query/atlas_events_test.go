package query

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestAtlasEventsIngestAndQuery(t *testing.T) {
	svc := &Service{}
	body := bytes.NewReader([]byte(`{"workloadKey":"acme/prod/checkout","epoch":3,"trigger":"stockout","state":"SPILLING_ACTIVE","summary":"spilled to gcp"}`))
	rec := httptest.NewRecorder()
	svc.handleAtlasEvents(rec, httptest.NewRequest(http.MethodPost, "/v1/atlas/events", body))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("post status = %d body=%s", rec.Code, rec.Body.String())
	}
	var postResp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &postResp); err != nil || postResp["ok"] != true {
		t.Fatalf("post response = %v err=%v", postResp, err)
	}
	// Second event for filtering.
	body2 := bytes.NewReader([]byte(`{"workloadKey":"acme/prod/payments","epoch":4,"trigger":"steady","timestamp":"2026-12-15T12:00:00Z"}`))
	rec2 := httptest.NewRecorder()
	svc.handleAtlasEvents(rec2, httptest.NewRequest(http.MethodPost, "/v1/atlas/events", body2))
	if rec2.Code != http.StatusAccepted {
		t.Fatalf("post2 = %d", rec2.Code)
	}
	rec3 := httptest.NewRecorder()
	svc.handleAtlasEvents(rec3, httptest.NewRequest(http.MethodGet, "/v1/atlas/events?workloadKey=checkout&trigger=stockout", nil))
	if rec3.Code != http.StatusOK {
		t.Fatalf("get = %d", rec3.Code)
	}
	var got struct {
		Events []map[string]any `json:"events"`
		Count  int              `json:"count"`
	}
	if err := json.Unmarshal(rec3.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Count != 1 || got.Events[0]["epoch"].(float64) != 3 || got.Events[0]["kind"] != "atlas.decision" {
		t.Fatalf("filtered events = %+v", got)
	}
	if got.Events[0]["timestamp"] == "" {
		t.Fatal("missing timestamp")
	}
	// Identical consecutive decision is deduplicated, even with a new epoch.
	dupBody := bytes.NewReader([]byte(`{"workloadKey":"acme/prod/checkout","epoch":5,"trigger":"stockout","state":"SPILLING_ACTIVE","summary":"spilled to gcp"}`))
	recDup := httptest.NewRecorder()
	svc.handleAtlasEvents(recDup, httptest.NewRequest(http.MethodPost, "/v1/atlas/events", dupBody))
	if recDup.Code != http.StatusAccepted {
		t.Fatalf("duplicate post = %d", recDup.Code)
	}
	var dupResp map[string]any
	if err := json.Unmarshal(recDup.Body.Bytes(), &dupResp); err != nil || dupResp["deduplicated"] != true {
		t.Fatalf("duplicate response = %v err=%v", dupResp, err)
	}
	recAfterDup := httptest.NewRecorder()
	svc.handleAtlasEvents(recAfterDup, httptest.NewRequest(http.MethodGet, "/v1/atlas/events?workloadKey=checkout&trigger=stockout", nil))
	var afterDup struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal(recAfterDup.Body.Bytes(), &afterDup); err != nil || afterDup.Count != 1 {
		t.Fatalf("duplicate event was stored: count=%d err=%v", afterDup.Count, err)
	}
	// Bad payload and method.
	rec4 := httptest.NewRecorder()
	svc.handleAtlasEvents(rec4, httptest.NewRequest(http.MethodPost, "/v1/atlas/events", bytes.NewReader([]byte("not-json"))))
	if rec4.Code != http.StatusBadRequest {
		t.Fatalf("bad payload = %d", rec4.Code)
	}
	rec5 := httptest.NewRecorder()
	svc.handleAtlasEvents(rec5, httptest.NewRequest(http.MethodDelete, "/v1/atlas/events", nil))
	if rec5.Code != http.StatusMethodNotAllowed {
		t.Fatalf("delete = %d", rec5.Code)
	}
	_ = time.Now
}
