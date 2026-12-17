package delivery

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/radryc/doctor/internal/netguard"
)

func TestWebhookDeliveryBlocksClusterDNSWithPrivateOptIn(t *testing.T) {
	policy := &netguard.Policy{
		AllowPrivate: true,
		LookupIP: func(string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("10.0.0.5")}, nil
		},
	}
	err := DefaultRegistry().Send(context.Background(), Runtime{URLPolicy: policy}, Receiver{
		Name: "hook", Type: "webhook", URL: "http://doctor-query.strata.svc.cluster.local:18080/qa",
	}, Message{Kind: KindAlert, ID: "a1"})
	if err == nil || !strings.Contains(err.Error(), "cluster DNS") {
		t.Fatalf("error = %v, want cluster DNS rejection", err)
	}
}

func TestWebhookDeliveryBlocksMetadataByDefault(t *testing.T) {
	err := DefaultRegistry().Send(context.Background(), Runtime{}, Receiver{
		Name: "hook", Type: "webhook", URL: "http://169.254.169.254/latest/meta-data",
	}, Message{Kind: KindAlert, ID: "a1"})
	if err == nil || !strings.Contains(err.Error(), "http") {
		t.Fatalf("error = %v, want fail-closed URL rejection", err)
	}
}

func TestWebhookDeliveryDoesNotReflectResponseBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("TOP-SECRET-INTERNAL-BODY"))
	}))
	defer server.Close()

	err := DefaultRegistry().Send(context.Background(), testLoopbackRuntime(), Receiver{
		Name: "hook", Type: "webhook", URL: server.URL,
	}, Message{Kind: KindAlert, ID: "a1"})
	if err == nil {
		t.Fatal("expected delivery error for HTTP 500")
	}
	if strings.Contains(err.Error(), "TOP-SECRET-INTERNAL-BODY") {
		t.Fatalf("response body reflected in error: %v", err)
	}
	if !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("error = %v, want status code", err)
	}
}

func TestWebhookDeliveryRejectsRedirects(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redirector.Close()

	err := DefaultRegistry().Send(context.Background(), testLoopbackRuntime(), Receiver{
		Name: "hook", Type: "webhook", URL: redirector.URL,
	}, Message{Kind: KindAlert, ID: "a1"})
	if err == nil {
		t.Fatal("expected redirect rejection")
	}
	if targetHits.Load() != 0 {
		t.Fatalf("redirect target was contacted %d times", targetHits.Load())
	}
}

func TestWebhookDeliveryBlocksDialTimeDNSRebinding(t *testing.T) {
	calls := 0
	policy := &netguard.Policy{
		LookupIP: func(string) ([]net.IP, error) {
			calls++
			if calls == 1 {
				return []net.IP{net.ParseIP("93.184.216.34")}, nil
			}
			return []net.IP{net.ParseIP("127.0.0.1")}, nil
		},
	}
	err := DefaultRegistry().Send(context.Background(), Runtime{URLPolicy: policy}, Receiver{
		Name: "hook", Type: "webhook", URL: "https://rebind.example.test/hook",
	}, Message{Kind: KindAlert, ID: "a1"})
	if err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("error = %v, want dial-time loopback rejection", err)
	}
}

func TestWebhookDeliveryExplicitAllowlistAllowsInternal(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	policy := &netguard.Policy{AllowedHosts: []string{"127.0.0.1"}}
	err := DefaultRegistry().Send(context.Background(), Runtime{URLPolicy: policy}, Receiver{
		Name: "hook", Type: "webhook", URL: server.URL,
	}, Message{Kind: KindAlert, ID: "a1"})
	if err != nil {
		t.Fatalf("explicitly allowlisted internal delivery failed: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}
}
