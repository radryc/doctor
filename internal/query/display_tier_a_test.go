package query

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	doctorDisplay "github.com/radryc/doctor/internal/display"
	"github.com/radryc/monofs/pkg/authz"
	shared "github.com/radryc/monofs/pkg/display"
)

func newDisplayService(t *testing.T) *doctorDisplay.Service {
	t.Helper()
	for _, key := range []string{
		"DOCTOR_DISPLAY_BUNDLE_URL",
		"DOCTOR_DISPLAY_BUNDLE_FILE",
		"DOCTOR_DISPLAY_BUNDLE_TOKEN",
		"DOCTOR_ACCESS_POLICY_TOKEN",
		"DOCTOR_DISPLAY_REFRESH_INTERVAL",
	} {
		t.Setenv(key, "")
	}
	bundle := shared.Bundle{
		Version: "v-test",
		Profiles: []shared.CompiledProfile{{
			ID: "team-view",
			Keys: map[string]string{
				"partition": "team_partition",
			},
		}},
		Defaults: map[string]string{"user:alice@example.com": "team-view"},
		Assignments: []shared.Assignment{{
			Partition: "p1",
			Keys:      map[string]string{"partition": "team_partition"},
		}},
	}
	data, err := json.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "bundle.json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCTOR_DISPLAY_BUNDLE_FILE", path)
	svc := doctorDisplay.NewFromEnv()
	if svc == nil {
		t.Fatal("expected display service")
	}
	return svc
}

func TestHandleDisplayProfiles(t *testing.T) {
	svc := &Service{displayProfiles: newDisplayService(t)}

	req := httptest.NewRequest(http.MethodGet, "/v1/display-profiles", nil)
	rec := httptest.NewRecorder()
	svc.handleDisplayProfiles(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get(shared.VersionHeader); got != "v-test" {
		t.Fatalf("version header = %q", got)
	}
	var payload struct {
		Profiles []shared.CompiledProfile `json:"profiles"`
		Version  string                   `json:"version"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Version != "v-test" || len(payload.Profiles) != 1 || payload.Profiles[0].ID != "team-view" {
		t.Fatalf("payload = %+v", payload)
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/display-profiles", nil)
	rec = httptest.NewRecorder()
	svc.handleDisplayProfiles(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestHandleDisplayProfilesUnavailable(t *testing.T) {
	t.Setenv("DOCTOR_DISPLAY_BUNDLE_FILE", filepath.Join(t.TempDir(), "missing.json"))
	svc := &Service{displayProfiles: doctorDisplay.NewFromEnv()}
	req := httptest.NewRequest(http.MethodGet, "/v1/display-profiles", nil)
	rec := httptest.NewRecorder()
	svc.handleDisplayProfiles(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestHandleDisplayEffective(t *testing.T) {
	svc := &Service{displayProfiles: newDisplayService(t)}
	ctx := authz.ContextWithIdentity(httptest.NewRequest(http.MethodGet, "/", nil).Context(), authz.Identity{Email: "alice@example.com"})
	req := httptest.NewRequest(http.MethodGet, "/v1/display-profiles/effective", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	svc.handleDisplayEffective(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var payload map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["profile"] != "team-view" {
		t.Fatalf("profile = %q", payload["profile"])
	}
	if rec.Header().Get(shared.VersionHeader) != "v-test" {
		t.Fatalf("version header = %q", rec.Header().Get(shared.VersionHeader))
	}

	// No identity => no subjects => no profile.
	req = httptest.NewRequest(http.MethodGet, "/v1/display-profiles/effective", nil)
	rec = httptest.NewRecorder()
	svc.handleDisplayEffective(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["profile"] != "" {
		t.Fatalf("profile = %q, want empty", payload["profile"])
	}

	req = httptest.NewRequest(http.MethodPut, "/v1/display-profiles/effective", nil)
	rec = httptest.NewRecorder()
	svc.handleDisplayEffective(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestWithDisplayMapping(t *testing.T) {
	svc := &Service{displayProfiles: newDisplayService(t)}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("partition"); got != "p1" {
			t.Errorf("translated partition = %q", got)
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"partition":"p0","count":2}`))
	})
	handler := svc.withDisplayMapping(next)

	req := httptest.NewRequest(http.MethodGet, "/v1/logs/search?team_partition=p1", nil)
	req.Header.Set(shared.HeaderName, "team-view")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if got := rec.Header().Get(shared.HeaderName); got != "team-view" {
		t.Fatalf("profile header = %q", got)
	}
	if got := rec.Header().Get(shared.VersionHeader); got != "v-test" {
		t.Fatalf("version header = %q", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "private" {
		t.Fatalf("cache-control = %q", got)
	}
	if got := rec.Header().Get("Vary"); got != shared.HeaderName {
		t.Fatalf("vary = %q", got)
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["team_partition"] != "p0" {
		t.Fatalf("mapped body = %v", payload)
	}
	if _, ok := payload["partition"]; ok {
		t.Fatalf("canonical key still present: %v", payload)
	}
}

func TestWithDisplayMappingKeepCanonical(t *testing.T) {
	svc := &Service{displayProfiles: newDisplayService(t)}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"partition":"p0"}`))
	})
	req := httptest.NewRequest(http.MethodGet, "/v1/logs/search", nil)
	req.Header.Set(shared.HeaderName, "team-view")
	req.Header.Set(shared.KeepCanonicalHeader, "true")
	rec := httptest.NewRecorder()
	svc.withDisplayMapping(next).ServeHTTP(rec, req)
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["partition"] != "p0" || payload["team_partition"] != "p0" {
		t.Fatalf("payload = %v", payload)
	}
}

func TestWithDisplayMappingPassThrough(t *testing.T) {
	called := 0
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called++
		w.WriteHeader(http.StatusNoContent)
	})

	// Nil service returns next unchanged.
	var nilSvc *Service
	if got := nilSvc.withDisplayMapping(next); got == nil {
		t.Fatal("expected handler")
	}

	svc := &Service{displayProfiles: newDisplayService(t)}

	// Surface excluded from mapping.
	req := httptest.NewRequest(http.MethodGet, "/v1/audit/events", nil)
	req.Header.Set(shared.HeaderName, "team-view")
	rec := httptest.NewRecorder()
	svc.withDisplayMapping(next).ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d", rec.Code)
	}
	if rec.Header().Get(shared.HeaderName) != "" {
		t.Fatal("unexpected display header on audit surface")
	}

	// Unknown requested profile falls through to next.
	req = httptest.NewRequest(http.MethodGet, "/v1/logs/search", nil)
	req.Header.Set(shared.HeaderName, "does-not-exist")
	rec = httptest.NewRecorder()
	svc.withDisplayMapping(next).ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d", rec.Code)
	}

	// Non-JSON success response is passed through without mapping.
	htmlNext := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html/>"))
	})
	req = httptest.NewRequest(http.MethodGet, "/v1/logs/search", nil)
	req.Header.Set(shared.HeaderName, "team-view")
	rec = httptest.NewRecorder()
	svc.withDisplayMapping(htmlNext).ServeHTTP(rec, req)
	if got := rec.Body.String(); got != "<html/>" {
		t.Fatalf("body = %q", got)
	}
	if rec.Header().Get(shared.HeaderName) != "team-view" {
		t.Fatalf("profile header = %q", rec.Header().Get(shared.HeaderName))
	}

	// Error status responses are not mapped.
	errorNext := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"partition":"p0"}`))
	})
	req = httptest.NewRequest(http.MethodGet, "/api/v1/query", nil)
	req.Header.Set(shared.HeaderName, "team-view")
	rec = httptest.NewRecorder()
	svc.withDisplayMapping(errorNext).ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
	if got := rec.Body.String(); got != `{"partition":"p0"}` {
		t.Fatalf("body = %q", got)
	}

	if called == 0 {
		t.Fatal("next handler never called")
	}
}

func TestDisplayBuffer(t *testing.T) {
	buf := &displayBuffer{header: make(http.Header)}
	if buf.Header() == nil {
		t.Fatal("expected header map")
	}
	if _, err := buf.Write([]byte("first")); err != nil {
		t.Fatal(err)
	}
	buf.WriteHeader(http.StatusCreated)
	buf.WriteHeader(http.StatusTeapot)
	if buf.status != http.StatusOK {
		t.Fatalf("status = %d, want implicit OK", buf.status)
	}
	if buf.body.String() != "first" {
		t.Fatalf("body = %q", buf.body.String())
	}
	empty := &displayBuffer{header: make(http.Header)}
	empty.WriteHeader(http.StatusAccepted)
	if empty.status != http.StatusAccepted {
		t.Fatalf("status = %d", empty.status)
	}
}

func TestDisplaySurfaceHelpers(t *testing.T) {
	for _, path := range []string{"/v1/logs/search", "/loki/api/v1/query", "/api/v1/query", "/api/v2/traces/abc"} {
		if !displaySurface(path) {
			t.Fatalf("displaySurface(%q) = false", path)
		}
	}
	for _, path := range []string{"/v1/audit/events", "/v1/display-profiles", "/healthz", "/"} {
		if displaySurface(path) {
			t.Fatalf("displaySurface(%q) = true", path)
		}
	}

	cases := map[string]string{
		"/api/v1/query":       "metrics",
		"/loki/api/v1/query":  "logs",
		"/api/v2/traces/abc":  "traces",
		"/v1/sql/query":       "sql",
		"/v1/logs/search":     "",
		"/api/search":         "",
		"/v1/federation/plan": "",
	}
	for path, want := range cases {
		if got := displaySurfaceName(path); got != want {
			t.Fatalf("displaySurfaceName(%q) = %q, want %q", path, got, want)
		}
	}

	if subjects := displaySubjects(httptest.NewRequest(http.MethodGet, "/", nil)); subjects != nil {
		t.Fatalf("subjects = %v, want nil", subjects)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	ctx := authz.ContextWithIdentity(req.Context(), authz.Identity{
		Email:    "alice@example.com",
		Subject:  "sub-1",
		ClientID: "client-1",
		Groups:   []string{"platform", " ", "ops"},
	})
	subjects := displaySubjects(req.WithContext(ctx))
	want := []string{"user:alice@example.com", "platform", "team:platform", "ops", "team:ops"}
	if len(subjects) != len(want) {
		t.Fatalf("subjects = %v, want %v", subjects, want)
	}
	for i := range want {
		if subjects[i] != want[i] {
			t.Fatalf("subjects = %v, want %v", subjects, want)
		}
	}
}

func TestSetDisplayProfiles(t *testing.T) {
	svc := &Service{}
	display := newDisplayService(t)
	svc.SetDisplayProfiles(display)
	if svc.displayProfiles == nil {
		t.Fatal("expected display profiles installed")
	}
	var nilSvc *Service
	nilSvc.SetDisplayProfiles(display) // must not panic
}
