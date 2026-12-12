package rum

import (
	"context"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/alerting"
)

func TestStorePutSanitizeList(t *testing.T) {
	store := NewStore(alerting.NewMemoryStore(), "tok", "")
	ctx := context.Background()
	now := time.Now().UTC()
	events := []Event{
		{Type: EventPage, SessionID: "s1", URL: "https://app.example.com/checkout?token=secret#frag", Timestamp: now},
		{Type: EventError, SessionID: "s1", URL: "https://app.example.com/x?q=1", Message: "boom", Stack: "at x", Timestamp: now},
		{Type: EventVital, SessionID: "s1", Name: "LCP", Value: 1200, Timestamp: now},
	}
	if _, err := store.Put(ctx, "default", events); err != nil {
		t.Fatal(err)
	}
	listed, err := store.List(ctx, "default", now.Add(-time.Minute), now.Add(time.Minute))
	if err != nil || len(listed) != 3 {
		t.Fatalf("listed=%d err=%v", len(listed), err)
	}
	if listed[0].URL != "https://app.example.com/checkout" || listed[0].SessionID != "s1" {
		t.Fatalf("sanitized = %+v", listed[0])
	}
	summary := Summarize(listed)
	if summary.PageViews != 1 || summary.ErrorCount != 1 || summary.ErrorRate != 1 {
		t.Fatalf("summary = %+v", summary)
	}
	if summary.Vitals["LCP"].P50 != 1200 {
		t.Fatalf("vitals = %+v", summary.Vitals)
	}
	if _, err := store.Put(ctx, "default", nil); err == nil {
		t.Fatal("empty batch should fail")
	}
}

func TestPolicyAndLimiter(t *testing.T) {
	policy := Policy{AllowedOrigins: []string{"https://app.example.com"}}
	if !policy.Allow("https://app.example.com/") || policy.Allow("https://evil.example.com") {
		t.Fatal("origin policy mismatch")
	}
	if !(&Policy{}).Allow("https://anything") {
		t.Fatal("empty allowlist should allow")
	}
	limiter := NewLimiter(2, time.Minute)
	limiter.Now = func() time.Time { return time.Unix(0, 0) }
	if !limiter.Allow("t") || !limiter.Allow("t") || limiter.Allow("t") {
		t.Fatal("limiter should allow exactly two")
	}
	if !limiter.Allow("other") {
		t.Fatal("limiter should be per tenant")
	}
}
