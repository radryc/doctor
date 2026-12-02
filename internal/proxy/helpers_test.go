package proxy

import (
	"testing"
	"time"

	awsstore "github.com/radryc/doctor/internal/store/aws"
)

func TestInsightsRegexAndDedupe(t *testing.T) {
	t.Parallel()

	if got := insightsRegex("a/b\r\nc"); got != `a\/b  c` {
		t.Fatalf("insightsRegex = %q", got)
	}
	if got := dedupeStrings([]string{"b", "", "a", "b", "a"}); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("dedupeStrings = %v", got)
	}
	if got := dedupeStrings(nil); len(got) != 0 {
		t.Fatalf("dedupeStrings(nil) = %v", got)
	}
}

func TestTraceIDFormats(t *testing.T) {
	t.Parallel()

	w3c := "4bf92f3577b34da6a3ce929d0e0e4736"
	xray := xrayTraceID(w3c)
	if xray == w3c || xray == "" {
		t.Fatalf("xrayTraceID = %q", xray)
	}
	if got := normalizeXRayTraceID(xray); got != w3c {
		t.Fatalf("normalizeXRayTraceID = %q, want %q", got, w3c)
	}
	if got := xrayTraceID("not-a-trace"); got != "not-a-trace" {
		t.Fatalf("invalid xrayTraceID = %q", got)
	}
	if got := normalizeXRayTraceID("not-a-trace"); got != "not-a-trace" {
		t.Fatalf("invalid normalizeXRayTraceID = %q", got)
	}
	if got := xrayTraceID("  "); got != "" {
		t.Fatalf("blank xrayTraceID = %q", got)
	}
}

func TestAWSSummaryTags(t *testing.T) {
	t.Parallel()

	summary := awsstore.TraceSummary{Region: "us-east-1", Account: "123", Service: "api"}
	tests := map[string]string{
		"source":      SourceAWS,
		"region":      "us-east-1",
		"aws.region":  "us-east-1",
		"account":     "123",
		"aws.account": "123",
		"service":     "api",
	}
	for key, want := range tests {
		got, known := awsSummaryTagValue(summary, key)
		if !known || got != want {
			t.Fatalf("awsSummaryTagValue(%q) = %q, %v", key, got, known)
		}
	}
	if _, known := awsSummaryTagValue(summary, "missing"); known {
		t.Fatal("awsSummaryTagValue accepted an unknown key")
	}
	empty := awsstore.TraceSummary{}
	if got, _ := awsSummaryTagValue(empty, "service"); got != SourceAWS {
		t.Fatalf("empty service = %q", got)
	}
	if got := firstNonEmpty("", " ", "x", "y"); got != "x" {
		t.Fatalf("firstNonEmpty = %q", got)
	}
	if got := firstNonEmpty("", " "); got != "" {
		t.Fatalf("firstNonEmpty empty = %q", got)
	}
}

func TestAWSLogRecords(t *testing.T) {
	t.Parallel()

	records := []awsstore.LogRecord{{
		Timestamp: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		Message:   "hello",
		Fields:    map[string]string{"custom": "x"},
	}, {
		LogGroup:  "guardian/123/us-east-1/payments/api",
		LogStream: "stream",
		Account:   "456",
		Region:    "eu-west-1",
		Timestamp: time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC),
		Message:   "world",
	}}
	out := AWSLogRecords(records, "tenant", "default-group", "default-account", "default-region")
	if len(out) != 2 {
		t.Fatalf("records = %d", len(out))
	}
	if out[0].Attributes["aws_log_group"] != "default-group" || out[0].Attributes["custom"] != "x" {
		t.Fatalf("first attributes = %v", out[0].Attributes)
	}
	if out[0].Partition != "default-region" {
		t.Fatalf("first partition = %q", out[0].Partition)
	}
	if out[1].Partition != "payments" {
		t.Fatalf("second partition = %q", out[1].Partition)
	}
	if out[1].Attributes["aws_log_stream"] != "stream" {
		t.Fatalf("second attributes = %v", out[1].Attributes)
	}
}

func TestDiscoveryHelpers(t *testing.T) {
	t.Parallel()

	if DefaultSignals(KindPrometheus)[0] != SignalMetrics {
		t.Fatal("prometheus signals")
	}
	if len(DefaultSignals(KindElasticsearch)) != 2 {
		t.Fatal("elasticsearch signals")
	}
	if len(DefaultSignals(KindMonoFS)) != 3 {
		t.Fatal("monofs signals")
	}
	if DefaultSignals("unknown") != nil {
		t.Fatal("unknown signals")
	}

	if !sourceValueMatches("=", "aws", "aws", "aws") {
		t.Fatal("source equals failed")
	}
	if sourceValueMatches("=", "gcp", "aws", "aws") {
		t.Fatal("source equals matched")
	}
	if !sourceValueMatches("=~", "aws|gcp", "gcp", "gcp") {
		t.Fatal("source regex failed")
	}
	if sourceValueMatches("=~", "gcp", "aws", "aws") {
		t.Fatal("source regex matched")
	}

	if got := cleanSelectorPunctuation(`{a="b",}`); got != `{a="b"}` {
		t.Fatalf("cleanSelectorPunctuation = %q", got)
	}
	if got := stripDiscoverySourceMatcher(`{source="aws",service="api"}`); got != `{service="api"}` {
		t.Fatalf("stripDiscoverySourceMatcher = %q", got)
	}
	if got := stripDiscoveryTargetLabels(`{region="us-east-1",service="api"}`); got != `{service="api"}` {
		t.Fatalf("stripDiscoveryTargetLabels = %q", got)
	}
	if got := stripDiscoverySourceMatcher(`{source!="aws"}`); got != `{source!="aws"}` {
		t.Fatalf("negative source matcher = %q", got)
	}
}
