package display

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	shared "github.com/radryc/monofs/pkg/display"
)

func clearDisplayEnv(t *testing.T) {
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
}

func writeBundle(t *testing.T) (path string, bundle shared.Bundle) {
	t.Helper()
	bundle = shared.Bundle{
		Version: "v1",
		Profiles: []shared.CompiledProfile{{
			ID: "team-view",
			Keys: map[string]string{
				"partition": "team",
			},
		}},
		Defaults: map[string]string{"user:alice": "team-view"},
		Assignments: []shared.Assignment{{
			Partition: "p1",
			Keys:      map[string]string{"partition": "team"},
		}},
	}
	data, err := json.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(t.TempDir(), "bundle.json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path, bundle
}

func TestNewFromEnvDisabled(t *testing.T) {
	clearDisplayEnv(t)
	if svc := NewFromEnv(); svc != nil {
		t.Fatalf("NewFromEnv = %+v, want nil", svc)
	}
}

func TestNewFromEnvConfiguration(t *testing.T) {
	clearDisplayEnv(t)
	t.Setenv("DOCTOR_DISPLAY_BUNDLE_FILE", " /tmp/bundle.json ")
	t.Setenv("DOCTOR_ACCESS_POLICY_TOKEN", "fallback-token")
	t.Setenv("DOCTOR_DISPLAY_REFRESH_INTERVAL", "5m")

	svc := NewFromEnv()
	if svc == nil {
		t.Fatal("NewFromEnv returned nil")
	}
	if svc.file != "/tmp/bundle.json" {
		t.Fatalf("file = %q", svc.file)
	}
	if svc.token != "fallback-token" {
		t.Fatalf("token = %q", svc.token)
	}
	if svc.interval != 5*time.Minute {
		t.Fatalf("interval = %v", svc.interval)
	}

	clearDisplayEnv(t)
	t.Setenv("DOCTOR_DISPLAY_BUNDLE_URL", "http://example")
	t.Setenv("DOCTOR_DISPLAY_BUNDLE_TOKEN", "explicit-token")
	t.Setenv("DOCTOR_DISPLAY_REFRESH_INTERVAL", "not-a-duration")
	svc = NewFromEnv()
	if svc.token != "explicit-token" {
		t.Fatalf("explicit token = %q", svc.token)
	}
	if svc.interval != 30*time.Second {
		t.Fatalf("invalid interval fell back to %v, want 30s", svc.interval)
	}
}

func TestNilServiceMethods(t *testing.T) {
	t.Parallel()

	var svc *Service
	profile, version, err := svc.Resolve(context.Background(), []string{"user:a"}, "team-view")
	if profile != nil || version != "" || err != nil {
		t.Fatalf("nil Resolve = (%v, %q, %v)", profile, version, err)
	}
	values := map[string][]string{"a": {"b"}}
	if got := svc.TranslateQuery(context.Background(), values); len(got) != 1 {
		t.Fatalf("nil TranslateQuery = %v", got)
	}
	if profiles, version, err := svc.Profiles(context.Background()); profiles != nil || version != "" || err != nil {
		t.Fatalf("nil Profiles = (%v, %q, %v)", profiles, version, err)
	}
	if got := svc.Version(context.Background()); got != "" {
		t.Fatalf("nil Version = %q", got)
	}
}

func TestFileBundle(t *testing.T) {
	clearDisplayEnv(t)
	path, _ := writeBundle(t)
	t.Setenv("DOCTOR_DISPLAY_BUNDLE_FILE", path)
	svc := NewFromEnv()
	ctx := context.Background()

	profile, version, err := svc.Resolve(ctx, []string{"user:alice"}, "")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if version != "v1" || profile == nil || profile.ID != "team-view" {
		t.Fatalf("Resolve = (%+v, %q, %v)", profile, version, err)
	}

	if _, _, err := svc.Resolve(ctx, []string{"user:alice"}, "missing"); err == nil {
		t.Fatal("Resolve accepted an unknown profile")
	}

	profiles, version, err := svc.Profiles(ctx)
	if err != nil || len(profiles) != 1 || version != "v1" {
		t.Fatalf("Profiles = (%v, %q, %v)", profiles, version, err)
	}

	if got := svc.Version(ctx); got != "v1" {
		t.Fatalf("Version = %q", got)
	}

	values := map[string][]string{"team": {"p1"}}
	translated := svc.TranslateQuery(ctx, values)
	if got := translated["partition"]; len(got) != 1 || got[0] != "p1" {
		t.Fatalf("TranslateQuery = %v", translated)
	}

	other := map[string][]string{"team": {"p2"}}
	if _, ok := svc.TranslateQuery(ctx, other)["partition"]; ok {
		t.Fatal("TranslateQuery translated an unrelated partition")
	}
}

func TestFileBundleErrors(t *testing.T) {
	clearDisplayEnv(t)
	t.Setenv("DOCTOR_DISPLAY_BUNDLE_FILE", filepath.Join(t.TempDir(), "missing.json"))
	svc := NewFromEnv()
	if _, _, err := svc.Resolve(context.Background(), nil, "x"); err == nil {
		t.Fatal("Resolve accepted a missing bundle file")
	}

	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCTOR_DISPLAY_BUNDLE_FILE", bad)
	svc = NewFromEnv()
	if _, _, err := svc.Resolve(context.Background(), nil, "x"); err == nil {
		t.Fatal("Resolve accepted malformed bundle JSON")
	}
}

func TestHTTPBundleAndCaching(t *testing.T) {
	clearDisplayEnv(t)
	_, bundle := writeBundle(t)
	data, _ := json.Marshal(bundle)

	var requests atomic.Int32
	var sawAuth atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") == "Bearer secret" {
			sawAuth.Store(true)
		}
		w.Header().Set(shared.VersionHeader, "server-v1")
		_, _ = w.Write(data)
	}))
	defer server.Close()

	t.Setenv("DOCTOR_DISPLAY_BUNDLE_URL", server.URL)
	t.Setenv("DOCTOR_DISPLAY_BUNDLE_TOKEN", "secret")
	svc := NewFromEnv()
	ctx := context.Background()

	profile, version, err := svc.Resolve(ctx, []string{"user:alice"}, "team-view")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if profile == nil || version != "server-v1" {
		t.Fatalf("Resolve = (%+v, %q)", profile, version)
	}
	if !sawAuth.Load() {
		t.Fatal("bundle request did not send the bearer token")
	}

	// Within the refresh interval, the cached bundle is used.
	svc.interval = time.Hour
	if _, _, err := svc.Resolve(ctx, []string{"user:alice"}, "team-view"); err != nil {
		t.Fatalf("cached Resolve: %v", err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("requests = %d, want 1 (cached)", got)
	}
}

func TestHTTPBundleErrors(t *testing.T) {
	clearDisplayEnv(t)

	tests := []struct {
		name    string
		handler http.HandlerFunc
	}{
		{
			name: "status",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
			},
		},
		{
			name: "invalid json",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(shared.VersionHeader, "v1")
				_, _ = w.Write([]byte("{not json"))
			},
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(tt.handler)
			defer server.Close()
			t.Setenv("DOCTOR_DISPLAY_BUNDLE_URL", server.URL)
			svc := NewFromEnv()
			if _, _, err := svc.Resolve(context.Background(), nil, "x"); err == nil {
				t.Fatal("Resolve accepted a failing bundle endpoint")
			}
		})
	}
}

func TestHTTPErrorFallsBackToCachedBundle(t *testing.T) {
	clearDisplayEnv(t)
	_, bundle := writeBundle(t)
	data, _ := json.Marshal(bundle)

	var fail atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set(shared.VersionHeader, "v1")
		_, _ = w.Write(data)
	}))
	defer server.Close()

	t.Setenv("DOCTOR_DISPLAY_BUNDLE_URL", server.URL)
	svc := NewFromEnv()
	ctx := context.Background()
	if _, _, err := svc.Resolve(ctx, nil, "team-view"); err != nil {
		t.Fatalf("first Resolve: %v", err)
	}

	svc.interval = 0
	fail.Store(true)
	profile, version, err := svc.Resolve(ctx, nil, "team-view")
	if err != nil {
		t.Fatalf("Resolve did not fall back to cache: %v", err)
	}
	if profile == nil || version != "v1" {
		t.Fatalf("cached Resolve = (%+v, %q)", profile, version)
	}
}

func TestRequestError(t *testing.T) {
	clearDisplayEnv(t)
	t.Setenv("DOCTOR_DISPLAY_BUNDLE_URL", "http://127.0.0.1:1")
	svc := NewFromEnv()
	svc.client.Timeout = time.Millisecond
	if _, _, err := svc.Resolve(context.Background(), nil, "x"); err == nil {
		t.Fatal("Resolve accepted an unreachable endpoint")
	}
}
