package query

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	promlabels "github.com/prometheus/prometheus/model/labels"
	"github.com/radryc/doctor/internal/segment"
	"github.com/radryc/doctor/internal/telemetrylabels"
	"github.com/radryc/monofs/pkg/authz"
)

// TestDiscoveryScansRunConcurrently guards the fan-out fix: discovery used to
// scan every partition sequentially, which exceeded the cache deadline and
// returned a different partial catalog on every refresh.
func TestDiscoveryScansRunConcurrently(t *testing.T) {
	const jobsCount = 8
	started := make(chan struct{}, jobsCount)
	release := make(chan struct{})
	jobs := make([]discoveryScanJob, 0, jobsCount)
	for i := 0; i < jobsCount; i++ {
		jobs = append(jobs, discoveryScanJob{run: func(ctx context.Context, _ string) bool {
			started <- struct{}{}
			select {
			case <-release:
				return true
			case <-ctx.Done():
				return false
			}
		}})
	}
	go func() {
		for i := 0; i < jobsCount; i++ {
			<-started
		}
		close(release)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if !runDiscoveryScans(ctx, jobs) {
		t.Fatal("discovery scans did not run concurrently")
	}
}

// TestDiscoveryScansSkipSlowBackend verifies that one slow or down backend
// cannot consume the whole discovery budget; the remaining scans still run and
// the caller learns the catalog is partial.
func TestDiscoveryScansSkipSlowBackend(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	ran := false
	jobs := []discoveryScanJob{
		{run: func(ctx context.Context, _ string) bool {
			<-ctx.Done()
			return false
		}},
		{run: func(context.Context, string) bool {
			ran = true
			return true
		}},
	}
	start := time.Now()
	if runDiscoveryScans(ctx, jobs) {
		t.Fatal("expected the timed-out scan to mark discovery partial")
	}
	if !ran {
		t.Fatal("healthy scan did not run alongside the slow backend")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("discovery waited %s for a slow backend", elapsed)
	}
}

// TestServiceDiscoveryKeepsServiceVisibleInAnyPartition covers shared services
// whose records arrive from several partitions. The catalog must expose the
// service when any partition is visible, not whichever record was merged last.
func TestServiceDiscoveryKeepsServiceVisibleInAnyPartition(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	backend := &fakeLogEngineBackend{
		metrics: []segment.MetricPointRecord{
			{
				Service: "shared", MetricName: "http_requests_total", Timestamp: base,
				Partition: "div-b-inventory",
				Attributes: map[string]string{
					"guardian_asset_type": "Compute",
					"guardian.partition":  "div-b-inventory",
				},
			},
			{
				Service: "shared", MetricName: "http_requests_total", Timestamp: base,
				Partition: "div-a-orders",
				Attributes: map[string]string{
					"guardian_asset_type": "Compute",
					"guardian.partition":  "div-a-orders",
				},
			},
		},
	}

	for i := 0; i < 20; i++ {
		svc := &Service{defaultTenant: "default"}
		svc.logEngine = backend
		svc.SetPolicyGate(newCatalogGate(t))

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/services/discover?tenant=default&window=1h", nil)
		req = req.WithContext(authz.ContextWithIdentity(req.Context(), catalogIdentity("usera@example.com")))
		svc.serveServiceDiscovery(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}

		var payload struct {
			Services []struct {
				Name      string `json:"name"`
				Partition string `json:"partition"`
			} `json:"services"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, service := range payload.Services {
			if service.Name != "shared" {
				continue
			}
			found = true
			if service.Partition != "div-a-orders" {
				t.Fatalf("iteration %d: representative partition = %q, want deterministic visible partition", i, service.Partition)
			}
		}
		if !found {
			t.Fatalf("iteration %d: shared service hidden because the last merged partition was not visible: %+v", i, payload.Services)
		}
	}
}

// TestPartitionMetricCatalogUsesManifestDiscovery guards the metric picker
// fast path: a partition-scoped __name__ lookup must use the chunk-index
// discovery mode instead of scanning samples, which times out on wide windows.
func TestPartitionMetricCatalogUsesManifestDiscovery(t *testing.T) {
	base := time.Now().UTC()
	backend := &fakeLogEngineBackend{
		metrics: []segment.MetricPointRecord{
			{Service: "a", MetricName: "metric_in_partition", Partition: "prom", Timestamp: base},
			{Service: "b", MetricName: "metric_outside", Partition: "other", Timestamp: base},
		},
	}
	querier := &doctorPromQuerier{
		backend: backend,
		tenant:  "default",
		mint:    base.Add(-time.Hour).UnixMilli(),
		maxt:    base.Add(time.Minute).UnixMilli(),
	}
	matcher := promlabels.MustNewMatcher(promlabels.MatchEqual, telemetrylabels.GuardianPartition, "prom")
	values, _, err := querier.LabelValues(context.Background(), promlabels.MetricName, nil, matcher)
	if err != nil {
		t.Fatalf("LabelValues: %v", err)
	}
	if got := fakeMetricDiscoveryMode(backend.lastMetricQuery); got != fakeMetricDiscoveryModeNames {
		t.Fatalf("discovery mode = %q, want %q", got, fakeMetricDiscoveryModeNames)
	}
	joined := strings.Join(values, ",")
	if !strings.Contains(joined, "metric_in_partition") || strings.Contains(joined, "metric_outside") {
		t.Fatalf("values = %v, want only the selected partition", values)
	}
}

type manifestServiceDiscoveryBackend struct {
	*fakeLogEngineBackend
	records []segment.ServiceDiscoveryRecord
}

func (b *manifestServiceDiscoveryBackend) QueryServiceDiscovery(context.Context, string, time.Time, time.Time) (segment.ServiceDiscoverySnapshot, error) {
	return segment.ServiceDiscoverySnapshot{Services: b.records}, nil
}

func TestServiceDiscoveryUsesManifestServiceIndex(t *testing.T) {
	now := time.Now().UTC()
	backend := &manifestServiceDiscoveryBackend{
		fakeLogEngineBackend: &fakeLogEngineBackend{
			metrics: []segment.MetricPointRecord{
				{Service: "fallback-service", MetricName: "cpu", Timestamp: now.Add(-time.Minute), Partition: "div-a-orders"},
			},
		},
		records: []segment.ServiceDiscoveryRecord{
			{
				Service:      "indexed-service",
				Partitions:   []string{"div-b-inventory", "div-a-orders"},
				Signals:      []string{"logs", "metrics", "traces"},
				AssetType:    "Compute",
				IdentityKind: "managed",
				LogCount:     10,
				ErrorCount:   2,
				TraceCount:   3,
				MetricSeries: 4,
				LastSeen:     now.Add(-30 * time.Second),
			},
		},
	}
	svc := &Service{defaultTenant: "default"}
	svc.logEngine = backend
	svc.SetPolicyGate(newCatalogGate(t))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/services/discover?tenant=default&window=5m", nil)
	req = req.WithContext(authz.ContextWithIdentity(req.Context(), catalogIdentity("usera@example.com")))
	svc.serveServiceDiscovery(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Services []struct {
			Name       string  `json:"name"`
			Partition  string  `json:"partition"`
			AssetType  string  `json:"asset_type"`
			LogCount   int     `json:"log_count"`
			TraceCount int     `json:"trace_count"`
			ErrorRate  float64 `json:"error_rate"`
			HasLogs    bool    `json:"has_logs"`
			HasMetrics bool    `json:"has_metrics"`
			HasTraces  bool    `json:"has_traces"`
		} `json:"services"`
		Partial bool `json:"partial"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Partial {
		t.Fatal("manifest-backed discovery should be complete")
	}
	byName := map[string]struct {
		Partition  string
		AssetType  string
		LogCount   int
		TraceCount int
		ErrorRate  float64
		HasLogs    bool
		HasMetrics bool
		HasTraces  bool
	}{}
	for _, service := range payload.Services {
		byName[service.Name] = struct {
			Partition  string
			AssetType  string
			LogCount   int
			TraceCount int
			ErrorRate  float64
			HasLogs    bool
			HasMetrics bool
			HasTraces  bool
		}{service.Partition, service.AssetType, service.LogCount, service.TraceCount, service.ErrorRate, service.HasLogs, service.HasMetrics, service.HasTraces}
	}
	indexed, ok := byName["indexed-service"]
	if !ok {
		t.Fatalf("indexed service missing: %+v", payload.Services)
	}
	if indexed.Partition != "div-a-orders" || indexed.AssetType != "Compute" || indexed.LogCount != 10 || indexed.TraceCount != 3 || indexed.ErrorRate != 0.2 || !indexed.HasLogs || !indexed.HasMetrics || !indexed.HasTraces {
		t.Fatalf("indexed service = %+v", indexed)
	}
	if _, ok := byName["fallback-service"]; ok {
		t.Fatalf("fallback scan ran despite the manifest index: %+v", payload.Services)
	}
}
