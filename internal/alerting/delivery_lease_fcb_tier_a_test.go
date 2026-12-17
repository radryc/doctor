package alerting

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/delivery"
)

const tierADeliveryNow = "2026-07-01T10:00:00Z"

func tierADeliveryTime(t *testing.T) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, tierADeliveryNow)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func tierADeliveryFixture(t *testing.T, receiverURL, channel string) (*Store, *Dispatcher, Alert) {
	t.Helper()
	ctx := context.Background()
	store := NewStore(NewMemoryStore(), "token", "/doctor/v1/alerts")
	now := tierADeliveryTime(t)
	if err := store.PutPartitionRouting(ctx, "default", "payments", PartitionRouting{
		Receivers: []Receiver{
			{Name: "hook", Type: "webhook", URL: receiverURL},
			{Name: "other", Type: "webhook", URL: receiverURL},
		},
		DefaultReceiver: "hook",
	}); err != nil {
		t.Fatal(err)
	}
	alert := Alert{
		Fingerprint: "fp-1", ID: "fp-1", Tenant: "default", Partition: "payments",
		Source: "guardian", Status: StatusFiring, Severity: "critical",
		Labels: map[string]string{"alertname": "Down"}, Annotations: map[string]string{"summary": "down"},
		StartsAt: now, CreatedAt: now, UpdatedAt: now,
	}
	if err := store.SaveAlert(ctx, alert, nil); err != nil {
		t.Fatal(err)
	}
	dispatcher := &Dispatcher{
		Store: store, Client: &http.Client{Timeout: time.Second},
		URLPolicy: allowLoopbackDeliveryPolicy(),
		Now:       func() time.Time { return now }, Owner: "me",
		Logger: log.New(io.Discard, "", 0),
	}
	_ = channel
	return store, dispatcher, alert
}

func tierAPutAlertOutbox(t *testing.T, store *Store, id, fingerprint, channel string, now time.Time) OutboxRecord {
	t.Helper()
	record := OutboxRecord{
		ID: id, Tenant: "default", Partition: "payments", Fingerprint: fingerprint,
		Channel: channel, Status: "pending", CreatedAt: now,
	}
	if err := store.PutOutbox(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	return record
}

func TestDeliveryRecordSuccessAndDrops(t *testing.T) {
	ctx := context.Background()
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	// Successful delivery removes the record.
	store, dispatcher, _ := tierADeliveryFixture(t, server.URL, "hook")
	now := tierADeliveryTime(t)
	tierAPutAlertOutbox(t, store, "ok", "fp-1", "hook", now)
	if err := dispatcher.DispatchOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d", calls)
	}
	if _, err := store.GetOutbox(ctx, "default", "payments", "ok"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delivered record remains: %v", err)
	}

	// Acked alerts are dropped without sending.
	store, dispatcher, alert := tierADeliveryFixture(t, server.URL, "hook")
	alert.Acked = true
	if err := store.SaveAlert(ctx, alert, nil); err != nil {
		t.Fatal(err)
	}
	tierAPutAlertOutbox(t, store, "acked", "fp-1", "hook", now)
	if err := dispatcher.DispatchOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetOutbox(ctx, "default", "payments", "acked"); !errors.Is(err, ErrNotFound) {
		t.Fatal("acked record remains")
	}

	// Silenced alerts are dropped.
	store, dispatcher, alert = tierADeliveryFixture(t, server.URL, "hook")
	alert.SilenceIDs = []string{"sil-1"}
	if err := store.SaveAlert(ctx, alert, nil); err != nil {
		t.Fatal(err)
	}
	tierAPutAlertOutbox(t, store, "silenced", "fp-1", "hook", now)
	if err := dispatcher.DispatchOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetOutbox(ctx, "default", "payments", "silenced"); !errors.Is(err, ErrNotFound) {
		t.Fatal("silenced record remains")
	}

	// Stale receivers are dropped.
	store, dispatcher, _ = tierADeliveryFixture(t, server.URL, "gone")
	tierAPutAlertOutbox(t, store, "stale", "fp-1", "gone", now)
	if err := dispatcher.DispatchOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetOutbox(ctx, "default", "payments", "stale"); !errors.Is(err, ErrNotFound) {
		t.Fatal("stale record remains")
	}

	// Missing alert state marks the record failed.
	store, dispatcher, _ = tierADeliveryFixture(t, server.URL, "hook")
	tierAPutAlertOutbox(t, store, "missing", "missing-fp", "hook", now)
	if err := dispatcher.DispatchOnce(ctx); err != nil {
		t.Fatal(err)
	}
	record, err := store.GetOutbox(ctx, "default", "payments", "missing")
	if err != nil {
		t.Fatal(err)
	}
	if record.Status != "failed" || !strings.Contains(record.LastError, "alert not found") {
		t.Fatalf("missing record = %#v", record)
	}

	// Routing errors are recorded and retried.
	store, dispatcher, _ = tierADeliveryFixture(t, server.URL, "hook")
	tierAWriteFile(t, store, store.routingPath("default", "payments"), "receivers: nope")
	tierAPutAlertOutbox(t, store, "routing", "fp-1", "hook", now)
	if err := dispatcher.DispatchOnce(ctx); err != nil {
		t.Fatal(err)
	}
	record, err = store.GetOutbox(ctx, "default", "payments", "routing")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(record.LastError, "routing config") {
		t.Fatalf("routing record = %#v", record)
	}
}

func TestDeliveryRecordClaimAndFailure(t *testing.T) {
	ctx := context.Background()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	now := tierADeliveryTime(t)

	store, dispatcher, _ := tierADeliveryFixture(t, server.URL, "hook")

	// Another replica's unexpired claim prevents delivery.
	claimed := tierAPutAlertOutbox(t, store, "claimed", "fp-1", "hook", now)
	claimed.ClaimedBy = "other"
	claimed.ClaimedUntil = now.Add(time.Hour)
	if err := store.PutOutbox(ctx, claimed); err != nil {
		t.Fatal(err)
	}
	dispatcher.deliverRecord(ctx, claimed, now, "me", func(string, string) (outboxRoutingEntry, error) {
		return outboxRoutingEntry{receivers: map[string]Receiver{}}, nil
	})
	record, err := store.GetOutbox(ctx, "default", "payments", "claimed")
	if err != nil {
		t.Fatal(err)
	}
	if record.Attempts != 0 || record.ClaimedBy != "other" {
		t.Fatalf("claim stolen: %#v", record)
	}

	// A failing webhook schedules a retry.
	tierAPutAlertOutbox(t, store, "fail", "fp-1", "hook", now)
	if err := dispatcher.DispatchOnce(ctx); err != nil {
		t.Fatal(err)
	}
	record, err = store.GetOutbox(ctx, "default", "payments", "fail")
	if err != nil {
		t.Fatal(err)
	}
	if record.Attempts != 1 || record.Status != "pending" || record.NextAttempt.IsZero() {
		t.Fatalf("failure record = %#v", record)
	}
}

func TestDispatcherHelpers(t *testing.T) {
	ctx := context.Background()
	store, dispatcher, _ := tierADeliveryFixture(t, "http://example", "hook")

	// Run dispatches once then exits on a cancelled context.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	dispatcher.Run(cancelled)

	// ensurePendingIndex is idempotent.
	dispatcher.ensurePendingIndex(ctx)
	dispatcher.ensurePendingIndex(ctx)

	// Owner defaults to hostname/pid and honours an explicit owner.
	if owner := dispatcher.owner(); owner != "me" {
		t.Fatalf("owner = %q", owner)
	}
	dispatcher.Owner = ""
	if owner := dispatcher.owner(); !strings.Contains(owner, "/") {
		t.Fatalf("default owner = %q", owner)
	}

	// Explicit registry override is used.
	dispatcher.Receivers = delivery.DefaultRegistry()
	if dispatcher.registry() == nil {
		t.Fatal("registry override not honoured")
	}

	// Reconcile failure is logged but does not stop dispatch.
	failing, fail, base := tierAFailingStore(t)
	if err := NewStore(base, "token", "/doctor/v1/alerts").PutOutbox(ctx, OutboxRecord{ID: "x", Tenant: "t", Partition: "p"}); err != nil {
		t.Fatal(err)
	}
	fail.upsertErr = errors.New("boom")
	failingDispatcher := &Dispatcher{Store: failing, Logger: log.New(io.Discard, "", 0)}
	failingDispatcher.ensurePendingIndex(ctx)

	// alertMessage includes Value and skips reserved labels.
	alert := Alert{
		Fingerprint: "fp", Tenant: "default", Partition: "payments", Source: "guardian",
		Status: StatusFiring, Severity: "critical", Value: "42",
		Labels:      map[string]string{"alertname": "Down", "severity": "critical", "partition": "payments", "service": "checkout"},
		Annotations: map[string]string{"summary": "down", "guardian.url": "https://example/1"},
		StartsAt:    tierADeliveryTime(t),
	}
	message := alertMessage(alert)
	if message.Title != "Down" || message.URL != "https://example/1" {
		t.Fatalf("message = %#v", message)
	}
	found := false
	for _, field := range message.Fields {
		if field.Label == "Value" && field.Value == "42" {
			found = true
		}
		if field.Label == "severity" || field.Label == "partition" || field.Label == "alertname" {
			t.Fatalf("reserved label leaked: %#v", field)
		}
	}
	if !found {
		t.Fatalf("value field missing: %#v", message.Fields)
	}
	_ = store
}

func TestFCBAckBranches(t *testing.T) {
	api, store := testAPI(t)
	now := time.Now().UTC()
	alert := Alert{
		Fingerprint: "fp-ack", ID: "fp-ack", Tenant: "default", Partition: "payments",
		Source: "guardian", Status: StatusFiring, Severity: "critical",
		Labels: map[string]string{"alertname": "Down"}, StartsAt: now, CreatedAt: now, UpdatedAt: now,
	}
	if err := store.SaveAlert(context.Background(), alert, nil); err != nil {
		t.Fatal(err)
	}

	// Method guard.
	rec := tierAReq(t, api, http.MethodGet, "/v1/alerts/intake/fcb/ack", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("fcb GET = %d", rec.Code)
	}

	// Disabled callback.
	api.AllowAll = false
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/intake/fcb/ack", []byte(`{}`))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("disabled fcb = %d", rec.Code)
	}
	api.AllowAll = true

	// Invalid JSON and bad action/alert id.
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/intake/fcb/ack", []byte(`{`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad JSON = %d", rec.Code)
	}
	for _, body := range []map[string]any{
		{"action": "maybe", "alertId": "x"},
		{"action": "ack"},
	} {
		rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/intake/fcb/ack", body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid body %#v = %d", body, rec.Code)
		}
	}

	// Unknown alert -> 404.
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/intake/fcb/ack", map[string]any{"action": "ack", "alertId": "missing"})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown alert = %d", rec.Code)
	}

	// Tenant scan (no partition), actor from device name, ack.
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/intake/fcb/ack", map[string]any{
		"action": "ack", "alertId": "fp-ack", "tenant": "default", "deviceName": "pixel",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("tenant scan ack = %d %s", rec.Code, rec.Body.String())
	}
	updated, err := store.GetAlert(context.Background(), "default", "payments", "fp-ack")
	if err != nil || !updated.Acked {
		t.Fatalf("alert not acked: %#v err=%v", updated, err)
	}

	// Incident callback results.
	api.AckIncident = func(context.Context, string, string, string, bool) (bool, error) {
		return false, errors.New("incident boom")
	}
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/intake/fcb/ack", map[string]any{"action": "ack", "alertId": "inc-1", "kind": EventKindIncident})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("incident error = %d", rec.Code)
	}
	api.AckIncident = func(context.Context, string, string, string, bool) (bool, error) { return false, nil }
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/intake/fcb/ack", map[string]any{"action": "ack", "alertId": "inc-1", "kind": EventKindIncident})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("incident missing = %d", rec.Code)
	}
	api.AckIncident = func(context.Context, string, string, string, bool) (bool, error) { return true, nil }
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/intake/fcb/ack", map[string]any{"action": "nack", "alertId": "inc-1", "kind": EventKindIncident})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("incident ack = %d", rec.Code)
	}

	// Store failure during tenant lookup.
	failing, fail, _ := tierAFailingStore(t)
	fail.listErr[failing.Root+"/state/default"] = errors.New("boom")
	api.Store = failing
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/intake/fcb/ack", map[string]any{"action": "ack", "alertId": "fp-ack", "tenant": "default"})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("store error = %d", rec.Code)
	}
}

func TestLeaseManagerBranches(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	files := NewMemoryStore()
	manager := NewLeaseManager(files, "token", "/leases/shard-0", "owner-a", 0, 0, 0, log.New(io.Discard, "", 0))
	manager.Now = func() time.Time { return now }
	if manager.TTL != 30*time.Second || manager.Renew != 10*time.Second {
		t.Fatalf("defaults = %#v", manager)
	}
	if !manager.TryAcquire(ctx) {
		t.Fatal("first acquire failed")
	}
	if ok, err := manager.tryAcquire(ctx); err != nil || !ok {
		t.Fatalf("renewal failed: %v %v", ok, err)
	}

	// A different owner cannot take an unexpired lease.
	other := NewLeaseManager(files, "token", "/leases/shard-0", "owner-b", 0, time.Hour, time.Minute, log.New(io.Discard, "", 0))
	other.Now = func() time.Time { return now }
	if other.TryAcquire(ctx) {
		t.Fatal("unexpired lease stolen")
	}

	// An expired lease is taken over.
	later := now.Add(2 * time.Hour)
	other.Now = func() time.Time { return later }
	if !other.TryAcquire(ctx) {
		t.Fatal("expired lease not taken over")
	}

	// Malformed lease documents are ignored.
	tierAWriteFile(t, NewStore(files, "token", "/leases"), "/leases/bad", "{")
	bad := NewLeaseManager(files, "token", "/leases/bad", "owner", 0, time.Hour, time.Minute, nil)
	bad.Now = func() time.Time { return now }
	if bad.TryAcquire(ctx) {
		t.Fatal("malformed lease acquired")
	}

	// Read errors surface through tryAcquire.
	_, fail, _ := tierAFailingStore(t)
	fail.readErr["/leases/shard-0"] = errors.New("boom")
	failing := NewLeaseManager(fail, "token", "/leases/shard-0", "owner", 0, time.Hour, time.Minute, log.New(io.Discard, "", 0))
	if _, err := failing.tryAcquire(ctx); err == nil {
		t.Fatal("expected read error")
	}

	// Write conflicts surface as lease conflicts.
	_, conflictFiles, _ := tierAFailingStore(t)
	conflictFiles.upsertErr = errors.New("conflict")
	conflict := NewLeaseManager(conflictFiles, "token", "/leases/new", "owner", 0, time.Hour, time.Minute, nil)
	if _, err := conflict.tryAcquire(ctx); !errors.Is(err, ErrLeaseConflict) {
		t.Fatalf("expected lease conflict, got %v", err)
	}

	// Run exits when the context is already cancelled.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	manager.Run(cancelled, func(context.Context) { t.Fatal("leader callback should not run") })

	// Run clears leadership when the context is cancelled inside the callback.
	manager.Now = func() time.Time { return later.Add(3 * time.Hour) }
	runCtx, stopRun := context.WithCancel(ctx)
	manager.Run(runCtx, func(context.Context) { stopRun() })
	if manager.Leader() {
		t.Fatal("leader flag should clear after Run")
	}

	if got := ShardFor("t", "p", "g", 1); got != 0 {
		t.Fatalf("shard for count 1 = %d", got)
	}
	if got := ShardFor("t", "p", "g", 4); got < 0 || got >= 4 {
		t.Fatalf("shard = %d", got)
	}
}
