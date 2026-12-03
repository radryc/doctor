package auth

import (
	"bytes"
	"context"
	"encoding/base64"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/radryc/monofs/pkg/authz"
)

func TestConfigEnabled(t *testing.T) {
	if (Config{}).Enabled() {
		t.Fatal("empty config reported enabled")
	}
	if !(Config{Issuer: "https://idp", Audience: "doctor"}).Enabled() {
		t.Fatal("issuer+audience reported disabled")
	}
	if !(Config{BreakGlassToken: "token"}).Enabled() {
		t.Fatal("break-glass token reported disabled")
	}
}

func TestNewVerifierBuildsOIDCChain(t *testing.T) {
	verifier, err := NewVerifier(Config{
		Issuer:   "https://idp.example.com",
		Audience: "doctor",
		JWKSURL:  "https://idp.example.com/keys",
	})
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	if verifier == nil {
		t.Fatal("expected a chain verifier")
	}
}

func TestNewWebAuthenticatorDisabled(t *testing.T) {
	authenticator, err := NewWebAuthenticator(context.Background(), Config{}, nil)
	if err != nil || authenticator != nil {
		t.Fatalf("authenticator = %#v, err = %v", authenticator, err)
	}
}

func TestNewWebAuthenticatorConfigured(t *testing.T) {
	verifier, err := NewVerifier(Config{BreakGlassToken: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Issuer:        "https://idp.example.com",
		Audience:      "doctor",
		ClientID:      "doctor",
		ClientSecret:  "secret",
		RedirectURL:   "http://localhost:18080/auth/callback",
		AuthURL:       " https://idp.example.com/authorize ",
		Scopes:        []string{"openid"},
		Require:       true,
		ExemptPaths:   []string{"/healthz"},
		EndSessionURL: "https://idp.example.com/logout",
	}
	authenticator, err := NewWebAuthenticator(context.Background(), cfg, verifier)
	if err != nil {
		t.Fatalf("NewWebAuthenticator: %v", err)
	}
	if authenticator == nil {
		t.Fatal("expected an authenticator")
	}

	dir := t.TempDir()
	cfg.SessionDir = dir
	authenticator, err = NewWebAuthenticator(context.Background(), cfg, verifier)
	if err != nil {
		t.Fatalf("NewWebAuthenticator with session dir: %v", err)
	}
	if authenticator == nil {
		t.Fatal("expected an authenticator with session store")
	}
}

func TestNewWebAuthenticatorSessionStoreError(t *testing.T) {
	verifier, err := NewVerifier(Config{BreakGlassToken: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	// A regular file in place of a directory makes MkdirAll fail.
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = NewWebAuthenticator(context.Background(), Config{
		Issuer:       "https://idp.example.com",
		Audience:     "doctor",
		ClientID:     "doctor",
		ClientSecret: "secret",
		RedirectURL:  "http://localhost:18080/auth/callback",
		SessionDir:   filepath.Join(file, "sessions"),
	}, verifier)
	if err == nil {
		t.Fatal("expected session store error")
	}
}

func TestMiddlewareNilWrap(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	var middleware *Middleware
	rec := httptest.NewRecorder()
	middleware.Wrap(next).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/anything", nil))
	if rec.Code != http.StatusTeapot {
		t.Fatalf("status = %d, want 418", rec.Code)
	}
}

func TestMiddlewareExemptPathMatching(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	handler := NewMiddleware(nil, true, []string{"", "/prefix/", "/exact"}, nil).Wrap(next)

	for _, path := range []string{"/prefix/anything", "/prefix/deeper/still", "/exact/child", "/exact"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("path %q status = %d, want 200", path, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/private", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("private path status = %d, want 401", rec.Code)
	}
}

func TestMiddlewareRejectsAnonymousIdentity(t *testing.T) {
	// A verifier that returns a valid but anonymous identity.
	verifier := authz.NewStaticTokenVerifier()
	verifier.Add("anon", authz.Identity{})
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	handler := NewMiddleware(verifier, true, nil, nil).Wrap(next)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/query", nil)
	req.Header.Set("Authorization", "Bearer anon")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 for anonymous identity", rec.Code)
	}
}

func TestSignInternalIdentityValidation(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	if _, err := SignInternalIdentity("  ", authz.Identity{Subject: "a"}, time.Minute, now); err == nil {
		t.Fatal("expected error for empty secret")
	}
	// Non-positive TTL falls back to the default.
	token, err := SignInternalIdentity("secret", authz.Identity{Subject: "a"}, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyInternalIdentity("secret", token, now.Add(30*time.Second)); err != nil {
		t.Fatalf("default TTL token rejected: %v", err)
	}
}

func TestVerifyInternalIdentityErrors(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	if _, err := VerifyInternalIdentity(" ", "anything", now); err == nil {
		t.Fatal("expected error for empty secret")
	}
	if _, err := VerifyInternalIdentity("secret", "no-dot", now); err == nil {
		t.Fatal("expected error for malformed token")
	}

	// Correctly signed but non-base64 payload.
	payload := "!!!not-base64!!!"
	token := payload + "." + signInternalIdentity("secret", payload)
	if _, err := VerifyInternalIdentity("secret", token, now); err == nil {
		t.Fatal("expected decode error")
	}

	// Correctly signed base64 payload that is not JSON.
	notJSON := base64.RawURLEncoding.EncodeToString([]byte("not json"))
	token = notJSON + "." + signInternalIdentity("secret", notJSON)
	if _, err := VerifyInternalIdentity("secret", token, now); err == nil {
		t.Fatal("expected parse error")
	}

	// Signed payload without any principal is anonymous.
	anon, err := SignInternalIdentity("secret", authz.Identity{Groups: []string{"team"}}, time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyInternalIdentity("secret", anon, now); err == nil {
		t.Fatal("expected anonymous identity to be rejected")
	}
}

func TestInternalIdentityMiddlewareEdges(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })

	// Empty secret disables the middleware.
	handler := InternalIdentityMiddleware("   ", nil)(next)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("disabled middleware status = %d", rec.Code)
	}

	// A request without the header passes through.
	handler = InternalIdentityMiddleware("secret", nil)(next)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("headerless request status = %d", rec.Code)
	}

	// Invalid header with a logger does not panic and fails closed.
	var logs bytes.Buffer
	logger := log.New(&logs, "", 0)
	handler = InternalIdentityMiddleware("secret", logger)(next)
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set(InternalIdentityHeader, "garbage")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("invalid header status = %d, want 401", rec.Code)
	}
	if logs.Len() == 0 {
		t.Fatal("expected a log line for the rejected identity")
	}
}

func TestIdentityFromContextHelper(t *testing.T) {
	ctx := authz.ContextWithIdentity(context.Background(), authz.Identity{Subject: "alice"})
	identity, ok := IdentityFromContext(ctx)
	if !ok || identity.Subject != "alice" {
		t.Fatalf("identity = %#v, ok = %v", identity, ok)
	}
	if _, ok := IdentityFromContext(context.Background()); ok {
		t.Fatal("expected no identity in a bare context")
	}
}

func TestTenantGuardDefaultsAndNormalization(t *testing.T) {
	guard := NewTenantGuard("  ", "  ", []string{"", " edge ", "edge", "other"}, "  ")
	if guard.Header != "X-Doctor-Tenant" {
		t.Fatalf("header = %q", guard.Header)
	}
	if guard.DefaultTenant != "default" {
		t.Fatalf("default tenant = %q", guard.DefaultTenant)
	}
	if len(guard.AllowedTenants) != 2 || guard.AllowedTenants[0] != "edge" || guard.AllowedTenants[1] != "other" {
		t.Fatalf("allowed tenants = %#v", guard.AllowedTenants)
	}
	if guard.SingleTenant != "" {
		t.Fatalf("single tenant = %q", guard.SingleTenant)
	}
}

func TestNewTenantTrustDefaultHeader(t *testing.T) {
	trust := NewTenantTrust("   ", nil)
	if trust.Header != "X-Doctor-Tenant" {
		t.Fatalf("header = %q", trust.Header)
	}
}
