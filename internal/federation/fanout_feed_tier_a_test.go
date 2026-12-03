package federation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/radryc/doctor/internal/proxy"
)

func TestFanoutCircuitOpen(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(managerTestCatalog(t), Options{
		ClientFactory: func(Target) (proxy.AWSClient, error) { return &fakeAWSClient{}, nil },
	})
	manager.SetMetrics(&CatalogMetrics{})
	for i := 0; i < 5; i++ {
		manager.noteTargetFailure("aws-a", errors.New("down"))
	}
	// Circuit-open fanout results are returned directly for typed calls.
	results := fanoutTargets(manager, ctx, managerTestCatalog(t).Targets()[:1], SignalMetrics, func(context.Context, Target) (string, error) {
		t.Fatal("open circuit should not call the backend")
		return "", nil
	})
	if len(results) != 1 || results[0].err == nil {
		t.Fatalf("results = %#v", results)
	}
}

func TestGuardianFeedErrors(t *testing.T) {
	ctx := context.Background()
	feed := &GuardianFeed{}
	if _, _, err := feed.Pushers(ctx); err == nil {
		t.Fatal("empty pushers URL should fail")
	}
	if _, err := feed.Partitions(ctx); err == nil {
		t.Fatal("empty partitions URL should fail")
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/m2m/pushers":
			if r.URL.Query().Get("includeTokens") != "1" {
				t.Errorf("missing includeTokens")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"pushers": []map[string]any{
					{"name": "", "account": "x"},
					{"name": "aws-a", "provider": "AWS", "account": "1", "region": "r", "observedApiUrl": "http://a/", "tokenEnv": "ENV", "status": "healthy", "version": "v1"},
				},
				"hasMore": true,
			})
		case "/api/m2m/federation/partitions":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"partitions": []map[string]any{{"name": "div-a", "provider": "AWS", "account": "1", "region": "r", "labels": map[string]string{"a": "b"}}},
				"hasMore":    true,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	pushers, tokens, err := NewGuardianFeed(server.URL, "", server.Client()).Pushers(ctx)
	if err != nil || len(pushers) != 1 || tokens == nil {
		t.Fatalf("pushers = %#v %#v %v", pushers, tokens, err)
	}
	if pushers[0].Provider != "aws" || pushers[0].Endpoint != "http://a" {
		t.Fatalf("pusher = %#v", pushers[0])
	}
	partitions, err := NewGuardianFeed(server.URL, "", server.Client()).Partitions(ctx)
	if err != nil || len(partitions) != 1 || partitions[0].Labels["a"] != "b" {
		t.Fatalf("partitions = %#v err=%v", partitions, err)
	}

	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer failing.Close()
	if _, _, err := NewGuardianFeed(failing.URL, "", failing.Client()).Pushers(ctx); err == nil {
		t.Fatal("pusher HTTP error should fail")
	}
	if _, err := NewGuardianFeed(failing.URL, "", failing.Client()).Partitions(ctx); err == nil {
		t.Fatal("partition HTTP error should fail")
	}

	badJSON := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("{"))
	}))
	defer badJSON.Close()
	if _, _, err := NewGuardianFeed(badJSON.URL, "", badJSON.Client()).Pushers(ctx); err == nil {
		t.Fatal("pusher decode error should fail")
	}
	if _, err := NewGuardianFeed(badJSON.URL, "", badJSON.Client()).Partitions(ctx); err == nil {
		t.Fatal("partition decode error should fail")
	}
}
