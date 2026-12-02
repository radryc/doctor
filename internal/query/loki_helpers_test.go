package query

import (
	"regexp"
	"testing"
	"time"
)

func TestParseLokiDurationAndStep(t *testing.T) {
	t.Parallel()

	durations := map[string]time.Duration{
		"5m":   5 * time.Minute,
		"2h":   2 * time.Hour,
		"2d":   48 * time.Hour,
		"1w":   7 * 24 * time.Hour,
		"1.5w": 10*24*time.Hour + 12*time.Hour,
	}
	for in, want := range durations {
		if got, ok := parseLokiDuration(in); !ok || got != want {
			t.Fatalf("parseLokiDuration(%q) = %v, %v", in, got, ok)
		}
	}
	for _, in := range []string{"", "nope", "0s", "-1h", "0d"} {
		if _, ok := parseLokiDuration(in); ok {
			t.Fatalf("parseLokiDuration(%q) accepted", in)
		}
	}

	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if got := parseLokiStep("5m", start, start.Add(time.Hour)); got != 5*time.Minute {
		t.Fatalf("duration step = %v", got)
	}
	if got := parseLokiStep("30", start, start.Add(time.Hour)); got != 30*time.Second {
		t.Fatalf("seconds step = %v", got)
	}
	if got := parseLokiStep("", start, start.Add(100*time.Minute)); got != time.Minute {
		t.Fatalf("derived step = %v", got)
	}
	if got := parseLokiStep("", start, start); got != time.Minute {
		t.Fatalf("zero span step = %v", got)
	}
}

func TestLokiFilters(t *testing.T) {
	t.Parallel()

	plan := lokiPlan{
		lineFilters: []lokiLineFilter{
			{op: "|=", value: "error"},
			{op: "!=", value: "debug"},
			{op: "|~", regex: regexp.MustCompile(`code=\d+`)},
			{op: "!~", regex: regexp.MustCompile(`secret=\w+`)},
		},
	}
	if !plan.matchLineFilters("error code=500") {
		t.Fatal("matching body rejected")
	}
	if plan.matchLineFilters("error debug code=500") {
		t.Fatal("excluded body accepted")
	}
	if plan.matchLineFilters("debug code=500") {
		t.Fatal("body without required text accepted")
	}
	if plan.matchLineFilters("error code=x") {
		t.Fatal("body without regex match accepted")
	}
	if plan.matchLineFilters("error code=500 secret=abc") {
		t.Fatal("body with excluded regex accepted")
	}
	if (&lokiPlan{}).matchLineFilters("anything") != true {
		t.Fatal("empty filters should match")
	}

	plan = lokiPlan{labelFilters: []lokiLabelFilter{
		{name: "service", op: "=", value: "api"},
		{name: "env", op: "!=", value: "dev"},
		{name: "region", op: "=~", regex: regexp.MustCompile("us-.*")},
		{name: "tier", op: "!~", regex: regexp.MustCompile("legacy")},
	}}
	if !plan.matchLabelFilters(map[string]string{"service": "api", "env": "prod", "region": "us-east-1", "tier": "hot"}) {
		t.Fatal("matching labels rejected")
	}
	if plan.matchLabelFilters(map[string]string{"service": "web", "env": "prod", "region": "us-east-1", "tier": "hot"}) {
		t.Fatal("wrong service accepted")
	}
	if plan.matchLabelFilters(map[string]string{"service": "api", "env": "dev", "region": "us-east-1", "tier": "hot"}) {
		t.Fatal("excluded env accepted")
	}
	if plan.matchLabelFilters(map[string]string{"service": "api", "env": "prod", "region": "eu-west-1", "tier": "hot"}) {
		t.Fatal("wrong region accepted")
	}
	if plan.matchLabelFilters(map[string]string{"service": "api", "env": "prod", "region": "us-east-1", "tier": "legacy"}) {
		t.Fatal("excluded tier accepted")
	}
}

func TestLogfmtParsing(t *testing.T) {
	t.Parallel()

	fields := map[string]string{}
	parseLogfmtInto(`level=info msg="hello \"world\"" count=3 flag`, fields)
	if fields["level"] != "info" || fields["msg"] != `hello "world"` || fields["count"] != "3" {
		t.Fatalf("fields = %v", fields)
	}
	if _, ok := fields["flag"]; ok {
		t.Fatalf("bare token stored: %v", fields)
	}

	if got, next := readLogfmtQuoted(`"abc" rest`, 0); got != "abc" || next != 5 {
		t.Fatalf("quoted = %q, %d", got, next)
	}
	if got, next := readLogfmtQuoted(`"unterminated`, 0); got != "unterminated" || next != 13 {
		t.Fatalf("unterminated = %q, %d", got, next)
	}
	if got, next := readLogfmtQuoted(`"bad\q"`, 0); got != `bad\q` || next != 7 {
		t.Fatalf("bad escape = %q, %d", got, next)
	}
}

func TestStringifyLokiValue(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in   any
		want string
	}{
		{nil, ""},
		{"x", "x"},
		{true, "true"},
		{false, "false"},
		{float64(1.5), "1.5"},
		{int(1), "1"},
		{map[string]any{"a": "b"}, `{"a":"b"}`},
	}
	for _, tt := range tests {
		if got := stringifyLokiValue(tt.in); got != tt.want {
			t.Fatalf("stringifyLokiValue(%v) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
