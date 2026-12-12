package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/radryc/doctor/internal/oncall"
)

// guardianRunbookDispatcher starts a Guardian runbook through the UI/API. The
// doctor-oncall process already owns escalation timers and paging; this keeps
// the runbook queue and its approval semantics in Guardian.
type guardianRunbookDispatcher struct {
	baseURL string
	token   string
	client  *http.Client
}

func newGuardianRunbookDispatcher(baseURL, token string, client *http.Client) *guardianRunbookDispatcher {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &guardianRunbookDispatcher{baseURL: strings.TrimRight(baseURL, "/"), token: token, client: client}
}

func (d *guardianRunbookDispatcher) DispatchRunbook(ctx context.Context, req oncall.RunbookRequest) error {
	if d == nil || d.baseURL == "" {
		return fmt.Errorf("oncall: guardian runbook dispatcher is not configured")
	}
	runbook := strings.TrimSpace(req.Runbook)
	if runbook == "" {
		return fmt.Errorf("oncall: runbook id is required")
	}
	payload := map[string]any{
		"tenant":     req.Tenant,
		"partition":  req.Partition,
		"parameters": req.Parameters,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	endpoint := d.baseURL + "/api/runbooks/" + url.PathEscape(runbook) + "/run"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if d.token != "" {
		httpReq.Header.Set("Authorization", "Bearer "+d.token)
	}
	resp, err := d.client.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return fmt.Errorf("guardian runbook %s: status %d: %s", runbook, resp.StatusCode, strings.TrimSpace(string(message)))
	}
	return nil
}
