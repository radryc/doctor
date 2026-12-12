package status

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/radryc/doctor/internal/netguard"
)

// EmailSender delivers a confirmation or update email.
type EmailSender interface {
	Send(ctx context.Context, to, subject, body string) error
}

// Notifier delivers status notifications and applies webhook SSRF protection.
type Notifier struct {
	Client *http.Client
	Policy netguard.Policy
	Secret string
	Email  EmailSender
	Now    func() time.Time
}

func (n *Notifier) now() time.Time {
	if n.Now != nil {
		return n.Now().UTC()
	}
	return time.Now().UTC()
}

// Deliver sends one outbox notification.
func (n *Notifier) Deliver(ctx context.Context, msg Notification) error {
	switch SubscriberKind(msg.Kind) {
	case SubscriberWebhook:
		return n.deliverWebhook(ctx, msg)
	case SubscriberEmail:
		if n.Email == nil {
			return fmt.Errorf("status: email provider is not configured")
		}
		subject := "Status update for " + msg.Page
		return n.Email.Send(ctx, msg.Address, subject, msg.Payload)
	default:
		return fmt.Errorf("status: unknown notification kind %q", msg.Kind)
	}
}

func (n *Notifier) deliverWebhook(ctx context.Context, msg Notification) error {
	if err := n.Policy.Validate(msg.Address); err != nil {
		return fmt.Errorf("status: webhook %s rejected: %w", msg.Address, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, msg.Address, bytes.NewReader([]byte(msg.Payload)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Doctor-Event", "status.update")
	req.Header.Set("X-Doctor-Notification", msg.ID)
	if strings.TrimSpace(n.Secret) != "" {
		mac := hmac.New(sha256.New, []byte(n.Secret))
		mac.Write([]byte(msg.Payload))
		req.Header.Set("X-Doctor-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}
	client := n.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<12))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("status: webhook %s returned %d: %s", msg.Address, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// Backoff returns the delay before the next delivery attempt.
func Backoff(attempts int) time.Duration {
	switch {
	case attempts <= 1:
		return 30 * time.Second
	case attempts == 2:
		return 2 * time.Minute
	case attempts == 3:
		return 10 * time.Minute
	default:
		return time.Hour
	}
}

// NotificationPayload builds the JSON delivered to subscribers.
func NotificationPayload(page string, update Update) (string, error) {
	payload := map[string]any{
		"page": page, "updateId": update.ID, "incident": update.Incident,
		"status": update.Status, "components": update.Components,
		"body": update.Body, "publishedAt": update.PublishAt,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return string(data), nil
}
