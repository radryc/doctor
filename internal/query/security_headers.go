package query

import (
	"fmt"
	"net"
	"net/http"
	"strings"
)

const doctorCSPTemplate = "default-src 'self'; " +
	"base-uri 'self'; " +
	"connect-src 'self'; " +
	"font-src 'self' data:; " +
	"form-action 'self'; " +
	"frame-ancestors 'none'; " +
	"frame-src 'self' http://localhost:9191 http://127.0.0.1:9191 http://*:9191 https://*:9191%s; " +
	"img-src 'self' data:; " +
	"object-src 'none'; " +
	"script-src 'self' 'unsafe-inline'; " +
	"style-src 'self' 'unsafe-inline'"

// siblingAgentHost returns the agent.<domain> host that the UI falls back to
// when no explicit agent URL is configured. It is empty for loopback, IP
// literals, and single-label hosts, where the agent defaults to the same host
// on port 9191.
func siblingAgentHost(hostport string) string {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	if host == "" || net.ParseIP(host) != nil {
		return ""
	}
	for _, r := range host {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '.' || r == '-' {
			continue
		}
		return ""
	}
	dot := strings.IndexByte(host, '.')
	if dot <= 0 || dot == len(host)-1 {
		return ""
	}
	return "agent." + host[dot+1:]
}

func doctorCSPForHost(hostport string) string {
	agentFrameSources := ""
	if agentHost := siblingAgentHost(hostport); agentHost != "" {
		agentFrameSources = fmt.Sprintf(" http://%s https://%s", agentHost, agentHost)
	}
	return fmt.Sprintf(doctorCSPTemplate, agentFrameSources)
}

// withSecurityHeaders applies a conservative browser baseline to every
// doctor-query response, including the embedded UI and static assets.
func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", doctorCSPForHost(r.Host))
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		if r.TLS != nil {
			h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		next.ServeHTTP(w, r)
	})
}
