package query

import (
	"io"
	"net/http"
	"strings"
	"time"
)

// handleRejectedMetrics proxies the ingest-side rejected-series ring. It is
// the operator view for the metrics ACL backfill (P0-04 T1.2): which records
// are being dropped because they carry no guardian_partition.
func (s *Service) handleRejectedMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if strings.TrimSpace(s.ingestURL) == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "ingest URL is not configured"})
		return
	}
	target := strings.TrimRight(s.ingestURL, "/") + "/v1/ingest/metrics/rejected"
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, target, nil)
	if err != nil {
		writeInternalError(w, r, err)
		return
	}
	if token := strings.TrimSpace(s.ingestToken); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	defer resp.Body.Close()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, 1<<20))
}
