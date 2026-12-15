package cost

import (
	"testing"
	"time"
)

func TestEffectiveRatesAggregatesPerPool(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	rows := []Row{
		{
			Provider: "aws", Service: "EC2", AmortizedCost: 100, Currency: "USD",
			UsageStart: now.Add(-time.Hour), UsageEnd: now.Add(-30 * time.Minute),
			ResourceType: "compute", Tags: map[string]string{
				"atlas.pool": "aws-reserved", "vcpu_hours": "50",
			},
		},
		{
			Provider: "aws", Service: "EC2", AmortizedCost: 50, Currency: "USD",
			UsageStart: now.Add(-time.Hour), UsageEnd: now,
			ResourceType: "compute", Tags: map[string]string{
				"atlas.pool": "aws-reserved", "memory_gib_hours": "100",
			},
		},
		{
			Provider: "openai", Service: "LLM", AmortizedCost: 40, Currency: "USD",
			UsageStart: now.Add(-time.Hour), UsageEnd: now.Add(-10 * time.Minute),
			ResourceType: "api", Tags: map[string]string{
				"pool": "openai-api", "input_tokens": "1000000", "output_tokens": "500000",
			},
		},
	}
	rates := EffectiveRates(rows, nil, now)
	reserved, ok := rates["aws-reserved"]
	if !ok {
		t.Fatalf("missing aws-reserved rate: %+v", rates)
	}
	if reserved.VCPUHourlyUSD != 150.0/50.0 || reserved.MemoryGiBHourlyUSD != 150.0/100.0 {
		t.Fatalf("aws-reserved derived rates wrong: %+v", reserved)
	}
	if reserved.Source != "doctor-cost" || reserved.Currency != "USD" || !reserved.UpdatedAt.Equal(now) {
		t.Fatalf("aws-reserved metadata wrong: %+v", reserved)
	}
	if !reserved.Fresh(now, DoctorRateMaxAge) || reserved.Fresh(now.Add(49*time.Hour), DoctorRateMaxAge) {
		t.Fatal("freshness check wrong")
	}
	api := rates["openai-api"]
	if api.InputPer1MTokensUSD != 40 || api.OutputPer1MTokensUSD != 80 {
		t.Fatalf("api token rates wrong: %+v", api)
	}
}

func TestEffectiveRatesAllocationFallbackAndStale(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	rows := []Row{{
		Service: "EC2", AmortizedCost: 25, UsageEnd: now.Add(-72 * time.Hour),
		Tags: map[string]string{"partition": "payments", "vcpu_hourly_usd": "2.5"},
	}}
	rules := []AllocationRule{{Match: Match{Tag: "partition"}, Allocate: Allocate{By: "tag", Key: "partition"}}}
	rates := EffectiveRates(rows, rules, now)
	rate, ok := rates["payments"]
	if !ok || rate.VCPUHourlyUSD != 2.5 {
		t.Fatalf("allocation fallback rates = %+v", rates)
	}
	if rate.Fresh(now, DoctorRateMaxAge) {
		t.Fatal("72h old rate should be stale")
	}
}
