package alerting

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func retryFixture(t *testing.T, status int) (*Store, *Service, *Dispatcher, *int32) {
	t.Helper()
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(status)
	}))
	t.Cleanup(server.Close)

	store := NewStore(NewMemoryStore(), "token", "/doctor/v1/alerts")
	ctx := context.Background()
	if err := store.PutReceiverConfig(ctx, ReceiverConfig{
		Receivers:       []Receiver{{Name: "hook", Type: "webhook", URL: server.URL}},
		DefaultReceiver: "hook",
	}); err != nil {
		t.Fatalf("PutReceiverConfig: %v", err)
	}
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	service := &Service{Store: store, DefaultTenant: "default", DeliveryEnabled: true, Now: func() time.Time { return now }}
	dispatcher := &Dispatcher{Store: store, Client: server.Client(), URLPolicy: allowLoopbackDeliveryPolicy(), Now: func() time.Time { return now }, Owner: "test"}
	if _, err := service.IngestGuardian(ctx, "default", GuardianAlert{
		Event: "partition.failing", Partition: "payments", Status: "firing",
		Severity: "critical", Summary: "failing", FiredAt: now,
	}, ""); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	return store, service, dispatcher, &calls
}

func TestDeliveryRetryBackoffAndExhaustion(t *testing.T) {
	store, _, dispatcher, calls := retryFixture(t, http.StatusInternalServerError)

	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for attempt := 1; attempt <= defaultMaxAttempts; attempt++ {
		dispatcher.Now = func() time.Time { return base.Add(time.Duration(attempt) * 10 * time.Minute) }
		if err := dispatcher.DispatchOnce(context.Background()); err != nil {
			t.Fatalf("dispatch %d: %v", attempt, err)
		}
		records, err := store.ListOutboxAll(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(records) != 1 {
			t.Fatalf("records after attempt %d = %d", attempt, len(records))
		}
		record := records[0]
		if record.Attempts != attempt {
			t.Fatalf("attempts = %d, want %d", record.Attempts, attempt)
		}
		if attempt < defaultMaxAttempts {
			if record.Status != "pending" || record.NextAttempt.IsZero() {
				t.Fatalf("attempt %d record = %+v", attempt, record)
			}
		} else if record.Status != "failed" {
			t.Fatalf("final record = %+v", record)
		}
	}
	if *calls != defaultMaxAttempts {
		t.Fatalf("webhook calls = %d, want %d", *calls, defaultMaxAttempts)
	}
}

func TestDeliveryDropsStaleReceiver(t *testing.T) {
	store, _, dispatcher, _ := retryFixture(t, http.StatusOK)
	ctx := context.Background()
	if err := store.PutReceiverConfig(ctx, ReceiverConfig{Receivers: []Receiver{{Name: "other", Type: "webhook", URL: "http://example"}}}); err != nil {
		t.Fatal(err)
	}
	if err := dispatcher.DispatchOnce(ctx); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	records, err := store.ListOutboxAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 0 {
		t.Fatalf("stale record was not dropped: %+v", records)
	}
}

func TestDeliveryDeletesAckedAlert(t *testing.T) {
	store, service, dispatcher, _ := retryFixture(t, http.StatusOK)
	ctx := context.Background()
	alerts, err := store.ListAlerts(ctx, "default", "payments")
	if err != nil || len(alerts) != 1 {
		t.Fatalf("alerts = %+v, %v", alerts, err)
	}
	if _, err := service.Ack(ctx, "default", "payments", alerts[0].Fingerprint, "tester", true); err != nil {
		t.Fatalf("ack: %v", err)
	}
	if err := dispatcher.DispatchOnce(ctx); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	records, err := store.ListOutboxAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 0 {
		t.Fatalf("acked alert was delivered: %+v", records)
	}
}
