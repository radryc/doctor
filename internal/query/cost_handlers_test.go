package query

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/radryc/doctor/internal/cost"
)

type fakeCostStore struct {
	rows  []cost.Row
	rules []cost.AllocationRule
}

func (f *fakeCostStore) Rows(_ context.Context, _ string, _, _ time.Time) ([]cost.Row, []string, error) {
	return f.rows, []string{"2026-12-01"}, nil
}

func (f *fakeCostStore) Rules(_ context.Context, _ string) ([]cost.AllocationRule, error) {
	return f.rules, nil
}

func (f *fakeCostStore) PutRows(_ context.Context, batch cost.Batch) error {
	f.rows = append(f.rows, batch.Rows...)
	return nil
}

func costTestService() *Service {
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	store := &fakeCostStore{
		rows: []cost.Row{
			{Service: "EC2", ResourceID: "i-1", UsageStart: day, Cost: 10, Currency: "USD", Tags: map[string]string{"partition": "payments"}},
			{Service: "S3", ResourceID: "b-1", UsageStart: day, Cost: 5, Currency: "USD", Tags: map[string]string{"partition": "payments"}},
		},
		rules: []cost.AllocationRule{{Match: cost.Match{Tag: "partition"}, Allocate: cost.Allocate{By: "tag", Key: "partition"}}},
	}
	return &Service{defaultTenant: "default", costStore: store}
}

func costRequest(t *testing.T, svc *Service, path string) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	svc.handleCostRouter(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("%s = %d %s", path, rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestCostSummaryAndBreakdown(t *testing.T) {
	svc := costTestService()
	rates := costRequest(t, svc, "/v1/cost/rates")
	if rates["rates"] == nil {
		t.Fatalf("rates response missing rates: %+v", rates)
	}
	summary := costRequest(t, svc, "/v1/cost/summary")
	if summary["total"] != 15.0 || summary["allocated"] != 15.0 || summary["coverage"] != 1.0 {
		t.Fatalf("summary = %+v", summary)
	}
	partitions := summary["partitions"].(map[string]any)
	if partitions["payments"] != 15.0 {
		t.Fatalf("partitions = %+v", partitions)
	}
	breakdown := costRequest(t, svc, "/v1/cost/breakdown?groupBy=service")
	services := breakdown["breakdown"].(map[string]any)
	if services["EC2"] != 10.0 || services["S3"] != 5.0 {
		t.Fatalf("breakdown = %+v", services)
	}
	trend := costRequest(t, svc, "/v1/cost/trend")
	if points := trend["trend"].([]any); len(points) != 1 {
		t.Fatalf("trend = %+v", trend)
	}
	coverage := costRequest(t, svc, "/v1/cost/coverage")
	if coverage["ratio"] != 1.0 || coverage["untagged"] != 0.0 {
		t.Fatalf("coverage = %+v", coverage)
	}
	forecast := costRequest(t, svc, "/v1/cost/forecast")
	if forecast["forecast"] == nil {
		t.Fatalf("forecast = %+v", forecast)
	}
}

func TestCostPartitionFilterAndMissingStore(t *testing.T) {
	svc := costTestService()
	summary := costRequest(t, svc, "/v1/cost/summary?partition=other")
	if summary["total"] != 15.0 {
		t.Fatalf("total should remain the source total: %+v", summary)
	}
	if partitions := summary["partitions"].(map[string]any); len(partitions) != 0 {
		t.Fatalf("partitions = %+v", partitions)
	}
	empty := &Service{}
	rec := httptest.NewRecorder()
	empty.handleCostRouter(rec, httptest.NewRequest(http.MethodGet, "/v1/cost/summary", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("missing store = %d", rec.Code)
	}
}

func TestCostIngest(t *testing.T) {
	svc := costTestService()
	body := bytes.NewReader([]byte(`{"tenant":"default","period":"2026-12-02","rows":[{"service":"EC2","usageStart":"2026-12-02T00:00:00Z","cost":3,"currency":"USD","tags":{"partition":"payments"}}]}`))
	rec := httptest.NewRecorder()
	svc.handleCostRouter(rec, httptest.NewRequest(http.MethodPost, "/v1/cost/ingest", body))
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"rows":1`) {
		t.Fatalf("ingest = %d %s", rec.Code, rec.Body.String())
	}
	bad := bytes.NewReader([]byte(`{"tenant":"default","period":"bad"}`))
	rec = httptest.NewRecorder()
	svc.handleCostRouter(rec, httptest.NewRequest(http.MethodPost, "/v1/cost/ingest", bad))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad ingest = %d", rec.Code)
	}
}

func TestRefreshCostMetrics(t *testing.T) {
	svc := costTestService()
	svc.RefreshCostMetrics(context.Background())
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var usd, coverage float64
	for _, family := range families {
		switch family.GetName() {
		case "strata_cost_usd_total":
			for _, metric := range family.GetMetric() {
				if labelValue(metric, "partition") == "payments" {
					usd = metric.GetGauge().GetValue()
				}
			}
		case "strata_cost_coverage_ratio":
			coverage = family.GetMetric()[0].GetGauge().GetValue()
		}
	}
	if usd != 15 || coverage != 1 {
		t.Fatalf("usd=%v coverage=%v", usd, coverage)
	}
}

func labelValue(metric *dto.Metric, name string) string {
	for _, label := range metric.GetLabel() {
		if label.GetName() == name {
			return label.GetValue()
		}
	}
	return ""
}
