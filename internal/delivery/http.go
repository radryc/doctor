package delivery

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/radryc/doctor/internal/netguard"
)

const (
	defaultTimeout   = 10 * time.Second
	maxResponseBytes = 1 << 20
)

func (rt Runtime) effectivePolicy() *netguard.Policy {
	if rt.URLPolicy != nil {
		return rt.URLPolicy
	}
	// Fail closed when no policy was supplied: refuse plain HTTP, loopback,
	// private ranges, metadata endpoints, and internal cluster DNS names.
	return &netguard.Policy{}
}

func (rt Runtime) client() *http.Client {
	policy := rt.effectivePolicy()
	base := rt.Client
	if base == nil {
		base = &http.Client{Timeout: defaultTimeout}
	}
	clone := *base
	// Never follow redirects: each hop would need its own destination check,
	// and a redirect is a common way around a validated initial URL.
	clone.CheckRedirect = func(*http.Request, []*http.Request) error {
		return fmt.Errorf("delivery: redirects are not allowed")
	}
	var transport *http.Transport
	switch tr := base.Transport.(type) {
	case nil:
		transport = http.DefaultTransport.(*http.Transport).Clone()
	case *http.Transport:
		transport = tr.Clone()
	default:
		transport = &http.Transport{}
	}
	// Disable environment proxies: the dial guard must see the actual target
	// address rather than a proxy endpoint.
	transport.Proxy = nil
	transport.DialContext = policy.DialContext
	clone.Transport = transport
	return &clone
}

func (rt Runtime) checkURL(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return fmt.Errorf("delivery: receiver has no url")
	}
	return rt.effectivePolicy().Validate(raw)
}

func (rt Runtime) do(req *http.Request) error {
	resp, err := rt.client().Do(req)
	if err != nil {
		return sanitizeDeliveryError(err)
	}
	defer resp.Body.Close()
	// Drain without retaining the response body. Delivery errors must not
	// reflect internal service response bodies back through lastError.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

func sanitizeDeliveryError(err error) error {
	if err == nil {
		return nil
	}
	message := err.Error()
	lower := strings.ToLower(message)
	if strings.Contains(lower, "malformed http response") ||
		strings.Contains(lower, "malformed http status code") ||
		strings.Contains(lower, "malformed http version") {
		return fmt.Errorf("delivery: invalid HTTP response")
	}
	return err
}

func (rt Runtime) postJSON(ctx context.Context, receiver Receiver, payload []byte) error {
	endpoint := receiver.URLValue()
	if err := rt.checkURL(endpoint); err != nil {
		return fmt.Errorf("delivery: receiver %q: %w", receiver.Name, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "doctor-sentinel")
	for key, value := range receiver.Headers {
		req.Header.Set(key, value)
	}
	return rt.do(req)
}

func (rt Runtime) postWithHMAC(ctx context.Context, receiver Receiver, payload []byte) error {
	return rt.postSigned(ctx, receiver, payload, nil)
}

func (rt Runtime) postSigned(ctx context.Context, receiver Receiver, payload []byte, headers map[string]string) error {
	merged := make(map[string]string, len(receiver.Headers)+len(headers))
	for key, value := range headers {
		merged[key] = value
	}
	// Static receiver headers win over per-message headers, matching the
	// historical transport behaviour.
	for key, value := range receiver.Headers {
		merged[key] = value
	}
	return rt.postSignedTo(ctx, receiver.Name, receiver.URLValue(), receiver.SecretValue(), payload, merged)
}

// postSignedTo is the transport shared by senders that resolve the endpoint
// and secret from global runtime defaults instead of the receiver document.
func (rt Runtime) postSignedTo(ctx context.Context, name, endpoint, secret string, payload []byte, headers map[string]string) error {
	if err := rt.checkURL(endpoint); err != nil {
		return fmt.Errorf("delivery: receiver %q: %w", name, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "doctor-sentinel")
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	if secret != "" {
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write(payload)
		signature := "sha256=" + hex.EncodeToString(mac.Sum(nil))
		req.Header.Set("X-Sentinel-Signature", signature)
		req.Header.Set("X-Doctor-Signature", signature)
	}
	return rt.do(req)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
