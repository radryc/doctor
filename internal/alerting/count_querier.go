package alerting

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/radryc/doctor/internal/tlsconfig"
)

// HTTPCountQuerier calls doctor-query's POST /v1/logs/count and
// /v1/traces/count endpoints. It is the Sentinel counterpart of the in-process
// CountQuerier used by tests.
type HTTPCountQuerier struct {
	BaseURL string
	Token   string
	Client  *http.Client
}

// NewHTTPCountQuerier builds a count client for a doctor-query base URL.
func NewHTTPCountQuerier(baseURL, token string, client *http.Client) *HTTPCountQuerier {
	baseURL = tlsconfig.URL(strings.TrimRight(strings.TrimSpace(baseURL), "/"))
	if client == nil {
		client = tlsconfig.HTTPClient(15 * time.Second)
	}
	return &HTTPCountQuerier{BaseURL: baseURL, Token: strings.TrimSpace(token), Client: client}
}

func (q *HTTPCountQuerier) CountLogs(ctx context.Context, tenant, partition, selector string, from, to time.Time) (int64, error) {
	return q.count(ctx, "/v1/logs/count", map[string]any{
		"tenant": tenant, "partition": partition, "selector": selector,
		"from": from, "to": to, "limit": 5000,
	})
}

func (q *HTTPCountQuerier) CountTraces(ctx context.Context, tenant, partition, query string, from, to time.Time) (int64, error) {
	return q.count(ctx, "/v1/traces/count", map[string]any{
		"tenant": tenant, "partition": partition, "query": query,
		"from": from, "to": to, "limit": 5000,
	})
}

func (q *HTTPCountQuerier) count(ctx context.Context, path string, body map[string]any) (int64, error) {
	if q == nil || q.BaseURL == "" {
		return 0, fmt.Errorf("alerting: count query URL is not configured")
	}
	data, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, q.BaseURL+path, bytes.NewReader(data))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if q.Token != "" {
		req.Header.Set("Authorization", "Bearer "+q.Token)
	}
	resp, err := q.Client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("alerting: count %s: status %d", path, resp.StatusCode)
	}
	var out struct {
		Count     int64 `json:"count"`
		Truncated bool  `json:"truncated"`
		NoData    bool  `json:"noData"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, err
	}
	if out.NoData {
		return 0, ErrNoData
	}
	if out.Truncated {
		return out.Count, fmt.Errorf("alerting: count %s truncated at the scan cap", path)
	}
	return out.Count, nil
}
