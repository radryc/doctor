package netguard

import (
	"net"
	"testing"
)

func TestPolicyValidateEmptyAndMalformed(t *testing.T) {
	policy := Policy{AllowPrivate: true}
	if err := policy.Validate("   "); err != nil {
		t.Fatalf("empty URL should be allowed: %v", err)
	}
	if err := policy.Validate("http://[::1"); err == nil {
		t.Fatal("malformed URL should be rejected")
	}
	if err := policy.Validate("http:///just/a/path"); err == nil {
		t.Fatal("URL without host should be rejected")
	}
}

func TestPolicyLocalhostExplicitOptIn(t *testing.T) {
	if err := (Policy{AllowLoopback: true}).Validate("http://localhost:3100"); err != nil {
		t.Fatalf("AllowLoopback should accept localhost: %v", err)
	}
	if err := (Policy{AllowPrivate: true}).Validate("http://localhost:3100"); err == nil {
		t.Fatal("localhost should be rejected without AllowLoopback")
	}
}

func TestPolicyRejectsUnicastAndMulticast(t *testing.T) {
	policy := Policy{AllowPrivate: true, AllowLoopback: true}
	for _, raw := range []string{
		"http://224.0.0.1:3100",
		"http://[ff02::1]:3100",
	} {
		if err := policy.Validate(raw); err == nil {
			t.Fatalf("multicast host accepted: %q", raw)
		}
	}
}

func TestPolicyRejectsEmptyLookupResult(t *testing.T) {
	policy := Policy{
		AllowPrivate: true,
		LookupIP: func(string) ([]net.IP, error) {
			return nil, nil
		},
	}
	if err := policy.Validate("https://empty.example.com"); err == nil {
		t.Fatal("empty DNS result should be rejected")
	}
}

func TestPolicyAllowlistSkipsEmptyEntries(t *testing.T) {
	policy := Policy{
		AllowedHosts: []string{"", "   ", "loki"},
	}
	if err := policy.Validate("http://loki:3100"); err != nil {
		t.Fatalf("exact allowlist entry rejected: %v", err)
	}
	if err := policy.Validate("http://other:3100"); err == nil {
		t.Fatal("non-allowlisted host accepted")
	}
}

func TestPolicyWildcardDoesNotMatchApex(t *testing.T) {
	policy := Policy{AllowedHosts: []string{"*.example.com"}}
	if err := policy.Validate("http://example.com"); err == nil {
		t.Fatal("wildcard allowlist matched the bare apex domain")
	}
	if err := policy.Validate("http://sub.example.com"); err != nil {
		t.Fatalf("wildcard allowlist rejected subdomain: %v", err)
	}
}
