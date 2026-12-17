package query

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAtlasUIProxyForwardsWithToken(t *testing.T) {
	var gotPath, gotAuth, gotBody, gotMethod string
	atlas := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotMethod = r.Method
		gotAuth = r.Header.Get("Authorization")
		if r.Body != nil {
			raw := make([]byte, 256)
			n, _ := r.Body.Read(raw)
			gotBody = string(raw[:n])
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer atlas.Close()
	t.Setenv("DOCTOR_ATLAS_URL", atlas.URL)
	t.Setenv("DOCTOR_ATLAS_TOKEN", "atlas-secret")
	svc := &Service{}
	rec := httptest.NewRecorder()
	svc.handleAtlasRouter(rec, httptest.NewRequest(http.MethodPost, "/v1/atlas/simulate?x=1", bytes.NewReader([]byte(`{"tenant":"acme"}`))))
	if rec.Code != http.StatusOK || gotPath != "/v1/simulate" || gotMethod != http.MethodPost || gotAuth != "Bearer atlas-secret" {
		t.Fatalf("proxy mismatch: code=%d path=%s method=%s auth=%s body=%s", rec.Code, gotPath, gotMethod, gotAuth, gotBody)
	}
	if gotBody != `{"tenant":"acme"}` {
		t.Fatalf("proxy body = %q", gotBody)
	}
	// Pools list maps to /v1/pools.
	rec = httptest.NewRecorder()
	svc.handleAtlasRouter(rec, httptest.NewRequest(http.MethodGet, "/v1/atlas/pools", nil))
	if rec.Code != http.StatusOK || gotPath != "/v1/pools" {
		t.Fatalf("pools proxy path=%s code=%d", gotPath, rec.Code)
	}
	// Events route stays local timeline.
	rec = httptest.NewRecorder()
	svc.handleAtlasRouter(rec, httptest.NewRequest(http.MethodGet, "/v1/atlas/events", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("events route = %d", rec.Code)
	}
	// Missing config returns 503.
	t.Setenv("DOCTOR_ATLAS_URL", "")
	rec = httptest.NewRecorder()
	svc.handleAtlasRouter(rec, httptest.NewRequest(http.MethodGet, "/v1/atlas/pools", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("missing config = %d", rec.Code)
	}
}
