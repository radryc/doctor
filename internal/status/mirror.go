package status

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/radryc/doctor/internal/netguard"
)

// Mirror repeats a published update into Slack or Kestrel. It is opt-in and
// best-effort: failures never block publishing.
type Mirrorer struct {
	URL    string
	Kind   string // slack|kestrel
	Token  string
	Client *http.Client
	Policy netguard.Policy
}

// Mirror builds and sends the mirror payload.
func (m *Mirrorer) Mirror(ctx context.Context, page string, update Update) error {
	if m == nil || strings.TrimSpace(m.URL) == "" {
		return nil
	}
	if err := m.Policy.Validate(m.URL); err != nil {
		return fmt.Errorf("status: mirror URL rejected: %w", err)
	}
	summary := fmt.Sprintf("[%s] %s", page, humanStatus(update.Status))
	if strings.TrimSpace(update.Incident) != "" {
		summary += ": " + update.Incident
	}
	var payload []byte
	var err error
	switch strings.ToLower(strings.TrimSpace(m.Kind)) {
	case "", "slack":
		payload, err = json.Marshal(map[string]any{"text": summary + "\n" + update.Body})
	case "kestrel":
		payload, err = json.Marshal(map[string]any{
			"title": summary, "body": update.Body, "severity": "info",
			"tags": []string{"status", page},
		})
	default:
		return fmt.Errorf("status: unsupported mirror kind %q", m.Kind)
	}
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.URL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(m.Token) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(m.Token))
	}
	client := m.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("status: mirror returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func humanStatus(value UpdateStatus) string {
	switch value {
	case UpdateInvestigating:
		return "Investigating"
	case UpdateIdentified:
		return "Identified"
	case UpdateMonitoring:
		return "Monitoring"
	case UpdateResolved:
		return "Resolved"
	}
	return string(value)
}
