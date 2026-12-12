package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/radryc/doctor/internal/incident"
)

// statusLifecycleHook mirrors incident open/resolve events onto the status page
// as drafts. Publishing is always an explicit human action.
func statusLifecycleHook(baseURL, page, token string, client *http.Client) incident.LifecycleHook {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		return nil
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return func(ctx context.Context, inc incident.Incident, event string) {
		status := "investigating"
		switch event {
		case "resolved":
			status = "resolved"
		case "opened":
		default:
			return
		}
		target := strings.TrimSpace(page)
		if target == "" || target == "auto" {
			target = inc.Partition
		}
		if strings.TrimSpace(target) == "" {
			return
		}
		body := fmt.Sprintf("%s (%s)", inc.Title, inc.Severity)
		if event == "resolved" && strings.TrimSpace(inc.Resolution) != "" {
			body += ": " + inc.Resolution
		}
		payload, err := json.Marshal(map[string]any{
			"incident": inc.ID, "status": status, "source": "sentinel",
			"components": []string{inc.Partition}, "body": body, "publish": false,
		})
		if err != nil {
			return
		}
		endpoint := strings.TrimRight(baseURL, "/") + "/status/" + url.PathEscape(target) + "/updates"
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		if strings.TrimSpace(token) != "" {
			req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
		}
		resp, err := client.Do(req)
		if err != nil {
			log.Printf("sentinel: status draft %s: %v", inc.ID, err)
			return
		}
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			log.Printf("sentinel: status draft %s: HTTP %d", inc.ID, resp.StatusCode)
		}
	}
}
