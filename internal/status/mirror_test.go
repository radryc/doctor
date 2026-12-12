package status

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/radryc/doctor/internal/netguard"
)

func TestMirrorerSlackAndKestrel(t *testing.T) {
	var payload map[string]any
	var auth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&payload)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	update := Update{ID: "u", Incident: "API down", Status: UpdateInvestigating, Body: "looking"}
	slack := &Mirrorer{URL: server.URL, Token: "t", Client: server.Client(), Policy: netguard.Policy{AllowLoopback: true}}
	if err := slack.Mirror(context.Background(), "public", update); err != nil {
		t.Fatal(err)
	}
	if auth != "Bearer t" || payload["text"] == nil {
		t.Fatalf("auth=%q payload=%+v", auth, payload)
	}
	payload = nil
	kestrel := &Mirrorer{URL: server.URL, Kind: "kestrel", Client: server.Client(), Policy: netguard.Policy{AllowLoopback: true}}
	if err := kestrel.Mirror(context.Background(), "public", update); err != nil {
		t.Fatal(err)
	}
	if payload["title"] == nil || payload["severity"] != "info" {
		t.Fatalf("kestrel payload=%+v", payload)
	}
	if err := (&Mirrorer{URL: server.URL, Kind: "bad", Client: server.Client(), Policy: netguard.Policy{AllowLoopback: true}}).Mirror(context.Background(), "p", update); err == nil {
		t.Fatal("unsupported kind should fail")
	}
	blocked := &Mirrorer{URL: server.URL, Client: server.Client()}
	if err := blocked.Mirror(context.Background(), "p", update); err == nil {
		t.Fatal("loopback should be rejected without AllowLoopback")
	}
}
