package ingest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/segment"
	"github.com/radryc/doctor/internal/wal"
	"github.com/radryc/monofs/pkg/authz"
)

type tierARecordingWriter struct {
	traces   []segment.TraceRecord
	logs     []segment.LogRecord
	metrics  []segment.MetricPointRecord
	events   []segment.GuardianEvent
	traceErr error
	logErr   error
}

func (w *tierARecordingWriter) WriteTraces(_ context.Context, records []segment.TraceRecord) error {
	if w.traceErr != nil {
		return w.traceErr
	}
	w.traces = append(w.traces, records...)
	return nil
}

func (w *tierARecordingWriter) WriteLogs(_ context.Context, records []segment.LogRecord) error {
	if w.logErr != nil {
		return w.logErr
	}
	w.logs = append(w.logs, records...)
	return nil
}

func (w *tierARecordingWriter) WriteMetrics(_ context.Context, records []segment.MetricPointRecord) error {
	w.metrics = append(w.metrics, records...)
	return nil
}

func (w *tierARecordingWriter) WriteGuardianEvents(_ context.Context, events []segment.GuardianEvent) error {
	w.events = append(w.events, events...)
	return nil
}

type tierASignalTraceWriter struct {
	ch chan int
}

func (w *tierASignalTraceWriter) WriteTraces(_ context.Context, records []segment.TraceRecord) error {
	select {
	case w.ch <- len(records):
	default:
	}
	return nil
}
func (w *tierASignalTraceWriter) WriteLogs(context.Context, []segment.LogRecord) error { return nil }
func (w *tierASignalTraceWriter) WriteMetrics(context.Context, []segment.MetricPointRecord) error {
	return nil
}
func (w *tierASignalTraceWriter) WriteGuardianEvents(context.Context, []segment.GuardianEvent) error {
	return nil
}

func tierANewTraceLog(t *testing.T) *wal.TraceBatchLog {
	t.Helper()
	log, err := wal.NewTraceBatchLog(filepath.Join(t.TempDir(), "trace-wal"))
	if err != nil {
		t.Fatalf("NewTraceBatchLog: %v", err)
	}
	return log
}

func tierANewLogLog(t *testing.T) *wal.LogBatchLog {
	t.Helper()
	log, err := wal.NewLogBatchLog(filepath.Join(t.TempDir(), "log-wal"))
	if err != nil {
		t.Fatalf("NewLogBatchLog: %v", err)
	}
	return log
}

func tierANewMetricLog(t *testing.T) *wal.MetricBatchLog {
	t.Helper()
	log, err := wal.NewMetricBatchLog(filepath.Join(t.TempDir(), "metric-wal"))
	if err != nil {
		t.Fatalf("NewMetricBatchLog: %v", err)
	}
	return log
}

func TestTierATraceBufferAppendStartStop(t *testing.T) {
	writer := &tierARecordingWriter{}
	log := tierANewTraceLog(t)
	buffer := NewTraceBuffer(writer, log, TraceBufferConfig{FlushInterval: 10 * time.Millisecond, MaxBytes: 1 << 20})
	if err := buffer.Append(context.Background(), nil); err != nil {
		t.Fatalf("Append(empty) = %v", err)
	}
	buffer.Start(context.Background())
	records := []segment.TraceRecord{testTraceRecord("a"), testTraceRecord("b")}
	if err := buffer.Append(context.Background(), records); err != nil {
		t.Fatalf("Append: %v", err)
	}
	buffer.Stop(2 * time.Second)
	if len(writer.traces) != 2 {
		t.Fatalf("written traces = %d", len(writer.traces))
	}
	if stats := buffer.Stats(); stats.Flushes != 1 || stats.PendingBatches != 0 {
		t.Fatalf("stats = %+v", stats)
	}
	if log.Count() != 0 {
		t.Fatalf("wal count = %d", log.Count())
	}
}

func TestTierATraceBufferTickerFlush(t *testing.T) {
	writer := &tierASignalTraceWriter{ch: make(chan int, 1)}
	buffer := NewTraceBuffer(writer, tierANewTraceLog(t), TraceBufferConfig{FlushInterval: 10 * time.Millisecond, MaxBytes: 1 << 20})
	buffer.Start(context.Background())
	defer buffer.Stop(time.Second)
	if err := buffer.Append(context.Background(), []segment.TraceRecord{testTraceRecord("tick")}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-writer.ch:
	case <-time.After(2 * time.Second):
		t.Fatal("ticker flush did not run")
	}
}

func TestTierATraceBufferPendingLimitAndErrors(t *testing.T) {
	buffer := NewTraceBuffer(&tierARecordingWriter{}, tierANewTraceLog(t), TraceBufferConfig{MaxPendingBytes: 1})
	record := testTraceRecord("one")
	if err := buffer.Append(context.Background(), []segment.TraceRecord{record}); err != nil {
		t.Fatalf("first Append: %v", err)
	}
	if err := buffer.Append(context.Background(), []segment.TraceRecord{record}); !errors.Is(err, ErrBufferFull) {
		t.Fatalf("second Append = %v, want ErrBufferFull", err)
	}
	if err := buffer.flushPending(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := buffer.flushPending(context.Background()); err != nil {
		t.Fatalf("empty flushPending = %v", err)
	}

	failing := &tierARecordingWriter{traceErr: errors.New("write failed")}
	failingBuffer := NewTraceBuffer(failing, tierANewTraceLog(t), TraceBufferConfig{})
	if err := failingBuffer.Append(context.Background(), []segment.TraceRecord{testTraceRecord("x")}); err != nil {
		t.Fatal(err)
	}
	if err := failingBuffer.flushPending(context.Background()); err == nil {
		t.Fatal("flushPending should surface the writer error")
	}
	if stats := failingBuffer.Stats(); stats.PendingBatches != 1 {
		t.Fatalf("pending after failure = %d", stats.PendingBatches)
	}
	failing.traceErr = nil
	if err := failingBuffer.flushPending(context.Background()); err != nil {
		t.Fatalf("retry flushPending = %v", err)
	}
	if stats := failingBuffer.Stats(); stats.PendingBatches != 0 {
		t.Fatalf("pending after retry = %d", stats.PendingBatches)
	}
}

func TestTierATraceBufferReplayNilAndErrors(t *testing.T) {
	if err := NewTraceBuffer(&tierARecordingWriter{}, nil, TraceBufferConfig{}).Replay(context.Background()); err != nil {
		t.Fatalf("Replay(nil log) = %v", err)
	}
	writer := &tierARecordingWriter{traceErr: errors.New("nope")}
	log := tierANewTraceLog(t)
	if _, err := log.Append(wal.TraceBatch{Records: []segment.TraceRecord{testTraceRecord("r")}}); err != nil {
		t.Fatal(err)
	}
	if err := NewTraceBuffer(writer, log, TraceBufferConfig{}).Replay(context.Background()); err == nil {
		t.Fatal("Replay should surface the writer error")
	}
}

func TestTierALogBufferAppendStartStop(t *testing.T) {
	writer := &tierARecordingWriter{}
	log := tierANewLogLog(t)
	buffer := NewLogBuffer(writer, log, LogBufferConfig{FlushInterval: 10 * time.Millisecond, MaxBytes: 1 << 20})
	if err := buffer.Append(context.Background(), nil); err != nil {
		t.Fatalf("Append(empty) = %v", err)
	}
	buffer.Start(context.Background())
	if err := buffer.Append(context.Background(), []segment.LogRecord{testLogRecord("a"), testLogRecord("b")}); err != nil {
		t.Fatal(err)
	}
	buffer.Stop(2 * time.Second)
	if len(writer.logs) != 2 {
		t.Fatalf("written logs = %d", len(writer.logs))
	}
	if stats := buffer.Stats(); stats.Flushes != 1 || stats.PendingBatches != 0 {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestTierALogBufferTickerAndErrors(t *testing.T) {
	signal := &tierALogSignalWriter{ch: make(chan int, 1)}
	buffer := NewLogBuffer(signal, tierANewLogLog(t), LogBufferConfig{FlushInterval: 10 * time.Millisecond, MaxBytes: 1 << 20})
	buffer.Start(context.Background())
	if err := buffer.Append(context.Background(), []segment.LogRecord{testLogRecord("tick")}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-signal.ch:
	case <-time.After(2 * time.Second):
		t.Fatal("log ticker flush did not run")
	}
	buffer.Stop(time.Second)

	failing := &tierARecordingWriter{logErr: errors.New("write failed")}
	failingBuffer := NewLogBuffer(failing, tierANewLogLog(t), LogBufferConfig{})
	if err := failingBuffer.Append(context.Background(), []segment.LogRecord{testLogRecord("x")}); err != nil {
		t.Fatal(err)
	}
	if err := failingBuffer.flushPending(context.Background()); err == nil {
		t.Fatal("flushPending should fail")
	}
	if stats := failingBuffer.Stats(); stats.PendingBatches != 1 {
		t.Fatalf("pending after failure = %d", stats.PendingBatches)
	}
	failing.logErr = nil
	if err := failingBuffer.flushPending(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := failingBuffer.flushPending(context.Background()); err != nil {
		t.Fatalf("empty flushPending = %v", err)
	}
}

type tierALogSignalWriter struct {
	ch chan int
}

func (w *tierALogSignalWriter) WriteTraces(context.Context, []segment.TraceRecord) error { return nil }
func (w *tierALogSignalWriter) WriteLogs(_ context.Context, records []segment.LogRecord) error {
	select {
	case w.ch <- len(records):
	default:
	}
	return nil
}
func (w *tierALogSignalWriter) WriteMetrics(context.Context, []segment.MetricPointRecord) error {
	return nil
}
func (w *tierALogSignalWriter) WriteGuardianEvents(context.Context, []segment.GuardianEvent) error {
	return nil
}

func TestTierALogBufferPendingLimitAndReplay(t *testing.T) {
	buffer := NewLogBuffer(&tierARecordingWriter{}, tierANewLogLog(t), LogBufferConfig{MaxPendingBytes: 1})
	record := testLogRecord("one")
	if err := buffer.Append(context.Background(), []segment.LogRecord{record}); err != nil {
		t.Fatal(err)
	}
	if err := buffer.Append(context.Background(), []segment.LogRecord{record}); !errors.Is(err, ErrBufferFull) {
		t.Fatalf("Append over limit = %v", err)
	}
	if err := NewLogBuffer(&tierARecordingWriter{}, nil, LogBufferConfig{}).Replay(context.Background()); err != nil {
		t.Fatalf("Replay(nil log) = %v", err)
	}
	failing := &tierARecordingWriter{logErr: errors.New("nope")}
	log := tierANewLogLog(t)
	if _, err := log.Append(wal.LogBatch{Records: []segment.LogRecord{testLogRecord("r")}}); err != nil {
		t.Fatal(err)
	}
	if err := NewLogBuffer(failing, log, LogBufferConfig{}).Replay(context.Background()); err == nil {
		t.Fatal("Replay should fail")
	}
}

func TestTierAMetricBufferAppendStartStop(t *testing.T) {
	writer := &tierARecordingWriter{}
	buffer := NewMetricBuffer(writer, tierANewMetricLog(t), MetricBufferConfig{FlushInterval: 10 * time.Millisecond, MaxBytes: 1 << 20})
	if err := buffer.Append(context.Background(), nil); err != nil {
		t.Fatalf("Append(empty) = %v", err)
	}
	buffer.Start(context.Background())
	if err := buffer.Append(context.Background(), []segment.MetricPointRecord{testMetricRecord("a", 1), testMetricRecord("b", 2)}); err != nil {
		t.Fatal(err)
	}
	buffer.Stop(2 * time.Second)
	if len(writer.metrics) != 2 {
		t.Fatalf("written metrics = %d", len(writer.metrics))
	}
	if stats := buffer.Stats(); stats.Flushes != 1 || stats.PendingBatches != 0 {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestTierAMetricBufferTickerAndLimits(t *testing.T) {
	writer := &tierAMetricSignalWriter{ch: make(chan int, 1)}
	buffer := NewMetricBuffer(writer, tierANewMetricLog(t), MetricBufferConfig{FlushInterval: 10 * time.Millisecond, MaxBytes: 1 << 20})
	buffer.Start(context.Background())
	if err := buffer.Append(context.Background(), []segment.MetricPointRecord{testMetricRecord("tick", 1)}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-writer.ch:
	case <-time.After(2 * time.Second):
		t.Fatal("metric ticker flush did not run")
	}
	buffer.Stop(time.Second)

	limited := NewMetricBuffer(&tierARecordingWriter{}, tierANewMetricLog(t), MetricBufferConfig{MaxPendingBytes: 1})
	record := testMetricRecord("one", 1)
	if err := limited.Append(context.Background(), []segment.MetricPointRecord{record}); err != nil {
		t.Fatal(err)
	}
	if err := limited.Append(context.Background(), []segment.MetricPointRecord{record}); !errors.Is(err, ErrBufferFull) {
		t.Fatalf("Append over limit = %v", err)
	}
	if err := NewMetricBuffer(&tierARecordingWriter{}, nil, MetricBufferConfig{}).Replay(context.Background()); err != nil {
		t.Fatalf("Replay(nil log) = %v", err)
	}
}

type tierAMetricSignalWriter struct {
	ch chan int
}

func (w *tierAMetricSignalWriter) WriteTraces(context.Context, []segment.TraceRecord) error {
	return nil
}
func (w *tierAMetricSignalWriter) WriteLogs(context.Context, []segment.LogRecord) error { return nil }
func (w *tierAMetricSignalWriter) WriteMetrics(_ context.Context, records []segment.MetricPointRecord) error {
	select {
	case w.ch <- len(records):
	default:
	}
	return nil
}
func (w *tierAMetricSignalWriter) WriteGuardianEvents(context.Context, []segment.GuardianEvent) error {
	return nil
}

func TestTierAMetricBufferHelpers(t *testing.T) {
	records := []segment.MetricPointRecord{testMetricRecord("a", 1), testMetricRecord("b", 2), testMetricRecord("c", 3)}
	batches := []wal.MetricBatch{
		{Records: records[:1]},
		{Records: records[1:2]},
		{Records: records[2:]},
	}
	if got, bytes := trimMetricBatches(batches, 0); len(got) != 3 || bytes == 0 {
		t.Fatalf("trim(0) = %d, %d", len(got), bytes)
	}
	if got, _ := trimMetricBatches(batches, 1); len(got) != 2 || got[0].Records[0].MetricName != "b" {
		t.Fatalf("trim(1) = %#v", got)
	}
	if got, _ := trimMetricBatches(batches, 2); len(got) != 1 || got[0].Records[0].MetricName != "c" {
		t.Fatalf("trim(2) = %#v", got)
	}
	if got := metricBatchesBytes(batches); got == 0 {
		t.Fatal("metricBatchesBytes = 0")
	}

	if chunks := splitMetricRecords(nil, 10); chunks != nil {
		t.Fatalf("split(empty) = %#v", chunks)
	}
	if chunks := splitMetricRecords(records, 0); len(chunks) != 1 {
		t.Fatalf("split(default) = %#v", chunks)
	}
	small := estimateMetricRecordSize(records[0]) + 1
	chunks := splitMetricRecords(records, small)
	if len(chunks) != 3 {
		t.Fatalf("split(small) = %d chunks", len(chunks))
	}

	if got := (&MetricBuffer{cfg: MetricBufferConfig{MaxBytes: 1}}).metricFlushChunkBytes(); got != defaultMetricFlushChunkBytes {
		t.Fatalf("metricFlushChunkBytes(small) = %d", got)
	}
	if got := (&MetricBuffer{cfg: MetricBufferConfig{MaxBytes: 100}}).metricFlushChunkBytes(); got != 50 {
		t.Fatalf("metricFlushChunkBytes(100) = %d", got)
	}

	direct := &MetricBuffer{cfg: MetricBufferConfig{MaxBytes: 0}}
	direct.batches = []wal.MetricBatch{{Records: []segment.MetricPointRecord{records[0]}}}
	direct.byteCount = estimateMetricRecordSize(records[0])
	selected, _ := direct.takeFlushBatchesLocked()
	if len(selected) != 1 || len(direct.batches) != 0 {
		t.Fatalf("takeFlushBatchesLocked = %d selected, %d left", len(selected), len(direct.batches))
	}

	withAttrs := segment.MetricPointRecord{
		Tenant: "t", Service: "s", MetricName: "m", Unit: "u", Description: "d", Type: "sum",
		MetricType: "cumulative", Temporality: "delta", TraceID: "tr", SpanID: "sp",
		ResourceAttributes: map[string]string{"a": "b"},
		Attributes:         map[string]string{"c": "d"},
	}
	if estimateMetricRecordSize(withAttrs) <= estimateMetricRecordSize(segment.MetricPointRecord{}) {
		t.Fatal("estimateMetricRecordSize should include attributes")
	}
	if estimateMetricBatchSize(wal.MetricBatch{Records: []segment.MetricPointRecord{withAttrs}}) == 0 {
		t.Fatal("estimateMetricBatchSize = 0")
	}
}

func TestTierAEstimateHelpers(t *testing.T) {
	logRecord := segment.LogRecord{
		Tenant: "t", Service: "s", Body: "b", SeverityText: "INFO", TraceID: "tr", SpanID: "sp",
		ResourceAttributes: map[string]string{"a": "b"},
		Attributes:         map[string]string{"c": "d"},
	}
	if estimateLogRecordSize(logRecord) == 0 {
		t.Fatal("estimateLogRecordSize = 0")
	}
	if estimateLogBatchSize(wal.LogBatch{Records: []segment.LogRecord{logRecord}}) == 0 {
		t.Fatal("estimateLogBatchSize = 0")
	}
	trace := testTraceRecord("t")
	trace.ResourceAttributes = map[string]string{"a": "b"}
	trace.Attributes = map[string]string{"c": "d"}
	trace.Events = []segment.TraceEvent{{Name: "e", Attributes: map[string]string{"x": "y"}}}
	if estimateTraceRecordSize(trace) == 0 {
		t.Fatal("estimateTraceRecordSize = 0")
	}
	if estimateTraceBatchSize(wal.TraceBatch{Records: []segment.TraceRecord{trace}}) == 0 {
		t.Fatal("estimateTraceBatchSize = 0")
	}
}

func TestTierAPipelineSubmitsAllSignals(t *testing.T) {
	writer := &tierARecordingWriter{}
	pipeline := NewPipeline(writer, PipelineConfig{QueueSize: 4, Workers: 2})
	pipeline.Start(context.Background())
	if err := pipeline.SubmitTraces(context.Background(), []segment.TraceRecord{testTraceRecord("p")}); err != nil {
		t.Fatal(err)
	}
	if err := pipeline.SubmitLogs(context.Background(), []segment.LogRecord{testLogRecord("p")}); err != nil {
		t.Fatal(err)
	}
	if err := pipeline.SubmitMetrics(context.Background(), []segment.MetricPointRecord{testMetricRecord("p", 1)}); err != nil {
		t.Fatal(err)
	}
	if err := pipeline.SubmitGuardianEvents(context.Background(), []segment.GuardianEvent{{Tenant: "default", Partition: "doctor", Intent: "intent", Status: "ok"}}); err != nil {
		t.Fatal(err)
	}
	pipeline.Stop(2 * time.Second)
	if len(writer.traces) != 1 || len(writer.logs) != 1 || len(writer.metrics) != 1 || len(writer.events) != 1 {
		t.Fatalf("writer = %+v", writer)
	}
	stats := pipeline.Stats()
	if stats.Processed != 4 || stats.Pending != 0 || stats.QueueCap != 4 {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestTierAPipelineErrorsAndDefaults(t *testing.T) {
	defaults := PipelineConfig{}.withDefaults()
	if defaults.QueueSize != 1000 || defaults.Workers != 4 {
		t.Fatalf("defaults = %+v", defaults)
	}
	failing := &tierARecordingWriter{traceErr: errors.New("write failed")}
	pipeline := NewPipeline(failing, PipelineConfig{QueueSize: 1, Workers: 1})
	pipeline.Start(context.Background())
	if err := pipeline.SubmitTraces(context.Background(), []segment.TraceRecord{testTraceRecord("x")}); err == nil {
		t.Fatal("SubmitTraces should surface writer errors")
	}
	pipeline.Stop(time.Second)

	full := NewPipeline(&tierARecordingWriter{}, PipelineConfig{QueueSize: 1, Workers: 1})
	full.queue <- work{}
	if err := full.SubmitTraces(context.Background(), []segment.TraceRecord{testTraceRecord("x")}); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("full queue = %v", err)
	}
	if stats := full.Stats(); stats.Dropped != 1 {
		t.Fatalf("dropped = %d", stats.Dropped)
	}

	errCh := make(chan error, 1)
	(&Pipeline{writer: &tierARecordingWriter{}}).processWork(context.Background(), work{signal: "unknown", errCh: errCh})
	if err := <-errCh; err != nil {
		t.Fatalf("unknown signal error = %v", err)
	}
}

func TestTierABufferedWriter(t *testing.T) {
	fallback := &tierARecordingWriter{}
	writer := NewBufferedWriter(fallback, nil, nil, nil)
	ctx := context.Background()
	if err := writer.WriteTraces(ctx, []segment.TraceRecord{testTraceRecord("a")}); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteLogs(ctx, []segment.LogRecord{testLogRecord("a")}); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteMetrics(ctx, []segment.MetricPointRecord{testMetricRecord("a", 1)}); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteGuardianEvents(ctx, []segment.GuardianEvent{{Tenant: "default", Partition: "doctor", Intent: "intent", Status: "ok"}}); err != nil {
		t.Fatal(err)
	}
	if len(fallback.traces) != 1 || len(fallback.logs) != 1 || len(fallback.metrics) != 1 || len(fallback.events) != 1 {
		t.Fatalf("fallback = %+v", fallback)
	}

	buffered := NewBufferedWriter(
		fallback,
		NewTraceBuffer(&tierARecordingWriter{}, tierANewTraceLog(t), TraceBufferConfig{}),
		NewLogBuffer(&tierARecordingWriter{}, tierANewLogLog(t), LogBufferConfig{}),
		NewMetricBuffer(&tierARecordingWriter{}, tierANewMetricLog(t), MetricBufferConfig{}),
	)
	if err := buffered.WriteTraces(ctx, []segment.TraceRecord{testTraceRecord("b")}); err != nil {
		t.Fatal(err)
	}
	if err := buffered.WriteLogs(ctx, []segment.LogRecord{testLogRecord("b")}); err != nil {
		t.Fatal(err)
	}
	if err := buffered.WriteMetrics(ctx, []segment.MetricPointRecord{testMetricRecord("b", 1)}); err != nil {
		t.Fatal(err)
	}
	if buffered.traces.Stats().PendingBatches != 1 || buffered.logs.Stats().PendingBatches != 1 || buffered.metrics.Stats().PendingBatches != 1 {
		t.Fatal("buffered writer did not stage records")
	}
}

func TestTierAMonoFSWriterSurface(t *testing.T) {
	if _, err := NewMonoFSWriter(context.Background(), ""); err == nil {
		t.Fatal("empty router address should fail")
	}
	if _, err := NewMonoFSWriterWithToken(context.Background(), "", "token"); err == nil {
		t.Fatal("empty router address should fail")
	}
	if id := newChunkID(); !strings.HasPrefix(id, "chunk-") {
		t.Fatalf("newChunkID = %q", id)
	}
	writer := &MonoFSWriter{}
	if err := writer.WriteGuardianEvents(context.Background(), nil); !errors.Is(err, ErrGuardianEventsUnsupported) {
		t.Fatalf("WriteGuardianEvents = %v", err)
	}
	if err := writer.WriteTraces(context.Background(), nil); err != nil {
		t.Fatalf("WriteTraces(empty) = %v", err)
	}
	if err := writer.WriteLogs(context.Background(), nil); err != nil {
		t.Fatalf("WriteLogs(empty) = %v", err)
	}
	if err := writer.WriteMetrics(context.Background(), nil); err != nil {
		t.Fatalf("WriteMetrics(empty) = %v", err)
	}
}

func TestTierAAuthTokenFile(t *testing.T) {
	dir := t.TempDir()
	valid := filepath.Join(dir, "tokens.yaml")
	content := `version: 1
tokens:
  - id: collector
    token: plaintext
    tenants: [default, edge]
  - id: hashed
    sha256: "` + hashToken("hashed-token") + `"
    tenants: [default]
`
	if err := os.WriteFile(valid, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	verifier, err := LoadTokenFile(valid)
	if err != nil {
		t.Fatalf("LoadTokenFile: %v", err)
	}
	if verifier.TokenCount() != 2 || !verifier.Scoped() {
		t.Fatalf("verifier = count %d scoped %t", verifier.TokenCount(), verifier.Scoped())
	}
	if _, err := verifier.Verify(context.Background(), "plaintext"); err != nil {
		t.Fatalf("Verify plaintext: %v", err)
	}
	if _, err := verifier.Verify(context.Background(), ""); err == nil {
		t.Fatal("empty token should fail")
	}
	if _, err := verifier.Verify(context.Background(), "unknown"); err == nil {
		t.Fatal("unknown token should fail")
	}

	if _, err := LoadTokenFile(filepath.Join(dir, "missing.yaml")); err == nil {
		t.Fatal("missing file should fail")
	}
	bad := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(bad, []byte("tokens: ["), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadTokenFile(bad); err == nil {
		t.Fatal("invalid yaml should fail")
	}
	empty := filepath.Join(dir, "empty.yaml")
	if err := os.WriteFile(empty, []byte("tokens: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadTokenFile(empty); err == nil {
		t.Fatal("empty token file should fail")
	}
	invalid := filepath.Join(dir, "invalid.yaml")
	if err := os.WriteFile(invalid, []byte("tokens:\n  - id: x\n    token: y\n    tenants: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadTokenFile(invalid); err == nil {
		t.Fatal("entry without tenants should fail")
	}
}

func TestTierAAuthVerifierSpecs(t *testing.T) {
	verifier := NewScopedTokenVerifier()
	if verifier.Scoped() {
		t.Fatal("empty verifier should not be scoped")
	}
	if err := verifier.AddSpec(TokenSpec{}); err == nil {
		t.Fatal("missing id should fail")
	}
	if err := verifier.AddSpec(TokenSpec{ID: "x"}); err == nil {
		t.Fatal("missing tenants should fail")
	}
	if err := verifier.AddSpec(TokenSpec{ID: "x", Tenants: []string{"default"}}); err == nil {
		t.Fatal("missing token and sha should fail")
	}
	if err := verifier.AddSpec(TokenSpec{ID: "x", Tenants: []string{"default"}, SHA256: "nothex"}); err == nil {
		t.Fatal("invalid sha should fail")
	}
	if err := verifier.AddSpec(TokenSpec{ID: "x", Tenants: []string{"default"}, Token: "secret"}); err != nil {
		t.Fatalf("AddSpec plaintext: %v", err)
	}
	if err := verifier.AddSpec(TokenSpec{ID: "y", Tenants: []string{"edge"}, SHA256: "sha256:" + hashToken("hashed")}); err != nil {
		t.Fatalf("AddSpec sha: %v", err)
	}
	verifier.Add(authz.Identity{}, "   ")
	verifier.AddHash("", authz.Identity{})
	if verifier.TokenCount() != 2 {
		t.Fatalf("token count = %d", verifier.TokenCount())
	}
	identity, err := verifier.Verify(context.Background(), "secret")
	if err != nil {
		t.Fatal(err)
	}
	if !IdentityHasTenantScope(identity) {
		t.Fatal("identity should be tenant scoped")
	}

	legacy := LegacyIdentity(nil)
	if !IdentityTenantAllowed(legacy, "anything") {
		t.Fatal("legacy wildcard identity should allow any tenant")
	}
	if IdentityHasTenantScope(authz.Identity{}) {
		t.Fatal("empty identity should not be scoped")
	}
	scoped := authz.Identity{Groups: []string{IngestGroup, TenantGroupPrefix + "edge"}}
	if !IdentityTenantAllowed(scoped, "edge") || IdentityTenantAllowed(scoped, "other") {
		t.Fatal("scoped identity tenant evaluation failed")
	}
	wildcard := authz.Identity{Groups: []string{TenantGroupPrefix + "*"}}
	if !IdentityTenantAllowed(wildcard, "anything") {
		t.Fatal("wildcard tenant group should allow any tenant")
	}
	if got := normalizeTenants([]string{" a ", "a", "", "b"}); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("normalizeTenants = %#v", got)
	}
	if groups := tenantGroups([]string{"a"}); len(groups) != 1 || groups[0] != TenantGroupPrefix+"a" {
		t.Fatalf("tenantGroups = %#v", groups)
	}
	if _, err := normalizeSHA256("sha256:" + strings.Repeat("0", 64)); err != nil {
		t.Fatalf("normalizeSHA256 = %v", err)
	}
}
