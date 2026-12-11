package oncall

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

// VerifyHMAC validates a hex SHA-256 HMAC of body against signature. The
// signature may be bare hex or prefixed with "sha256=".
func VerifyHMAC(secret string, body []byte, signature string) bool {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	expected := hex.EncodeToString(mac.Sum(nil))
	got := strings.TrimPrefix(strings.TrimSpace(signature), "sha256=")
	return hmac.Equal([]byte(expected), []byte(strings.ToLower(got)))
}

// AckPayload is the normalized provider ack/resolve callback.
type AckPayload struct {
	Fingerprint string
	Action      string // ack | resolve | silence
	Actor       string
}

// ParseAck normalizes a provider ack/resolve callback.
func ParseAck(body []byte) (AckPayload, error) {
	var raw struct {
		Fingerprint      string `json:"fingerprint"`
		AlertFingerprint string `json:"alert_fingerprint"`
		Action           string `json:"action"`
		Actor            string `json:"actor"`
		User             string `json:"user"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return AckPayload{}, fmt.Errorf("oncall: decode ack: %w", err)
	}
	fingerprint := firstNonEmpty(raw.Fingerprint, raw.AlertFingerprint)
	if fingerprint == "" {
		return AckPayload{}, fmt.Errorf("oncall: ack payload has no fingerprint")
	}
	action := strings.ToLower(strings.TrimSpace(raw.Action))
	if action == "" {
		action = "ack"
	}
	switch action {
	case "ack", "acknowledge", "acknowledged":
		action = "ack"
	case "resolve", "resolved":
		action = "resolve"
	case "silence", "silenced":
		action = "silence"
	default:
		return AckPayload{}, fmt.Errorf("oncall: unsupported action %q", action)
	}
	return AckPayload{Fingerprint: fingerprint, Action: action, Actor: firstNonEmpty(raw.Actor, raw.User)}, nil
}
