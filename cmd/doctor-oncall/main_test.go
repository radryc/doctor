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
	"strings"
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

func TestHandleScheduleCRUD(t *testing.T) {
	srv, _ := testOncallServer(t)

	create := `{"id":"platform","tenant":"default","partition":"p","timezone":"UTC","rotations":[{"id":"r","users":["alice","bob"],"start":"2026-01-01T00:00:00Z","duration":"168h"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/oncall/schedules", strings.NewReader(create))
	rec := httptest.NewRecorder()
	srv.handleSchedules(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/oncall/schedules/platform?partition=p", nil)
	rec = httptest.NewRecorder()
	srv.handleSchedule(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("get = %d %s", rec.Code, rec.Body.String())
	}

	update := `{"timezone":"UTC","rotations":[{"id":"r2","users":["carol"],"start":"2026-01-01T00:00:00Z","duration":"168h"}]}`
	req = httptest.NewRequest(http.MethodPut, "/v1/oncall/schedules/platform?partition=p", strings.NewReader(update))
	rec = httptest.NewRecorder()
	srv.handleSchedule(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("update = %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodDelete, "/v1/oncall/schedules/platform?partition=p", nil)
	rec = httptest.NewRecorder()
	srv.handleSchedule(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/oncall/schedules/platform?partition=p", nil)
	rec = httptest.NewRecorder()
	srv.handleSchedule(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("get-after-delete = %d, want 404", rec.Code)
	}
}

func TestHandleOverrideCRUD(t *testing.T) {
	srv, _ := testOncallServer(t)

	create := `{"id":"o1","schedule":"platform","user":"carol","from":"2026-12-20T00:00:00Z","to":"2026-12-27T00:00:00Z","reason":"vacation","createdBy":"alice"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/oncall/overrides?partition=p", strings.NewReader(create))
	rec := httptest.NewRecorder()
	srv.handleOverrides(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/oncall/overrides/o1?partition=p", nil)
	rec = httptest.NewRecorder()
	srv.handleOverride(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("get = %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodDelete, "/v1/oncall/overrides/o1?partition=p", nil)
	rec = httptest.NewRecorder()
	srv.handleOverride(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
}

func TestHandleEscalationCRUD(t *testing.T) {
	srv, _ := testOncallServer(t)

	create := `{"id":"e1","steps":[{"delay":"0m","target":{"channel":"x"}}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/oncall/escalations?partition=p", strings.NewReader(create))
	rec := httptest.NewRecorder()
	srv.handleEscalations(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/oncall/escalations/e1?partition=p", nil)
	rec = httptest.NewRecorder()
	srv.handleEscalation(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("get = %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodDelete, "/v1/oncall/escalations/e1?partition=p", nil)
	rec = httptest.NewRecorder()
	srv.handleEscalation(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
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
