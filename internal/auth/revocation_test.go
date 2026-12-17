package auth

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/radryc/monofs/pkg/authz"
)

func fakeJWTWithExp(exp time.Time) string {
	payload := []byte(`{"sub":"alice","exp":` + itoa64(exp.Unix()) + `}`)
	return "eyJhbGciOiJSUzI1NiJ9." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	var buf [32]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func TestLogoutRevokesSessionCookieAndBearerUntilExpiry(t *testing.T) {
	verifier := authz.NewStaticTokenVerifier()
	token := fakeJWTWithExp(time.Now().UTC().Add(time.Hour))
	verifier.Add(token, authz.Identity{Subject: "alice", Email: "alice@example.com"})

	store, err := NewRevocationStore(filepath.Join(t.TempDir(), "revoked.json"))
	if err != nil {
		t.Fatal(err)
	}
	wrapped := NewRevokingVerifier(verifier, store)
	if id, err := wrapped.Verify(context.Background(), token); err != nil || id.Subject != "alice" {
		t.Fatalf("before logout: id=%+v err=%v", id, err)
	}

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})
	handler := LogoutRevocationMiddleware(store, "doctor_session", "/auth/logout")(next)
	req := httptest.NewRequest(http.MethodGet, "/auth/logout", nil)
	req.AddCookie(&http.Cookie{Name: "doctor_session", Value: token})
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusTeapot {
		t.Fatalf("logout middleware status = %d", rec.Code)
	}
	if _, err := wrapped.Verify(context.Background(), token); !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("after logout Verify error = %v, want ErrTokenRevoked", err)
	}

	// Persisted revocation survives a new store instance.
	store2, err := NewRevocationStore(store.path)
	if err != nil {
		t.Fatal(err)
	}
	if !store2.IsRevoked(token) {
		t.Fatal("revocation was not persisted")
	}
}

func TestLogoutRevokesBearerTokenAndAuthMiddlewareRejects(t *testing.T) {
	verifier := authz.NewStaticTokenVerifier()
	token := fakeJWTWithExp(time.Now().UTC().Add(time.Hour))
	verifier.Add(token, authz.Identity{Subject: "bob", Email: "bob@example.com"})
	store, err := NewRevocationStore("")
	if err != nil {
		t.Fatal(err)
	}
	wrapped := NewRevokingVerifier(verifier, store)

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	logout := LogoutRevocationMiddleware(store, "doctor_session", "/auth/logout")(next)
	req := httptest.NewRequest(http.MethodGet, "/auth/logout", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	logout.ServeHTTP(rec, req)
	if !store.IsRevoked(token) {
		t.Fatal("bearer token was not revoked on logout")
	}

	middleware := NewMiddleware(wrapped, true, nil, nil).Wrap(next)
	req = httptest.NewRequest(http.MethodGet, "/v1/ui/user", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	middleware.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked bearer status = %d, want 401", rec.Code)
	}
}

func TestRevocationPrunesAfterTokenExpiry(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	store, err := NewRevocationStore("")
	if err != nil {
		t.Fatal(err)
	}
	store.now = func() time.Time { return now }
	token := fakeJWTWithExp(now.Add(time.Minute))
	store.RevokeToken(token)
	if !store.IsRevoked(token) {
		t.Fatal("token should be revoked before exp")
	}
	store.now = func() time.Time { return now.Add(2 * time.Minute) }
	if store.IsRevoked(token) {
		t.Fatal("expired token should be pruned from denylist")
	}
}

func TestLogoutPathFromRedirect(t *testing.T) {
	cases := map[string]string{
		"http://doctor.example.com/auth/callback":   "/auth/logout",
		"https://doctor.example.com/doctor/auth/cb": "/doctor/auth/logout",
		"": "/auth/logout",
		"http://doctor.example.com/custom/auth/callback": "/custom/auth/logout",
	}
	for raw, want := range cases {
		if got := LogoutPathFromRedirect(raw); got != want {
			t.Fatalf("LogoutPathFromRedirect(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestDefaultExemptPathsExcludesMetrics(t *testing.T) {
	for _, path := range DefaultExemptPaths() {
		if path == "/metrics" || path == "/debug/pprof/" {
			t.Fatalf("exempt path %q must not be public", path)
		}
	}
}

func TestMiddlewareMetricsScrapeTokenOnlyAllowsMetrics(t *testing.T) {
	verifier := authz.NewStaticTokenVerifier()
	middleware := NewMiddleware(verifier, true, nil, nil)
	middleware.SetMetricsToken("scrape-secret")
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _ := authz.IdentityFromContext(r.Context())
		if r.URL.Path == "/metrics" && id.ClientID != "metrics-scraper" {
			t.Fatalf("metrics identity = %+v, want metrics-scraper", id)
		}
		w.WriteHeader(http.StatusOK)
	})
	handler := middleware.Wrap(next)

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Authorization", "Bearer scrape-secret")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/metrics with scrape token = %d, want 200", rec.Code)
	}

	// The scrape token must not authenticate other API routes.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/query", nil)
	req.Header.Set("Authorization", "Bearer scrape-secret")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("scrape token on /api/v1/query = %d, want 401", rec.Code)
	}

	// Without a token /metrics is not public.
	req = httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous /metrics = %d, want 401", rec.Code)
	}
}
