package alerting

import (
	"context"
	"errors"
	"io"
	"log"
	"strings"
	"testing"
	"time"

	doctorstore "github.com/radryc/doctor/internal/store"
)

func TestCompileSLIAllKinds(t *testing.T) {
	base := SLO{Partition: "payments", Window: Duration(time.Hour), Objective: 99}

	// Custom ratio.
	custom := base
	custom.SLI = SLISpec{Kind: SLIKindCustomRatio, Good: "good_metric", Valid: "valid_metric"}
	good, valid, err := CompileSLI(custom, 0)
	if err != nil || good != "good_metric" || valid != "valid_metric" {
		t.Fatalf("custom ratio = %q %q %v", good, valid, err)
	}
	custom.SLI.Valid = ""
	if _, _, err := CompileSLI(custom, time.Hour); err == nil {
		t.Fatal("missing custom ratio valid should fail")
	}
	custom.SLI = SLISpec{Kind: SLIKindCustomRatio, Good: "g", Valid: "v"}

	// HTTP errors with service and extra filters.
	httpSLO := base
	httpSLO.Service = "payments.app"
	httpSLO.SLI = SLISpec{Kind: SLIKindHTTPErrors, Filters: map[string]string{"region": "us"}}
	good, valid, err = CompileSLI(httpSLO, time.Hour)
	if err != nil || !strings.Contains(good, "http_response_status_code") || !strings.Contains(valid, "http_server_request_duration_count") {
		t.Fatalf("http errors = %q %q %v", good, valid, err)
	}
	if !strings.Contains(good, `service="payments.app"`) || !strings.Contains(good, `region="us"`) {
		t.Fatalf("http filters = %q", good)
	}

	// HTTP latency defaults and validation.
	latency := base
	latency.SLI = SLISpec{Kind: SLIKindHTTPLatency, Service: "app"}
	good, _, err = CompileSLI(latency, time.Hour)
	if err != nil || !strings.Contains(good, `le="0.5"`) {
		t.Fatalf("latency default = %q %v", good, err)
	}
	latency.SLI.Threshold = "bad"
	if _, _, err := CompileSLI(latency, time.Hour); err == nil {
		t.Fatal("invalid latency threshold should fail")
	}

	// Unknown kind.
	unknown := base
	unknown.SLI = SLISpec{Kind: "bogus"}
	if _, _, err := CompileSLI(unknown, time.Hour); err == nil {
		t.Fatal("unknown SLI kind should fail")
	}

	if expr := SLOExpression("g", "v"); !strings.Contains(expr, "clamp_min") {
		t.Fatalf("slo expression = %q", expr)
	}
	if expr := BurnExpression("g", "v", 100, 14.4); !strings.Contains(expr, "0.001") {
		t.Fatalf("burn expression = %q", expr)
	}
	if body := selectorBody(nil); body != "" {
		t.Fatalf("empty selector body = %q", body)
	}
	if threshold, err := parseSLOThreshold(""); err != nil || threshold != 500*time.Millisecond {
		t.Fatalf("default threshold = %s %v", threshold, err)
	}
	if _, err := parseSLOThreshold("-1s"); err == nil {
		t.Fatal("negative threshold should fail")
	}

	filters := sloBaseFilters(SLO{
		Partition: "payments", Service: "svc",
		SLI: SLISpec{Kind: SLIKindHTTPErrors, Probe: "probe-x", Filters: map[string]string{"region": "us", "guardian_partition": "ignored"}},
	})
	names := map[string]bool{}
	for _, filter := range filters {
		names[filter.Name] = true
	}
	for _, want := range []string{"guardian_partition", "service", "guardian_probe_name", "region"} {
		if !names[want] {
			t.Fatalf("missing filter %q in %#v", want, filters)
		}
	}

	// Default name and slug fallbacks.
	slo := SLO{Tenant: "default", Partition: "payments", SLI: SLISpec{Kind: SLIKindProbeAvailability, Probe: "probe"}}
	if err := slo.EnsureDefaults(); err != nil {
		t.Fatal(err)
	}
	if slo.ID == "" || slo.Name == "" {
		t.Fatalf("defaults = %#v", slo)
	}
	if got := sloSlug("!!!"); got != "slo" {
		t.Fatalf("empty slug = %q", got)
	}
	if got := SLOBurnRate(1, 100); got == 0 {
		t.Fatal("zero budget burn should be non-zero")
	}
}

func TestEvaluateAllAndSharding(t *testing.T) {
	ctx := context.Background()
	files := NewMemoryStore()
	sloStore := NewSLOStore(files, "token", "/doctor/v1/slo")
	for i, id := range []string{"slo-a", "slo-b"} {
		slo := SLO{
			ID: id, Tenant: "default", Partition: "payments", Name: id,
			Service: "payments.app", Objective: 99,
			SLI:   SLISpec{Kind: SLIKindProbeAvailability, Service: "payments.app"},
			Window: Duration(28 * 24 * time.Hour), Enabled: boolPtr(i == 0),
		}
		if _, err := sloStore.Put(ctx, slo); err != nil {
			t.Fatal(err)
		}
	}
	svc := &SLOService{
		Store: sloStore, Querier: sloFakeQuerier{value: 0.995}, DefaultTenant: "default",
		Logger: log.New(io.Discard, "", 0),
	}
	svc.EvaluateAll(ctx)
	status, err := sloStore.GetStatus(ctx, "default", "payments", "slo-a")
	if err != nil || status.State == SLOStateError {
		t.Fatalf("status = %#v err=%v", status, err)
	}

	// Shard mismatch skips evaluation.
	shardSvc := &SLOService{
		Store: sloStore, Querier: sloFakeQuerier{value: 0.995}, DefaultTenant: "default",
		ShardCount: 2, ShardIndex: (ShardFor("default", "payments", "slo-a", 2) + 1) % 2,
	}
	shardSvc.EvaluateAll(ctx)

	// List failure is logged and returns.
	failingSLOStore := NewSLOStore(NewMemoryStore(), "token", "/doctor/v1/slo")
	failingSLOStore.Files = &tierAFailFiles{
		base: failingSLOStore.Files, readErr: map[string]error{}, listErr: map[string]error{failingSLOStore.Root: errors.New("boom")},
	}
	failingSvc := &SLOService{Store: failingSLOStore, Querier: sloFakeQuerier{value: 0.995}, Logger: log.New(io.Discard, "", 0), DefaultTenant: "default"}
	failingSvc.EvaluateAll(ctx)

	// Tenant defaulting and nil logger paths.
	plain := &SLOService{Store: sloStore}
	_ = plain.tenantOrDefault("")
	plain.logf("ignored")
}

func TestSLOStoreErrorBranches(t *testing.T) {
	ctx := context.Background()
	files := NewMemoryStore()
	sloStore := NewSLOStore(files, "token", "/doctor/v1/slo")
	slo := tierASLO("payments-availability")
	if _, err := sloStore.Put(ctx, slo); err != nil {
		t.Fatal(err)
	}

	_, fail, _ := tierAFailingStore(t)
	failingSLO := &SLOStore{Files: fail, Token: "token", Root: "/doctor/v1/slo", Principal: "test"}
	boom := errors.New("boom")

	fail.readErr[sloStore.sloPath("default", "payments", "payments-availability")] = boom
	if _, err := failingSLO.Get(ctx, "default", "payments", "payments-availability"); !errors.Is(err, boom) {
		t.Fatalf("slo get err = %v", err)
	}
	fail.readErr = map[string]error{}

	tierAWriteFile(t, NewStore(files, "token", "/x"), sloStore.sloPath("default", "payments", "broken"), "id: {a: b}")
	if _, err := sloStore.Get(ctx, "default", "payments", "broken"); err == nil {
		t.Fatal("expected corrupt slo error")
	}

	if _, err := sloStore.Put(ctx, SLO{Name: "invalid"}); err == nil {
		t.Fatal("expected invalid slo error")
	}
	fail.upsertErr = errors.New("conflict on version")
	if _, err := failingSLO.Put(ctx, slo); !errors.Is(err, doctorstore.ErrConflict) {
		t.Fatalf("conflict mapping err = %v", err)
	}
	fail.upsertErr = boom
	if _, err := failingSLO.Put(ctx, slo); !errors.Is(err, boom) {
		t.Fatalf("slo put err = %v", err)
	}

	statusPath := sloStore.statusPath("default", "payments", "payments-availability")
	tierAWriteFile(t, NewStore(files, "token", "/x"), statusPath, "{")
	if _, err := sloStore.GetStatus(ctx, "default", "payments", "payments-availability"); err == nil {
		t.Fatal("expected corrupt status error")
	}
	fail.upsertErr = boom
	if err := failingSLO.PutStatus(ctx, SLOStatus{}); !errors.Is(err, boom) {
		t.Fatalf("put status err = %v", err)
	}
	if err := failingSLO.DismissSuggestion(ctx, "default", "payments", "key"); !errors.Is(err, boom) {
		t.Fatalf("dismiss err = %v", err)
	}

	emptyRoot := NewSLOStore(NewMemoryStore(), "token", "///")
	if emptyRoot.Root != "/doctor/v1/slo" {
		t.Fatalf("empty root = %q", emptyRoot.Root)
	}
}

func TestGuardianHelperBranches(t *testing.T) {
	ctx := context.Background()

	source := &GuardianSource{Logger: log.New(io.Discard, "", 0)}
	source.logSummary(SourceSummary{Discovered: 2, Included: 1, Healthy: 1, Imported: 1, Resolved: 0})

	if policy := source.policyFor(ctx, GuardianPartitionSummary{Name: "payments"}); policy == nil || policy.Version == 0 {
		t.Fatalf("nil-store policy = %#v", policy)
	}

	api, store := testAPI(t)
	source.Store = store
	if policy := source.policyFor(ctx, GuardianPartitionSummary{Name: "payments"}); policy == nil {
		t.Fatal("stored policy missing")
	}
	tierAWriteFile(t, store, store.guardianPolicyPath("default", "payments"), "version: not-a-number")
	source.Service = api.Service
	if policy := source.policyFor(ctx, GuardianPartitionSummary{Name: "payments"}); policy == nil || policy.Version == 0 {
		t.Fatalf("fallback policy = %#v", policy)
	}

	if got := guardianDisplayStatus(GuardianPartitionSummary{LastHealth: "degraded"}); got != "degraded" {
		t.Fatalf("display status = %q", got)
	}
	if got := guardianDisplayStatus(GuardianPartitionSummary{}); got != "unknown" {
		t.Fatalf("empty display status = %q", got)
	}

	unavailable := GuardianPartitionSummary{Name: "p", Errors: []string{"timeout"}}
	if summary := guardianAlertSummary(unavailable, GuardianPartitionUnavailableAlert); !strings.Contains(summary, "observability failure") {
		t.Fatalf("unavailable summary = %q", summary)
	}
	if summary := guardianAlertSummary(GuardianPartitionSummary{Name: "p"}, GuardianPartitionUnavailableAlert); !strings.Contains(summary, "health is unknown") {
		t.Fatalf("unavailable summary = %q", summary)
	}
	if summary := guardianAlertSummary(GuardianPartitionSummary{Name: "p", Errors: []string{"x"}}, GuardianPartitionErrorAlert); !strings.Contains(summary, "error(s)") {
		t.Fatalf("error summary = %q", summary)
	}
	if summary := guardianAlertSummary(GuardianPartitionSummary{Name: "p", Health: "degraded"}, GuardianPartitionErrorAlert); !strings.Contains(summary, "needs action") {
		t.Fatalf("error summary = %q", summary)
	}
	if summary := guardianAlertSummary(GuardianPartitionSummary{Name: "p", Health: "degraded"}, GuardianPartitionAttentionAlert); !strings.Contains(summary, "needs attention") {
		t.Fatalf("attention summary = %q", summary)
	}

	if got := (&GuardianSource{}).partitionURL("payments"); got != "" {
		t.Fatalf("empty url = %q", got)
	}
	if got := (&GuardianSource{BaseURL: "://bad"}).partitionURL("payments"); !strings.Contains(got, "partition=payments") {
		t.Fatalf("invalid url = %q", got)
	}
	if got := (&GuardianSource{BaseURL: "https://guardian/?a=b"}).partitionURL("payments"); !strings.Contains(got, "a=b") || !strings.Contains(got, "partition=payments") {
		t.Fatalf("query url = %q", got)
	}
	if got := (&GuardianSource{BaseURL: "https://guardian/"}).partitionURL("payments"); got != "https://guardian/?partition=payments" {
		t.Fatalf("valid url = %q", got)
	}

	if got := (&GuardianSource{}).tenant(); got != "default" {
		t.Fatalf("default tenant = %q", got)
	}
	if got := (&GuardianSource{Tenant: "acme"}).tenant(); got != "acme" {
		t.Fatalf("explicit tenant = %q", got)
	}
	if got := (&GuardianSource{Service: &Service{DefaultTenant: "svc"}}).tenant(); got != "svc" {
		t.Fatalf("service tenant = %q", got)
	}
	if intString(0) != "" || intString(3) != "3" {
		t.Fatal("intString wrong")
	}
}
