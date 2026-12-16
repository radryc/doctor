package alerting

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func tierAOutboxEvent(t *testing.T, id string, receiver string, event Event) (*Store, OutboxRecord) {
	t.Helper()
	store := NewStore(NewMemoryStore(), "token", "/doctor/v1/alerts")
	payload, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	record := OutboxRecord{
		ID:          id,
		Kind:        EventKindIncident,
		SubjectID:   event.ID,
		Tenant:      "default",
		Partition:   "payments",
		Channel:     receiver,
		Status:      "pending",
		Payload:     payload,
		CreatedAt:   time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC),
		Attempts:    0,
		Fingerprint: "",
	}
	if err := store.PutOutbox(context.Background(), record); err != nil {
		t.Fatalf("put outbox: %v", err)
	}
	return store, record
}

func tierARouting(receivers ...Receiver) func(string, string) (outboxRoutingEntry, error) {
	return func(string, string) (outboxRoutingEntry, error) {
		entry := outboxRoutingEntry{cfg: &PartitionRouting{}, receivers: map[string]Receiver{}}
		for _, receiver := range receivers {
			entry.receivers[receiver.Name] = receiver
		}
		return entry, nil
	}
}

func tierAPendingRecord(t *testing.T, store *Store, record OutboxRecord) OutboxRecord {
	t.Helper()
	got, err := store.GetOutbox(context.Background(), record.Tenant, record.Partition, record.ID)
	if err != nil {
		t.Fatalf("get outbox: %v", err)
	}
	return *got
}

func TestDeliverClaimedEventRoutingError(t *testing.T) {
	store, record := tierAOutboxEvent(t, "evt-routing", "hook", testEvent())
	dispatcher := &Dispatcher{Store: store}
	dispatcher.deliverClaimedEvent(context.Background(), record, time.Now(), func(string, string) (outboxRoutingEntry, error) {
		return outboxRoutingEntry{}, context.DeadlineExceeded
	})
	got := tierAPendingRecord(t, store, record)
	if got.Status != "failed" || got.LastError == "" {
		t.Fatalf("record = %+v", got)
	}
}

func TestDeliverClaimedEventStaleReceiver(t *testing.T) {
	store, record := tierAOutboxEvent(t, "evt-stale", "gone", testEvent())
	dispatcher := &Dispatcher{Store: store}
	dispatcher.deliverClaimedEvent(context.Background(), record, time.Now(), tierARouting(Receiver{Name: "other", Type: "webhook"}))
	if _, err := store.GetOutbox(context.Background(), record.Tenant, record.Partition, record.ID); err == nil {
		t.Fatal("stale record was not deleted")
	}
}

func TestDeliverClaimedEventInvalidPayload(t *testing.T) {
	store, record := tierAOutboxEvent(t, "evt-bad", "hook", testEvent())
	record.Payload = []byte("{")
	if err := store.PutOutbox(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	dispatcher := &Dispatcher{Store: store}
	dispatcher.deliverClaimedEvent(context.Background(), record, time.Now(), tierARouting(Receiver{Name: "hook", Type: "webhook"}))
	got := tierAPendingRecord(t, store, record)
	if got.Status != "failed" || got.LastError == "" {
		t.Fatalf("record = %+v", got)
	}
}

func TestDeliverClaimedEventUnsupportedReceiver(t *testing.T) {
	store, record := tierAOutboxEvent(t, "evt-unsupported", "pd", testEvent())
	dispatcher := &Dispatcher{Store: store}
	dispatcher.deliverClaimedEvent(context.Background(), record, time.Now(), tierARouting(Receiver{Name: "pd", Type: "pagerduty"}))
	if _, err := store.GetOutbox(context.Background(), record.Tenant, record.Partition, record.ID); err == nil {
		t.Fatal("unsupported record was not deleted")
	}
}

func TestDeliverClaimedEventSuccess(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	store, record := tierAOutboxEvent(t, "evt-ok", "hook", testEvent())
	dispatcher := &Dispatcher{Store: store, Client: server.Client(), URLPolicy: allowLoopbackDeliveryPolicy()}
	dispatcher.deliverClaimedEvent(context.Background(), record, time.Now(), tierARouting(Receiver{Name: "hook", Type: "webhook", URL: server.URL}))
	if calls != 1 {
		t.Fatalf("calls = %d", calls)
	}
	if _, err := store.GetOutbox(context.Background(), record.Tenant, record.Partition, record.ID); err == nil {
		t.Fatal("delivered record was not deleted")
	}
}

func TestDeliverClaimedEventFailureRetriesThenFails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	store, record := tierAOutboxEvent(t, "evt-fail", "hook", testEvent())
	dispatcher := &Dispatcher{Store: store, Client: server.Client(), URLPolicy: allowLoopbackDeliveryPolicy(), Now: func() time.Time {
		return time.Date(2026, 1, 1, 12, 5, 0, 0, time.UTC)
	}}
	routing := tierARouting(Receiver{Name: "hook", Type: "webhook", URL: server.URL})

	dispatcher.deliverClaimedEvent(context.Background(), record, time.Now(), routing)
	got := tierAPendingRecord(t, store, record)
	if got.Attempts != 1 || got.Status != "pending" || got.NextAttempt.IsZero() {
		t.Fatalf("first failure record = %+v", got)
	}

	// Push the record to the edge of the retry budget.
	got.Attempts = defaultMaxAttempts - 1
	if err := store.PutOutbox(context.Background(), got); err != nil {
		t.Fatal(err)
	}
	dispatcher.deliverClaimedEvent(context.Background(), got, time.Now(), routing)
	final := tierAPendingRecord(t, store, got)
	if final.Status != "failed" || !final.NextAttempt.IsZero() || final.Attempts != defaultMaxAttempts {
		t.Fatalf("final record = %+v", final)
	}
}

func TestIncidentCapable(t *testing.T) {
	if !IncidentCapable("teams") {
		t.Fatal("teams should be incident capable")
	}
	if IncidentCapable("pagerduty") {
		t.Fatal("pagerduty should not be incident capable")
	}
}
