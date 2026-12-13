package ingest

import "testing"

func TestRejectedMetricsRing(t *testing.T) {
	rejectedMetrics.items = map[string]*RejectedMetric{}
	recordRejectedMetrics([]RejectedMetric{
		{Tenant: "a", Metric: "m1", Reason: "missing guardian_partition"},
		{Tenant: "b", Metric: "m2", Reason: "missing guardian_partition"},
	})
	all := RecentRejectedMetrics("", 0)
	if len(all) != 2 {
		t.Fatalf("all=%+v", all)
	}
	recordRejectedMetrics([]RejectedMetric{{Tenant: "a", Metric: "m1", Reason: "missing guardian_partition"}})
	filtered := RecentRejectedMetrics("a", 10)
	if len(filtered) != 1 || filtered[0].Count != 2 {
		t.Fatalf("filtered=%+v", filtered)
	}
	if filtered[0].FirstSeen.IsZero() || filtered[0].LastSeen.IsZero() {
		t.Fatal("timestamps were not set")
	}
	for i := 0; i < rejectedMetrics.max+10; i++ {
		recordRejectedMetrics([]RejectedMetric{{Tenant: "a", Metric: "m" + string(rune('a'+i%26)), Reason: "x"}})
	}
	if got := len(RecentRejectedMetrics("", 0)); got > rejectedMetrics.max {
		t.Fatalf("ring len=%d", got)
	}
}
