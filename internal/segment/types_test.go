package segment

import (
	"strconv"
	"testing"
)

func TestIsUnboundedMetricLabel(t *testing.T) {
	t.Parallel()

	unbounded := []string{
		"trace_id", "span_id", "task_id", "log_id", "request_id",
		"guardian.task.id", "guardian.task.correlation_id", "guardian.task.correlation.id",
		"guardian_task_id", "guardian_task_correlation_id", "guardian_correlation_id",
	}
	for _, name := range unbounded {
		if !IsUnboundedMetricLabel(name) {
			t.Errorf("IsUnboundedMetricLabel(%q) = false", name)
		}
	}

	bounded := []string{"service", "partition", "intent", "asset", "http.method", "", "TRACE_ID"}
	for _, name := range bounded {
		if IsUnboundedMetricLabel(name) {
			t.Errorf("IsUnboundedMetricLabel(%q) = true", name)
		}
	}
}

func TestNewID(t *testing.T) {
	t.Parallel()

	id := NewID()
	if id == "" {
		t.Fatal("NewID returned an empty string")
	}
	if _, err := strconv.ParseInt(id, 10, 64); err != nil {
		t.Fatalf("NewID(%q) is not a nanosecond timestamp: %v", id, err)
	}

	next := NewID()
	first, _ := strconv.ParseInt(id, 10, 64)
	second, _ := strconv.ParseInt(next, 10, 64)
	if second < first {
		t.Fatalf("NewID went backwards: %d then %d", first, second)
	}
}

func TestSignalConstants(t *testing.T) {
	t.Parallel()

	signals := map[Signal]string{
		SignalTraces:   "traces",
		SignalLogs:     "logs",
		SignalMetric:   "metrics",
		SignalGuardian: "guardian",
	}
	for signal, want := range signals {
		if string(signal) != want {
			t.Fatalf("signal = %q, want %q", signal, want)
		}
	}
}
