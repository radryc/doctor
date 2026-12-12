package status

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/alerting"
	"github.com/radryc/doctor/internal/netguard"
)

func TestSubscriberLifecycle(t *testing.T) {
	store := NewStore(alerting.NewMemoryStore(), "tok", "")
	ctx := context.Background()
	sub, err := NewSubscriber("default", "public", SubscriberWebhook, "https://example.com/hook")
	if err != nil {
		t.Fatal(err)
	}
	if sub.Status != SubscriberPending || sub.Token == "" || !strings.HasPrefix(sub.ID, "sub-") {
		t.Fatalf("subscriber = %+v", sub)
	}
	if err := store.PutSubscriber(ctx, sub, "absent"); err != nil {
		t.Fatal(err)
	}
	found, err := store.FindSubscriberByToken(ctx, "default", "public", sub.Token)
	if err != nil || found == nil || found.ID != sub.ID {
		t.Fatalf("found = %+v err=%v", found, err)
	}
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	found.Confirm(now)
	if found.Status != SubscriberConfirmed || found.ConfirmedAt == nil {
		t.Fatalf("confirmed = %+v", found)
	}
	version := "absent"
	if _, v, err := store.GetSubscriber(ctx, "default", "public", sub.ID); err == nil {
		version = v
	}
	if err := store.PutSubscriber(ctx, *found, version); err != nil {
		t.Fatal(err)
	}
	found.Unsubscribe(now.Add(time.Hour))
	if found.Status != SubscriberUnsubscribed || found.UnsubscribedAt == nil {
		t.Fatalf("unsubscribed = %+v", found)
	}
	if _, err := NewSubscriber("default", "public", SubscriberKind("sms"), "x"); err == nil {
		t.Fatal("invalid kind should fail")
	}
	if err := (&Subscriber{ID: "x", Token: "t", Kind: SubscriberEmail, Address: "bad", Status: SubscriberPending}).Validate(); err == nil {
		t.Fatal("invalid email should fail")
	}
}

func TestNotifierWebhook(t *testing.T) {
	var signature string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		signature = r.Header.Get("X-Doctor-Signature")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	notifier := &Notifier{Client: server.Client(), Policy: netguard.Policy{AllowLoopback: true}, Secret: "secret"}
	msg := Notification{ID: "n1", Kind: "webhook", Address: server.URL, Payload: `{"hello":"world"}`}
	if err := notifier.Deliver(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(signature, "sha256=") {
		t.Fatalf("signature = %q", signature)
	}

	blocked := &Notifier{Client: server.Client(), Policy: netguard.Policy{}}
	if err := blocked.Deliver(context.Background(), msg); err == nil {
		t.Fatal("loopback should be rejected without AllowLoopback")
	}
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer failing.Close()
	if err := notifier.Deliver(context.Background(), Notification{Kind: "webhook", Address: failing.URL}); err == nil {
		t.Fatal("5xx should fail")
	}
	if err := notifier.Deliver(context.Background(), Notification{Kind: "email", Address: "a@b"}); err == nil || !strings.Contains(err.Error(), "email provider") {
		t.Fatalf("email error = %v", err)
	}
}

func TestNotificationBackoff(t *testing.T) {
	if Backoff(1) != 30*time.Second || Backoff(2) != 2*time.Minute || Backoff(3) != 10*time.Minute || Backoff(9) != time.Hour {
		t.Fatalf("backoff = %v %v %v %v", Backoff(1), Backoff(2), Backoff(3), Backoff(9))
	}
	if _, err := NotificationPayload("p", Update{ID: "u"}); err != nil {
		t.Fatal(err)
	}
}
