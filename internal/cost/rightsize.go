package cost

import (
	"fmt"
	"math"
	"sort"
)

// WorkloadUsage is one workload's observed p95 and configured requests/limits.
type WorkloadUsage struct {
	Tenant          string `json:"tenant,omitempty"`
	Partition       string `json:"partition"`
	Namespace       string `json:"namespace,omitempty"`
	Workload        string `json:"workload"`
	CPURequestMilli int64  `json:"cpuRequestMilli"`
	CPULimitMilli   int64  `json:"cpuLimitMilli,omitempty"`
	CPUP95Milli     int64  `json:"cpuP95Milli"`
	MemRequestBytes int64  `json:"memRequestBytes"`
	MemLimitBytes   int64  `json:"memLimitBytes,omitempty"`
	MemP95Bytes     int64  `json:"memP95Bytes"`
}

// NodePrice is the blended hourly node price per CPU core and memory GiB.
type NodePrice struct {
	CPUCoreHour float64 `json:"cpuCoreHour"`
	MemGiBHour  float64 `json:"memGiBHour"`
}

// RightsizeSuggestion is one change proposal candidate.
type RightsizeSuggestion struct {
	Tenant                   string  `json:"tenant,omitempty"`
	Partition                string  `json:"partition"`
	Namespace                string  `json:"namespace,omitempty"`
	Workload                 string  `json:"workload"`
	CurrentCPURequestMilli   int64   `json:"currentCpuRequestMilli"`
	SuggestedCPURequestMilli int64   `json:"suggestedCpuRequestMilli"`
	CurrentMemRequestBytes   int64   `json:"currentMemRequestBytes"`
	SuggestedMemRequestBytes int64   `json:"suggestedMemRequestBytes"`
	MonthlySavingsUSD        float64 `json:"monthlySavingsUsd"`
	Reason                   string  `json:"reason"`
}

const hoursPerMonth = 730.0
const headroom = 1.2

// SuggestRightsize produces change proposals for workloads whose requests are
// well above p95. It never suggests below 1.2× p95 and never raises requests.
// Savings under 1% of the workload's cost are skipped to avoid churn.
func SuggestRightsize(usages []WorkloadUsage, price NodePrice) []RightsizeSuggestion {
	out := make([]RightsizeSuggestion, 0, len(usages))
	for _, usage := range usages {
		if usage.Workload == "" || usage.CPUP95Milli <= 0 || usage.MemP95Bytes <= 0 {
			continue
		}
		cpuTarget := int64(math.Ceil(float64(usage.CPUP95Milli) * headroom))
		memTarget := int64(math.Ceil(float64(usage.MemP95Bytes) * headroom))
		if usage.CPURequestMilli > 0 && cpuTarget > usage.CPURequestMilli {
			cpuTarget = usage.CPURequestMilli
		}
		if usage.MemRequestBytes > 0 && memTarget > usage.MemRequestBytes {
			memTarget = usage.MemRequestBytes
		}
		cpuSavedMilli := usage.CPURequestMilli - cpuTarget
		memSavedBytes := usage.MemRequestBytes - memTarget
		if cpuSavedMilli <= 0 && memSavedBytes <= 0 {
			continue
		}
		savings := 0.0
		if cpuSavedMilli > 0 && price.CPUCoreHour > 0 {
			savings += float64(cpuSavedMilli) / 1000 * price.CPUCoreHour * hoursPerMonth
		}
		if memSavedBytes > 0 && price.MemGiBHour > 0 {
			// Convert the blended node price into a per-GiB hourly rate only
			// once: MemGiBHour is already the right unit.
			savings += float64(memSavedBytes) / (1 << 30) * price.MemGiBHour * hoursPerMonth
		}
		currentCost := float64(usage.CPURequestMilli)/1000*price.CPUCoreHour*hoursPerMonth +
			float64(usage.MemRequestBytes)/(1<<30)*price.MemGiBHour*hoursPerMonth
		if savings <= 0 || (currentCost > 0 && savings/currentCost < 0.01) {
			continue
		}
		out = append(out, RightsizeSuggestion{
			Tenant: usage.Tenant, Partition: usage.Partition, Namespace: usage.Namespace, Workload: usage.Workload,
			CurrentCPURequestMilli: usage.CPURequestMilli, SuggestedCPURequestMilli: cpuTarget,
			CurrentMemRequestBytes: usage.MemRequestBytes, SuggestedMemRequestBytes: memTarget,
			MonthlySavingsUSD: round2(savings),
			Reason:            fmt.Sprintf("p95 cpu=%dm mem=%s; request exceeds 1.2× p95", usage.CPUP95Milli, humanBytes(usage.MemP95Bytes)),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].MonthlySavingsUSD > out[j].MonthlySavingsUSD })
	return out
}

func round2(value float64) float64 {
	return math.Round(value*100) / 100
}

func humanBytes(value int64) string {
	const unit = 1 << 20
	if value < unit {
		return fmt.Sprintf("%dB", value)
	}
	return fmt.Sprintf("%dMiB", value/unit)
}
