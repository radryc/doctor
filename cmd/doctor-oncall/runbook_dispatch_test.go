package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/radryc/doctor/internal/oncall"
)

func TestGuardianRunbookDispatcher(t *testing.T) {
	var path, token string
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		token = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"runId":"run-1"}`))
	}))
	defer server.Close()

	dispatcher := newGuardianRunbookDispatcher(server.URL, "guardian-token", nil)
	err := dispatcher.DispatchRunbook(context.Background(), oncall.RunbookRequest{
		Tenant: "default", Partition: "doctor", Runbook: "restart-api",
		Parameters: map[string]string{"fingerprint": "fp-1"},
	})
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if path != "/api/runbooks/restart-api/run" {
		t.Fatalf("path = %q", path)
	}
	if token != "Bearer guardian-token" {
		t.Fatalf("token = %q", token)
	}
	if body["partition"] != "doctor" || body["tenant"] != "default" {
		t.Fatalf("body = %#v", body)
	}
	params, _ := body["parameters"].(map[string]any)
	if params["fingerprint"] != "fp-1" {
		t.Fatalf("parameters = %#v", params)
	}
}

func TestGuardianRunbookDispatcherError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"not allowed"}`))
	}))
	defer server.Close()
	dispatcher := newGuardianRunbookDispatcher(server.URL, "", nil)
	err := dispatcher.DispatchRunbook(context.Background(), oncall.RunbookRequest{Runbook: "restart-api"})
	if err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("err = %v", err)
	}
}
