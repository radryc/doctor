package query

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// handleAtlasRouter serves the Atlas UI proxy endpoints. /v1/atlas/events is
// the local decision timeline store; every other /v1/atlas/* request is
// forwarded to atlasd's authenticated REST API with the server-side token so
// the browser never needs direct atlasd credentials.
func (s *Service) handleAtlasRouter(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/v1/atlas/events" {
		s.handleAtlasEvents(w, r)
		return
	}
	base := strings.TrimSpace(firstEnvString("DOCTOR_ATLAS_URL", "ATLAS_URL"))
	if base == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Atlas UI proxy is not configured (set DOCTOR_ATLAS_URL)"})
		return
	}
	suffix := strings.TrimPrefix(r.URL.Path, "/v1/atlas")
	if suffix == "" || suffix == "/" {
		suffix = "/pools"
	}
	target := strings.TrimRight(base, "/") + "/v1" + suffix
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	var body io.Reader
	if r.Body != nil && r.Method != http.MethodGet && r.Method != http.MethodHead {
		data, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	req.Header.Set("Accept", "application/json")
	if ct := r.Header.Get("Content-Type"); ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	if token := strings.TrimSpace(firstEnvString("DOCTOR_ATLAS_TOKEN", "ATLAS_TOKEN")); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "Atlas request failed: " + err.Error()})
		return
	}
	defer resp.Body.Close()
	for k, values := range resp.Header {
		if strings.EqualFold(k, "Content-Length") || strings.EqualFold(k, "Transfer-Encoding") || strings.EqualFold(k, "Connection") {
			continue
		}
		w.Header().Del(k)
		for _, v := range values {
			w.Header().Add(k, v)
		}
	}
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, 32<<20))
}

func firstEnvString(keys ...string) string {
	for _, key := range keys {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
	}
	return ""
}
