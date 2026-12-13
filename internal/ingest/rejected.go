package ingest

import (
	"sort"
	"sync"
	"time"
)

// RejectedMetric is one aggregated metric rejection. Rejections are keyed by
// tenant+metric+reason so a scraping producer cannot flood the view with
// thousands of identical rows.
type RejectedMetric struct {
	Tenant    string    `json:"tenant"`
	Partition string    `json:"partition,omitempty"`
	Metric    string    `json:"metric"`
	Reason    string    `json:"reason"`
	Count     int64     `json:"count"`
	FirstSeen time.Time `json:"firstSeen"`
	LastSeen  time.Time `json:"lastSeen"`
}

type rejectedRing struct {
	mu    sync.Mutex
	items map[string]*RejectedMetric
	max   int
}

var rejectedMetrics = &rejectedRing{items: map[string]*RejectedMetric{}, max: 200}

func rejectedKey(item RejectedMetric) string {
	return item.Tenant + "|" + item.Metric + "|" + item.Reason
}

func recordRejectedMetrics(records []RejectedMetric) {
	if len(records) == 0 {
		return
	}
	now := time.Now().UTC()
	rejectedMetrics.mu.Lock()
	defer rejectedMetrics.mu.Unlock()
	for _, record := range records {
		if record.Count <= 0 {
			record.Count = 1
		}
		if record.FirstSeen.IsZero() {
			record.FirstSeen = now
		}
		if record.LastSeen.IsZero() {
			record.LastSeen = record.FirstSeen
		}
		key := rejectedKey(record)
		if existing, ok := rejectedMetrics.items[key]; ok {
			existing.Count += record.Count
			existing.LastSeen = record.LastSeen
			continue
		}
		if len(rejectedMetrics.items) >= rejectedMetrics.max {
			// Evict the oldest entry so the ring stays bounded.
			var oldestKey string
			var oldest time.Time
			for key, item := range rejectedMetrics.items {
				if oldestKey == "" || item.LastSeen.Before(oldest) {
					oldestKey, oldest = key, item.LastSeen
				}
			}
			delete(rejectedMetrics.items, oldestKey)
		}
		copy := record
		rejectedMetrics.items[key] = &copy
	}
}

// RecentRejectedMetrics returns aggregated rejections, newest first.
func RecentRejectedMetrics(tenant string, limit int) []RejectedMetric {
	if limit <= 0 || limit > rejectedMetrics.max {
		limit = rejectedMetrics.max
	}
	rejectedMetrics.mu.Lock()
	defer rejectedMetrics.mu.Unlock()
	out := make([]RejectedMetric, 0, len(rejectedMetrics.items))
	for _, item := range rejectedMetrics.items {
		if tenant != "" && item.Tenant != tenant {
			continue
		}
		out = append(out, *item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastSeen.After(out[j].LastSeen) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}
