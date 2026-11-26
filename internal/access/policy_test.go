package access

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/segment"
	"github.com/radryc/monofs/pkg/authz"
	"github.com/radryc/monofs/pkg/authz/policy"
)

const testPolicyYAML = `
version: 1
defaults:
  partitions: deny
  logs: deny
  traces: deny
  monofs: deny
users:
  foo@example.com:
    partitions: [aws-x, k8s-z]
    logs: [aws-x]
    traces: [k8s-z]
  admin@example.com:
    partitions: ["*"]
    role: admin
  scoped@example.com:
    partitions: [doctor]
    role: admin
aws_bindings:
  - partition: aws-x
    account: "123456789012"
    region: us-east-1
`

func newTestGate(t *testing.T, enforce bool) *PolicyGate {
	t.Helper()
	file, err := policy.ParseFile([]byte(testPolicyYAML))
	if err != nil {
		t.Fatalf("parse policy: %v", err)
	}
	bundle, _, err := policy.Compile(file, nil, time.Unix(0, 0))
	if err != nil {
		t.Fatalf("compile policy: %v", err)
	}
	data, err := policy.MarshalBundle(*bundle)
	if err != nil {
		t.Fatalf("marshal bundle: %v", err)
	}
	path := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	gate := NewPolicyGate(PolicyOptions{
		File:    path,
		Enforce: enforce,
		Logger:  log.New(io.Discard, "", 0),
	})
	if gate == nil {
		t.Fatal("expected a gate")
	}
	if err := gate.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	return gate
}

func foo() authz.Identity   { return authz.Identity{Subject: "foo", Email: "foo@example.com"} }
func admin() authz.Identity { return authz.Identity{Subject: "admin", Email: "admin@example.com"} }

func logRecords() []segment.LogRecord {
	return []segment.LogRecord{
		{Partition: "aws-x", Body: "x"},
		{Partition: "k8s-z", Body: "z"},
		{Partition: "", Body: "unlabeled"},
	}
}

func spanRecords() []segment.TraceRecord {
	return []segment.TraceRecord{
		{Partition: "aws-x", TraceID: "t1", SpanID: "s1"},
		{Partition: "k8s-z", TraceID: "t2", SpanID: "s2"},
	}
}

func TestFilterLogsAndTraces(t *testing.T) {
	gate := newTestGate(t, true)

	logs := gate.FilterLogs(foo(), logRecords())
	if len(logs) != 1 || logs[0].Partition != "aws-x" {
		t.Fatalf("expected only aws-x logs, got %+v", logs)
	}

	spans := gate.FilterSpans(foo(), spanRecords())
	if len(spans) != 1 || spans[0].Partition != "k8s-z" {
		t.Fatalf("expected only k8s-z spans, got %+v", spans)
	}
}

func TestObserveModeDoesNotFilter(t *testing.T) {
	gate := newTestGate(t, false)
	logs := gate.FilterLogs(foo(), logRecords())
	if len(logs) != 3 {
		t.Fatalf("observe mode must return all records, got %d", len(logs))
	}
	spans := gate.FilterSpans(foo(), spanRecords())
	if len(spans) != 2 {
		t.Fatalf("observe mode must return all spans, got %d", len(spans))
	}
}

func TestAdminBypass(t *testing.T) {
	gate := newTestGate(t, true)
	if len(gate.FilterLogs(admin(), logRecords())) != 3 {
		t.Fatal("admin must keep every log record")
	}
	if len(gate.FilterSpans(admin(), spanRecords())) != 2 {
		t.Fatal("admin must keep every span")
	}
	bg := authz.Identity{Subject: "break-glass-admin"}
	if !gate.IsAdmin(bg) {
		t.Fatal("break-glass subject must be treated as admin")
	}
	// The production break-glass verifier attaches the reserved name as a
	// ClientID, not a Subject. Both spellings must bypass filtering.
	bgClient := authz.Identity{ClientID: "break-glass-admin"}
	if !gate.IsAdmin(bgClient) {
		t.Fatal("break-glass client id must be treated as admin")
	}
	if len(gate.FilterLogs(bgClient, logRecords())) != 3 {
		t.Fatal("break-glass client id must keep every log record")
	}
}

func TestObserveModeReportsWouldFilter(t *testing.T) {
	gate := newTestGate(t, false)
	if got := countLogDrops(gate, foo(), logRecords()); got != 2 {
		t.Fatalf("observe log drops = %d, want 2", got)
	}
	if got := countSpanDrops(gate, foo(), spanRecords()); got != 1 {
		t.Fatalf("observe span drops = %d, want 1", got)
	}
}

func TestFailClosedWhenNotReady(t *testing.T) {
	gate := NewPolicyGate(PolicyOptions{
		File:    filepath.Join(t.TempDir(), "missing.json"),
		Enforce: true,
		Logger:  log.New(io.Discard, "", 0),
	})
	if gate.Ready() {
		t.Fatal("gate must not be ready")
	}
	if got := gate.FilterLogs(foo(), logRecords()); len(got) != 0 {
		t.Fatalf("enforce without a policy must drop all records, got %d", len(got))
	}
	if gate.Allowed(foo(), policy.SignalLogs) {
		t.Fatal("enforce without a policy must deny authenticated callers")
	}
	if !gate.Allowed(foo(), policy.SignalMetrics) {
		t.Fatal("metrics are always allowed")
	}
	if !gate.Allowed(authz.Identity{Subject: "break-glass-admin"}, policy.SignalLogs) {
		t.Fatal("break-glass admin must pass even without a loaded policy")
	}
}

func TestAnonymousUnderEnforcement(t *testing.T) {
	gate := newTestGate(t, true)
	var anon authz.Identity
	if gate.Allowed(anon, policy.SignalLogs) || gate.Allowed(anon, policy.SignalTraces) {
		t.Fatal("anonymous callers must be denied under enforcement")
	}
	if !gate.Allowed(anon, policy.SignalMetrics) {
		t.Fatal("metrics stay open")
	}
}

func TestAWSCanonicalization(t *testing.T) {
	gate := newTestGate(t, true)
	records := []segment.LogRecord{{
		Partition: "us-east-1",
		ResourceAttributes: map[string]string{
			"aws_account": "123456789012",
			"aws_region":  "us-east-1",
		},
		Body: "cloudwatch line",
	}}
	kept := gate.FilterLogs(foo(), records)
	if len(kept) != 1 || kept[0].Partition != "aws-x" {
		t.Fatalf("expected record canonicalized to aws-x, got %+v", kept)
	}

	// Region-only fallback: the pre-binding behavior stored the region as
	// guardian_partition, so a bare region name must still resolve.
	regionOnly := gate.FilterLogs(foo(), []segment.LogRecord{{Partition: "us-east-1", Body: "line"}})
	if len(regionOnly) != 1 || regionOnly[0].Partition != "aws-x" {
		t.Fatalf("expected region-only record canonicalized to aws-x, got %+v", regionOnly)
	}
}

func TestReadPartitionsIncludesAWSAliases(t *testing.T) {
	gate := newTestGate(t, true)

	logs, restricted := gate.ReadPartitions(foo(), policy.SignalLogs)
	if !restricted {
		t.Fatal("logs should be restricted for foo")
	}
	wantLogs := []string{"123456789012", "aws-x", "us-east-1"}
	if len(logs) != len(wantLogs) {
		t.Fatalf("log read partitions = %v, want %v", logs, wantLogs)
	}
	for i, want := range wantLogs {
		if logs[i] != want {
			t.Fatalf("log read partitions = %v, want %v", logs, wantLogs)
		}
	}

	// k8s-z has no AWS binding, so only the canonical name is pushed down.
	traces, restricted := gate.ReadPartitions(foo(), policy.SignalTraces)
	if !restricted || len(traces) != 1 || traces[0] != "k8s-z" {
		t.Fatalf("trace read partitions = %v, restricted=%v; want [k8s-z]", traces, restricted)
	}

	// Admins are not restricted, so nothing is pushed down. Observe mode still
	// reports the set (the SQL console uses it), but the query layer only
	// pushes it down while enforcement is active.
	if parts, restricted := gate.ReadPartitions(admin(), policy.SignalTraces); restricted || parts != nil {
		t.Fatalf("admin read partitions = %v, restricted=%v; want unrestricted", parts, restricted)
	}
	if _, restricted := newTestGate(t, false).ReadPartitions(foo(), policy.SignalLogs); !restricted {
		t.Fatal("ReadPartitions should still report the visible set in observe mode")
	}
}

func TestCanSeePartition(t *testing.T) {
	gate := newTestGate(t, true)
	if !gate.CanSeePartition(foo(), "aws-x") || !gate.CanSeePartition(foo(), "k8s-z") {
		t.Fatal("foo should see granted partitions")
	}
	if gate.CanSeePartition(foo(), "other") {
		t.Fatal("foo should not see an ungranted partition")
	}
	if gate.CanSeePartition(foo(), "") {
		t.Fatal("empty partition should be denied under enforcement")
	}
	if !gate.CanSeePartition(admin(), "other") {
		t.Fatal("admin should see every partition")
	}
	observe := newTestGate(t, false)
	if !observe.CanSeePartition(foo(), "other") {
		t.Fatal("observe mode should not filter")
	}
}

func TestSignalForPath(t *testing.T) {
	cases := []struct {
		path   string
		signal policy.Signal
		ok     bool
	}{
		{"/v1/logs/search", policy.SignalLogs, true},
		{"/loki/api/v1/query_range", policy.SignalLogs, true},
		{"/v1/traces/recent", policy.SignalTraces, true},
		{"/api/v2/traces/abc", policy.SignalTraces, true},
		{"/api/search", policy.SignalTraces, true},
		{"/api/metrics/query", policy.SignalTraces, true},
		{"/api/v1/query", "", false},
		{"/v1/metrics/range", "", false},
		{"/v1/services/discover", "", false},
		{"/healthz", "", false},
	}
	for _, tc := range cases {
		signal, ok := SignalForPath(tc.path)
		if ok != tc.ok || signal != tc.signal {
			t.Fatalf("SignalForPath(%q) = (%q,%v), want (%q,%v)", tc.path, signal, ok, tc.signal, tc.ok)
		}
	}
}

func TestMiddleware(t *testing.T) {
	gate := newTestGate(t, true)
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := gate.Middleware(next)

	// Anonymous request to a logs path is rejected.
	req := httptest.NewRequest(http.MethodGet, "/v1/logs/search", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("anonymous logs request: got %d, want 403", rec.Code)
	}

	// Metrics paths are never gated.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/query", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics request: got %d, want 200", rec.Code)
	}

	// Authenticated request passes the request-level gate (record filtering
	// happens in the backend decorator).
	req = httptest.NewRequest(http.MethodGet, "/v1/traces/recent", nil)
	req = req.WithContext(authz.ContextWithIdentity(req.Context(), foo()))
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("authenticated trace request: got %d, want 200", rec.Code)
	}
}

func TestVisiblePartitionsForSQLRespectsSignalScopes(t *testing.T) {
	for _, enforce := range []bool{true, false} {
		gate := newTestGate(t, enforce)
		logs, restricted := gate.VisiblePartitions(foo(), policy.SignalLogs)
		if !restricted || len(logs) != 1 || logs[0] != "aws-x" {
			t.Fatalf("enforce=%v logs = %v, restricted=%v; want [aws-x] restricted", enforce, logs, restricted)
		}
		traces, restricted := gate.VisiblePartitions(foo(), policy.SignalTraces)
		if !restricted || len(traces) != 1 || traces[0] != "k8s-z" {
			t.Fatalf("enforce=%v traces = %v, restricted=%v; want [k8s-z] restricted", enforce, traces, restricted)
		}
		metrics, restricted := gate.VisiblePartitions(foo(), policy.SignalMetrics)
		if restricted || metrics != nil {
			t.Fatalf("enforce=%v metrics = %v, restricted=%v; want unrestricted", enforce, metrics, restricted)
		}
		adminLogs, restricted := gate.VisiblePartitions(admin(), policy.SignalLogs)
		if restricted || adminLogs != nil {
			t.Fatalf("enforce=%v admin logs = %v, restricted=%v; want unrestricted", enforce, adminLogs, restricted)
		}
	}
}

func TestAccessiblePartitionsUsesPartitionScope(t *testing.T) {
	gate := newTestGate(t, true)
	partitions, restricted := gate.AccessiblePartitions(foo())
	if !restricted {
		t.Fatal("expected a restricted partition list")
	}
	if len(partitions) != 2 || partitions[0] != "aws-x" || partitions[1] != "k8s-z" {
		t.Fatalf("partitions = %v, want [aws-x k8s-z]", partitions)
	}
	if _, restricted := gate.AccessiblePartitions(admin()); restricted {
		t.Fatal("admin must be unrestricted")
	}

	observe := newTestGate(t, false)
	if _, restricted := observe.AccessiblePartitions(foo()); restricted {
		t.Fatal("observe-only gate must not restrict the catalog")
	}
}

func TestCanReadAudit(t *testing.T) {
	gate := newTestGate(t, true)
	if gate.CanReadAudit(authz.Identity{}) {
		t.Fatal("anonymous caller must be denied under enforcement")
	}
	if gate.CanReadAudit(foo()) {
		t.Fatal("non-audit/non-admin caller must be denied under enforcement")
	}
	if !gate.CanReadAudit(admin()) {
		t.Fatal("admin caller must be allowed")
	}
	if !gate.CanReadAudit(authz.Identity{Subject: "break-glass-admin"}) {
		t.Fatal("break-glass admin must be allowed")
	}
	auditor := authz.Identity{Subject: "auditor", Email: "auditor@example.com", Groups: []string{"audit"}}
	if !gate.CanReadAudit(auditor) {
		t.Fatal("audit group caller must be allowed")
	}

	observe := newTestGate(t, false)
	if !observe.CanReadAudit(foo()) {
		t.Fatal("observe-only gate must allow audit reads")
	}
}

// An admin grant scoped to explicit partitions is not a global admin, but it
// must still hold the admin role on those partitions (Sentinel write access).
func TestRoleIsPartitionScoped(t *testing.T) {
	gate := newTestGate(t, true)
	id := authz.Identity{Subject: "scoped", Email: "scoped@example.com"}
	if gate.IsAdmin(id) {
		t.Fatal("partition-scoped admin must not be a global admin")
	}
	if got := gate.Role(id, "doctor"); got != authz.RoleAdmin {
		t.Fatalf("Role(doctor) = %q, want admin", got)
	}
	if got := gate.Role(id, "aws-x"); got != "" {
		t.Fatalf("Role(aws-x) = %q, want none", got)
	}
	if got := gate.Role(admin(), "anything"); got != authz.RoleAdmin {
		t.Fatalf("Role(admin, anything) = %q, want admin", got)
	}
}
