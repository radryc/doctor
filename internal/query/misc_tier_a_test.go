package query

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	promlabels "github.com/prometheus/prometheus/model/labels"
	promql "github.com/prometheus/prometheus/promql"
)

type eventsAuditReader struct {
	events    []map[string]any
	truncated bool
	err       error
}

func (r eventsAuditReader) ReadAuditEvents(context.Context, AuditQuery) ([]map[string]any, bool, error) {
	return r.events, r.truncated, r.err
}

func TestHandleAuditEvents(t *testing.T) {
	svc := &Service{auditReader: eventsAuditReader{events: []map[string]any{{"event_id": "a"}}, truncated: true}}
	rec := httptest.NewRecorder()
	svc.handleAuditEvents(rec, httptest.NewRequest(http.MethodPost, "/v1/audit/events", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	svc.handleAuditEvents(rec, httptest.NewRequest(http.MethodGet, "/v1/audit/events?limit=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"truncated":true`) {
		t.Fatalf("body = %s", rec.Body.String())
	}

	// Nil events are rendered as an empty list.
	rec = httptest.NewRecorder()
	(&Service{auditReader: eventsAuditReader{}}).handleAuditEvents(rec, httptest.NewRequest(http.MethodGet, "/v1/audit/events", nil))
	if !strings.Contains(rec.Body.String(), `"events":[]`) {
		t.Fatalf("body = %s", rec.Body.String())
	}

	// Reader failures map to 500.
	rec = httptest.NewRecorder()
	(&Service{auditReader: eventsAuditReader{err: errors.New("boom")}}).handleAuditEvents(rec, httptest.NewRequest(http.MethodGet, "/v1/audit/events", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}

	// Invalid filters are rejected.
	for _, raw := range []string{"from=bad", "to=bad", "from=2026-01-02T00:00:00Z&to=2026-01-01T00:00:00Z"} {
		rec = httptest.NewRecorder()
		svc.handleAuditEvents(rec, httptest.NewRequest(http.MethodGet, "/v1/audit/events?"+raw, nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d", raw, rec.Code)
		}
	}
}

func TestHandleFederationTargetsDefaults(t *testing.T) {
	svc := &Service{}
	rec := httptest.NewRecorder()
	svc.handleFederationTargets(rec, httptest.NewRequest(http.MethodGet, "/v1/federation/targets?limit=bad", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	svc.handleFederationTargets(rec, httptest.NewRequest(http.MethodGet, "/v1/federation/targets?limit=5&include_metadata=yes", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestGuardianPartitionHealthPresentation(t *testing.T) {
	cases := []struct {
		summary guardianPartitionSummary
		level   string
		score   float64
	}{
		{guardianPartitionSummary{Health: "healthy", Status: "Healthy"}, "healthy", 1.0},
		{guardianPartitionSummary{Health: "attention", DisplayStatus: "Attention"}, "attention", 0.6},
		{guardianPartitionSummary{Health: "pending", LastDisplayStatus: "Pending"}, "pending", 0.75},
		{guardianPartitionSummary{Health: "failing", Status: "Failed"}, "failing", 0.2},
		{guardianPartitionSummary{Health: "weird", Status: "Unknown"}, "unknown", 0.5},
	}
	for _, tc := range cases {
		level, score, _, reason := guardianPartitionHealthPresentation(tc.summary)
		if level != tc.level || score != tc.score {
			t.Fatalf("%+v = %q, %v", tc.summary, level, score)
		}
		if reason == "" {
			t.Fatalf("%+v missing reason", tc.summary)
		}
	}

	// Errors take precedence for the reason and whitespace falls back to the
	// default text.
	_, _, _, reason := guardianPartitionHealthPresentation(guardianPartitionSummary{
		Health: "healthy", Errors: []string{"disk full"}, DisplayStatus: "ignored",
	})
	if reason != "disk full" {
		t.Fatalf("reason = %q", reason)
	}
	_, _, _, reason = guardianPartitionHealthPresentation(guardianPartitionSummary{Health: "healthy"})
	if reason != "Stable" {
		t.Fatalf("reason = %q", reason)
	}
}

func TestConsumeLokiQuoted(t *testing.T) {
	if _, _, err := consumeLokiQuoted(""); err == nil {
		t.Fatal("empty input accepted")
	}
	if _, _, err := consumeLokiQuoted("unquoted"); err == nil {
		t.Fatal("unquoted input accepted")
	}
	if _, _, err := consumeLokiQuoted(`"unterminated`); err == nil {
		t.Fatal("unterminated string accepted")
	}

	value, rest, err := consumeLokiQuoted(`"hello\nworld" rest`)
	if err != nil || value != "hello\nworld" || rest != " rest" {
		t.Fatalf("double quote = %q, %q, %v", value, rest, err)
	}
	value, rest, err = consumeLokiQuoted(`'a' rest`)
	if err != nil || value != "a" || rest != " rest" {
		t.Fatalf("single quote = %q, %q, %v", value, rest, err)
	}
	value, rest, err = consumeLokiQuoted("`raw\\n` rest")
	if err != nil || value != `raw\n` || rest != " rest" {
		t.Fatalf("backtick = %q, %q, %v", value, rest, err)
	}
	if _, _, err := consumeLokiQuoted(`"\q"`); err == nil {
		t.Fatal("invalid escape accepted")
	}
}

func TestMarshalPrometheusValueTypes(t *testing.T) {
	vector := promql.Vector{{Metric: promlabels.FromStrings("__name__", "up"), F: 1.5}}
	data, err := marshalPrometheusValue(vector)
	if err != nil || data["resultType"] != "vector" {
		t.Fatalf("vector = %v, %v", data, err)
	}

	matrix := promql.Matrix{{
		Metric: promlabels.FromStrings("__name__", "up"),
		Floats: []promql.FPoint{{T: 1000, F: 2}},
	}}
	data, err = marshalPrometheusValue(matrix)
	if err != nil || data["resultType"] != "matrix" {
		t.Fatalf("matrix = %v, %v", data, err)
	}

	scalar := promql.Scalar{T: 1000, V: 3}
	data, err = marshalPrometheusValue(scalar)
	if err != nil || data["resultType"] != "scalar" {
		t.Fatalf("scalar = %v, %v", data, err)
	}

	stringValue := promql.String{T: 1000, V: "hello"}
	if _, err := marshalPrometheusValue(stringValue); err != nil {
		t.Fatalf("string = %v", err)
	}
}
