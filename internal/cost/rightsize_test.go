package cost

import "testing"

func TestSuggestRightsize(t *testing.T) {
	usages := []WorkloadUsage{
		{Partition: "payments", Workload: "api", CPURequestMilli: 2000, CPUP95Milli: 500, MemRequestBytes: 4 << 30, MemP95Bytes: 512 << 20},
		{Partition: "payments", Workload: "tight", CPURequestMilli: 500, CPUP95Milli: 450, MemRequestBytes: 1 << 30, MemP95Bytes: 900 << 20},
		{Partition: "payments", Workload: "nop95", CPURequestMilli: 2000},
	}
	suggestions := SuggestRightsize(usages, NodePrice{CPUCoreHour: 0.03, MemGiBHour: 0.004})
	if len(suggestions) != 1 {
		t.Fatalf("suggestions = %+v", suggestions)
	}
	s := suggestions[0]
	if s.Workload != "api" {
		t.Fatalf("workload = %s", s.Workload)
	}
	if s.SuggestedCPURequestMilli != 600 {
		t.Fatalf("cpu target = %d", s.SuggestedCPURequestMilli)
	}
	if s.SuggestedMemRequestBytes < 512<<20 || s.SuggestedMemRequestBytes > 700<<20 {
		t.Fatalf("mem target = %d", s.SuggestedMemRequestBytes)
	}
	if s.MonthlySavingsUSD <= 0 {
		t.Fatalf("savings = %f", s.MonthlySavingsUSD)
	}
	if s.MonthlySavingsUSD < 30 || s.MonthlySavingsUSD > 60 {
		t.Fatalf("savings = %f", s.MonthlySavingsUSD)
	}
}

func TestSuggestRightsizeSkipsSmall(t *testing.T) {
	usages := []WorkloadUsage{{Partition: "p", Workload: "small", CPURequestMilli: 100, CPUP95Milli: 99, MemRequestBytes: 100 << 20, MemP95Bytes: 99 << 20}}
	if got := SuggestRightsize(usages, NodePrice{CPUCoreHour: 0.03, MemGiBHour: 0.004}); len(got) != 0 {
		t.Fatalf("suggestions = %+v", got)
	}
}
