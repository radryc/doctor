package ingest

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/quota"
	"github.com/radryc/doctor/internal/segment"
	"github.com/radryc/monofs/pkg/authz/policy"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type tierAErrWriter struct {
	err error
}

func (w *tierAErrWriter) WriteTraces(context.Context, []segment.TraceRecord) error { return w.err }
func (w *tierAErrWriter) WriteLogs(context.Context, []segment.LogRecord) error     { return w.err }
func (w *tierAErrWriter) WriteMetrics(context.Context, []segment.MetricPointRecord) error {
	return w.err
}
func (w *tierAErrWriter) WriteGuardianEvents(context.Context, []segment.GuardianEvent) error {
	return w.err
}

func tierAQuotaEngine(t *testing.T, q policy.Quota, known []string) *quota.Engine {
	t.Helper()
	bundle := policy.Bundle{
		FormatVersion: 1,
		Quotas: &policy.QuotaBundle{
			Defaults:        q,
			KnownPartitions: known,
		},
	}
	pol := policy.New(bundle)
	provider := quota.NewProvider(quota.ProviderOptions{
		PolicyFunc: func() *policy.Policy { return pol },
		Enforce:    true,
	})
	return quota.NewEngine(provider, 1, nil)
}

func TestTierAServiceConstructorsAndConfig(t *testing.T) {
	var nilService *Service
	nilService.SetAllowedTenants([]string{"x"})
	nilService.SetQuotaEngine(nil)

	writer := &tierARecordingWriter{}
	svc := NewService("X-Tenant", "default", writer, nil)
	if svc == nil || svc.writer == nil {
		t.Fatal("NewService returned nil")
	}
	svc.SetAllowedTenants([]string{" default ", "", "edge"})
	if !svc.tenantAllowed("default") || !svc.tenantAllowed("edge") || svc.tenantAllowed("other") {
		t.Fatal("allowed tenant evaluation failed")
	}
	svc.SetAllowedTenants(nil)
	if !svc.tenantAllowed("other") {
		t.Fatal("empty allowlist should allow everything")
	}

	if got := NewServiceWithTraceBuffer("X-Tenant", "default", writer, nil, nil); got.traceBuffer != nil {
		t.Fatal("trace buffer should be nil")
	}
	if got := NewServiceWithPipeline("X-Tenant", "default", writer, nil, nil); got.pipeline != nil {
		t.Fatal("pipeline should be nil")
	}
	engine := quota.NewEngine(nil, 1, nil)
	svc.SetQuotaEngine(engine)
	if svc.quota != engine {
		t.Fatal("quota engine not installed")
	}
	svc.SetQuotaEngine(nil)
	if svc.quota != nil {
		t.Fatal("quota engine not cleared")
	}

	server := grpc.NewServer()
	svc.RegisterGRPC(server)
	server.Stop()
}

func TestTierAServiceTenantResolution(t *testing.T) {
	svc := NewService("X-Tenant", "fallback", &tierARecordingWriter{}, nil)
	req := httptest.NewRequest(http.MethodPost, "/v1/traces", nil)
	if got := svc.tenantFromHeader(req); got != "fallback" {
		t.Fatalf("tenantFromHeader = %q", got)
	}
	req.Header.Set("X-Tenant", "edge")
	if got := svc.tenantFromHeader(req); got != "edge" {
		t.Fatalf("tenantFromHeader = %q", got)
	}
	if got := svc.tenantFromHeader(nil); got != "fallback" {
		t.Fatalf("tenantFromHeader(nil) = %q", got)
	}
	if got := svc.fallbackTenant("   "); got != "fallback" {
		t.Fatalf("fallbackTenant = %q", got)
	}
	if got := (&Service{}).fallbackTenant(""); got != "default" {
		t.Fatalf("fallbackTenant empty = %q", got)
	}

	ctx := context.Background()
	if got := svc.tenantFromContext(ctx); got != "fallback" {
		t.Fatalf("tenantFromContext(no metadata) = %q", got)
	}
	mdCtx := metadata.NewIncomingContext(ctx, metadata.Pairs("x-tenant", "edge"))
	if got := svc.tenantFromContext(mdCtx); got != "edge" {
		t.Fatalf("tenantFromContext = %q", got)
	}
	emptyCtx := metadata.NewIncomingContext(ctx, metadata.Pairs("other", "x"))
	if got := svc.tenantFromContext(emptyCtx); got != "fallback" {
		t.Fatalf("tenantFromContext(empty) = %q", got)
	}
}

func TestTierAServiceHandlerBasics(t *testing.T) {
	writer := &tierARecordingWriter{}
	svc := NewService("X-Doctor-Tenant", "default", writer, nil)
	handler := svc.Handler()

	for _, path := range []string{"/healthz", "/api/v1/status/buildinfo", "/v1/quota/usage", "/metrics"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d", path, rec.Code)
		}
	}

	engine := quota.NewEngine(nil, 1, nil)
	svc.SetQuotaEngine(engine)
	req := httptest.NewRequest(http.MethodGet, "/v1/quota/usage", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"enabled":true`) {
		t.Fatalf("quota usage = %d %s", rec.Code, rec.Body.String())
	}
}

func TestTierAHTTPIngestMethodAndBodyErrors(t *testing.T) {
	svc := NewService("X-Doctor-Tenant", "default", &tierARecordingWriter{}, nil)
	for _, tc := range []struct {
		path string
		body string
		ct   string
	}{
		{"/v1/traces", "", "application/x-protobuf"},
		{"/v1/logs", "", "application/x-protobuf"},
		{"/v1/metrics", "", "application/x-protobuf"},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		rec := httptest.NewRecorder()
		svc.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("GET %s = %d", tc.path, rec.Code)
		}

		req = httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader("\xff"))
		req.Header.Set("Content-Type", tc.ct)
		rec = httptest.NewRecorder()
		svc.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("bad protobuf %s = %d", tc.path, rec.Code)
		}
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/traces", strings.NewReader(`{`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad json = %d", rec.Code)
	}
}

func TestTierAHTTPIngestProtobufResponse(t *testing.T) {
	svc := NewService("X-Doctor-Tenant", "default", &tierARecordingWriter{}, nil)
	payload, err := proto.Marshal(&coltracepb.ExportTraceServiceRequest{})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/traces", strings.NewReader(string(payload)))
	rec := httptest.NewRecorder()
	svc.handleHTTPTraces(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "protobuf") {
		t.Fatalf("content type = %q", ct)
	}
	writeOTLPResponse(httptest.NewRecorder(), http.StatusAccepted, false, &collogspb.ExportLogsServiceResponse{})
}

func TestTierAHTTPIngestWriterErrors(t *testing.T) {
	body := `{"resourceSpans":[{"resource":{"attributes":[{"key":"guardian.partition","value":{"stringValue":"doctor"}}]},"scopeSpans":[{"spans":[{"traceId":"4bf92f3577b34da6a3ce929d0e0e4736","spanId":"00f067aa0ba902b7","name":"span","startTimeUnixNano":"1700000000000000000","endTimeUnixNano":"1700000001000000000"}]}]}]}`
	post := func(svc *Service, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		svc.Handler().ServeHTTP(rec, req)
		return rec
	}

	full := NewService("X-Doctor-Tenant", "default", &tierAErrWriter{err: ErrBufferFull}, nil)
	if rec := post(full, "/v1/traces", body); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("buffer full = %d", rec.Code)
	}
	broken := NewService("X-Doctor-Tenant", "default", &tierAErrWriter{err: errors.New("backend down")}, nil)
	if rec := post(broken, "/v1/traces", body); rec.Code != http.StatusInternalServerError {
		t.Fatalf("writer error = %d", rec.Code)
	}

	denied := NewService("X-Doctor-Tenant", "default", &tierARecordingWriter{}, nil)
	denied.SetAllowedTenants([]string{"edge"})
	req := httptest.NewRequest(http.MethodPost, "/v1/traces", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Doctor-Tenant", "other")
	rec := httptest.NewRecorder()
	denied.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("tenant denied = %d", rec.Code)
	}
}

func TestTierAHTTPIngestQuotaRejections(t *testing.T) {
	body := `{"resourceSpans":[{"resource":{"attributes":[{"key":"guardian.partition","value":{"stringValue":"checkout"}}]},"scopeSpans":[{"spans":[{"traceId":"4bf92f3577b34da6a3ce929d0e0e4736","spanId":"00f067aa0ba902b7","name":"span","startTimeUnixNano":"1700000000000000000","endTimeUnixNano":"1700000001000000000"}]}]}]}`
	post := func(svc *Service) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/traces", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		svc.Handler().ServeHTTP(rec, req)
		return rec
	}

	limited := NewService("X-Doctor-Tenant", "default", &tierARecordingWriter{}, nil)
	limited.SetQuotaEngine(tierAQuotaEngine(t, policy.Quota{
		Ingest: &policy.IngestQuota{Traces: &policy.SignalIngestQuota{MaxBatchBytes: 1}},
	}, []string{"checkout"}))
	rec := post(limited)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("quota limit = %d", rec.Code)
	}
	if rec.Header().Get("X-RateLimit-Limit") == "" || rec.Header().Get("X-Doctor-Quota-Bucket") == "" {
		t.Fatalf("quota headers = %#v", rec.Header())
	}

	unknown := NewService("X-Doctor-Tenant", "default", &tierARecordingWriter{}, nil)
	unknown.SetQuotaEngine(tierAQuotaEngine(t, policy.Quota{}, []string{"other"}))
	if rec := post(unknown); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown partition = %d", rec.Code)
	}
}

func TestTierAHTTPIngestBufferedPath(t *testing.T) {
	traceBuffer := NewTraceBuffer(&tierARecordingWriter{}, tierANewTraceLog(t), TraceBufferConfig{})
	logBuffer := NewLogBuffer(&tierARecordingWriter{}, tierANewLogLog(t), LogBufferConfig{})
	metricBuffer := NewMetricBuffer(&tierARecordingWriter{}, tierANewMetricLog(t), MetricBufferConfig{})
	svc := NewServiceWithBuffers("X-Doctor-Tenant", "default", &tierARecordingWriter{}, nil, traceBuffer, logBuffer, metricBuffer, nil)
	traceBody := `{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"4bf92f3577b34da6a3ce929d0e0e4736","spanId":"00f067aa0ba902b7","name":"span"}]}]}]}`
	logBody := `{"resourceLogs":[{"scopeLogs":[{"logRecords":[{"body":{"stringValue":"hello"}}]}]}]}`
	metricBody := `{"resourceMetrics":[{"scopeMetrics":[{"metrics":[{"name":"m","gauge":{"dataPoints":[{"asDouble":1}]}}]}]}]}`
	for path, body := range map[string]string{"/v1/traces": traceBody, "/v1/logs": logBody, "/v1/metrics": metricBody} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		svc.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("%s = %d %s", path, rec.Code, rec.Body.String())
		}
	}
	if traceBuffer.Stats().PendingBatches != 1 || logBuffer.Stats().PendingBatches != 1 || metricBuffer.Stats().PendingBatches != 1 {
		t.Fatal("buffered ingest did not stage records")
	}
}

func TestTierAHTTPIngestPipelinePath(t *testing.T) {
	writer := &tierARecordingWriter{}
	pipeline := NewPipeline(writer, PipelineConfig{QueueSize: 2, Workers: 1})
	pipeline.Start(context.Background())
	defer pipeline.Stop(2 * time.Second)
	svc := NewServiceWithPipeline("X-Doctor-Tenant", "default", writer, pipeline, nil)
	body := `{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"4bf92f3577b34da6a3ce929d0e0e4736","spanId":"00f067aa0ba902b7","name":"span"}]}]}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/traces", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("pipeline ingest = %d", rec.Code)
	}
	if len(writer.traces) != 1 {
		t.Fatalf("pipeline wrote %d traces", len(writer.traces))
	}
}

func TestTierAGuardianEventsHandler(t *testing.T) {
	writer := &tierARecordingWriter{}
	svc := NewService("X-Doctor-Tenant", "default", writer, nil)
	handler := svc.Handler()

	req := httptest.NewRequest(http.MethodGet, "/v1/guardian/events", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET guardian events = %d", rec.Code)
	}

	for _, body := range []string{`{`, `[]`} {
		req = httptest.NewRequest(http.MethodPost, "/v1/guardian/events", strings.NewReader(body))
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("bad guardian events %q = %d", body, rec.Code)
		}
	}

	denied := NewService("X-Doctor-Tenant", "default", writer, nil)
	denied.SetAllowedTenants([]string{"edge"})
	req = httptest.NewRequest(http.MethodPost, "/v1/guardian/events", strings.NewReader(`[{"partition":"doctor"}]`))
	req.Header.Set("X-Doctor-Tenant", "other")
	rec = httptest.NewRecorder()
	denied.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("denied guardian events = %d", rec.Code)
	}

	unsupported := NewService("X-Doctor-Tenant", "default", &MonoFSWriter{}, nil)
	req = httptest.NewRequest(http.MethodPost, "/v1/guardian/events", strings.NewReader(`[{"partition":"doctor"}]`))
	rec = httptest.NewRecorder()
	unsupported.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("unsupported guardian events = %d", rec.Code)
	}

	erroring := NewService("X-Doctor-Tenant", "default", &tierAErrWriter{err: errors.New("boom")}, nil)
	req = httptest.NewRequest(http.MethodPost, "/v1/guardian/events", strings.NewReader(`[{"partition":"doctor"}]`))
	rec = httptest.NewRecorder()
	erroring.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("erroring guardian events = %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/guardian/events", strings.NewReader(`[{"partition":"doctor","intent":"i"},{"partition":"doctor","tenant":"edge"}]`))
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("guardian events = %d %s", rec.Code, rec.Body.String())
	}
	if len(writer.events) != 2 {
		t.Fatalf("events = %d", len(writer.events))
	}
	if writer.events[0].Tenant != "default" || writer.events[0].Timestamp.IsZero() {
		t.Fatalf("defaults not applied: %+v", writer.events[0])
	}
	if writer.events[1].Tenant != "edge" {
		t.Fatalf("explicit tenant overwritten: %+v", writer.events[1])
	}
}

func TestTierAOTLPIDNormalization(t *testing.T) {
	raw := []byte(`{"traceId":"4bf92f3577b34da6a3ce929d0e0e4736","other":"value"}`)
	normalized := normalizeOTLPJSONIDs(raw)
	if strings.Contains(string(normalized), "4bf92f3577b34da6a3ce929d0e0e4736") {
		t.Fatalf("trace id not rewritten: %s", normalized)
	}
	if got := normalizeOTLPJSONIDs([]byte("not json")); string(got) != "not json" {
		t.Fatalf("invalid json = %s", got)
	}
	unchanged := []byte(`{"name":"span"}`)
	if got := normalizeOTLPJSONIDs(unchanged); string(got) != string(unchanged) {
		t.Fatalf("unchanged = %s", got)
	}
	if rewriteOTLPIDs(map[string]any{"trace_id": 5}) {
		t.Fatal("non-string id should not count as changed")
	}
	if rewriteOTLPIDs(map[string]any{"span_id": "not-hex!"}) {
		t.Fatal("invalid hex should not count as changed")
	}
	if !rewriteOTLPIDs([]any{map[string]any{"traceId": "4bf92f3577b34da6a3ce929d0e0e4736"}}) {
		t.Fatal("nested list id should be rewritten")
	}
}

func TestTierAErrorMapping(t *testing.T) {
	cases := []struct {
		err  error
		code codes.Code
	}{
		{ErrBufferFull, codes.ResourceExhausted},
		{quota.ErrQuotaExceeded, codes.ResourceExhausted},
		{quota.ErrUnknownPartition, codes.InvalidArgument},
		{ErrTenantDenied, codes.PermissionDenied},
		{errors.New("other"), codes.Unknown},
	}
	for _, tc := range cases {
		if got := status.Code(grpcIngestError(tc.err)); got != tc.code {
			t.Fatalf("grpcIngestError(%v) = %s, want %s", tc.err, got, tc.code)
		}
	}
	httpCases := []struct {
		err  error
		code int
	}{
		{ErrBufferFull, http.StatusTooManyRequests},
		{quota.ErrQuotaExceeded, http.StatusTooManyRequests},
		{quota.ErrUnknownPartition, http.StatusBadRequest},
		{ErrTenantDenied, http.StatusForbidden},
		{errors.New("other"), http.StatusInternalServerError},
	}
	for _, tc := range httpCases {
		if got := httpIngestStatus(tc.err); got != tc.code {
			t.Fatalf("httpIngestStatus(%v) = %d, want %d", tc.err, got, tc.code)
		}
	}

	rec := httptest.NewRecorder()
	writeIngestError(rec, &quota.LimitError{Key: "partition:x", Resource: "traces.bytes", Limit: 10, RetryAfter: 0})
	if rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("Retry-After = %q", rec.Header().Get("Retry-After"))
	}
	rec = httptest.NewRecorder()
	writeIngestError(rec, ErrBufferFull)
	if rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("buffer full Retry-After = %q", rec.Header().Get("Retry-After"))
	}
}

func TestTierAPartitionCounts(t *testing.T) {
	if got := partitionKey("  "); got != quota.UnknownPartition {
		t.Fatalf("partitionKey = %q", got)
	}
	if got := partitionKey(" doctor "); got != "doctor" {
		t.Fatalf("partitionKey = %q", got)
	}
	traces := tracePartitionCounts([]segment.TraceRecord{{Partition: "doctor"}, {Partition: ""}})
	if traces["doctor"] != 1 || traces[quota.UnknownPartition] != 1 {
		t.Fatalf("trace counts = %#v", traces)
	}
	logs := logPartitionCounts([]segment.LogRecord{{Partition: "doctor"}})
	if logs["doctor"] != 1 {
		t.Fatalf("log counts = %#v", logs)
	}
	metrics := metricPartitionCounts([]segment.MetricPointRecord{{Partition: "doctor"}})
	if metrics["doctor"] != 1 {
		t.Fatalf("metric counts = %#v", metrics)
	}
	var nilService *Service
	if err := nilService.checkIngestQuota(context.Background(), "default", "traces", traces, nil); err != nil {
		t.Fatalf("nil service quota = %v", err)
	}
}

func TestTierAGRPCExport(t *testing.T) {
	writer := &tierARecordingWriter{}
	svc := NewService("X-Doctor-Tenant", "default", writer, nil)
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-doctor-tenant", "default"))
	if _, err := (&traceServer{svc: svc}).Export(ctx, &coltracepb.ExportTraceServiceRequest{}); err != nil {
		t.Fatalf("trace Export: %v", err)
	}
	if _, err := (&logsServer{svc: svc}).Export(ctx, &collogspb.ExportLogsServiceRequest{}); err != nil {
		t.Fatalf("logs Export: %v", err)
	}
	if _, err := (&metricsServer{svc: svc}).Export(ctx, &colmetricspb.ExportMetricsServiceRequest{}); err != nil {
		t.Fatalf("metrics Export: %v", err)
	}

	denied := NewService("X-Doctor-Tenant", "default", writer, nil)
	denied.SetAllowedTenants([]string{"edge"})
	if _, err := (&traceServer{svc: denied}).Export(ctx, &coltracepb.ExportTraceServiceRequest{}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("denied Export = %v", err)
	}
	full := NewService("X-Doctor-Tenant", "default", &tierAErrWriter{err: ErrBufferFull}, nil)
	if _, err := (&traceServer{svc: full}).Export(ctx, &coltracepb.ExportTraceServiceRequest{}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("buffer full Export = %v", err)
	}
}

func TestTierABufferMetrics(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	t.Cleanup(func() {
		_ = provider.Shutdown(context.Background())
		otel.SetMeterProvider(previous)
	})

	if handle, err := RegisterBufferMetrics(nil, nil, nil); err != nil || handle != nil {
		t.Fatalf("RegisterBufferMetrics(empty) = %#v, %v", handle, err)
	}
	traceBuffer := NewTraceBuffer(&tierARecordingWriter{}, nil, TraceBufferConfig{})
	logBuffer := NewLogBuffer(&tierARecordingWriter{}, nil, LogBufferConfig{})
	metricBuffer := NewMetricBuffer(&tierARecordingWriter{}, nil, MetricBufferConfig{})
	handle, err := RegisterBufferMetrics(traceBuffer, logBuffer, metricBuffer)
	if err != nil || handle == nil {
		t.Fatalf("RegisterBufferMetrics = %#v, %v", handle, err)
	}
	var collected metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &collected); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if err := handle.Unregister(); err != nil {
		t.Fatalf("Unregister = %v", err)
	}
	var nilHandle *BufferMetricsHandle
	if err := nilHandle.Unregister(); err != nil {
		t.Fatalf("nil Unregister = %v", err)
	}
}

func TestTierARecordAcceptedIngest(t *testing.T) {
	recordAcceptedIngest(context.Background(), "", 1)
	recordAcceptedIngest(context.Background(), "traces", -1)
	recordAcceptedIngest(context.Background(), "logs", 2)
}
