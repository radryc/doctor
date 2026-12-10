package dashboards

import (
	"strings"
	"testing"

	promparser "github.com/prometheus/prometheus/promql/parser"
)

// The AWS federation dashboard advertises source=aws scoping. The X-Ray panel
// must therefore use a trace query that filters by the canonical source label
// instead of the unscoped recent-traces endpoint (which also returns Guardian
// and MonoFS traces).
func TestAWSFederationPresetScopesXRayTraces(t *testing.T) {
	var preset DashboardDocument
	for _, candidate := range builtInPresets() {
		if candidate.ID == "preset-aws-federation" {
			preset = candidate
			break
		}
	}
	if preset.ID == "" {
		t.Fatal("preset-aws-federation not found")
	}

	for _, widget := range preset.Layout {
		if widget.ID != "aws-xray-traces" {
			continue
		}
		if len(widget.Queries) == 0 {
			t.Fatal("aws-xray-traces has no queries")
		}
		query := widget.Queries[0]
		if query.Datasource != DatasourceTempo {
			t.Fatalf("x-ray datasource = %q, want %q", query.Datasource, DatasourceTempo)
		}
		if !strings.Contains(query.Expr, `source = "aws"`) {
			t.Fatalf("x-ray query %q must scope to source=aws", query.Expr)
		}
		return
	}
	t.Fatal("aws-xray-traces widget not found")
}

func TestAWSFederationPresetDefaultsStayScoped(t *testing.T) {
	var preset DashboardDocument
	for _, candidate := range builtInPresets() {
		if candidate.ID == "preset-aws-federation" {
			preset = candidate
			break
		}
	}
	if preset.ID == "" {
		t.Fatal("preset-aws-federation not found")
	}
	for _, widget := range preset.Layout {
		if len(widget.Queries) == 0 {
			continue
		}
		query := widget.Queries[0]
		switch query.Datasource {
		case DatasourcePrometheus:
			if !strings.Contains(query.Expr, `@aws.account"=~"[0-9]+"`) {
				t.Fatalf("%s PromQL %q must carry a bounded account scope", widget.ID, query.Expr)
			}
		case DatasourceLoki:
			if !strings.Contains(query.Expr, `aws_log_group=~"guardian/`) {
				t.Fatalf("%s LogQL %q must carry a log-group scope", widget.ID, query.Expr)
			}
		}
	}
}

func TestClickHousePresetHasHealthPanels(t *testing.T) {
	var preset DashboardDocument
	for _, candidate := range builtInPresets() {
		if candidate.ID == "preset-clickhouse" {
			preset = candidate
			break
		}
	}
	if preset.ID == "" {
		t.Fatal("preset-clickhouse not found")
	}
	if preset.Title != "ClickHouse - Health & Status" {
		t.Fatalf("title = %q", preset.Title)
	}
	want := map[string]bool{
		"clickhouse-probes":   false,
		"clickhouse-uptime":   false,
		"clickhouse-readonly": false,
		"clickhouse-queries":  false,
		"clickhouse-failures": false,
		"clickhouse-pod-cpu":  false,
		"clickhouse-logs":     false,
		"clickhouse-log-note": false,
	}
	for _, widget := range preset.Layout {
		if _, ok := want[widget.ID]; ok {
			want[widget.ID] = true
		}
	}
	for id, found := range want {
		if !found {
			t.Fatalf("preset-clickhouse missing %s", id)
		}
	}
}

func TestDoctorSelfPresetHasFederationCatalogPanels(t *testing.T) {
	var preset DashboardDocument
	for _, candidate := range builtInPresets() {
		if candidate.ID == "preset-doctor-self" {
			preset = candidate
			break
		}
	}
	if preset.ID == "" {
		t.Fatal("preset-doctor-self not found")
	}
	want := map[string]bool{
		"doctor-catalog-targets":        false,
		"doctor-catalog-partitions":     false,
		"doctor-catalog-stale":          false,
		"doctor-catalog-age":            false,
		"doctor-catalog-targets-region": false,
		"doctor-catalog-reloads":        false,
		"doctor-catalog-reload-latency": false,
		"doctor-fanout-requests":        false,
		"doctor-fanout-p95":             false,
		"doctor-fanout-partials":        false,
		"doctor-fanout-circuits":        false,
		"doctor-plan-rate":              false,
		"doctor-token-cache":            false,
		"doctor-controller-publishes":   false,
	}
	for _, widget := range preset.Layout {
		if _, ok := want[widget.ID]; !ok {
			continue
		}
		want[widget.ID] = true
		for _, query := range widget.Queries {
			if query.Datasource != DatasourcePrometheus {
				continue
			}
			resolved := strings.ReplaceAll(query.Expr, "$__rate_interval", "5m")
			resolved = strings.ReplaceAll(resolved, "$__range", "1h")
			if _, err := promparser.NewParser(promparser.Options{}).ParseExpr(resolved); err != nil {
				t.Fatalf("%s query %q is not valid PromQL: %v", widget.ID, resolved, err)
			}
		}
	}
	for id, found := range want {
		if !found {
			t.Fatalf("preset-doctor-self missing %s", id)
		}
	}
}

// The Service RED "Top Failing Operations" panel must use TraceQL metrics
// syntax; a LogQL-style pipeline filter is rejected by the metrics parser.
func TestServiceREDPresetTopFailingOperationsIsTraceQL(t *testing.T) {
	var preset DashboardDocument
	for _, candidate := range builtInPresets() {
		if candidate.ID == "preset-service-red" {
			preset = candidate
			break
		}
	}
	if preset.ID == "" {
		t.Fatal("preset-service-red not found")
	}

	for _, widget := range preset.Layout {
		if widget.ID != "red-top-failing-ops" {
			continue
		}
		if len(widget.Queries) == 0 {
			t.Fatal("red-top-failing-ops has no queries")
		}
		query := widget.Queries[0]
		if query.Datasource != DatasourceTempo {
			t.Fatalf("datasource = %q, want %q", query.Datasource, DatasourceTempo)
		}
		if strings.Contains(query.Expr, "| status = error |") {
			t.Fatalf("query %q uses a LogQL-style filter stage", query.Expr)
		}
		if !strings.Contains(query.Expr, "status = error") ||
			!strings.Contains(query.Expr, "rate() by (span.name)") {
			t.Fatalf("query %q must filter status=error and group by span.name", query.Expr)
		}
		return
	}
	t.Fatal("red-top-failing-ops widget not found")
}

// The Active Series stat must match the exact canonical service name. Prefix
// matching would let doctor.ingest.ingest include doctor.ingest.ingest-edge.
func TestServiceREDPresetActiveSeriesMatchesExactServices(t *testing.T) {
	var preset DashboardDocument
	for _, candidate := range builtInPresets() {
		if candidate.ID == "preset-service-red" {
			preset = candidate
			break
		}
	}
	if preset.ID == "" {
		t.Fatal("preset-service-red not found")
	}
	for _, widget := range preset.Layout {
		if widget.ID != "red-active-series" {
			continue
		}
		if len(widget.Queries) == 0 {
			t.Fatal("red-active-series has no queries")
		}
		expr := widget.Queries[0].Expr
		if strings.Contains(expr, `$service(\\..*)?`) {
			t.Fatalf("active-series query %q must not use a service prefix matcher", expr)
		}
		resolved := strings.ReplaceAll(expr, "$service", ".*")
		if _, err := promparser.NewParser(promparser.Options{}).ParseExpr(resolved); err != nil {
			t.Fatalf("active-series query %q is not valid PromQL: %v", resolved, err)
		}
		return
	}
	t.Fatal("red-active-series widget not found")
}

func TestMonoFSCommitPipelinePreset(t *testing.T) {
	var preset DashboardDocument
	for _, candidate := range builtInPresets() {
		if candidate.ID == "preset-monofs-commit-pipeline" {
			preset = candidate
			break
		}
	}
	if preset.ID == "" {
		t.Fatal("preset-monofs-commit-pipeline not found")
	}
	if !preset.BuiltIn {
		t.Fatal("commit pipeline preset must be built-in")
	}

	want := map[string]bool{
		"sequencer-commit-rate":      false,
		"sequencer-conflicts":        false,
		"sequencer-wal-queue":        false,
		"sequencer-tracked-versions": false,
		"sequencer-wal-flush-p95":    false,
		"sequencer-verify-p95":       false,
		"sequencer-batch-size-p95":   false,
		"sequencer-inflight":         false,
		"sequencer-throughput":       false,
		"sequencer-errors":           false,
		"packer-queue":               false,
		"packer-batches":             false,
		"packer-failures":            false,
		"packer-dropped":             false,
		"packer-materialization-lag": false,
		"packer-worker-queues":       false,
		"sequencer-head-generation":  false,
		"packer-enqueued":            false,
	}
	for _, widget := range preset.Layout {
		if _, ok := want[widget.ID]; !ok {
			continue
		}
		want[widget.ID] = true
		for _, query := range widget.Queries {
			if query.Datasource != DatasourcePrometheus {
				continue
			}
			resolved := strings.ReplaceAll(query.Expr, "$__rate_interval", "5m")
			if _, err := promparser.NewParser(promparser.Options{}).ParseExpr(resolved); err != nil {
				t.Fatalf("%s query %q is not valid PromQL: %v", widget.ID, resolved, err)
			}
		}
	}
	for id, found := range want {
		if !found {
			t.Fatalf("preset-monofs-commit-pipeline missing %s", id)
		}
	}

	// The panel set must cover both sequencer and packer metrics.
	joined := ""
	for _, widget := range preset.Layout {
		for _, query := range widget.Queries {
			joined += " " + query.Expr
		}
	}
	for _, metric := range []string{
		"monofs_sequencer_pushes_total",
		"monofs_sequencer_conflicts_total",
		"monofs_sequencer_wal_queue_depth",
		"monofs_sequencer_wal_flush_seconds_bucket",
		"monofs_sequencer_signature_verify_seconds_bucket",
		"monofs_sequencer_tracked_versions",
		"monofs_sequencer_head_generation",
		"monofs_packer_queue_depth",
		"monofs_packer_batches_applied_total",
		"monofs_packer_batches_failed_total",
		"monofs_packer_commits_dropped_total",
		"monofs_packer_materialized_generation",
		"monofs_packer_worker_queue_depth",
	} {
		if !strings.Contains(joined, metric) {
			t.Fatalf("preset-monofs-commit-pipeline does not query %s", metric)
		}
	}
}
