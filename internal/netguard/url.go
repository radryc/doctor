// Package netguard validates operator- and discovery-supplied URLs before they
// are used as backend endpoints. It blocks the classic SSRF targets while
// allowing normal in-cluster private services through an explicit policy.
package netguard

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"
)

// Policy controls which backend URLs are accepted.
type Policy struct {
	// RequireHTTPS rejects plain HTTP endpoints. It is implied by the
	// zero-value policy and can be relaxed only through the explicit
	// AllowLoopback, AllowPrivate, AllowedHosts, or AllowClusterDNS opt-ins.
	RequireHTTPS bool
	// AllowLoopback permits 127.0.0.0/8, ::1, and localhost.
	AllowLoopback bool
	// AllowPrivate permits RFC1918/ULA addresses (normal for in-cluster
	// services). Link-local and metadata addresses are always rejected.
	AllowPrivate bool
	// AllowClusterDNS permits internal Kubernetes DNS suffixes (*.svc,
	// *.cluster.local). It is off by default; explicit AllowedHosts entries
	// may still allow a specific internal hostname.
	AllowClusterDNS bool
	// AllowedHosts is an exact-host or suffix allowlist (for example
	// "loki.monitoring.svc.cluster.local" or "*.example.com").
	AllowedHosts []string
	// LookupIP optionally overrides net.LookupIP (for example in unit tests).
	LookupIP func(host string) ([]net.IP, error)
}

var blockedHosts = map[string]struct{}{
	"metadata":                 {},
	"metadata.google.internal": {},
	"metadata.azure.internal":  {},
}

// IsClusterDNSHost reports whether host is an internal Kubernetes DNS name.
// The suffixes cover both short service names (service.namespace.svc) and the
// fully qualified forms ending in .cluster.local.
func IsClusterDNSHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" {
		return false
	}
	return host == "svc" || host == "cluster.local" ||
		strings.HasSuffix(host, ".svc") ||
		strings.HasSuffix(host, ".cluster.local")
}

// Validate parses rawURL and applies the policy. An empty rawURL is allowed so
// callers can validate optional fields without special-casing.
func (p Policy) Validate(rawURL string) error {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("URL scheme %q must be http or https", parsed.Scheme)
	}
	if p.requireHTTPS() && parsed.Scheme != "https" {
		return fmt.Errorf("URL %q must use https", rawURL)
	}
	host := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
	if host == "" {
		return fmt.Errorf("URL %q has no host", rawURL)
	}
	if p.hostAllowed(host) {
		return nil
	}
	if len(p.AllowedHosts) > 0 {
		return fmt.Errorf("URL host %q is not in the allowlist", host)
	}
	if err := p.validateHost(host); err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip != nil {
		return p.validateIP(host, ip)
	}
	lookup := p.LookupIP
	if lookup == nil {
		lookup = net.LookupIP
	}
	ips, err := lookup(host)
	if err != nil {
		return fmt.Errorf("resolve URL host %q: %w", host, err)
	}
	if len(ips) == 0 {
		return fmt.Errorf("resolve URL host %q: no addresses returned", host)
	}
	for _, resolved := range ips {
		if err := p.validateIP(host, resolved); err != nil {
			return err
		}
	}
	return nil
}

func (p Policy) validateHost(host string) error {
	if _, blocked := blockedHosts[host]; blocked {
		return fmt.Errorf("URL host %q is a cloud metadata endpoint", host)
	}
	if IsClusterDNSHost(host) && !p.AllowClusterDNS {
		return fmt.Errorf("URL host %q is an internal cluster DNS name", host)
	}
	if host == "localhost" && !p.AllowLoopback {
		return fmt.Errorf("URL host %q is loopback; set AllowLoopback for development", host)
	}
	return nil
}

func (p Policy) validateIP(host string, ip net.IP) error {
	if ip.IsUnspecified() || ip.IsMulticast() {
		return fmt.Errorf("URL host %q is not a unicast address", host)
	}
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return fmt.Errorf("URL host %q is link-local", host)
	}
	if isSharedOrReserved(ip) {
		if !p.AllowPrivate {
			return fmt.Errorf("URL host %q is private; set AllowPrivate for in-cluster backends", host)
		}
		return nil
	}
	if ip.IsLoopback() && !p.AllowLoopback {
		return fmt.Errorf("URL host %q is loopback; set AllowLoopback for development", host)
	}
	if ip.IsPrivate() && !p.AllowPrivate {
		return fmt.Errorf("URL host %q is private; set AllowPrivate for in-cluster backends", host)
	}
	return nil
}

// isSharedOrReserved covers non-RFC1918 ranges that must not be reachable as
// webhook destinations (CGNAT, 0.0.0.0/8, benchmarking and documentation
// ranges) when private destinations have not been explicitly enabled.
func isSharedOrReserved(ip net.IP) bool {
	if ip4 := ip.To4(); ip4 != nil {
		switch {
		case ip4[0] == 0:
			return true
		case ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127:
			return true
		case ip4[0] == 198 && (ip4[1] == 18 || ip4[1] == 19):
			return true
		}
	}
	return false
}

// DialContext resolves host and validates every resolved address immediately
// before dialing the validated IP directly. Dialing the IP (instead of the
// hostname) prevents DNS rebinding between validation and connection setup.
func (p Policy) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("invalid dial address %q: %w", addr, err)
	}
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" {
		return nil, fmt.Errorf("dial address %q has no host", addr)
	}
	allowed := p.hostAllowed(host)
	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IP{ip}
	} else {
		if !allowed {
			if len(p.AllowedHosts) > 0 {
				return nil, fmt.Errorf("URL host %q is not in the allowlist", host)
			}
			if err := p.validateHost(host); err != nil {
				return nil, err
			}
		}
		lookup := p.LookupIP
		if lookup == nil {
			lookup = net.LookupIP
		}
		resolved, lookupErr := lookup(host)
		if lookupErr != nil {
			return nil, fmt.Errorf("resolve URL host %q: %w", host, lookupErr)
		}
		ips = resolved
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("resolve URL host %q: no addresses returned", host)
	}
	validated := make([]net.IP, 0, len(ips))
	for _, ip := range ips {
		if allowed {
			// Explicit allowlist entries may target private/loopback internal
			// services, but never metadata/link-local/multicast.
			if err := p.validateAllowlistedIP(host, ip); err != nil {
				return nil, err
			}
		} else if err := p.validateIP(host, ip); err != nil {
			return nil, err
		}
		validated = append(validated, ip)
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	var lastErr error
	for _, ip := range validated {
		if network == "tcp4" && ip.To4() == nil {
			continue
		}
		if network == "tcp6" && ip.To4() != nil {
			continue
		}
		conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no address for %q matches network %q", host, network)
	}
	return nil, lastErr
}

func (p Policy) validateAllowlistedIP(host string, ip net.IP) error {
	if ip.IsUnspecified() || ip.IsMulticast() {
		return fmt.Errorf("URL host %q is not a unicast address", host)
	}
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return fmt.Errorf("URL host %q is link-local", host)
	}
	return nil
}

// requireHTTPS reports whether HTTPS is mandatory. RequireHTTPS enables it
// explicitly. A zero-value policy has no opt-ins, so it also defaults to
// HTTPS-only rather than disabling validation.
func (p Policy) requireHTTPS() bool {
	if p.RequireHTTPS {
		return true
	}
	return !p.AllowLoopback && !p.AllowPrivate && len(p.AllowedHosts) == 0
}

func (p Policy) hostAllowed(host string) bool {
	for _, allowed := range p.AllowedHosts {
		allowed = strings.ToLower(strings.TrimSpace(allowed))
		if allowed == "" {
			continue
		}
		if strings.HasPrefix(allowed, "*.") {
			suffix := strings.TrimPrefix(allowed, "*")
			if strings.HasSuffix(host, suffix) && host != strings.TrimPrefix(suffix, ".") {
				return true
			}
			continue
		}
		if host == allowed {
			return true
		}
	}
	return false
}
