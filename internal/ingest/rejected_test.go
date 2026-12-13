package ingest

import "testing"

func TestRejectedMetricsRing(t *testing.T) {
	rejectedMetrics.items = nil
	recordRejectedMetrics([]RejectedMetric{{Tenant: "a", Metric: "m1"}, {Tenant: "b", Metric: "m2"}})
	all := RecentRejectedMetrics("", 0)
	if len(all) != 2 || all[0].Metric != "m2" {
		t.Fatalf("all=%+v", all)
	}
	if all[0].At.IsZero() {
		t.Fatal("timestamp was not set")
	}
	filtered := RecentRejectedMetrics("a", 10)
	if len(filtered) != 1 || filtered[0].Metric != "m1" {
		t.Fatalf("filtered=%+v", filtered)
	}
	for i := 0; i < rejectedMetrics.max+10; i++ {
		recordRejectedMetrics([]RejectedMetric{{Tenant: "a", Metric: "m"}})
	}
	if got := len(RecentRejectedMetrics("", 0)); got != rejectedMetrics.max {
		t.Fatalf("ring len=%d", got)
	}
}
