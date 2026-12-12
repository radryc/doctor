package cost

import (
	"fmt"
	"time"
)

// ChangeProposal is the Guardian change request generated from a rightsizing
// suggestion. Approval is always manual.
type ChangeProposal struct {
	APIVersion string           `json:"apiVersion" yaml:"apiVersion"`
	Kind       string           `json:"kind" yaml:"kind"`
	Metadata   ProposalMetadata `json:"metadata" yaml:"metadata"`
	Spec       ProposalSpec     `json:"spec" yaml:"spec"`
}

// ProposalMetadata identifies the proposal.
type ProposalMetadata struct {
	Name      string `json:"name" yaml:"name"`
	Namespace string `json:"namespace,omitempty" yaml:"namespace,omitempty"`
}

// ProposalSpec carries the suggested resource change.
type ProposalSpec struct {
	Partition         string    `json:"partition" yaml:"partition"`
	Workload          string    `json:"workload" yaml:"workload"`
	CPURequestMilli   int64     `json:"cpuRequestMilli" yaml:"cpuRequestMilli"`
	MemRequestBytes   int64     `json:"memRequestBytes" yaml:"memRequestBytes"`
	MonthlySavingsUSD float64   `json:"monthlySavingsUsd" yaml:"monthlySavingsUsd"`
	Reason            string    `json:"reason" yaml:"reason"`
	Approval          string    `json:"approval" yaml:"approval"`
	CreatedAt         time.Time `json:"createdAt" yaml:"createdAt"`
}

// BuildProposals turns suggestions into manual-approval Guardian proposals.
func BuildProposals(suggestions []RightsizeSuggestion, now time.Time) []ChangeProposal {
	out := make([]ChangeProposal, 0, len(suggestions))
	for _, suggestion := range suggestions {
		name := "rightsize-" + suggestion.Workload
		out = append(out, ChangeProposal{
			APIVersion: "guardian.strata/v1alpha1",
			Kind:       "ChangeProposal",
			Metadata:   ProposalMetadata{Name: name, Namespace: suggestion.Namespace},
			Spec: ProposalSpec{
				Partition: suggestion.Partition, Workload: suggestion.Workload,
				CPURequestMilli:   suggestion.SuggestedCPURequestMilli,
				MemRequestBytes:   suggestion.SuggestedMemRequestBytes,
				MonthlySavingsUSD: suggestion.MonthlySavingsUSD,
				Reason:            fmt.Sprintf("%s (current cpu=%dm mem=%dMiB)", suggestion.Reason, suggestion.CurrentCPURequestMilli, suggestion.CurrentMemRequestBytes/(1<<20)),
				Approval:          "required", CreatedAt: now.UTC(),
			},
		})
	}
	return out
}
