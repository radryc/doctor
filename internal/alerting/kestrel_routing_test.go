package alerting

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/delivery"
)

func TestApplySeverityRoutingSplitsKestrelAndFCB(t *testing.T) {
	cfg := &PartitionRouting{Receivers: []Receiver{
		{Name: "fb", Type: "fcb"},
		{Name: "kes", Type: "kestrel"},
		{Name: "chat", Type: "slack"},
	}}

	warning := Alert{Severity: "warning"}
	got := applySeverityRouting(cfg, warning, []string{"fb", "chat"}, true)
	if !sameStrings(got, []string{"chat", "kes"}) {
		t.Fatalf("warning routing = %#v", got)
	}

	critical := Alert{Severity: "critical"}
	got = applySeverityRouting(cfg, critical, []string{"fb", "kes", "chat"}, true)
	if !sameStrings(got, []string{"fb", "chat"}) {
		t.Fatalf("critical routing = %#v", got)
	}

	// Without Kestrel the routing is unchanged.
	if got := applySeverityRouting(cfg, warning, []string{"fb"}, false); !sameStrings(got, []string{"fb"}) {
		t.Fatalf("disabled routing = %#v", got)
	}

	// Explicit receiver filters override the transport default, in both
	// directions.
	override := &PartitionRouting{Receivers: []Receiver{
		{Name: "fb", Type: "fcb", Severities: []string{"warning"}},
		{Name: "kes", Type: "kestrel", Severities: []string{"critical"}},
	}}
	if got := applySeverityRouting(override, warning, []string{"fb"}, true); !sameStrings(got, []string{"fb"}) {
		t.Fatalf("explicit fcb warning routing = %#v", got)
	}
	if got := applySeverityRouting(override, critical, []string{"kes"}, true); !sameStrings(got, []string{"kes"}) {
		t.Fatalf("explicit kestrel critical routing = %#v", got)
	}
}

func TestDispatcherReceiverAllowsSeverityPolicy(t *testing.T) {
	dispatcher := &Dispatcher{Kestrel: delivery.KestrelConfig{Enabled: true}}
	fcb := Receiver{Name: "fb", Type: "fcb"}
	kestrel := Receiver{Name: "kes", Type: "kestrel"}

	if dispatcher.receiverAllows(fcb, "warning") {
		t.Fatal("fcb should not page for warning alerts when Kestrel is enabled")
	}
	if !dispatcher.receiverAllows(fcb, "critical") {
		t.Fatal("fcb should page for critical alerts")
	}
	if !dispatcher.receiverAllows(kestrel, "warning") {
		t.Fatal("kestrel should record warning alerts")
	}
	if dispatcher.receiverAllows(kestrel, "critical") {
		t.Fatal("kestrel should not record critical alerts")
	}

	// An explicit severity filter wins over the transport defaults.
	override := Receiver{Name: "fb", Type: "fcb", Severities: []string{"warning"}}
	if !dispatcher.receiverAllows(override, "warning") {
		t.Fatal("explicit fcb severities should be honored")
	}
}

func TestBuildOutboxRoutesNonCriticalToKestrel(t *testing.T) {
	ctx := context.Background()
	store := NewStore(NewMemoryStore(), "token", "/doctor/v1/alerts")
	if err := store.PutPartitionRouting(ctx, "default", "payments", PartitionRouting{
		Receivers:       []Receiver{{Name: "fb", Type: "fcb"}},
		DefaultReceiver: "fb",
	}); err != nil {
		t.Fatal(err)
	}
	service := &Service{Store: store, DefaultTenant: "default", DeliveryEnabled: true, KestrelEnabled: true}

	warning, err := service.buildOutbox(ctx, Alert{
		Tenant: "default", Partition: "payments", Severity: "warning",
		Fingerprint: "fp-warning", Source: "guardian", Labels: map[string]string{"alertname": "GuardianPartitionAttention"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(warning) != 1 || warning[0].Channel != "kestrel" {
		t.Fatalf("warning outbox = %#v", warning)
	}

	critical, err := service.buildOutbox(ctx, Alert{
		Tenant: "default", Partition: "payments", Severity: "critical",
		Fingerprint: "fp-critical", Source: "guardian", Labels: map[string]string{"alertname": "GuardianPartitionError"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(critical) != 1 || critical[0].Channel != "fb" {
		t.Fatalf("critical outbox = %#v", critical)
	}
}

func TestDispatchRoutesBySeverityEndToEnd(t *testing.T) {
	ctx := context.Background()
	var (
		kestrelBodies []string
		fcmBodies     []string
	)
	kestrelServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		kestrelBodies = append(kestrelBodies, string(body))
		w.WriteHeader(http.StatusCreated)
	}))
	defer kestrelServer.Close()
	fcmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		fcmBodies = append(fcmBodies, string(body))
		w.WriteHeader(http.StatusOK)
	}))
	defer fcmServer.Close()

	store := NewStore(NewMemoryStore(), "token", "/doctor/v1/alerts")
	if err := store.PutPartitionRouting(ctx, "default", "payments", PartitionRouting{
		Receivers:       []Receiver{{Name: "fb", Type: "fcb", URL: fcmServer.URL}},
		DefaultReceiver: "fb",
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	service := &Service{Store: store, DefaultTenant: "default", DeliveryEnabled: true, KestrelEnabled: true, Now: func() time.Time { return now }}
	dispatcher := &Dispatcher{
		Store:     store,
		Client:    kestrelServer.Client(),
		URLPolicy: allowLoopbackDeliveryPolicy(),
		Now:       func() time.Time { return now },
		Owner:     "test",
		Kestrel:   delivery.KestrelConfig{Enabled: true, BaseURL: kestrelServer.URL, Project: "ops", Token: "machine"},
	}

	if _, err := service.IngestGuardian(ctx, "default", GuardianAlert{
		Event: "GuardianPartitionAttention", Partition: "payments", Status: "firing",
		Severity: "warning", Summary: "needs attention", FiredAt: now,
	}, ""); err != nil {
		t.Fatal(err)
	}
	if err := dispatcher.DispatchOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(kestrelBodies) != 1 || len(fcmBodies) != 0 {
		t.Fatalf("warning delivery: kestrel=%d fcm=%d", len(kestrelBodies), len(fcmBodies))
	}
	if !strings.Contains(kestrelBodies[0], "GuardianPartitionAttention") {
		t.Fatalf("kestrel body = %s", kestrelBodies[0])
	}

	if _, err := service.IngestGuardian(ctx, "default", GuardianAlert{
		Event: "GuardianPartitionError", Partition: "payments", Status: "firing",
		Severity: "critical", Summary: "failing", FiredAt: now,
	}, ""); err != nil {
		t.Fatal(err)
	}
	if err := dispatcher.DispatchOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(kestrelBodies) != 1 || len(fcmBodies) != 1 {
		t.Fatalf("critical delivery: kestrel=%d fcm=%d", len(kestrelBodies), len(fcmBodies))
	}
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
