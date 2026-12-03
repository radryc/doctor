package access

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/segment"
	"github.com/radryc/monofs/pkg/authz"
	"github.com/radryc/monofs/pkg/authz/policy"
)

const extraPolicyYAML = `
version: 1
defaults:
  partitions: deny
  logs: deny
  traces: deny
  monofs: deny
users:
  wild@example.com:
    partitions: ["*"]
    logs: ["*"]
  scopeless@example.com:
    logs: [doctor]
  logsonly@example.com:
    logs: [doctor]
  viewer@example.com:
    partitions: [doctor]
    logs: [doctor]
    role: viewer
  maintainer@example.com:
    partitions: [doctor]
    logs: [doctor]
    role: maintainer
aws_bindings:
  - partition: aws-x
    account: "123456789012"
    region: us-east-1
`

func newExtraGate(t *testing.T, enforce bool) *PolicyGate {
	t.Helper()
	file, err := policy.ParseFile([]byte(extraPolicyYAML))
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
	gate := NewPolicyGate(PolicyOptions{File: path, Enforce: enforce, Logger: log.New(io.Discard, "", 0)})
	if gate == nil {
		t.Fatal("expected a gate")
	}
	if err := gate.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	return gate
}

func TestPolicyGateNilAndDisabled(t *testing.T) {
	if gate := NewPolicyGate(PolicyOptions{URL: "  ", File: "  "}); gate != nil {
		t.Fatalf("empty options returned a gate: %#v", gate)
	}
	urlGate := NewPolicyGate(PolicyOptions{URL: "https://guardiand.example.com/api/access/policy", Token: " tok ", Logger: nil})
	if urlGate == nil || !urlGate.Enabled() {
		t.Fatal("URL-configured gate should be enabled")
	}

	var nilGate *PolicyGate
	nilGate.Run(context.Background())
	if err := nilGate.Refresh(context.Background()); err != nil {
		t.Fatalf("nil Refresh: %v", err)
	}
	if nilGate.Enabled() {
		t.Fatal("nil gate reported enabled")
	}
	if nilGate.Ready() || nilGate.Enforced() {
		t.Fatal("nil gate reported ready/enforced")
	}
	if got := nilGate.Version(); got != "" {
		t.Fatalf("nil Version = %q", got)
	}
	if got := nilGate.CurrentPolicy(); got != nil {
		t.Fatalf("nil CurrentPolicy = %#v", got)
	}
	if got := nilGate.Role(authz.Identity{Subject: "a"}, "doctor"); got != "" {
		t.Fatalf("nil Role = %q", got)
	}
	if !nilGate.CanReadAudit(authz.Identity{Subject: "a"}) {
		t.Fatal("nil gate should allow audit reads (feature disabled)")
	}
	if got := nilGate.CanonicalPartition("", "", "current"); got != "current" {
		t.Fatalf("nil CanonicalPartition = %q", got)
	}
}

func TestPolicyGateRunAndRefresh(t *testing.T) {
	gate := newExtraGate(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	gate.Run(ctx)

	if !gate.Enabled() || !gate.Ready() || gate.Enforced() {
		t.Fatalf("gate state enabled=%v ready=%v enforced=%v", gate.Enabled(), gate.Ready(), gate.Enforced())
	}
	if got := gate.Version(); got == "" {
		t.Fatal("expected a policy version")
	}
	if gate.CurrentPolicy() == nil {
		t.Fatal("expected a current policy")
	}
	if got := gate.Role(authz.Identity{Subject: "wild@example.com"}, "doctor"); got != "" {
		t.Fatalf("wild user Role = %q, want none", got)
	}
	if got := gate.Role(authz.Identity{Subject: "viewer@example.com"}, ""); got != "" {
		t.Fatalf("blank partition Role = %q", got)
	}
}

func TestPolicyGateVisiblePartitionsWildcard(t *testing.T) {
	gate := newExtraGate(t, true)
	wild := authz.Identity{Subject: "wild@example.com"}

	if parts, restricted := gate.VisiblePartitions(wild, policy.SignalLogs); restricted || parts != nil {
		t.Fatalf("wild logs = %v restricted=%v, want unrestricted", parts, restricted)
	}
	if parts, restricted := gate.VisiblePartitions(wild, policy.SignalTraces); !restricted || len(parts) != 0 {
		t.Fatalf("wild traces = %v restricted=%v, want empty restricted", parts, restricted)
	}
}

func TestPolicyGateVisiblePartitionsWithoutPolicy(t *testing.T) {
	gate := NewPolicyGate(PolicyOptions{File: filepath.Join(t.TempDir(), "missing.json"), Enforce: true, Logger: log.New(io.Discard, "", 0)})
	id := authz.Identity{Subject: "anyone"}
	if parts, restricted := gate.VisiblePartitions(id, policy.SignalLogs); !restricted || len(parts) != 0 {
		t.Fatalf("not-ready VisiblePartitions = %v restricted=%v", parts, restricted)
	}
	if got, restricted := gate.ReadPartitions(id, policy.SignalLogs); !restricted || got == nil {
		t.Fatalf("ReadPartitions = %v restricted=%v, want empty restricted", got, restricted)
	}
	if gate.CanSeePartition(id, "doctor") {
		t.Fatal("not-ready gate must deny CanSeePartition")
	}
	if gate.CanModifyPartition(id, "doctor") {
		t.Fatal("not-ready gate must deny CanModifyPartition")
	}
	if gate.Allowed(id, policy.SignalLogs) {
		t.Fatal("not-ready gate must deny Allowed")
	}
	if parts, restricted := gate.AccessiblePartitions(id); restricted || parts != nil {
		t.Fatalf("not-ready AccessiblePartitions = %v restricted=%v", parts, restricted)
	}
}

func TestPolicyGateReadPartitionsEmptyAndAccessible(t *testing.T) {
	gate := newExtraGate(t, true)
	// No partition grant at all: restricted but empty.
	id := authz.Identity{Subject: "scopeless@example.com"}
	parts, restricted := gate.ReadPartitions(id, policy.SignalLogs)
	if !restricted || len(parts) != 0 {
		t.Fatalf("ReadPartitions = %v restricted=%v, want empty restricted", parts, restricted)
	}

	// A grant without partitions yields a nil names list from the policy.
	logsonly := authz.Identity{Subject: "logsonly@example.com"}
	parts, restricted = gate.AccessiblePartitions(logsonly)
	if !restricted || len(parts) != 0 {
		t.Fatalf("AccessiblePartitions = %v restricted=%v, want empty restricted", parts, restricted)
	}
}

func TestPolicyGateObserveModeShortCircuits(t *testing.T) {
	gate := newExtraGate(t, false)
	id := authz.Identity{Subject: "viewer@example.com"}
	if !gate.Allowed(id, policy.SignalLogs) {
		t.Fatal("observe mode should allow")
	}
	if !gate.CanSeePartition(id, "") {
		t.Fatal("observe mode should allow CanSeePartition")
	}
	if !gate.CanModifyPartition(id, "") {
		t.Fatal("observe mode should allow CanModifyPartition")
	}
	if !gate.PartitionVisible(id, "", policy.SignalLogs) {
		t.Fatal("observe mode should allow PartitionVisible")
	}
}

func TestPolicyGateCanModifyPartition(t *testing.T) {
	gate := newExtraGate(t, true)
	viewer := authz.Identity{Subject: "viewer@example.com"}
	maintainer := authz.Identity{Subject: "maintainer@example.com"}
	if gate.CanModifyPartition(viewer, "doctor") {
		t.Fatal("viewer must not modify")
	}
	if !gate.CanModifyPartition(maintainer, "doctor") {
		t.Fatal("maintainer should modify")
	}
	if gate.CanModifyPartition(maintainer, "") {
		t.Fatal("blank partition must be denied")
	}
	if gate.CanModifyPartition(authz.Identity{}, "doctor") {
		t.Fatal("anonymous caller must be denied")
	}
	if !gate.CanModifyPartition(authz.Identity{Subject: "break-glass-admin"}, "doctor") {
		t.Fatal("break-glass admin should modify")
	}
}

func TestPolicyGatePartitionHelpers(t *testing.T) {
	gate := newExtraGate(t, true)
	id := authz.Identity{Subject: "viewer@example.com"}
	if !gate.PartitionVisible(id, "doctor", policy.SignalMetrics) {
		t.Fatal("metrics should always be visible")
	}
	if !gate.PartitionVisible(id, "doctor", policy.SignalLogs) {
		t.Fatal("partition-scoped user should see doctor logs")
	}
	if gate.PartitionVisible(id, "", policy.SignalLogs) {
		t.Fatal("blank partition must be denied under enforcement")
	}
	if !gate.partitionReadable(id, "", policy.SignalMetrics) {
		t.Fatal("partitionReadable metrics should pass")
	}
	if gate.partitionReadable(id, "", policy.SignalLogs) {
		t.Fatal("partitionReadable blank partition should fail")
	}
	if !gate.partitionReadable(authz.Identity{Subject: "break-glass-admin"}, "", policy.SignalLogs) {
		t.Fatal("partitionReadable admin should pass")
	}

	// A gate without a loaded policy cannot predict observe-mode decisions.
	notReady := NewPolicyGate(PolicyOptions{File: filepath.Join(t.TempDir(), "missing.json"), Enforce: true, Logger: log.New(io.Discard, "", 0)})
	if !notReady.partitionReadable(id, "", policy.SignalLogs) {
		t.Fatal("partitionReadable without a policy should pass")
	}
	if notReady.PartitionVisible(id, "", policy.SignalLogs) {
		t.Fatal("not-ready enforced gate should fail closed")
	}
}

func TestFilterNilsAndEmpty(t *testing.T) {
	var nilGate *PolicyGate
	logs := []segment.LogRecord{{Partition: "a"}}
	if got := nilGate.FilterLogs(authz.Identity{}, logs); len(got) != 1 {
		t.Fatalf("nil FilterLogs = %v", got)
	}
	if got := nilGate.FilterLogs(authz.Identity{}, nil); got != nil {
		t.Fatalf("nil FilterLogs(nil) = %v", got)
	}
	spans := []segment.TraceRecord{{Partition: "a"}}
	if got := nilGate.FilterSpans(authz.Identity{}, spans); len(got) != 1 {
		t.Fatalf("nil FilterSpans = %v", got)
	}
	if got := nilGate.FilterSpans(authz.Identity{}, nil); got != nil {
		t.Fatalf("nil FilterSpans(nil) = %v", got)
	}
}

func TestMergedAttributesAndPrincipalString(t *testing.T) {
	resource := map[string]string{"a": "1"}
	attrs := map[string]string{"b": "2", "a": "override"}
	merged := mergedAttributes(resource, attrs)
	if merged["a"] != "override" || merged["b"] != "2" {
		t.Fatalf("merged = %#v", merged)
	}
	if got := mergedAttributes(resource, nil); got["a"] != "1" || len(got) != 1 {
		t.Fatalf("resource-only merge = %#v", got)
	}
	if got := principalString(authz.Identity{ClientID: "ci"}); got != "client:ci" {
		t.Fatalf("client principal = %q", got)
	}
	if got := principalString(authz.Identity{Subject: "alice"}); got != "user:alice" {
		t.Fatalf("subject principal = %q", got)
	}
	if got := principalString(authz.Identity{Email: "a@example.com"}); got != "user:a@example.com" {
		t.Fatalf("email principal = %q", got)
	}
	if got := principalString(authz.Identity{}); got != "anonymous" {
		t.Fatalf("anonymous principal = %q", got)
	}
}

func TestMiddlewareUnavailableReason(t *testing.T) {
	gate := NewPolicyGate(PolicyOptions{File: filepath.Join(t.TempDir(), "missing.json"), Enforce: true, Logger: log.New(io.Discard, "", 0)})
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	handler := gate.Middleware(next)

	req := httptest.NewRequest(http.MethodGet, "/v1/logs/search", nil)
	req = req.WithContext(authz.ContextWithIdentity(req.Context(), authz.Identity{Subject: "alice"}))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	if body := rec.Body.String(); !strings.Contains(body, "access policy unavailable") {
		t.Fatalf("body = %q", body)
	}

	// Non-signal paths pass through even when the gate is unavailable.
	req = httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("health status = %d", rec.Code)
	}

	// A nil or observe gate is a no-op.
	var nilGate *PolicyGate
	rec = httptest.NewRecorder()
	nilGate.Middleware(next).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/logs", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("nil middleware status = %d", rec.Code)
	}
}

// ---- resolver coverage ----

func TestAllowAllAndNames(t *testing.T) {
	decision, err := AllowAll{}.Allowed(context.Background(), authz.Identity{}, Endpoint{Name: "x"}, SignalLogs)
	if err != nil || !decision.Allowed || decision.Resolver != "allow-all" {
		t.Fatalf("decision = %#v err = %v", decision, err)
	}
	if got := (AllowAll{}).ResolverName(); got != "allow-all" {
		t.Fatalf("name = %q", got)
	}
	if got := (&Static{}).ResolverName(); got != "static" {
		t.Fatalf("static name = %q", got)
	}
	if got := (&Chain{}).ResolverName(); got != "chain" {
		t.Fatalf("chain name = %q", got)
	}
}

func TestStaticEmailDeny(t *testing.T) {
	resolver := NewStatic("", "", "blocked@example.com")
	decision, err := resolver.Allowed(context.Background(), authz.Identity{Subject: "s", Email: "blocked@example.com"}, Endpoint{Name: "x"}, SignalLogs)
	if err != nil || decision.Allowed || decision.Reason != "email denied" {
		t.Fatalf("decision = %#v err = %v", decision, err)
	}
	// An empty email never matches the deny list.
	decision, err = resolver.Allowed(context.Background(), authz.Identity{Subject: "s"}, Endpoint{Name: "x"}, SignalLogs)
	if err != nil || decision.Allowed {
		t.Fatalf("decision = %#v err = %v", decision, err)
	}
}

type failingResolver struct{ err error }

func (f failingResolver) Allowed(context.Context, authz.Identity, Endpoint, Signal) (Decision, error) {
	return Decision{}, f.err
}
func (f failingResolver) ResolverName() string { return "failing" }

func TestChainErrorsAndEmpty(t *testing.T) {
	sentinel := errors.New("boom")
	chain := NewChain(failingResolver{err: sentinel}, AllowAll{})
	if _, err := chain.Allowed(context.Background(), authz.Identity{}, Endpoint{Name: "x"}, SignalLogs); !errors.Is(err, sentinel) {
		t.Fatalf("err = %v, want boom", err)
	}
	empty := NewChain()
	decision, err := empty.Allowed(context.Background(), authz.Identity{Subject: "a"}, Endpoint{Name: "x"}, SignalLogs)
	if err != nil {
		t.Fatalf("empty chain err = %v", err)
	}
	if decision.Resolver != "chain" || decision.Reason != "no resolver allowed" || decision.Allowed {
		t.Fatalf("empty chain decision = %#v", decision)
	}
}

func TestGateNilAndResolverName(t *testing.T) {
	var nilGate *Gate
	if got := nilGate.ResolverName(); got != "none" {
		t.Fatalf("nil ResolverName = %q", got)
	}
	if got := NewGate(nil, nil, nil, nil).ResolverName(); got != "none" {
		t.Fatalf("resolverless ResolverName = %q", got)
	}
	if got := NewGate(AllowAll{}, nil, nil, nil).ResolverName(); got != "allow-all" {
		t.Fatalf("ResolverName = %q", got)
	}

	allowed, decision, enforced := nilGate.Allowed(context.Background(), authz.Identity{}, Endpoint{Name: "x"}, SignalLogs)
	if !allowed || enforced || decision.Resolver != "none" {
		t.Fatalf("nil Allowed = %v %#v %v", allowed, decision, enforced)
	}
	if got := nilGate.Decide(context.Background(), authz.Identity{}, Endpoint{Name: "x"}, SignalLogs); got.Resolver != "none" || !got.Allowed {
		t.Fatalf("nil Decide = %#v", got)
	}
}

func TestGateErrorAndObserveCallback(t *testing.T) {
	sentinel := errors.New("resolver down")
	var observed Decision
	gate := NewGate(failingResolver{err: sentinel}, map[Signal]bool{SignalLogs: true}, nil, func(d Decision) {
		observed = d
	})
	allowed, decision, enforced := gate.Allowed(context.Background(), authz.Identity{Subject: "a"}, Endpoint{Name: "x"}, SignalLogs)
	if allowed || !enforced {
		t.Fatalf("allowed=%v enforced=%v", allowed, enforced)
	}
	if decision.Reason != "resolver down" || observed.Reason != "resolver down" {
		t.Fatalf("decision=%#v observed=%#v", decision, observed)
	}
	got := gate.Decide(context.Background(), authz.Identity{Subject: "a"}, Endpoint{Name: "x"}, SignalLogs)
	if got.Allowed || got.Reason != "resolver down" || got.Resolver != "failing" {
		t.Fatalf("Decide = %#v", got)
	}
}

func TestGateLogsDeniedDecisions(t *testing.T) {
	var buf logBuffer
	logger := log.New(&buf, "", 0)
	// Observe mode logs "observe".
	observe := NewGate(NewStatic("", "", ""), nil, logger, nil)
	observe.Allowed(context.Background(), authz.Identity{Subject: "a"}, Endpoint{Name: "x"}, SignalLogs)
	if buf.Len() == 0 {
		t.Fatal("expected an observe-mode log line")
	}
	buf.Reset()
	// Enforce mode logs "enforce".
	enforce := NewGate(NewStatic("", "", ""), map[Signal]bool{SignalLogs: true}, logger, nil)
	enforce.Allowed(context.Background(), authz.Identity{Subject: "a"}, Endpoint{Name: "x"}, SignalLogs)
	if buf.Len() == 0 {
		t.Fatal("expected an enforce-mode log line")
	}
}

type logBuffer struct {
	data []byte
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.data = append(b.data, p...)
	return len(p), nil
}
func (b *logBuffer) Len() int       { return len(b.data) }
func (b *logBuffer) Reset()         { b.data = nil }
func (b *logBuffer) String() string { return string(b.data) }

func TestTTLDuration(t *testing.T) {
	if got := TTLDuration(0); got != time.Minute {
		t.Fatalf("zero TTL = %v", got)
	}
	if got := TTLDuration(-time.Second); got != time.Minute {
		t.Fatalf("negative TTL = %v", got)
	}
	if got := TTLDuration(5 * time.Second); got != 5*time.Second {
		t.Fatalf("positive TTL = %v", got)
	}
}

// ---- owners coverage ----

func TestOwnersNoSourceAndPathFallback(t *testing.T) {
	resolver := NewOwners(nil, nil, "", time.Minute)
	decision, err := resolver.Allowed(context.Background(), authz.Identity{Subject: "alice"}, Endpoint{Name: "x"}, SignalLogs)
	if err != nil || decision.Allowed || decision.Reason != "no owners source configured" {
		t.Fatalf("decision = %#v err = %v", decision, err)
	}

	source := &fakeOwnersSource{files: map[string]*authz.OwnersFile{
		"doctor/v1/endpoints/loki": ownerFile([]string{"alice"}, nil, nil),
	}}
	fallback := NewOwners(source, nil, " /doctor/v1/endpoints/ ", time.Minute)
	if fallback.Root != "doctor/v1/endpoints" {
		t.Fatalf("root = %q", fallback.Root)
	}
	decision, err = fallback.Allowed(context.Background(), authz.Identity{Subject: "alice"}, Endpoint{Name: "loki"}, SignalLogs)
	if err != nil || !decision.Allowed {
		t.Fatalf("fallback owners path decision = %#v err = %v", decision, err)
	}
}

type errorOwnersSource struct{ err error }

func (e errorOwnersSource) LoadOwners(context.Context, string) (*authz.OwnersFile, error) {
	return nil, e.err
}
func (e errorOwnersSource) Version(context.Context, string) (string, error) { return "", nil }

func TestOwnersLoadError(t *testing.T) {
	sentinel := errors.New("disk on fire")
	resolver := NewOwners(errorOwnersSource{err: sentinel}, nil, "", time.Minute)
	_, err := resolver.Allowed(context.Background(), authz.Identity{Subject: "alice"}, Endpoint{Name: "x"}, SignalLogs)
	if !errors.Is(err, sentinel) {
		t.Fatalf("err = %v, want sentinel", err)
	}
}

type blockingOwnersSource struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingOwnersSource) LoadOwners(_ context.Context, _ string) (*authz.OwnersFile, error) {
	b.once.Do(func() { close(b.started) })
	<-b.release
	return nil, nil
}
func (b *blockingOwnersSource) Version(context.Context, string) (string, error) { return "", nil }

func TestOwnersInflightDeduplication(t *testing.T) {
	source := &blockingOwnersSource{started: make(chan struct{}), release: make(chan struct{})}
	resolver := NewOwners(source, nil, "", time.Minute)
	endpoint := Endpoint{Name: "x"}

	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		_, _ = resolver.Allowed(context.Background(), authz.Identity{Subject: "alice"}, endpoint, SignalLogs)
	}()
	<-source.started

	secondDone := make(chan struct{})
	secondErr := make(chan error, 1)
	go func() {
		defer close(secondDone)
		_, err := resolver.Allowed(context.Background(), authz.Identity{Subject: "bob"}, endpoint, SignalLogs)
		secondErr <- err
	}()

	// The second caller must be waiting on the in-flight load, which finishes
	// once release closes.
	close(source.release)
	<-firstDone
	<-secondDone
	if err := <-secondErr; err != nil {
		t.Fatalf("second caller err = %v", err)
	}
}

func TestOwnersInflightContextCancel(t *testing.T) {
	source := &blockingOwnersSource{started: make(chan struct{}), release: make(chan struct{})}
	resolver := NewOwners(source, nil, "", time.Minute)
	endpoint := Endpoint{Name: "x"}

	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		_, _ = resolver.Allowed(context.Background(), authz.Identity{Subject: "alice"}, endpoint, SignalLogs)
	}()
	<-source.started

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := resolver.Allowed(ctx, authz.Identity{Subject: "bob"}, endpoint, SignalLogs); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	close(source.release)
	<-firstDone
}

func TestOwnersInvalidateReloads(t *testing.T) {
	source := &fakeOwnersSource{files: map[string]*authz.OwnersFile{
		"doctor/v1/endpoints/loki": ownerFile([]string{"alice"}, nil, nil),
	}}
	resolver := NewOwners(source, nil, "", time.Minute)
	endpoint := Endpoint{Name: "loki", OwnersPath: "doctor/v1/endpoints/loki"}
	id := authz.Identity{Subject: "alice"}
	if _, err := resolver.Allowed(context.Background(), id, endpoint, SignalLogs); err != nil {
		t.Fatal(err)
	}
	resolver.Invalidate()
	if _, err := resolver.Allowed(context.Background(), id, endpoint, SignalLogs); err != nil {
		t.Fatal(err)
	}
	if got := source.loads["doctor/v1/endpoints/loki"]; got != 2 {
		t.Fatalf("loads = %d, want 2 after invalidate", got)
	}
}

func TestGrantsAllowSkips(t *testing.T) {
	grants := []authz.Grant{
		{Partition: "other", Role: authz.RoleAdmin, Subject: "alice"},
		{Partition: "doctor", Role: authz.Role(""), Subject: "alice"},
		{Partition: "doctor", Role: authz.RoleViewer, Subject: "alice"},
	}
	if !grantsAllow(grants, authz.Identity{Subject: "alice"}, "doctor") {
		t.Fatal("expected a matching viewer grant to allow")
	}
	if grantsAllow(grants, authz.Identity{Subject: "bob"}, "doctor") {
		t.Fatal("unlisted subject must be denied")
	}
}

// ---- monoFS source coverage ----

type fakeFileReader struct {
	data []byte
	err  error
}

func (f fakeFileReader) ReadFile(context.Context, string) ([]byte, error) {
	return f.data, f.err
}

func TestMonoFSSource(t *testing.T) {
	source := &MonoFSSource{}
	if _, err := source.Version(context.Background(), "dir"); err != nil {
		t.Fatalf("Version err = %v", err)
	}
	if file, err := source.LoadOwners(context.Background(), "dir"); err != nil || file != nil {
		t.Fatalf("nil reader = %#v err = %v", file, err)
	}

	missing := &MonoFSSource{Reader: fakeFileReader{err: os.ErrNotExist}}
	if file, err := missing.LoadOwners(context.Background(), "dir"); err != nil || file != nil {
		t.Fatalf("missing OWNERS = %#v err = %v", file, err)
	}

	sentinel := errors.New("read failed")
	failing := &MonoFSSource{Reader: fakeFileReader{err: sentinel}}
	if _, err := failing.LoadOwners(context.Background(), "dir"); !errors.Is(err, sentinel) {
		t.Fatalf("err = %v, want sentinel", err)
	}

	ok := &MonoFSSource{Reader: fakeFileReader{data: []byte("version: 1\nviewers:\n  - alice\n")}}
	file, err := ok.LoadOwners(context.Background(), "dir")
	if err != nil || file == nil || len(file.Viewers) != 1 {
		t.Fatalf("file = %#v err = %v", file, err)
	}

	invalid := &MonoFSSource{Reader: fakeFileReader{data: []byte("not: owners")}}
	if _, err := invalid.LoadOwners(context.Background(), "dir"); err == nil {
		t.Fatal("expected a parse error for invalid OWNERS")
	}
}

// ---- owners policy-side helpers ----

func TestOwnersDirectGrantSkips(t *testing.T) {
	// Calling grantsAllow with a viewer grant on the wrong partition and a
	// non-view role exercises the skip branches above.
	if grantsAllow([]authz.Grant{{Partition: "other", Role: authz.RoleViewer, Subject: "alice"}}, authz.Identity{Subject: "alice"}, "doctor") {
		t.Fatal("wrong-partition grant must not allow")
	}
}
