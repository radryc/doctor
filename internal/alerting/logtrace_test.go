package alerting

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakeCountQuerier struct {
	logs   int64
	traces int64
	err    error
}

func (f *fakeCountQuerier) CountLogs(context.Context, string, string, string, time.Time, time.Time) (int64, error) {
	return f.logs, f.err
}
func (f *fakeCountQuerier) CountTraces(context.Context, string, string, string, time.Time, time.Time) (int64, error) {
	return f.traces, f.err
}

func TestLogRuleValidate(t *testing.T) {
	valid := LogRuleSpec{Selector: `{service="api"}`, Condition: RecordCondition{Type: CondCount, Operator: "gt", Threshold: 5}}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid rule rejected: %v", err)
	}
	cases := []LogRuleSpec{
		{Condition: RecordCondition{Type: CondCount, Operator: "gt"}},                                               // no selector
		{Selector: "s", Window: Duration(time.Second), Condition: RecordCondition{Type: CondCount, Operator: "gt"}}, // window too small
		{Selector: "s", Condition: RecordCondition{Type: CondRatio, Operator: "gt"}},                                // ratio phase 2
		{Selector: "s", Condition: RecordCondition{Type: "bogus", Operator: "gt"}},                                  // bad type
		{Selector: "s", Condition: RecordCondition{Type: CondCount, Operator: "bogus"}},                             // bad op
		{Selector: "s", Condition: RecordCondition{Type: CondCount, Operator: "gt", Threshold: -1}},                 // negative threshold
	}
	for i, rule := range cases {
		if err := rule.Validate(); err == nil {
			t.Fatalf("case %d: expected an error", i)
		}
	}
}

func TestTraceRuleValidate(t *testing.T) {
	valid := TraceRuleSpec{Query: `{ status = error }`, Condition: RecordCondition{Type: CondCount, Operator: ">", Threshold: 0}}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid rule rejected: %v", err)
	}
	if err := (TraceRuleSpec{Condition: RecordCondition{Type: CondCount, Operator: ">"}}).Validate(); err == nil {
		t.Fatal("missing query should be rejected")
	}
}

func TestEvaluateLogRule(t *testing.T) {
	at := time.Unix(1700000000, 0)
	cases := []struct {
		name  string
		cond  RecordCondition
		count int64
		want  bool
	}{
		{"count above", RecordCondition{Type: CondCount, Operator: "gt", Threshold: 5}, 6, true},
		{"count equal not above", RecordCondition{Type: CondCount, Operator: "gt", Threshold: 5}, 5, false},
		{"count gte", RecordCondition{Type: CondCount, Operator: "gte", Threshold: 5}, 5, true},
		{"absent fires", RecordCondition{Type: CondAbsent}, 0, true},
		{"absent quiet", RecordCondition{Type: CondAbsent}, 1, false},
		{"rate", RecordCondition{Type: CondRate, Operator: ">", Threshold: 0.1}, 60, true}, // 60 records / 300s = 0.2/s
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rule := LogRuleSpec{Selector: "s", Window: Duration(5 * time.Minute), Condition: tc.cond}
			got, _, err := EvaluateLogRule(context.Background(), &fakeCountQuerier{logs: tc.count}, "default", "default", rule, at)
			if err != nil {
				t.Fatalf("eval: %v", err)
			}
			if got != tc.want {
				t.Fatalf("fire = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestEvaluateLogRuleErrors(t *testing.T) {
	rule := LogRuleSpec{Selector: "s", Condition: RecordCondition{Type: CondCount, Operator: ">", Threshold: 1}}
	if _, _, err := EvaluateLogRule(context.Background(), &fakeCountQuerier{err: errors.New("boom")}, "default", "default", rule, time.Now()); err == nil {
		t.Fatal("expected a querier error")
	}
	if _, _, err := EvaluateLogRule(context.Background(), &fakeCountQuerier{}, "default", "default", LogRuleSpec{}, time.Now()); err == nil {
		t.Fatal("expected a validation error")
	}
}

func TestEvaluateTraceRule(t *testing.T) {
	rule := TraceRuleSpec{Query: "q", Condition: RecordCondition{Type: CondCount, Operator: ">", Threshold: 0}}
	fire, value, err := EvaluateTraceRule(context.Background(), &fakeCountQuerier{traces: 2}, "default", "default", rule, time.Unix(1700000000, 0))
	if err != nil || !fire || value != 2 {
		t.Fatalf("trace eval = %v,%v,%v", fire, value, err)
	}
}

func TestWindowOrDefault(t *testing.T) {
	if got := (LogRuleSpec{}).WindowOrDefault(); got != 5*time.Minute {
		t.Fatalf("log default window = %v", got)
	}
	if got := (TraceRuleSpec{}).WindowOrDefault(); got != 5*time.Minute {
		t.Fatalf("trace default window = %v", got)
	}
}

func BenchmarkEvaluateLogRule(b *testing.B) {
	rule := LogRuleSpec{Selector: "s", Window: Duration(5 * time.Minute), Condition: RecordCondition{Type: CondRate, Operator: ">", Threshold: 1}}
	q := &fakeCountQuerier{logs: 1000}
	at := time.Unix(1700000000, 0)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := EvaluateLogRule(context.Background(), q, "default", "default", rule, at); err != nil {
			b.Fatal(err)
		}
	}
}

func TestRecordRuleLabelAllowlist(t *testing.T) {
	base := LogRuleSpec{Selector: `{service="api"}`, Condition: RecordCondition{Type: CondCount, Operator: "gt", Threshold: 1}}
	if err := (LogRuleSpec{Selector: base.Selector, Condition: base.Condition, LabelAllowlist: []string{"service", "severity", "namespace"}}).Validate(); err != nil {
		t.Fatalf("valid labels rejected: %v", err)
	}
	for _, labels := range [][]string{
		{"trace_id"},
		{"user_id"},
		{"service", "service"},
		{"bad label"},
		{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l", "m"},
	} {
		rule := LogRuleSpec{Selector: base.Selector, Condition: base.Condition, LabelAllowlist: labels}
		if err := rule.Validate(); err == nil {
			t.Fatalf("labels %v should be rejected", labels)
		}
	}
}

type selectorCountQuerier struct{ counts map[string]int64 }

func (q selectorCountQuerier) CountLogs(_ context.Context, _, _, selector string, _, _ time.Time) (int64, error) {
	return q.counts[selector], nil
}
func (q selectorCountQuerier) CountTraces(_ context.Context, _, _, query string, _, _ time.Time) (int64, error) {
	return q.counts[query], nil
}

func TestEvaluateLogRatioRule(t *testing.T) {
	q := selectorCountQuerier{counts: map[string]int64{
		`{service="api"} |= "error"`: 5,
		`{service="api"}`:            100,
	}}
	rule := LogRuleSpec{
		Selector:  `{service="api"} |= "error"`,
		RatioBase: `{service="api"}`,
		Condition: RecordCondition{Type: CondRatio, Operator: ">", Threshold: 0.2},
	}
	fire, value, err := EvaluateLogRule(context.Background(), q, "default", "api", rule, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if fire || value != 0.05 {
		t.Fatalf("ratio fire=%v value=%v", fire, value)
	}
	rule.Condition.Threshold = 0.01
	if fire, _, _ := EvaluateLogRule(context.Background(), q, "default", "api", rule, time.Now()); !fire {
		t.Fatal("ratio below threshold should fire")
	}
	if err := (LogRuleSpec{Selector: "x", Condition: RecordCondition{Type: CondRatio}}).Validate(); err == nil {
		t.Fatal("ratio without base should fail validation")
	}
	if _, _, err := EvaluateLogRule(context.Background(), q, "default", "api", LogRuleSpec{
		Selector: "z", RatioBase: "z", Condition: RecordCondition{Type: CondRatio, Operator: ">", Threshold: 0.1},
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestKindOrDefaultInfersSpec(t *testing.T) {
	logRule := AlertRule{Log: &LogRuleSpec{Selector: "x", Condition: RecordCondition{Type: CondCount}}}
	if got := logRule.KindOrDefault(); got != KindLog {
		t.Fatalf("log kind = %s", got)
	}
	traceRule := AlertRule{Trace: &TraceRuleSpec{Query: "x", Condition: RecordCondition{Type: CondCount}}}
	if got := traceRule.KindOrDefault(); got != KindTrace {
		t.Fatalf("trace kind = %s", got)
	}
	guided := AlertRule{Spec: &AlertSpec{}}
	if got := guided.KindOrDefault(); got != KindGuided {
		t.Fatalf("guided kind = %s", got)
	}
	if got := (&AlertRule{}).KindOrDefault(); got != KindPromQL {
		t.Fatalf("empty kind = %s", got)
	}
}
