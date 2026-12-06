package config

import (
	"os"
	"testing"
	"time"
)

func TestLoadRulesEnabledByDefault(t *testing.T) {
	t.Setenv("DOCTOR_RULES_ENABLED", "")

	cfg := LoadRules("doctor-rules")
	if !cfg.Enabled {
		t.Fatal("LoadRules() Enabled = false, want true by default")
	}
	if cfg.HTTPAddr != ":18081" {
		t.Fatalf("HTTPAddr = %q, want :18081", cfg.HTTPAddr)
	}
}

func TestLoadRulesHonorsDisableSwitch(t *testing.T) {
	t.Setenv("DOCTOR_RULES_ENABLED", "false")

	cfg := LoadRules("doctor-rules")
	if cfg.Enabled {
		t.Fatal("LoadRules() Enabled = true, want false when DOCTOR_RULES_ENABLED=false")
	}
}

func TestLoadSentinelFCBIsOptional(t *testing.T) {
	t.Setenv("DOCTOR_SENTINEL_FCB_BACKEND_URL", "")
	t.Setenv("DOCTOR_SENTINEL_FCB_ENABLED", "")
	t.Setenv("DOCTOR_SENTINEL_FCB_WEBHOOK_SECRET", "")
	t.Setenv("DOCTOR_SENTINEL_FCB_ACK_SECRET", "")
	t.Setenv("DOCTOR_SENTINEL_FCB_DEFAULT_TOPIC", "")
	t.Setenv("DOCTOR_SENTINEL_FCB_TIMEOUT", "")
	t.Setenv("DOCTOR_FCB_BACKEND_URL", "")
	t.Setenv("DOCTOR_FCB_ENABLED", "")
	t.Setenv("DOCTOR_FCB_WEBHOOK_SECRET", "")
	t.Setenv("DOCTOR_FCB_ACK_SECRET", "")
	t.Setenv("DOCTOR_FCB_DEFAULT_TOPIC", "")
	t.Setenv("DOCTOR_FCB_TIMEOUT", "")

	cfg := LoadSentinel("doctor-sentinel")
	if cfg.FCBEnabled {
		t.Fatal("FCBEnabled = true, want false when no backend URL is configured")
	}
	if cfg.FCBDefaultTopic != "" {
		t.Fatalf("FCBDefaultTopic = %q, want empty", cfg.FCBDefaultTopic)
	}
	if cfg.FCBAckSecret != "" {
		t.Fatalf("FCBAckSecret = %q, want empty", cfg.FCBAckSecret)
	}
	if cfg.FCBTimeout != 10*time.Second {
		t.Fatalf("FCBTimeout = %v", cfg.FCBTimeout)
	}
}

func TestLoadSentinelFCBEnablesWithBackendURL(t *testing.T) {
	t.Setenv("DOCTOR_SENTINEL_FCB_BACKEND_URL", "http://doctor-fcm-bridge:8080/webhook")
	t.Setenv("DOCTOR_SENTINEL_FCB_ENABLED", "")
	t.Setenv("DOCTOR_SENTINEL_FCB_WEBHOOK_SECRET", "shared-secret")
	t.Setenv("DOCTOR_SENTINEL_FCB_ACK_SECRET", "")
	t.Setenv("DOCTOR_SENTINEL_FCB_DEFAULT_TOPIC", "doctor-alerts")
	t.Setenv("DOCTOR_SENTINEL_FCB_TIMEOUT", "3s")

	cfg := LoadSentinel("doctor-sentinel")
	if !cfg.FCBEnabled {
		t.Fatal("FCBEnabled = false, want true when a backend URL is configured")
	}
	if cfg.FCBBackendURL != "http://doctor-fcm-bridge:8080/webhook" {
		t.Fatalf("FCBBackendURL = %q", cfg.FCBBackendURL)
	}
	if cfg.FCBWebhookSecret != "shared-secret" {
		t.Fatalf("FCBWebhookSecret = %q", cfg.FCBWebhookSecret)
	}
	if cfg.FCBAckSecret != "shared-secret" {
		t.Fatalf("FCBAckSecret = %q, want webhook secret fallback", cfg.FCBAckSecret)
	}
	if cfg.FCBTimeout != 3*time.Second {
		t.Fatalf("FCBTimeout = %v", cfg.FCBTimeout)
	}
}

func TestLoadSentinelFCBAckSecretOverride(t *testing.T) {
	t.Setenv("DOCTOR_SENTINEL_FCB_WEBHOOK_SECRET", "shared-secret")
	t.Setenv("DOCTOR_SENTINEL_FCB_ACK_SECRET", "ack-secret")

	cfg := LoadSentinel("doctor-sentinel")
	if cfg.FCBAckSecret != "ack-secret" {
		t.Fatalf("FCBAckSecret = %q, want explicit override", cfg.FCBAckSecret)
	}
}

func TestLoadSentinelFCBAliasEnv(t *testing.T) {
	t.Setenv("DOCTOR_SENTINEL_FCB_BACKEND_URL", "")
	t.Setenv("DOCTOR_SENTINEL_FCB_ENABLED", "")
	t.Setenv("DOCTOR_SENTINEL_FCB_WEBHOOK_SECRET", "")
	t.Setenv("DOCTOR_SENTINEL_FCB_DEFAULT_TOPIC", "")
	t.Setenv("DOCTOR_SENTINEL_FCB_TIMEOUT", "")
	t.Setenv("DOCTOR_FCB_ENABLED", "")
	t.Setenv("DOCTOR_FCB_DEFAULT_TOPIC", "")
	t.Setenv("DOCTOR_FCB_TIMEOUT", "")
	t.Setenv("DOCTOR_FCB_BACKEND_URL", "http://doctor-fcm-bridge:8080/webhook")
	t.Setenv("DOCTOR_FCB_WEBHOOK_SECRET", "alias-secret")

	cfg := LoadSentinel("doctor-sentinel")
	if !cfg.FCBEnabled || cfg.FCBBackendURL != "http://doctor-fcm-bridge:8080/webhook" {
		t.Fatalf("FCB alias config = %#v", cfg)
	}
	if cfg.FCBWebhookSecret != "alias-secret" {
		t.Fatalf("FCBWebhookSecret = %q", cfg.FCBWebhookSecret)
	}
}

func TestLoadSentinelKestrelIsOptional(t *testing.T) {
	t.Setenv("DOCTOR_SENTINEL_KESTREL_URL", "")
	t.Setenv("DOCTOR_SENTINEL_KESTREL_ENABLED", "")
	t.Setenv("DOCTOR_SENTINEL_KESTREL_TOKEN", "")
	t.Setenv("DOCTOR_SENTINEL_KESTREL_PROJECT", "")
	t.Setenv("DOCTOR_SENTINEL_KESTREL_PRINCIPAL", "")
	t.Setenv("DOCTOR_SENTINEL_KESTREL_TIMEOUT", "")
	t.Setenv("DOCTOR_KESTREL_URL", "")
	t.Setenv("DOCTOR_KESTREL_ENABLED", "")
	t.Setenv("DOCTOR_KESTREL_TOKEN", "")
	t.Setenv("DOCTOR_KESTREL_PROJECT", "")
	t.Setenv("DOCTOR_KESTREL_PRINCIPAL", "")
	t.Setenv("DOCTOR_KESTREL_TIMEOUT", "")
	t.Setenv("DOCTOR_SENTINEL_FCB_BACKEND_URL", "")
	t.Setenv("DOCTOR_SENTINEL_FCB_ENABLED", "")
	unsetEnv(t, "DOCTOR_SENTINEL_DEFAULT_RECEIVER")

	cfg := LoadSentinel("doctor-sentinel")
	if cfg.KestrelEnabled {
		t.Fatal("KestrelEnabled = true, want false when no URL is configured")
	}
	if cfg.KestrelProject != "ops" {
		t.Fatalf("KestrelProject = %q, want ops", cfg.KestrelProject)
	}
	if cfg.KestrelPrincipal != "doctor" {
		t.Fatalf("KestrelPrincipal = %q, want doctor", cfg.KestrelPrincipal)
	}
	if cfg.KestrelTimeout != 10*time.Second {
		t.Fatalf("KestrelTimeout = %v", cfg.KestrelTimeout)
	}
}

func TestLoadSentinelKestrelEnablesWithURL(t *testing.T) {
	t.Setenv("DOCTOR_SENTINEL_KESTREL_URL", "http://kestrel:8080")
	t.Setenv("DOCTOR_SENTINEL_KESTREL_ENABLED", "")
	t.Setenv("DOCTOR_SENTINEL_KESTREL_TOKEN", "machine-token")
	t.Setenv("DOCTOR_SENTINEL_KESTREL_PROJECT", "ops")
	t.Setenv("DOCTOR_SENTINEL_KESTREL_PRINCIPAL", "doctor-sentinel")
	t.Setenv("DOCTOR_SENTINEL_KESTREL_TIMEOUT", "3s")
	t.Setenv("DOCTOR_SENTINEL_FCB_BACKEND_URL", "")
	t.Setenv("DOCTOR_SENTINEL_FCB_ENABLED", "")
	unsetEnv(t, "DOCTOR_SENTINEL_DEFAULT_RECEIVER")

	cfg := LoadSentinel("doctor-sentinel")
	if !cfg.KestrelEnabled {
		t.Fatal("KestrelEnabled = false, want true when a URL is configured")
	}
	if cfg.DefaultReceiver != "kestrel" {
		t.Fatalf("DefaultReceiver = %q, want kestrel when FCB is disabled", cfg.DefaultReceiver)
	}
	if cfg.KestrelBaseURL != "http://kestrel:8080" || cfg.KestrelToken != "machine-token" {
		t.Fatalf("kestrel config = %#v", cfg)
	}
	if cfg.KestrelProject != "ops" || cfg.KestrelPrincipal != "doctor-sentinel" {
		t.Fatalf("kestrel identity = %#v", cfg)
	}
	if cfg.KestrelTimeout != 3*time.Second {
		t.Fatalf("KestrelTimeout = %v", cfg.KestrelTimeout)
	}
}

func unsetEnv(t *testing.T, key string) {
	t.Helper()
	previous, ok := os.LookupEnv(key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("unset %s: %v", key, err)
	}
	t.Cleanup(func() {
		if ok {
			_ = os.Setenv(key, previous)
		} else {
			_ = os.Unsetenv(key)
		}
	})
}

func TestLoadIngestRequiresAuthToken(t *testing.T) {
	t.Setenv("DOCTOR_PRIVACY_HMAC_KEY", "test-hmac-key")
	t.Setenv("DOCTOR_INGEST_AUTH_TOKEN", "")
	if _, err := LoadIngest("doctor-ingest"); err == nil {
		t.Fatal("LoadIngest() succeeded without DOCTOR_INGEST_AUTH_TOKEN")
	}
}

func TestLoadIngestAcceptsCollectorTokenFile(t *testing.T) {
	t.Setenv("DOCTOR_PRIVACY_HMAC_KEY", "test-hmac-key")
	t.Setenv("DOCTOR_INGEST_AUTH_TOKEN", "")
	t.Setenv("DOCTOR_INGEST_TOKENS_FILE", "/etc/doctor/ingest-tokens.yaml")
	cfg, err := LoadIngest("doctor-ingest")
	if err != nil {
		t.Fatalf("LoadIngest() error = %v", err)
	}
	if cfg.AuthTokensFile != "/etc/doctor/ingest-tokens.yaml" {
		t.Fatalf("AuthTokensFile = %q", cfg.AuthTokensFile)
	}
	if len(cfg.AllowedTenants) != 0 {
		t.Fatalf("AllowedTenants = %v, want no implicit default with a token file", cfg.AllowedTenants)
	}
}

func TestLoadIngestMTLSConfiguration(t *testing.T) {
	t.Setenv("DOCTOR_PRIVACY_HMAC_KEY", "test-hmac-key")
	t.Setenv("DOCTOR_INGEST_AUTH_TOKEN", "test-ingest-token")
	t.Setenv("DOCTOR_INGEST_MTLS_MODE", "require")
	t.Setenv("DOCTOR_INGEST_MTLS_CA_FILE", "/etc/doctor/collectors-ca.pem")
	t.Setenv("DOCTOR_HTTP_MTLS_MODE", "off")
	t.Setenv("DOCTOR_HTTP_MTLS_CA_FILE", "")

	cfg, err := LoadIngest("doctor-ingest")
	if err != nil {
		t.Fatalf("LoadIngest: %v", err)
	}
	if cfg.GRPCMTLSMode != "require" || cfg.GRPCMTLSCAFile != "/etc/doctor/collectors-ca.pem" {
		t.Fatalf("grpc mTLS = %q / %q", cfg.GRPCMTLSMode, cfg.GRPCMTLSCAFile)
	}
	if cfg.HTTPMTLSMode != "off" {
		t.Fatalf("http mTLS = %q, want explicit override", cfg.HTTPMTLSMode)
	}

	t.Setenv("DOCTOR_INGEST_MTLS_CA_FILE", "")
	if _, err := LoadIngest("doctor-ingest"); err == nil {
		t.Fatal("expected require mode without a CA file to fail")
	}
}

func TestLoadIngestUsesLowLatencyBufferDefaults(t *testing.T) {
	t.Setenv("DOCTOR_PRIVACY_HMAC_KEY", "test-hmac-key")
	t.Setenv("DOCTOR_INGEST_AUTH_TOKEN", "test-ingest-token")
	t.Setenv("DOCTOR_TRACE_BUFFER_FLUSH_INTERVAL", "")
	t.Setenv("DOCTOR_LOG_BUFFER_FLUSH_INTERVAL", "")
	t.Setenv("DOCTOR_METRIC_BUFFER_FLUSH_INTERVAL", "")
	t.Setenv("DOCTOR_TRACE_BUFFER_MAX_RECORDS", "")
	t.Setenv("DOCTOR_TRACE_BUFFER_MAX_BYTES", "")
	t.Setenv("DOCTOR_LOG_BUFFER_MAX_BYTES", "")
	t.Setenv("DOCTOR_METRIC_BUFFER_MAX_BYTES", "")

	cfg, err := LoadIngest("doctor-ingest")
	if err != nil {
		t.Fatalf("LoadIngest() error = %v", err)
	}

	if cfg.TraceBuffer.FlushInterval != 5*time.Second {
		t.Fatalf("trace flush interval = %v, want 5s", cfg.TraceBuffer.FlushInterval)
	}
	if cfg.LogBuffer.FlushInterval != 5*time.Second {
		t.Fatalf("log flush interval = %v, want 5s", cfg.LogBuffer.FlushInterval)
	}
	if cfg.MetricBuffer.FlushInterval != 5*time.Second {
		t.Fatalf("metric flush interval = %v, want 5s", cfg.MetricBuffer.FlushInterval)
	}
	if cfg.TraceBuffer.MaxRecords != 4096 {
		t.Fatalf("trace max records = %d, want 4096", cfg.TraceBuffer.MaxRecords)
	}
	if cfg.TraceBuffer.MaxBytes != 4<<20 {
		t.Fatalf("trace max bytes = %d, want %d", cfg.TraceBuffer.MaxBytes, 4<<20)
	}
	if cfg.LogBuffer.MaxBytes != 4<<20 {
		t.Fatalf("log max bytes = %d, want %d", cfg.LogBuffer.MaxBytes, 4<<20)
	}
	if cfg.MetricBuffer.MaxBytes != 4<<20 {
		t.Fatalf("metric max bytes = %d, want %d", cfg.MetricBuffer.MaxBytes, 4<<20)
	}
	if len(cfg.AllowedTenants) != 1 || cfg.AllowedTenants[0] != "default" {
		t.Fatalf("allowed tenants = %#v, want [default]", cfg.AllowedTenants)
	}
}

func TestLoadSentinelSecurityDefaults(t *testing.T) {
	t.Setenv("DOCTOR_SENTINEL_AUTH_ALLOW_ALL", "")
	t.Setenv("DOCTOR_SENTINEL_IDENTITY_SECRET", "sentinel-hmac")

	cfg := LoadSentinel("doctor-sentinel")
	if cfg.AuthAllowAll {
		t.Fatal("AuthAllowAll = true, want false by default")
	}
	if cfg.IdentityHMACSecret != "sentinel-hmac" {
		t.Fatalf("IdentityHMACSecret = %q, want sentinel-hmac", cfg.IdentityHMACSecret)
	}
}

func TestLoadQuerySecurityDefaults(t *testing.T) {
	t.Setenv("DOCTOR_BACKEND_ALLOW_PRIVATE", "")
	cfg := LoadQuery("doctor-query")
	if cfg.BackendAllowPrivate {
		t.Fatal("BackendAllowPrivate = true, want false by default")
	}
}

func TestLoadIngestDebugDisabledByDefault(t *testing.T) {
	t.Setenv("DOCTOR_PRIVACY_HMAC_KEY", "test-hmac-key")
	t.Setenv("DOCTOR_INGEST_AUTH_TOKEN", "test-ingest-token")
	t.Setenv("DOCTOR_DEBUG_ENABLED", "")

	cfg, err := LoadIngest("doctor-ingest")
	if err != nil {
		t.Fatalf("LoadIngest() error = %v", err)
	}
	if cfg.DebugEnabled {
		t.Fatal("DebugEnabled = true, want false by default")
	}

	t.Setenv("DOCTOR_DEBUG_ENABLED", "true")
	cfg, err = LoadIngest("doctor-ingest")
	if err != nil {
		t.Fatalf("LoadIngest() error = %v", err)
	}
	if !cfg.DebugEnabled {
		t.Fatal("DebugEnabled = false, want true when DOCTOR_DEBUG_ENABLED=true")
	}
}

func TestLoadSentinelDefaultReceiverDefaultsToFCB(t *testing.T) {
	key := "DOCTOR_SENTINEL_DEFAULT_RECEIVER"
	old, had := os.LookupEnv(key)
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(key, old)
			return
		}
		_ = os.Unsetenv(key)
	})
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}

	cfg := LoadSentinel("doctor-sentinel")
	if cfg.DefaultReceiver != "fcb" {
		t.Fatalf("DefaultReceiver = %q, want fcb", cfg.DefaultReceiver)
	}
}

func TestLoadSentinelDefaultReceiverCanBeOverridden(t *testing.T) {
	t.Setenv("DOCTOR_SENTINEL_DEFAULT_RECEIVER", "mobile")
	cfg := LoadSentinel("doctor-sentinel")
	if cfg.DefaultReceiver != "mobile" {
		t.Fatalf("DefaultReceiver = %q, want mobile", cfg.DefaultReceiver)
	}
}

func TestLoadSentinelDefaultReceiverEmptyDisables(t *testing.T) {
	t.Setenv("DOCTOR_SENTINEL_DEFAULT_RECEIVER", "")
	cfg := LoadSentinel("doctor-sentinel")
	if cfg.DefaultReceiver != "" {
		t.Fatalf("DefaultReceiver = %q, want empty to disable the built-in fallback", cfg.DefaultReceiver)
	}
}
