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
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestTierABufferSignalFlush(t *testing.T) {
	traceBuffer := NewTraceBuffer(&tierARecordingWriter{}, tierANewTraceLog(t), TraceBufferConfig{MaxBytes: 1})
	if err := traceBuffer.Append(context.Background(), []segment.TraceRecord{testTraceRecord("signal")}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-traceBuffer.triggerCh:
	default:
		t.Fatal("trace Append should signal a flush over MaxBytes")
	}

	logBuffer := NewLogBuffer(&tierARecordingWriter{}, tierANewLogLog(t), LogBufferConfig{MaxBytes: 1})
	if err := logBuffer.Append(context.Background(), []segment.LogRecord{testLogRecord("signal")}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-logBuffer.triggerCh:
	default:
		t.Fatal("log Append should signal a flush over MaxBytes")
	}

	metricBuffer := NewMetricBuffer(&tierARecordingWriter{}, tierANewMetricLog(t), MetricBufferConfig{MaxBytes: 1})
	if err := metricBuffer.Append(context.Background(), []segment.MetricPointRecord{testMetricRecord("signal", 1)}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-metricBuffer.triggerCh:
	default:
		t.Fatal("metric Append should signal a flush over MaxBytes")
	}
}

func TestTierAAuthNilReceiver(t *testing.T) {
	var verifier *ScopedTokenVerifier
	if verifier.Scoped() {
		t.Fatal("nil verifier should not be scoped")
	}
	if verifier.TokenCount() != 0 {
		t.Fatal("nil verifier should have zero tokens")
	}
}

func TestTierAIngestLogsMetricsPaths(t *testing.T) {
	ctx := context.Background()

	failing := NewService("X-Doctor-Tenant", "default", &tierAErrWriter{err: errors.New("boom")}, nil)
	if err := failing.ingestLogs(ctx, "default", &collogspb.ExportLogsServiceRequest{}); err == nil {
		t.Fatal("ingestLogs should surface writer errors")
	}
	if err := failing.ingestMetrics(ctx, "default", &colmetricspb.ExportMetricsServiceRequest{}); err == nil {
		t.Fatal("ingestMetrics should surface writer errors")
	}

	denied := NewService("X-Doctor-Tenant", "default", &tierARecordingWriter{}, nil)
	denied.SetAllowedTenants([]string{"edge"})
	if err := denied.ingestLogs(ctx, "other", &collogspb.ExportLogsServiceRequest{}); !errors.Is(err, ErrTenantDenied) {
		t.Fatalf("ingestLogs denied = %v", err)
	}
	if err := denied.ingestMetrics(ctx, "other", &colmetricspb.ExportMetricsServiceRequest{}); !errors.Is(err, ErrTenantDenied) {
		t.Fatalf("ingestMetrics denied = %v", err)
	}

	writer := &tierARecordingWriter{}
	pipeline := NewPipeline(writer, PipelineConfig{QueueSize: 2, Workers: 1})
	pipeline.Start(ctx)
	viaPipeline := NewServiceWithPipeline("X-Doctor-Tenant", "default", writer, pipeline, nil)
	if err := viaPipeline.ingestLogs(ctx, "default", &collogspb.ExportLogsServiceRequest{}); err != nil {
		t.Fatalf("pipeline ingestLogs = %v", err)
	}
	if err := viaPipeline.ingestMetrics(ctx, "default", &colmetricspb.ExportMetricsServiceRequest{}); err != nil {
		t.Fatalf("pipeline ingestMetrics = %v", err)
	}
	pipeline.Stop(2 * time.Second)

	logBuffer := NewLogBuffer(&tierARecordingWriter{}, tierANewLogLog(t), LogBufferConfig{})
	metricBuffer := NewMetricBuffer(&tierARecordingWriter{}, tierANewMetricLog(t), MetricBufferConfig{})
	viaBuffers := NewServiceWithBuffers("X-Doctor-Tenant", "default", &tierARecordingWriter{}, nil, nil, logBuffer, metricBuffer, nil)
	if err := viaBuffers.ingestLogs(ctx, "default", &collogspb.ExportLogsServiceRequest{}); err != nil {
		t.Fatalf("buffered ingestLogs = %v", err)
	}
	if err := viaBuffers.ingestMetrics(ctx, "default", &colmetricspb.ExportMetricsServiceRequest{}); err != nil {
		t.Fatalf("buffered ingestMetrics = %v", err)
	}

	fullLogs := NewLogBuffer(&tierARecordingWriter{}, tierANewLogLog(t), LogBufferConfig{MaxPendingBytes: 1})
	fullService := NewServiceWithBuffers("X-Doctor-Tenant", "default", &tierARecordingWriter{}, nil, nil, fullLogs, nil, nil)
	logRequest := &collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{
		ScopeLogs: []*logspb.ScopeLogs{{LogRecords: []*logspb.LogRecord{{}}}},
	}}}
	if err := fullService.ingestLogs(ctx, "default", logRequest); err != nil {
		t.Fatal(err)
	}
	if err := fullService.ingestLogs(ctx, "default", logRequest); !errors.Is(err, ErrBufferFull) {
		t.Fatalf("full log buffer = %v", err)
	}
}

func TestTierAHTTPLogsMetricsErrors(t *testing.T) {
	svc := NewService("X-Doctor-Tenant", "default", &tierAErrWriter{err: errors.New("boom")}, nil)
	cases := map[string]string{
		"/v1/logs":    `{"resourceLogs":[{"scopeLogs":[{"logRecords":[{"body":{"stringValue":"x"}}]}]}]}`,
		"/v1/metrics": `{"resourceMetrics":[{"scopeMetrics":[{"metrics":[{"name":"m","gauge":{"dataPoints":[{"asDouble":1}]}}]}]}]}`,
	}
	for path, body := range cases {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		svc.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("%s writer error = %d", path, rec.Code)
		}
	}

	full := NewService("X-Doctor-Tenant", "default", &tierAErrWriter{err: ErrBufferFull}, nil)
	for path, body := range cases {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		full.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("%s buffer full = %d", path, rec.Code)
		}
	}
}

func TestTierAGRPCExportLogsMetricsErrors(t *testing.T) {
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-doctor-tenant", "default"))
	denied := NewService("X-Doctor-Tenant", "default", &tierARecordingWriter{}, nil)
	denied.SetAllowedTenants([]string{"edge"})
	if _, err := (&logsServer{svc: denied}).Export(ctx, &collogspb.ExportLogsServiceRequest{}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("denied logs Export = %v", err)
	}
	if _, err := (&metricsServer{svc: denied}).Export(ctx, &colmetricspb.ExportMetricsServiceRequest{}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("denied metrics Export = %v", err)
	}

	full := NewService("X-Doctor-Tenant", "default", &tierAErrWriter{err: ErrBufferFull}, nil)
	if _, err := (&logsServer{svc: full}).Export(ctx, &collogspb.ExportLogsServiceRequest{}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("buffer full logs Export = %v", err)
	}
	if _, err := (&metricsServer{svc: full}).Export(ctx, &colmetricspb.ExportMetricsServiceRequest{}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("buffer full metrics Export = %v", err)
	}

	quotaLimited := NewService("X-Doctor-Tenant", "default", &tierARecordingWriter{}, nil)
	quotaLimited.SetQuotaEngine(tierAQuotaEngine(t, policy.Quota{
		Ingest: &policy.IngestQuota{Logs: &policy.SignalIngestQuota{MaxBatchBytes: 1}},
	}, nil))
	if err := quotaLimited.ingestLogs(ctx, "default", &collogspb.ExportLogsServiceRequest{
		ResourceLogs: []*logspb.ResourceLogs{{ScopeLogs: []*logspb.ScopeLogs{{LogRecords: []*logspb.LogRecord{{}}}}}},
	}); !errors.Is(err, quota.ErrQuotaExceeded) {
		t.Fatalf("quota limited logs = %v", err)
	}
}

func TestTierALoadClientCAsErrors(t *testing.T) {
	if _, err := loadClientCAs(""); err == nil {
		t.Fatal("empty CA path should fail")
	}
	if _, err := loadClientCAs(t.TempDir() + "/missing.pem"); err == nil {
		t.Fatal("missing CA file should fail")
	}
}
