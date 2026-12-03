package otlp

import (
	"testing"

	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/radryc/doctor/internal/segment"
)

func TestFlattenNilRequests(t *testing.T) {
	if got := FlattenTraces(nil, "t", nil); len(got) != 0 {
		t.Fatalf("traces = %d, want 0", len(got))
	}
	if got := FlattenLogs(nil, "t", nil); len(got) != 0 {
		t.Fatalf("logs = %d, want 0", len(got))
	}
	if got := FlattenMetrics(nil, "t", nil); len(got) != 0 {
		t.Fatalf("metrics = %d, want 0", len(got))
	}
}

func TestFlattenTracesRecordsSpanEvents(t *testing.T) {
	req := &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{{
				Name: "op",
				Events: []*tracepb.Span_Event{{
					Name:         "exception",
					TimeUnixNano: 1_700_000_000_000_000_000,
					Attributes: []*commonpb.KeyValue{{
						Key:   "exception.type",
						Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "boom"}},
					}},
				}},
			}}}},
		}},
	}
	records := FlattenTraces(req, "tenant", nil)
	if len(records) != 1 || len(records[0].Events) != 1 {
		t.Fatalf("records = %#v", records)
	}
	if records[0].Events[0].Name != "exception" || records[0].Events[0].Attributes["exception.type"] != "boom" {
		t.Fatalf("event = %#v", records[0].Events[0])
	}
	if records[0].Service != "unknown" {
		t.Fatalf("service = %q, want unknown", records[0].Service)
	}
}

func TestCanonicalizeIdentityFromServiceName(t *testing.T) {
	gotService, gotPartition, gotIntent, gotAsset := canonicalizeResourceIdentity(
		"edge.probe.check", "", "", "", map[string]string{},
	)
	if gotService != "edge.probe.check" || gotPartition != "edge" || gotIntent != "probe" || gotAsset != "check" {
		t.Fatalf("identity = %q %q %q %q", gotService, gotPartition, gotIntent, gotAsset)
	}
}

func TestNormalizeMetricRecordNil(t *testing.T) {
	normalizeMetricRecordInPlace(nil)
}

func metricWithPoint(attrs map[string]string) *colmetricspb.ExportMetricsServiceRequest {
	kvs := make([]*commonpb.KeyValue, 0, len(attrs))
	for key, value := range attrs {
		kvs = append(kvs, &commonpb.KeyValue{
			Key:   key,
			Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: value}},
		})
	}
	return &colmetricspb.ExportMetricsServiceRequest{
		ResourceMetrics: []*metricspb.ResourceMetrics{{
			ScopeMetrics: []*metricspb.ScopeMetrics{{Metrics: []*metricspb.Metric{{
				Name: "probe_up",
				Data: &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{
					DataPoints: []*metricspb.NumberDataPoint{{
						Attributes: kvs,
						Value:      &metricspb.NumberDataPoint_AsInt{AsInt: 1},
					}},
				}},
			}}}},
		}},
	}
}

func TestNormalizeMetricPointCanonicalService(t *testing.T) {
	records := FlattenMetrics(metricWithPoint(map[string]string{"service.name": "edge.probe.check"}), "t", nil)
	if len(records) != 1 {
		t.Fatalf("records = %d", len(records))
	}
	if records[0].Service != "edge.probe.check" || records[0].Partition != "edge" {
		t.Fatalf("record = %#v", records[0])
	}
	if records[0].Attributes["guardian.target.service"] != "edge.probe.check" {
		t.Fatalf("target service = %q", records[0].Attributes["guardian.target.service"])
	}
}

func TestNormalizeMetricPointTargetLabelsWithPlainService(t *testing.T) {
	records := FlattenMetrics(metricWithPoint(map[string]string{
		"service.name":              "plain",
		"guardian.target.partition": "edge",
		"guardian.target.intent":    "probe",
		"guardian.target.asset":     "check",
	}), "t", nil)
	if len(records) != 1 {
		t.Fatalf("records = %d", len(records))
	}
	if records[0].Service != "edge.probe.check" {
		t.Fatalf("service = %q", records[0].Service)
	}
	if records[0].Attributes["service.alias"] != "unknown" {
		t.Fatalf("service.alias = %q", records[0].Attributes["service.alias"])
	}
}

func TestNormalizeMetricPointPartialTargetIdentity(t *testing.T) {
	records := FlattenMetrics(metricWithPoint(map[string]string{
		"service.name":              "edge.probe.check",
		"guardian.target.partition": "edge",
	}), "t", nil)
	if len(records) != 1 {
		t.Fatalf("records = %d", len(records))
	}
	if records[0].Partition != "edge" || records[0].Intent != "probe" || records[0].Asset != "check" {
		t.Fatalf("record = %#v", records[0])
	}
}

func TestNormalizeMetricSubjectKeepsProducerAlias(t *testing.T) {
	req := &colmetricspb.ExportMetricsServiceRequest{
		ResourceMetrics: []*metricspb.ResourceMetrics{{
			Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{
				{Key: "service.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "edge.other.y"}}},
				{Key: "service.alias", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "legacy"}}},
			}},
			ScopeMetrics: []*metricspb.ScopeMetrics{{Metrics: []*metricspb.Metric{{
				Name: "probe_up",
				Data: &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{
					DataPoints: []*metricspb.NumberDataPoint{{
						Attributes: []*commonpb.KeyValue{
							{Key: "service.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "edge.probe.check"}}},
						},
						Value: &metricspb.NumberDataPoint_AsInt{AsInt: 1},
					}},
				}},
			}}}},
		}},
	}
	records := FlattenMetrics(req, "t", nil)
	if len(records) != 1 {
		t.Fatalf("records = %d", len(records))
	}
	if records[0].Service != "edge.probe.check" {
		t.Fatalf("service = %q", records[0].Service)
	}
	if records[0].Attributes["guardian.producer.service"] != "edge.other.y" {
		t.Fatalf("producer service = %q", records[0].Attributes["guardian.producer.service"])
	}
	if records[0].Attributes["guardian.producer.alias"] != "legacy" {
		t.Fatalf("producer alias = %q", records[0].Attributes["guardian.producer.alias"])
	}
	if _, ok := records[0].ResourceAttributes["service.alias"]; ok {
		t.Fatal("service.alias should be removed from resource attributes")
	}
}

func TestApplySubjectIdentityEmptySubject(t *testing.T) {
	record := segment.MetricPointRecord{}
	applySubjectIdentity(&record, "edge.other.y", "", "", "", "")
	if record.Service != "" {
		t.Fatalf("service = %q, want empty", record.Service)
	}
	if record.Attributes["guardian.producer.service"] != "edge.other.y" {
		t.Fatalf("producer service = %q", record.Attributes["guardian.producer.service"])
	}
}

func TestSetAttrHelpersIgnoreEmptyAndAllocate(t *testing.T) {
	record := segment.MetricPointRecord{}
	setRecordAttr(&record, "k", "")
	if record.Attributes != nil {
		t.Fatal("empty value should not allocate attributes")
	}
	setRecordAttr(&record, "k", "v")
	setRecordAttr(&record, "k", "other")
	if record.Attributes["k"] != "v" {
		t.Fatalf("setRecordAttr does not preserve existing value: %q", record.Attributes["k"])
	}
	empty := segment.MetricPointRecord{}
	setPointAttr(&empty, "k", "")
	if empty.Attributes != nil {
		t.Fatal("empty value should not allocate attributes")
	}
	setPointAttr(&empty, "k", "v")
	if empty.Attributes["k"] != "v" {
		t.Fatalf("setPointAttr = %q", empty.Attributes["k"])
	}
}

func TestMergeStringMaps(t *testing.T) {
	got := mergeStringMaps(
		map[string]string{"a": "1", "empty": ""},
		map[string]string{"b": "2", "a": ""},
	)
	if len(got) != 2 || got["a"] != "1" || got["b"] != "2" {
		t.Fatalf("merged = %#v", got)
	}
}

func TestRawPointRecord(t *testing.T) {
	base := metricBaseRecord{tenant: "t", service: "s", name: "m", metricType: "gauge"}
	record := rawPointRecord(base, "gauge", 10, 5, "delta", []*commonpb.KeyValue{{
		Key:   "k",
		Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "v"}},
	}}, &metricspb.NumberDataPoint{})
	if record.MetricName != "m" || record.Type != "gauge" || record.Temporality != "delta" {
		t.Fatalf("record = %#v", record)
	}
	if record.Attributes["k"] != "v" || len(record.Raw) == 0 {
		t.Fatalf("raw record = %#v", record)
	}
}

func TestCopyAttributesNonEmpty(t *testing.T) {
	attrs := map[string]string{"a": "1"}
	dup := copyAttributes(attrs)
	if dup["a"] != "1" {
		t.Fatalf("dup = %#v", dup)
	}
	dup["a"] = "2"
	if attrs["a"] != "1" {
		t.Fatal("copyAttributes returned an aliased map")
	}
	if got := copyAttributes(nil); len(got) != 0 {
		t.Fatalf("nil copy = %#v", got)
	}
}

func TestTemporalityString(t *testing.T) {
	if got := temporalityString(metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA); got != "delta" {
		t.Fatalf("delta = %q", got)
	}
	if got := temporalityString(metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_UNSPECIFIED); got != "" {
		t.Fatalf("unspecified = %q", got)
	}
}

func TestNumberDataPointValueUnknown(t *testing.T) {
	if _, ok := numberDataPointValue(&metricspb.NumberDataPoint{}); ok {
		t.Fatal("empty point reported a value")
	}
}

func TestExemplarTraceSpanSkipsNil(t *testing.T) {
	traceID, spanID := exemplarTraceSpan([]*metricspb.Exemplar{nil, {TraceId: []byte{0xab}}})
	if traceID != "ab" {
		t.Fatalf("traceID = %q", traceID)
	}
	if spanID != "" {
		t.Fatalf("spanID = %q", spanID)
	}
}

func TestExponentialHistogramBucketsEdges(t *testing.T) {
	if got := exponentialHistogramBuckets(nil); got != nil {
		t.Fatalf("nil point buckets = %#v", got)
	}
	if got := exponentialHistogramBuckets(&metricspb.ExponentialHistogramDataPoint{Scale: 21}); got != nil {
		t.Fatalf("out-of-range scale buckets = %#v", got)
	}
	if got := exponentialHistogramBuckets(&metricspb.ExponentialHistogramDataPoint{Scale: -20}); got != nil {
		t.Fatalf("infinite base buckets = %#v", got)
	}
	// Negative and positive offsets that overflow to infinity abort expansion.
	if got := exponentialHistogramBuckets(&metricspb.ExponentialHistogramDataPoint{
		Scale:    -9,
		Positive: &metricspb.ExponentialHistogramDataPoint_Buckets{Offset: 2, BucketCounts: []uint64{1}},
	}); got != nil {
		t.Fatalf("overflowing positive buckets = %#v", got)
	}
	if got := exponentialHistogramBuckets(&metricspb.ExponentialHistogramDataPoint{
		Scale:    -9,
		Negative: &metricspb.ExponentialHistogramDataPoint_Buckets{Offset: 2, BucketCounts: []uint64{1}},
	}); got != nil {
		t.Fatalf("overflowing negative buckets = %#v", got)
	}
}

func TestAttributesMapSkipsNilAndSanitizesUnknown(t *testing.T) {
	attrs := []*commonpb.KeyValue{
		nil,
		{Key: "nil-value"},
		{Key: "bool", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: true}}},
		{Key: "int", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: 7}}},
		{Key: "double", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: 1.5}}},
		{Key: "bytes", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_BytesValue{BytesValue: []byte("hi")}}},
		{Key: "array", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{}}}},
		{Key: "kvlist", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_KvlistValue{KvlistValue: &commonpb.KeyValueList{}}}},
	}
	got := attributesMap(attrs, nil)
	if got["nil-value"] != "" {
		t.Fatalf("nil value = %q", got["nil-value"])
	}
	if got["bool"] != "true" || got["int"] != "7" || got["double"] != "1.5" || got["bytes"] != "aGk=" {
		t.Fatalf("scalar attrs = %#v", got)
	}
	if got["array"] == "" || got["kvlist"] == "" {
		t.Fatalf("aggregate attrs = %#v", got)
	}
}

func TestAnyValueStringNil(t *testing.T) {
	if got := anyValueString(nil); got != "" {
		t.Fatalf("nil any value = %q", got)
	}
	if got := anyValueString(&commonpb.AnyValue{}); got != "" {
		t.Fatalf("empty any value = %q", got)
	}
}

func TestHistogramWithAttributesCopiesBucketLabels(t *testing.T) {
	req := &colmetricspb.ExportMetricsServiceRequest{
		ResourceMetrics: []*metricspb.ResourceMetrics{{
			ScopeMetrics: []*metricspb.ScopeMetrics{{Metrics: []*metricspb.Metric{{
				Name: "latency",
				Data: &metricspb.Metric_Histogram{Histogram: &metricspb.Histogram{
					DataPoints: []*metricspb.HistogramDataPoint{{
						Attributes: []*commonpb.KeyValue{{
							Key:   "route",
							Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "/x"}},
						}},
						BucketCounts:   []uint64{1},
						ExplicitBounds: []float64{0.5},
					}},
				}},
			}}}},
		}},
	}
	records := FlattenMetrics(req, "t", nil)
	if len(records) != 3 {
		t.Fatalf("records = %d, want 3", len(records))
	}
	if records[0].Attributes["le"] != "0.5" || records[0].Attributes["route"] != "/x" {
		t.Fatalf("bucket attrs = %#v", records[0].Attributes)
	}
}
