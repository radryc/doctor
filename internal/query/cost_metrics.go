package query

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/radryc/doctor/internal/cost"
)

var (
	costMetricsOnce sync.Once
	costUSDGauge    = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "strata_cost_usd_total",
		Help: "Allocated cloud cost in USD over the reporting window.",
	}, []string{"tenant", "partition"})
	costCoverageGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "strata_cost_coverage_ratio",
		Help: "Fraction of cost with an allocated partition.",
	}, []string{"tenant"})
)

func registerCostMetrics() {
	costMetricsOnce.Do(func() {
		prometheus.MustRegister(costUSDGauge, costCoverageGauge)
	})
}

// CostMetricsLoop refreshes cost gauges from stored batches every five
// minutes. It is a no-op when no cost store is configured.
func (s *Service) CostMetricsLoop(ctx context.Context) {
	registerCostMetrics()
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		s.RefreshCostMetrics(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// RefreshCostMetrics recomputes the gauges once.
func (s *Service) RefreshCostMetrics(ctx context.Context) {
	registerCostMetrics()
	if s == nil || s.costStore == nil {
		return
	}
	tenant := strings.TrimSpace(s.defaultTenant)
	if tenant == "" {
		tenant = "default"
	}
	to := time.Now().UTC()
	rows, _, err := s.costStore.Rows(ctx, tenant, to.AddDate(0, 0, -30), to)
	if err != nil {
		return
	}
	rules, err := s.costStore.Rules(ctx, tenant)
	if err != nil {
		return
	}
	allocated, coverage := cost.AllocateRows(rows, rules)
	totals := map[string]float64{}
	for _, item := range allocated {
		totals[item.Partition] += item.Amount
	}
	costUSDGauge.Reset()
	for partition, amount := range totals {
		costUSDGauge.WithLabelValues(tenant, partition).Set(amount)
	}
	costCoverageGauge.WithLabelValues(tenant).Set(coverage.Ratio)
}
