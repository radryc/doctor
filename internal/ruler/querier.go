package ruler

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/radryc/doctor/internal/proxy"
	"github.com/radryc/doctor/internal/tlsconfig"
)

// HTTPQuerier executes PromQL through doctor-query's Prometheus API.
type HTTPQuerier struct {
	BaseURL string
	Token   string
	Client  *http.Client
}

// NewHTTPQuerier builds a querier for a doctor-query base URL. The URL is
// upgraded to https:// when STRATA_TLS_MODE=required, and the shared TLS
// client is used when no explicit client is supplied.
func NewHTTPQuerier(baseURL, token string, client *http.Client) *HTTPQuerier {
	baseURL = tlsconfig.URL(strings.TrimRight(strings.TrimSpace(baseURL), "/"))
	if client == nil {
		client = tlsconfig.HTTPClient(30 * time.Second)
	}
	return &HTTPQuerier{
		BaseURL: baseURL,
		Token:   strings.TrimSpace(token),
		Client:  client,
	}
}

// PromRange implements RangeQuerier using doctor-query's Prometheus range API.
// It returns the unwrapped "data" object, matching PromInstant.
func (q *HTTPQuerier) PromRange(ctx context.Context, query string, start, end time.Time, step time.Duration) (map[string]any, bool, error) {
	if q.BaseURL == "" {
		return nil, false, fmt.Errorf("ruler: query URL is not configured")
	}
	if !end.After(start) {
		return nil, false, fmt.Errorf("ruler: range end must be after start")
	}
	stepSeconds := step.Seconds()
	if stepSeconds < 1 {
		stepSeconds = 60
	}
	form := url.Values{}
	form.Set("query", query)
	form.Set("start", strconv.FormatFloat(float64(start.UnixMilli())/1000, 'f', 3, 64))
	form.Set("end", strconv.FormatFloat(float64(end.UnixMilli())/1000, 'f', 3, 64))
	form.Set("step", strconv.FormatFloat(stepSeconds, 'f', 0, 64))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, q.BaseURL+"/api/v1/query_range", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if q.Token != "" {
		req.Header.Set("Authorization", "Bearer "+q.Token)
	}
	resp, err := q.Client.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("ruler: query doctor-query: %w", err)
	}
	defer resp.Body.Close()
	partial := resp.Header.Get("X-Doctor-Partial") != ""
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, partial, fmt.Errorf("ruler: range query HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var response map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(&response); err != nil {
		return nil, partial, fmt.Errorf("ruler: decode range response: %w", err)
	}
	if status, _ := response["status"].(string); status != "" && status != "success" {
		return nil, partial, fmt.Errorf("ruler: range query failed: %v", response["error"])
	}
	return proxy.ExtractPrometheusData(response), partial, nil
}

// PromRange implements Querier.
func (q *HTTPQuerier) PromInstant(ctx context.Context, query string, at time.Time) (map[string]any, bool, error) {
	if q.BaseURL == "" {
		return nil, false, fmt.Errorf("ruler: query URL is not configured")
	}
	form := url.Values{}
	form.Set("query", query)
	form.Set("time", strconv.FormatFloat(float64(at.UnixMilli())/1000, 'f', 3, 64))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, q.BaseURL+"/api/v1/query", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if q.Token != "" {
		req.Header.Set("Authorization", "Bearer "+q.Token)
	}
	resp, err := q.Client.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("ruler: query doctor-query: %w", err)
	}
	defer resp.Body.Close()
	partial := resp.Header.Get("X-Doctor-Partial") != ""
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, partial, fmt.Errorf("ruler: query HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var response map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(&response); err != nil {
		return nil, partial, fmt.Errorf("ruler: decode query response: %w", err)
	}
	if status, _ := response["status"].(string); status != "" && status != "success" {
		return nil, partial, fmt.Errorf("ruler: query failed: %v", response["error"])
	}
	return proxy.ExtractPrometheusData(response), partial, nil
}
