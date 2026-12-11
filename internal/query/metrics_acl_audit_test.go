package query

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRecordMetricsACLDenialSetsTelemetry(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/api/v1/query", nil)
	r = withQueryAuditTelemetry(r)
	recordMetricsACLDenial(r, "/api/v1/query", `sum(rate(http_requests_total{service="payments-api"}[5m]))`)

	tel, ok := r.Context().Value(queryAuditTelemetryKey{}).(*queryAuditTelemetry)
	if !ok || tel == nil {
		t.Fatal("expected audit telemetry on the request context")
	}
	if tel.Endpoint != "/api/v1/query" {
		t.Fatalf("endpoint = %q, want /api/v1/query", tel.Endpoint)
	}
	if tel.TemplateHash == "" || tel.QueryTemplate == "" {
		t.Fatalf("expected a redacted template and hash, got %+v", tel)
	}
}
