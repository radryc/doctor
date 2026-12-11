package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/radryc/doctor/internal/alerting"
	"github.com/radryc/doctor/internal/config"
	"github.com/radryc/doctor/internal/oncall"
)

func signOncall(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func testOncallServer(t *testing.T) (*server, *oncall.Engine) {
	t.Helper()
	store := oncall.NewStore(alerting.NewMemoryStore(), "tok", "/doctor/v1/oncall")
	policy := oncall.EscalationPolicy{
		ID: "pol", Tenant: "default", Partition: "p",
		Steps: []oncall.Step{{Delay: "0m", Target: oncall.Target{Channel: "x"}}},
	}
	if err := store.PutEscalation(context.Background(), policy, "absent"); err != nil {
		t.Fatalf("put policy: %v", err)
	}
	engine := &oncall.Engine{
		Timers:   oncall.NewMemoryTimerStore(),
		Policies: store,
		Pager:    oncall.PagerFunc(func(context.Context, oncall.PageRequest) error { return nil }),
		Logger:   log.New(io.Discard, "", 0),
	}
	return &server{cfg: config.OnCallConfig{DefaultTenant: "default", AckSecret: "s3cret"}, store: store, engine: engine}, engine
}

func TestHandleTrigger(t *testing.T) {
	srv, _ := testOncallServer(t)
	body := []byte(`{"tenant":"default","partition":"p","policy":"pol","fingerprint":"fp1"}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/oncall/trigger", bytes.NewReader(body))
	rec := httptest.NewRecorder()

	srv.handleTrigger(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestHandleAck(t *testing.T) {
	srv, engine := testOncallServer(t)
	policy := oncall.EscalationPolicy{
		ID: "pol", Tenant: "default", Partition: "p",
		Steps: []oncall.Step{{Delay: "0m", Target: oncall.Target{Channel: "x"}}},
	}
	if _, err := engine.Start(context.Background(), policy, oncall.AlertRef{Tenant: "default", Partition: "p", Fingerprint: "fp2"}); err != nil {
		t.Fatalf("start: %v", err)
	}

	body := []byte(`{"fingerprint":"fp2","action":"ack","actor":"bob"}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/oncall/ack/fp2", bytes.NewReader(body))
	req.Header.Set("X-Doctor-Signature", signOncall("s3cret", body))
	rec := httptest.NewRecorder()
	srv.handleAck(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}

	// A bad signature is rejected.
	req = httptest.NewRequest(http.MethodPost, "/v1/oncall/ack/fp2", bytes.NewReader(body))
	req.Header.Set("X-Doctor-Signature", "deadbeef")
	rec = httptest.NewRecorder()
	srv.handleAck(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad signature status = %d, want 401", rec.Code)
	}
}
