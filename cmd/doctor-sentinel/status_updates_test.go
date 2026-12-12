package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/radryc/doctor/internal/incident"
)

func TestStatusLifecycleHook(t *testing.T) {
	var got map[string]any
	var path, auth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		auth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()
	hook := statusLifecycleHook(server.URL, "public", "secret", server.Client())
	if hook == nil {
		t.Fatal("hook should be configured")
	}
	inc := incident.Incident{ID: "inc-1", Partition: "payments", Title: "API down", Severity: "critical"}
	hook(context.Background(), inc, "opened")
	if path != "/status/public/updates" || auth != "Bearer secret" {
		t.Fatalf("path=%q auth=%q", path, auth)
	}
	if got["status"] != "investigating" || got["publish"] != false || got["incident"] != "inc-1" {
		t.Fatalf("payload = %+v", got)
	}
	inc.Resolution = "rolled back"
	hook(context.Background(), inc, "resolved")
	if got["status"] != "resolved" || got["body"] != "API down (critical): rolled back" {
		t.Fatalf("resolved payload = %+v", got)
	}
	hook(context.Background(), inc, "acknowledged")
	if got["status"] != "resolved" {
		t.Fatal("unrelated events should be ignored")
	}
	if statusLifecycleHook("", "public", "", nil) != nil {
		t.Fatal("empty URL should disable the hook")
	}
	// auto page uses the incident partition
	auto := statusLifecycleHook(server.URL, "auto", "", server.Client())
	auto(context.Background(), inc, "opened")
	if path != "/status/payments/updates" {
		t.Fatalf("auto path = %q", path)
	}
}
