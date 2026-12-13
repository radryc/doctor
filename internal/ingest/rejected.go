package ingest

import (
	"sync"
	"time"
)

// RejectedMetric is one metric record dropped because it had no canonical
// guardian_partition. The ring is bounded so the ingest hot path cannot grow
// without limit.
type RejectedMetric struct {
	Tenant    string    `json:"tenant"`
	Partition string    `json:"partition,omitempty"`
	Metric    string    `json:"metric"`
	Reason    string    `json:"reason"`
	At        time.Time `json:"at"`
}

type rejectedRing struct {
	mu    sync.Mutex
	items []RejectedMetric
	max   int
}

var rejectedMetrics = &rejectedRing{max: 200}

func recordRejectedMetrics(records []RejectedMetric) {
	if len(records) == 0 {
		return
	}
	now := time.Now().UTC()
	for i := range records {
		if records[i].At.IsZero() {
			records[i].At = now
		}
	}
	rejectedMetrics.mu.Lock()
	defer rejectedMetrics.mu.Unlock()
	rejectedMetrics.items = append(rejectedMetrics.items, records...)
	if len(rejectedMetrics.items) > rejectedMetrics.max {
		rejectedMetrics.items = rejectedMetrics.items[len(rejectedMetrics.items)-rejectedMetrics.max:]
	}
}

// RecentRejectedMetrics returns the newest rejections, optionally filtered by
// tenant, newest first.
func RecentRejectedMetrics(tenant string, limit int) []RejectedMetric {
	if limit <= 0 || limit > rejectedMetrics.max {
		limit = rejectedMetrics.max
	}
	rejectedMetrics.mu.Lock()
	defer rejectedMetrics.mu.Unlock()
	out := make([]RejectedMetric, 0, limit)
	for i := len(rejectedMetrics.items) - 1; i >= 0 && len(out) < limit; i-- {
		if tenant != "" && rejectedMetrics.items[i].Tenant != tenant {
			continue
		}
		out = append(out, rejectedMetrics.items[i])
	}
	return out
}
