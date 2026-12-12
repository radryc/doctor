package cost

import (
	"strings"
	"testing"
	"time"
)

func TestBuildProposals(t *testing.T) {
	suggestions := []RightsizeSuggestion{{
		Partition: "payments", Namespace: "payments", Workload: "api",
		CurrentCPURequestMilli: 2000, SuggestedCPURequestMilli: 600,
		CurrentMemRequestBytes: 4 << 30, SuggestedMemRequestBytes: 1 << 30,
		MonthlySavingsUSD: 42.5, Reason: "p95 cpu=500m mem=512MiB; request exceeds 1.2× p95",
	}}
	proposals := BuildProposals(suggestions, time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC))
	if len(proposals) != 1 {
		t.Fatalf("proposals = %d", len(proposals))
	}
	p := proposals[0]
	if p.Kind != "ChangeProposal" || p.Spec.Approval != "required" || p.Spec.MonthlySavingsUSD != 42.5 {
		t.Fatalf("proposal = %+v", p)
	}
	if !strings.Contains(p.Spec.Reason, "current cpu=2000m") {
		t.Fatalf("reason = %s", p.Spec.Reason)
	}
}
