package alerting

import (
	"context"
	"testing"
)

func TestDefaultReceiverConfigUsesFCB(t *testing.T) {
	ctx := context.Background()
	store := NewStore(NewMemoryStore(), "token", "/doctor/v1/alerts")
	store.DefaultReceiver = DefaultFCBReceiverName

	cfg, err := store.GetReceiverConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("built-in config is invalid: %v", err)
	}
	if cfg.DefaultReceiver != DefaultFCBReceiverName {
		t.Fatalf("DefaultReceiver = %q, want %q", cfg.DefaultReceiver, DefaultFCBReceiverName)
	}
	if len(cfg.Receivers) != 1 {
		t.Fatalf("Receivers = %#v, want one built-in receiver", cfg.Receivers)
	}
	receiver := cfg.Receivers[0]
	if receiver.Name != DefaultFCBReceiverName || receiver.Type != "fcb" {
		t.Fatalf("built-in receiver = %#v, want fcb", receiver)
	}
	if receiver.Target != "" {
		t.Fatalf("built-in receiver target = %q, want the backend default", receiver.Target)
	}

	routing, err := store.GetPartitionRouting(ctx, "default", "payments")
	if err != nil {
		t.Fatal(err)
	}
	if routing.DefaultReceiver != DefaultFCBReceiverName {
		t.Fatalf("partition fallback DefaultReceiver = %q, want %q", routing.DefaultReceiver, DefaultFCBReceiverName)
	}
	if len(routing.Receivers) != 1 || routing.Receivers[0].Name != DefaultFCBReceiverName {
		t.Fatalf("partition fallback receivers = %#v", routing.Receivers)
	}
}

func TestDefaultReceiverConfigCanBeRenamed(t *testing.T) {
	ctx := context.Background()
	store := NewStore(NewMemoryStore(), "token", "/doctor/v1/alerts")
	store.DefaultReceiver = "mobile"

	cfg, err := store.GetReceiverConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultReceiver != "mobile" || len(cfg.Receivers) != 1 || cfg.Receivers[0].Name != "mobile" {
		t.Fatalf("renamed default = %#v", cfg)
	}
}

func TestDefaultReceiverConfigCanBeDisabled(t *testing.T) {
	ctx := context.Background()
	store := NewStore(NewMemoryStore(), "token", "/doctor/v1/alerts")

	cfg, err := store.GetReceiverConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultReceiver != "" || len(cfg.Receivers) != 0 {
		t.Fatalf("disabled default = %#v, want an empty config", cfg)
	}

	routing, err := store.GetPartitionRouting(ctx, "default", "payments")
	if err != nil {
		t.Fatal(err)
	}
	if routing.DefaultReceiver != "" || len(routing.Receivers) != 0 {
		t.Fatalf("disabled partition fallback = %#v", routing)
	}
}

func TestStoredReceiverConfigOverridesBuiltInDefault(t *testing.T) {
	ctx := context.Background()
	store := NewStore(NewMemoryStore(), "token", "/doctor/v1/alerts")
	store.DefaultReceiver = DefaultFCBReceiverName
	if err := store.PutReceiverConfig(ctx, ReceiverConfig{
		Receivers:       []Receiver{{Name: "legacy", Type: "slack", URL: "https://example.invalid"}},
		DefaultReceiver: "legacy",
	}); err != nil {
		t.Fatal(err)
	}

	cfg, err := store.GetReceiverConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultReceiver != "legacy" || len(cfg.Receivers) != 1 || cfg.Receivers[0].Name != "legacy" {
		t.Fatalf("stored config should override the built-in default: %#v", cfg)
	}
}
