// Package cost implements cloud billing normalization (FOCUS-aligned) and the
// partition allocation engine used by doctor-cost.
package cost

import (
	"strings"
	"time"
)

// Row is one normalized billing record (FOCUS-aligned subset).
type Row struct {
	BillingAccount string            `json:"billingAccount"`
	Provider       string            `json:"provider"`
	Service        string            `json:"service"`
	ResourceID     string            `json:"resourceId"`
	ResourceType   string            `json:"resourceType"`
	Region         string            `json:"region"`
	UsageStart     time.Time         `json:"usageStart"`
	UsageEnd       time.Time         `json:"usageEnd"`
	Cost           float64           `json:"cost"`
	Currency       string            `json:"currency,omitempty"`
	ChargeType     string            `json:"chargeType,omitempty"`
	Tags           map[string]string `json:"tags,omitempty"`
	AmortizedCost  float64           `json:"amortizedCost,omitempty"`
}

// Amount returns the amortized cost, falling back to the gross cost.
func (r Row) Amount() float64 {
	if r.AmortizedCost != 0 {
		return r.AmortizedCost
	}
	return r.Cost
}

// Match selects rows for an allocation rule.
type Match struct {
	Tag          string `json:"tag,omitempty"`
	Key          string `json:"key,omitempty"`
	Namespace    string `json:"namespace,omitempty"`
	ResourceType string `json:"resourceType,omitempty"`
	Service      string `json:"service,omitempty"`
	Unallocated  bool   `json:"unallocated,omitempty"`
}

// Allocate describes the allocation action.
type Allocate struct {
	By     string             `json:"by"` // tag|label|fixed_split|to
	Key    string             `json:"key,omitempty"`
	To     string             `json:"to,omitempty"`
	Shares map[string]float64 `json:"shares,omitempty"`
}

// AllocationRule is one ordered allocation rule.
type AllocationRule struct {
	Match    Match    `json:"match"`
	Allocate Allocate `json:"allocate"`
}

// Allocated is one cost row attributed to a partition (a fixed split yields
// several rows for the same source row).
type Allocated struct {
	Row       Row     `json:"row"`
	Partition string  `json:"partition"`
	Amount    float64 `json:"amount"`
}

// Coverage summarizes how much spend has a partition.
type Coverage struct {
	Total     float64 `json:"total"`
	Allocated float64 `json:"allocated"`
	Untagged  float64 `json:"untagged"`
	Ratio     float64 `json:"ratio"`
}

// Untagged is the partition bucket for unmatched spend.
const Untagged = "__untagged__"

func (r AllocationRule) matches(row Row) bool {
	switch {
	case r.Match.Unallocated:
		return false // handled after specific rules
	case r.Match.Tag != "":
		return strings.TrimSpace(row.Tags[r.Match.Tag]) != ""
	case r.Match.Namespace != "":
		return strings.TrimSpace(row.Tags["namespace"]) == r.Match.Namespace
	case r.Match.ResourceType != "":
		return row.ResourceType == r.Match.ResourceType
	case r.Match.Service != "":
		return row.Service == r.Match.Service
	}
	return false
}

func (r AllocationRule) apply(row Row) ([]Allocated, bool) {
	if !r.matches(row) {
		return nil, false
	}
	amount := row.Amount()
	switch r.Allocate.By {
	case "tag", "label":
		key := r.Allocate.Key
		if key == "" {
			key = r.Match.Tag
		}
		partition := strings.TrimSpace(row.Tags[key])
		if partition == "" {
			return nil, false
		}
		return []Allocated{{Row: row, Partition: partition, Amount: amount}}, true
	case "fixed_split":
		if len(r.Allocate.Shares) == 0 {
			return nil, false
		}
		out := make([]Allocated, 0, len(r.Allocate.Shares))
		for partition, share := range r.Allocate.Shares {
			out = append(out, Allocated{Row: row, Partition: partition, Amount: amount * share})
		}
		return out, true
	case "to":
		to := strings.TrimSpace(r.Allocate.To)
		if to == "" {
			to = Untagged
		}
		return []Allocated{{Row: row, Partition: to, Amount: amount}}, true
	}
	return nil, false
}

// Allocate applies ordered rules to every row. Unmatched rows land in the
// Untagged bucket; an explicit unallocated rule can redirect them.
func AllocateRows(rows []Row, rules []AllocationRule) ([]Allocated, Coverage) {
	out := make([]Allocated, 0, len(rows))
	coverage := Coverage{}
	for _, row := range rows {
		amount := row.Amount()
		coverage.Total += amount
		allocated := false
		for _, rule := range rules {
			if rule.Match.Unallocated {
				continue
			}
			if result, ok := rule.apply(row); ok {
				out = append(out, result...)
				allocated = true
				break
			}
		}
		if !allocated {
			if result, ok := applyUnallocated(rules, row); ok {
				out = append(out, result...)
				allocated = true
			}
		}
		if !allocated {
			out = append(out, Allocated{Row: row, Partition: Untagged, Amount: amount})
		}
	}
	for _, item := range out {
		if item.Partition == Untagged {
			coverage.Untagged += item.Amount
		} else {
			coverage.Allocated += item.Amount
		}
	}
	if coverage.Total > 0 {
		coverage.Ratio = coverage.Allocated / coverage.Total
	}
	return out, coverage
}

func applyUnallocated(rules []AllocationRule, row Row) ([]Allocated, bool) {
	for _, rule := range rules {
		if !rule.Match.Unallocated {
			continue
		}
		to := strings.TrimSpace(rule.Allocate.To)
		if to == "" {
			to = Untagged
		}
		return []Allocated{{Row: row, Partition: to, Amount: row.Amount()}}, true
	}
	return nil, false
}
