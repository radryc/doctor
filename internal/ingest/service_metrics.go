package ingest

import (
	"context"
	"sync"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	metricapi "go.opentelemetry.io/otel/metric"
)

var (
	ingestMetricsOnce      sync.Once
	ingestMetricsPrimed    sync.Once
	ingestRequestsAccepted metricapi.Int64Counter
	ingestRecordsAccepted  metricapi.Int64Counter
	ingestUnscopedOnce     sync.Once
	ingestUnscopedRejected metricapi.Int64Counter
)

var ingestSignals = []string{"traces", "logs", "metrics"}

func recordAcceptedIngest(ctx context.Context, signal string, records int) {
	if signal == "" || records < 0 {
		return
	}
	requests, acceptedRecords := ingestInstruments()
	attrs := metricapi.WithAttributes(attribute.String("signal", signal))
	requests.Add(ctx, 1, attrs)
	acceptedRecords.Add(ctx, int64(records), attrs)
}

func primeAcceptedIngestMetrics() {
	ingestMetricsPrimed.Do(func() {
		requests, acceptedRecords := ingestInstruments()
		ctx := context.Background()
		for _, signal := range ingestSignals {
			attrs := metricapi.WithAttributes(attribute.String("signal", signal))
			requests.Add(ctx, 0, attrs)
			acceptedRecords.Add(ctx, 0, attrs)
		}
		unscopedRejectedInstrument()
	})
}

// recordUnscopedMetricsRejected counts metric records dropped because they had
// no canonical guardian_partition. It is the visibility surface for the ingest
// boundary (T1.2); operators watch it while backfilling labels.
func recordUnscopedMetricsRejected(ctx context.Context, records int) {
	if records <= 0 {
		return
	}
	unscopedRejectedInstrument().Add(ctx, int64(records))
}

func unscopedRejectedInstrument() metricapi.Int64Counter {
	ingestUnscopedOnce.Do(func() {
		meter := otel.Meter("doctor.ingest")
		ingestUnscopedRejected, _ = meter.Int64Counter(
			"doctor.ingest.metrics.unscoped_rejected",
			metricapi.WithDescription("Metric records rejected because they have no canonical guardian_partition."),
		)
	})
	return ingestUnscopedRejected
}

func ingestInstruments() (metricapi.Int64Counter, metricapi.Int64Counter) {
	ingestMetricsOnce.Do(func() {
		meter := otel.Meter("doctor.ingest")
		ingestRequestsAccepted, _ = meter.Int64Counter(
			"doctor.ingest.requests.accepted",
			metricapi.WithDescription("Total accepted ingest requests, by signal."),
		)
		ingestRecordsAccepted, _ = meter.Int64Counter(
			"doctor.ingest.records.accepted",
			metricapi.WithDescription("Total accepted telemetry records, by signal."),
		)
	})
	return ingestRequestsAccepted, ingestRecordsAccepted
}
