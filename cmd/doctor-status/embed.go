package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/radryc/doctor/internal/status"
)

const maxEmbedTTL = 24 * time.Hour

func (s *server) embedSecret() string {
	return strings.TrimSpace(s.cfg.EmbedSecret)
}

func (s *server) issueEmbedToken(page string, ttl time.Duration) (string, time.Time, error) {
	secret := s.embedSecret()
	if secret == "" {
		return "", time.Time{}, fmt.Errorf("embed secret is not configured")
	}
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	if ttl > maxEmbedTTL {
		ttl = maxEmbedTTL
	}
	expires := s.currentTime().Add(ttl)
	payload := page + "|" + strconv.FormatInt(expires.Unix(), 10)
	signature := signEmbed(secret, payload)
	return payload + "|" + signature, expires, nil
}

func (s *server) verifyEmbedToken(page, token string) bool {
	secret := s.embedSecret()
	if secret == "" || strings.TrimSpace(token) == "" {
		return false
	}
	parts := strings.Split(token, "|")
	if len(parts) != 3 {
		return false
	}
	payload := parts[0] + "|" + parts[1]
	if !hmac.Equal([]byte(signEmbed(secret, payload)), []byte(parts[2])) {
		return false
	}
	if parts[0] != page {
		return false
	}
	expires, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || s.currentTime().Unix() > expires {
		return false
	}
	return true
}

func signEmbed(secret, payload string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payload))
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *server) handleEmbedToken(w http.ResponseWriter, r *http.Request, pageName string) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	page, _, err := s.store.GetPage(r.Context(), s.tenant(r), pageName)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if page == nil || !s.visible(page) {
		writeError(w, http.StatusNotFound, "page not found")
		return
	}
	ttl := 15 * time.Minute
	if raw := strings.TrimSpace(r.URL.Query().Get("ttl")); raw != "" {
		if parsed, err := time.ParseDuration(raw); err == nil {
			ttl = parsed
		}
	}
	token, expires, err := s.issueEmbedToken(pageName, ttl)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	writeJSON(w, map[string]any{"page": pageName, "token": token, "expiresAt": expires})
}

// handleRoot serves JSON by custom domain (Host header).
func (s *server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.NotFound(w, r)
		return
	}
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(r.Host)), ".")
	if host == "" {
		http.NotFound(w, r)
		return
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	pages, err := s.store.ListPages(r.Context(), s.tenant(r))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	for i := range pages {
		candidate := &pages[i]
		if !strings.EqualFold(strings.TrimSuffix(strings.TrimSpace(candidate.Domain), "."), host) {
			continue
		}
		if !s.visible(candidate) {
			http.NotFound(w, r)
			return
		}
		s.writeJSONCached(w, r, s.view(r.Context(), candidate), candidate.Visibility == "public")
		return
	}
	http.NotFound(w, r)
}

// pageVisibleWithToken allows an internal page when a valid embed token is
// supplied.
func (s *server) pageVisibleWithToken(r *http.Request, page *status.Page) bool {
	if s.visible(page) {
		return true
	}
	return s.verifyEmbedToken(page.ID, r.URL.Query().Get("embed"))
}
