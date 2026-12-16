package query

import (
	"crypto/subtle"
	"net/http"
	"strings"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/radryc/doctor/internal/access"
)

// SetOperationalAuthorizer installs the operational authorization policy used
// by the HTTP handler.
func (s *Service) SetOperationalAuthorizer(a *access.OperationalAuthorizer) {
	s.operationalAuthz = a
}

// SetMetricsToken configures the bearer token scrapers may present to
// /metrics. Without a token, only admins may scrape metrics.
func (s *Service) SetMetricsToken(token string) {
	s.metricsToken = strings.TrimSpace(token)
}

func (s *Service) operationalAuthorizer() *access.OperationalAuthorizer {
	if s.operationalAuthz != nil {
		return s.operationalAuthz
	}
	return access.NewOperationalAuthorizer(access.OperationalOptions{Gate: s.policyGate})
}

// operationalAuthMiddleware enforces fail-closed per-user/role authorization on
// the operational API. Health endpoints, the UI identity/config endpoints, and
// the metrics scrape endpoint (which performs its own token/admin check) are
// handled separately.
func (s *Service) operationalAuthMiddleware(next http.Handler) http.Handler {
	authz := s.operationalAuthorizer()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if !isOperationalAPIPath(path) || isPublicOperationalPath(path) {
			next.ServeHTTP(w, r)
			return
		}
		id := identityFromContext(r.Context())
		if id.IsAnonymous() && !authz.Unrestricted() {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden: authenticated operator or access policy required"})
			return
		}

		// Atlas configuration and virtual-key management are high-impact
		// global operations.
		if path == "/v1/atlas" || strings.HasPrefix(path, "/v1/atlas/") {
			if !authz.CanOperate(id, "") {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden: operator role required"})
				return
			}
			next.ServeHTTP(w, r)
			return
		}

		mutation := r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions
		if path == "/v1/sql/query" {
			// The SQL console is a read-only POST query surface.
			mutation = false
		}
		if mutation {
			partition := authzRequestPartition(r)
			allowed := false
			if partition != "" {
				allowed = authz.CanOperate(id, partition)
			} else if path == "/v1/dashboards" || strings.HasPrefix(path, "/v1/dashboards/") ||
				path == "/v1/display-profiles" || strings.HasPrefix(path, "/v1/display-profiles/") {
				allowed = authz.CanOperateAny(id)
			} else {
				allowed = authz.CanOperate(id, "")
			}
			if !allowed {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden: operator role required"})
				return
			}
			next.ServeHTTP(w, r)
			return
		}

		if path == "/v1/audit/events" || path == "/v1/audit/status" {
			if !authz.CanReadAudit(id) {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden: audit or admin scope required"})
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		kind := telemetryKindForPath(path)
		if !authz.CanReadTelemetry(id, kind) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden: telemetry access requires an access policy grant"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isOperationalAPIPath(path string) bool {
	if path == "/v1" || strings.HasPrefix(path, "/v1/") {
		return true
	}
	for _, prefix := range []string{"/api/", "/loki/", "/prometheus/", "/tempo/", "/zipkin/", "/grafana/"} {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

func isPublicOperationalPath(path string) bool {
	switch path {
	case "/api/echo",
		"/api/v1/status/buildinfo",
		"/api/status/buildinfo",
		"/loki/api/v1/status/buildinfo",
		"/v1/rum/ingest",
		"/v1/ui/config",
		"/v1/ui/user",
		"/v1/access/metrics/preview":
		return true
	}
	return false
}

func authzRequestPartition(r *http.Request) string {
	path := r.URL.Path
	if strings.HasPrefix(path, "/v1/alerts") || strings.HasPrefix(path, "/v1/slos") ||
		strings.HasPrefix(path, "/v1/incidents") || strings.HasPrefix(path, "/v1/alert-sets") ||
		strings.HasPrefix(path, "/v1/incident-policy") || strings.HasPrefix(path, "/v1/postmortem-engines") ||
		strings.HasPrefix(path, "/api/v2") {
		if partition := sentinelRequestPartition(r); partition != "" {
			return partition
		}
	}
	if strings.HasPrefix(path, "/v1/rules/") {
		if partition, ok := rulesProxyPartition(path); ok {
			return partition
		}
	}
	return partitionFromRequest(r)
}

func telemetryKindForPath(path string) access.TelemetryKind {
	switch {
	case path == "/v1/logs" || strings.HasPrefix(path, "/v1/logs/") ||
		strings.HasPrefix(path, "/loki/"):
		return access.TelemetryLogs
	case path == "/v1/traces" || strings.HasPrefix(path, "/v1/traces/") ||
		path == "/v1/spans" || strings.HasPrefix(path, "/v1/spans/") ||
		strings.HasPrefix(path, "/api/traces") || strings.HasPrefix(path, "/api/v2/traces") ||
		strings.HasPrefix(path, "/api/search") ||
		strings.HasPrefix(path, "/tempo/") || strings.HasPrefix(path, "/zipkin/"):
		return access.TelemetryTraces
	case strings.HasPrefix(path, "/api/metrics/") || strings.HasPrefix(path, "/v1/metrics/") ||
		strings.HasPrefix(path, "/api/v1/") || strings.HasPrefix(path, "/prometheus/"):
		return access.TelemetryMetrics
	default:
		return access.TelemetryGeneral
	}
}

// handleMetrics restricts the Prometheus scrape endpoint to an internal scrape
// token or an authenticated admin. Ordinary authenticated users are denied.
func (s *Service) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if s.metricsAuthorized(r) {
		promhttp.Handler().ServeHTTP(w, r)
		return
	}
	id := identityFromContext(r.Context())
	if id.IsAnonymous() {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "metrics scrape token required"})
		return
	}
	writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden: metrics scrape token or admin role required"})
}

func (s *Service) metricsAuthorized(r *http.Request) bool {
	if token := strings.TrimSpace(s.metricsToken); token != "" {
		if bearer := bearerToken(r); bearer != "" && subtle.ConstantTimeCompare([]byte(bearer), []byte(token)) == 1 {
			return true
		}
		if header := strings.TrimSpace(r.Header.Get("X-Doctor-Metrics-Token")); header != "" &&
			subtle.ConstantTimeCompare([]byte(header), []byte(token)) == 1 {
			return true
		}
	}
	id := identityFromContext(r.Context())
	if id.ClientID == "metrics-scraper" || id.HasGroup("doctor:metrics-scraper") {
		return true
	}
	return s.operationalAuthorizer().IsAdmin(id)
}

func bearerToken(r *http.Request) string {
	raw := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(raw) < 7 || !strings.EqualFold(raw[:7], "bearer ") {
		return ""
	}
	return strings.TrimSpace(raw[7:])
}
