package cost

import (
	"testing"
	"time"
)

func row(tags map[string]string) Row {
	return Row{Service: "svc", ResourceType: "ec2", AmortizedCost: 10, Tags: tags}
}

func TestAllocateByTag(t *testing.T) {
	rows := []Row{
		row(map[string]string{"guardian:partition": "payments"}),
		row(map[string]string{"guardian:partition": "checkout"}),
		row(nil),
	}
	rules := []AllocationRule{{
		Match:    Match{Tag: "guardian:partition"},
		Allocate: Allocate{By: "tag"},
	}}
	out, coverage := AllocateRows(rows, rules)
	if len(out) != 3 {
		t.Fatalf("out = %d, want 3", len(out))
	}
	if out[0].Partition != "payments" || out[1].Partition != "checkout" || out[2].Partition != Untagged {
		t.Fatalf("partitions = %q/%q/%q", out[0].Partition, out[1].Partition, out[2].Partition)
	}
	if coverage.Total != 30 || coverage.Allocated != 20 || coverage.Untagged != 10 {
		t.Fatalf("coverage = %+v", coverage)
	}
	if coverage.Ratio < 0.66 || coverage.Ratio > 0.67 {
		t.Fatalf("ratio = %f", coverage.Ratio)
	}
}

func TestAllocateFixedSplit(t *testing.T) {
	rows := []Row{row(map[string]string{"team": "shared"})}
	rules := []AllocationRule{{
		Match:    Match{Tag: "team"},
		Allocate: Allocate{By: "fixed_split", Shares: map[string]float64{"a": 0.6, "b": 0.4}},
	}}
	out, _ := AllocateRows(rows, rules)
	if len(out) != 2 {
		t.Fatalf("split rows = %d, want 2", len(out))
	}
	total := 0.0
	for _, item := range out {
		total += item.Amount
	}
	if total != 10 {
		t.Fatalf("split total = %f, want 10", total)
	}
}

func TestAllocateUnallocatedBucket(t *testing.T) {
	rows := []Row{row(nil)}
	rules := []AllocationRule{{
		Match:    Match{Unallocated: true},
		Allocate: Allocate{By: "to", To: "__untagged__"},
	}}
	out, coverage := AllocateRows(rows, rules)
	if len(out) != 1 || out[0].Partition != Untagged || coverage.Untagged != 10 {
		t.Fatalf("out = %+v coverage = %+v", out, coverage)
	}
}

func TestAllocateNamespaceAndTo(t *testing.T) {
	rows := []Row{{Service: "s", ResourceType: "r", AmortizedCost: 5, Tags: map[string]string{"namespace": "api"}}}
	rules := []AllocationRule{{
		Match:    Match{Namespace: "api"},
		Allocate: Allocate{By: "to", To: "shared-ingress"},
	}}
	out, _ := AllocateRows(rows, rules)
	if len(out) != 1 || out[0].Partition != "shared-ingress" || out[0].Amount != 5 {
		t.Fatalf("out = %+v", out)
	}
}

func TestAmountFallback(t *testing.T) {
	r := Row{Cost: 3}
	if r.Amount() != 3 {
		t.Fatalf("amount = %f", r.Amount())
	}
	r.AmortizedCost = 4
	if r.Amount() != 4 {
		t.Fatalf("amortized = %f", r.Amount())
	}
}

func TestCoverageZero(t *testing.T) {
	_, coverage := AllocateRows(nil, nil)
	if coverage.Total != 0 || coverage.Ratio != 0 {
		t.Fatalf("coverage = %+v", coverage)
	}
}

func TestFixedSplitNoShares(t *testing.T) {
	rows := []Row{row(map[string]string{"team": "x"})}
	rules := []AllocationRule{{Match: Match{Tag: "team"}, Allocate: Allocate{By: "fixed_split"}}}
	out, _ := AllocateRows(rows, rules)
	if len(out) != 1 || out[0].Partition != Untagged {
		t.Fatalf("out = %+v", out)
	}
}

func TestAllocateEdges(t *testing.T) {
	// An unallocated rule with an empty To defaults to Untagged.
	out, _ := AllocateRows([]Row{{AmortizedCost: 1}}, []AllocationRule{{Match: Match{Unallocated: true}, Allocate: Allocate{By: "to"}}})
	if len(out) != 1 || out[0].Partition != Untagged {
		t.Fatalf("unallocated = %+v", out)
	}
	// A tag match with a missing key falls through to Untagged.
	out, _ = AllocateRows([]Row{{AmortizedCost: 1, Tags: map[string]string{}}}, []AllocationRule{{Match: Match{Tag: "guardian:partition"}, Allocate: Allocate{By: "tag", Key: "missing"}}})
	if len(out) != 1 || out[0].Partition != Untagged {
		t.Fatalf("missing tag = %+v", out)
	}
	// Resource-type and service matches.
	out, _ = AllocateRows([]Row{{ResourceType: "ec2", AmortizedCost: 1}}, []AllocationRule{{Match: Match{ResourceType: "ec2"}, Allocate: Allocate{By: "to", To: "infra"}}})
	if len(out) != 1 || out[0].Partition != "infra" {
		t.Fatalf("resource type = %+v", out)
	}
	out, _ = AllocateRows([]Row{{Service: "api", AmortizedCost: 1}}, []AllocationRule{{Match: Match{Service: "api"}, Allocate: Allocate{By: "to", To: "api"}}})
	if len(out) != 1 || out[0].Partition != "api" {
		t.Fatalf("service = %+v", out)
	}
	// An unknown allocation action falls through to Untagged.
	out, _ = AllocateRows([]Row{{AmortizedCost: 1, Tags: map[string]string{"team": "x"}}}, []AllocationRule{{Match: Match{Tag: "team"}, Allocate: Allocate{By: "bogus"}}})
	if len(out) != 1 || out[0].Partition != Untagged {
		t.Fatalf("bogus action = %+v", out)
	}
}

func BenchmarkAllocate(b *testing.B) {
	rows := make([]Row, 1000)
	for i := range rows {
		rows[i] = Row{Service: "svc", ResourceType: "ec2", AmortizedCost: 10, UsageStart: time.Unix(1700000000, 0), Tags: map[string]string{"guardian:partition": "p"}}
	}
	rules := []AllocationRule{{Match: Match{Tag: "guardian:partition"}, Allocate: Allocate{By: "tag"}}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = AllocateRows(rows, rules)
	}
}
