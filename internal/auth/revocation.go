package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/radryc/monofs/pkg/authz"
)

// ErrTokenRevoked is returned when a validly signed token was revoked by
// logout and is still inside its original expiry window.
var ErrTokenRevoked = errors.New("auth: token has been revoked")

const defaultRevocationTTL = 24 * time.Hour

// RevocationStore keeps a denylist of logged-out session tokens keyed by the
// SHA-256 hash of the raw token until the token's exp. It can optionally
// persist to a file so revocations survive a process restart.
type RevocationStore struct {
	mu      sync.Mutex
	revoked map[string]time.Time
	path    string
	now     func() time.Time
}

// NewRevocationStore builds a revocation store. An empty path keeps the
// denylist in memory; a non-empty path is loaded and persisted to that file.
func NewRevocationStore(path string) (*RevocationStore, error) {
	path = strings.TrimSpace(path)
	s := &RevocationStore{
		revoked: make(map[string]time.Time),
		path:    path,
		now:     func() time.Time { return time.Now().UTC() },
	}
	if path == "" {
		return s, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("auth: create revocation dir: %w", err)
	}
	s.load()
	return s, nil
}

func (s *RevocationStore) load() {
	if s == nil || s.path == "" {
		return
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		return
	}
	var raw map[string]int64
	if err := json.Unmarshal(data, &raw); err != nil {
		return
	}
	now := s.now()
	for hash, expUnix := range raw {
		exp := time.Unix(expUnix, 0).UTC()
		if exp.After(now) {
			s.revoked[hash] = exp
		}
	}
}

func (s *RevocationStore) persistLocked() {
	if s == nil || s.path == "" {
		return
	}
	raw := make(map[string]int64, len(s.revoked))
	for hash, exp := range s.revoked {
		raw[hash] = exp.Unix()
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, s.path)
}

func (s *RevocationStore) pruneLocked(now time.Time) {
	for hash, exp := range s.revoked {
		if !exp.After(now) {
			delete(s.revoked, hash)
		}
	}
}

func tokenHash(raw string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(raw)))
	return hex.EncodeToString(sum[:])
}

// RevokeToken records raw as revoked until its JWT exp (or a conservative
// fallback TTL when the token is opaque/malformed).
func (s *RevocationStore) RevokeToken(raw string) {
	if s == nil {
		return
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return
	}
	now := s.now()
	exp := tokenExpiry(raw, now)
	s.mu.Lock()
	s.pruneLocked(now)
	s.revoked[tokenHash(raw)] = exp
	s.persistLocked()
	s.mu.Unlock()
}

// IsRevoked reports whether raw was revoked and has not yet reached exp.
func (s *RevocationStore) IsRevoked(raw string) bool {
	if s == nil {
		return false
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}
	now := s.now()
	hash := tokenHash(raw)
	s.mu.Lock()
	defer s.mu.Unlock()
	exp, ok := s.revoked[hash]
	if !ok {
		return false
	}
	if !exp.After(now) {
		delete(s.revoked, hash)
		s.persistLocked()
		return false
	}
	return true
}

func tokenExpiry(raw string, now time.Time) time.Time {
	parts := strings.Split(raw, ".")
	if len(parts) >= 2 {
		if payload, err := base64.RawURLEncoding.DecodeString(parts[1]); err == nil {
			var claims struct {
				Exp json.Number `json:"exp"`
			}
			dec := json.NewDecoder(strings.NewReader(string(payload)))
			dec.UseNumber()
			if dec.Decode(&claims) == nil {
				if expUnix, err := claims.Exp.Int64(); err == nil && expUnix > 0 {
					return time.Unix(expUnix, 0).UTC()
				}
			}
		}
	}
	return now.Add(defaultRevocationTTL)
}

// RevokingVerifier wraps a TokenVerifier and rejects revoked tokens before
// delegating verification.
type RevokingVerifier struct {
	Inner authz.TokenVerifier
	Store *RevocationStore
}

// NewRevokingVerifier builds a revocation-aware verifier.
func NewRevokingVerifier(inner authz.TokenVerifier, store *RevocationStore) *RevokingVerifier {
	return &RevokingVerifier{Inner: inner, Store: store}
}

// Verify implements authz.TokenVerifier.
func (v *RevokingVerifier) Verify(ctx context.Context, rawToken string) (authz.Identity, error) {
	if v == nil || v.Inner == nil {
		return authz.Identity{}, ErrNotConfigured
	}
	if v.Store != nil && v.Store.IsRevoked(rawToken) {
		return authz.Identity{}, ErrTokenRevoked
	}
	return v.Inner.Verify(ctx, rawToken)
}

// LogoutRevocationMiddleware revokes the caller's session token when the
// request hits the logout route, before the underlying web authenticator
// clears the cookie and redirects to the IdP.
func LogoutRevocationMiddleware(store *RevocationStore, cookieName, logoutPath string) func(http.Handler) http.Handler {
	if strings.TrimSpace(cookieName) == "" {
		cookieName = "doctor_session"
	}
	if strings.TrimSpace(logoutPath) == "" {
		logoutPath = "/auth/logout"
	}
	return func(next http.Handler) http.Handler {
		if store == nil {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == logoutPath {
				if c, err := r.Cookie(cookieName); err == nil && c.Value != "" {
					store.RevokeToken(c.Value)
				}
				raw := strings.TrimSpace(r.Header.Get("Authorization"))
				if len(raw) >= 7 && strings.EqualFold(raw[:7], "bearer ") {
					store.RevokeToken(strings.TrimSpace(raw[7:]))
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// LogoutPathFromRedirect derives the mounted logout path from the OIDC
// redirect URL (for example http://doctor/auth/callback -> /auth/logout).
func LogoutPathFromRedirect(redirectURL string) string {
	u, err := url.Parse(strings.TrimSpace(redirectURL))
	prefix := "/auth"
	if err == nil && strings.TrimSpace(u.Path) != "" {
		p := strings.TrimSuffix(u.Path, "/")
		if strings.HasSuffix(p, "/callback") {
			p = strings.TrimSuffix(p, "/callback")
		} else if i := strings.LastIndex(p, "/"); i >= 0 {
			p = p[:i]
		}
		if p != "" {
			prefix = p
		}
	}
	return strings.TrimRight(prefix, "/") + "/logout"
}

// SessionRevocationFile returns the default persistence path for revocations
// under the configured session directory.
func SessionRevocationFile(sessionDir string) string {
	dir := strings.TrimSpace(sessionDir)
	if dir == "" {
		return ""
	}
	return filepath.Join(filepath.Clean(dir), "revoked_tokens.json")
}
