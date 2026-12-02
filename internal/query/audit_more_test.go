package query

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseAuditQuery(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/?actor=alice&action=Write&partition=p1&decision=allow&limit=2", nil)
	q, err := parseAuditQuery(req)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if q.Actor != "alice" || q.Action != "Write" || q.Partition != "p1" || q.Decision != "allow" || q.Limit != 2 {
		t.Fatalf("query = %+v", q)
	}

	req = httptest.NewRequest(http.MethodGet, "/?from=2026-01-01T00:00:00Z&to=2026-01-02T00:00:00Z", nil)
	if _, err := parseAuditQuery(req); err != nil {
		t.Fatalf("time range: %v", err)
	}
	for _, raw := range []string{
		"/?from=nope",
		"/?to=nope",
		"/?from=2026-01-02T00:00:00Z&to=2026-01-01T00:00:00Z",
	} {
		req = httptest.NewRequest(http.MethodGet, raw, nil)
		if _, err := parseAuditQuery(req); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
}

func TestReadAuditEventsFromFile(t *testing.T) {
	t.Parallel()

	events := []string{
		`{"time":"2026-01-01T00:00:00Z","actor":"alice","action":"Write","partition":"p1","decision":"allow"}`,
		`{"time":"2026-01-01T01:00:00Z","actor":"bob","action":"Delete","partition":"p2","decision":"deny"}`,
		`not json`,
		``,
	}
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(events, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	matched, truncated, err := readAuditEventsFromFile(path, AuditQuery{})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(matched) != 2 || truncated {
		t.Fatalf("matched = %d, truncated = %v", len(matched), truncated)
	}
	// Newest first.
	if matched[0]["actor"] != "bob" {
		t.Fatalf("order = %+v", matched)
	}

	matched, truncated, err = readAuditEventsFromFile(path, AuditQuery{Limit: 1})
	if err != nil || len(matched) != 1 || !truncated || matched[0]["actor"] != "bob" {
		t.Fatalf("limited = %+v, %v, %v", matched, truncated, err)
	}

	matched, _, err = readAuditEventsFromFile(path, AuditQuery{Actor: "alice"})
	if err != nil || len(matched) != 1 || matched[0]["actor"] != "alice" {
		t.Fatalf("actor filter = %+v, %v", matched, err)
	}

	if got, _, err := readAuditEventsFromFile("", AuditQuery{}); err != nil || len(got) != 0 {
		t.Fatalf("empty path = %+v, %v", got, err)
	}
	if got, _, err := readAuditEventsFromFile(filepath.Join(t.TempDir(), "missing"), AuditQuery{}); err != nil || len(got) != 0 {
		t.Fatalf("missing file = %+v, %v", got, err)
	}
}

func TestMatchesAuditQuery(t *testing.T) {
	t.Parallel()

	event := map[string]any{
		"time": "2026-01-01T00:00:00Z", "actor": "alice", "email": "alice@example.com",
		"action": "Write", "partition": "p1", "decision": "allow",
	}
	if !matchesAuditQuery(event, AuditQuery{}) {
		t.Fatal("empty query did not match")
	}
	if !matchesAuditQuery(event, AuditQuery{Actor: "alice@example.com", Action: "write", Partition: "P1", Decision: "ALLOW"}) {
		t.Fatal("case-insensitive filters did not match")
	}
	if matchesAuditQuery(event, AuditQuery{Actor: "bob"}) {
		t.Fatal("actor filter matched")
	}
	if matchesAuditQuery(event, AuditQuery{Action: "Delete"}) {
		t.Fatal("action filter matched")
	}
	if matchesAuditQuery(event, AuditQuery{Partition: "p2"}) {
		t.Fatal("partition filter matched")
	}
	if matchesAuditQuery(event, AuditQuery{Decision: "deny"}) {
		t.Fatal("decision filter matched")
	}

	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if !matchesAuditQuery(event, AuditQuery{From: from, To: from.Add(time.Hour)}) {
		t.Fatal("time range did not match")
	}
	if matchesAuditQuery(event, AuditQuery{From: from.Add(time.Hour)}) {
		t.Fatal("from filter matched")
	}
	if matchesAuditQuery(map[string]any{"actor": "alice"}, AuditQuery{From: from}) {
		t.Fatal("missing timestamp matched")
	}
}

func TestAuditHelpers(t *testing.T) {
	t.Parallel()

	ts, ok := auditEventTime(map[string]any{"timestamp": "2026-01-01T00:00:00.5Z"})
	if !ok || ts.Nanosecond() != 500000000 {
		t.Fatalf("auditEventTime = %v, %v", ts, ok)
	}
	if _, ok := auditEventTime(map[string]any{"time": "nope"}); ok {
		t.Fatal("invalid time accepted")
	}
	if _, ok := auditEventTime(map[string]any{"time": 1}); ok {
		t.Fatal("non-string time accepted")
	}

	if !matchesAuditActor(map[string]any{"clientId": "ci"}, "CI") {
		t.Fatal("matchesAuditActor missed clientId")
	}
	if matchesAuditActor(map[string]any{"actor": "alice"}, "bob") {
		t.Fatal("matchesAuditActor matched wrong actor")
	}
	if got := auditStringField(map[string]any{"a": " x "}, "a"); got != "x" {
		t.Fatalf("auditStringField = %q", got)
	}
	if got := auditStringField(map[string]any{"a": 1}, "a"); got != "" {
		t.Fatalf("auditStringField non-string = %q", got)
	}
	if got := auditStringField(map[string]any{}, "a"); got != "" {
		t.Fatalf("auditStringField missing = %q", got)
	}

	for _, path := range []string{"/v1/logs", "/loki/api/v1/query", "/api/v1/query", "/api/search"} {
		if !auditReadPath(path) {
			t.Fatalf("auditReadPath(%q) = false", path)
		}
	}
	if auditReadPath("/v1/dashboards") {
		t.Fatal("auditReadPath matched a mutation path")
	}
	for _, path := range []string{"/v1/dashboards", "/v1/rules", "/v1/alerts", "/v1/federation"} {
		if !auditPath(path) {
			t.Fatalf("auditPath(%q) = false", path)
		}
	}
	if auditPath("/v1/logs") {
		t.Fatal("auditPath matched a read path")
	}
}

func TestRequestIDMiddlewareAndAuditTelemetry(t *testing.T) {
	t.Parallel()

	handler := withRequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := requestIDFromContext(r); got == "" {
			t.Fatal("request id missing from context")
		}
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Request-ID", " req-1 ")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Header().Get("X-Request-ID") != "req-1" {
		t.Fatalf("request id header = %q", rec.Header().Get("X-Request-ID"))
	}

	req = httptest.NewRequest(http.MethodGet, "/", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Header().Get("X-Request-ID") == "" {
		t.Fatal("generated request id is empty")
	}
	if requestIDFromContext(nil) != "" {
		t.Fatal("nil request id")
	}

	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Strata-Dashboard-ID", "dash-1")
	req = withQueryAuditTelemetry(req)
	tel, ok := req.Context().Value(queryAuditTelemetryKey{}).(*queryAuditTelemetry)
	if !ok || tel.DashboardID != "dash-1" {
		t.Fatalf("telemetry = %+v", tel)
	}
	// Idempotent.
	if again := withQueryAuditTelemetry(req); again != req {
		t.Fatal("telemetry wrapper was not idempotent")
	}
	recordQueryAuditTelemetry(req, func(tel *queryAuditTelemetry) { tel.DashboardID = "dash-2" })
	if tel.DashboardID != "dash-2" {
		t.Fatalf("recorded dashboard = %q", tel.DashboardID)
	}
	recordQueryAuditTelemetry(nil, func(*queryAuditTelemetry) {})
	recordQueryAuditTelemetry(req, nil)
}

func TestWriteAuditTo(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "audit.jsonl")
	if err := writeAuditTo(path, map[string]any{"actor": "alice", "action": "Write"}); err != nil {
		t.Fatalf("writeAuditTo: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "alice") {
		t.Fatalf("audit file = %q", data)
	}
	_ = context.Background()
}
