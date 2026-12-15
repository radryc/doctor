package ingest

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/radryc/doctor/internal/auditlog"
	"github.com/radryc/doctor/internal/buildinfo"
	"github.com/radryc/doctor/internal/otlp"
	"github.com/radryc/doctor/internal/privacy"
	"github.com/radryc/doctor/internal/quota"
	"github.com/radryc/doctor/internal/segment"
	"github.com/radryc/monofs/pkg/authz"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// Flusher is the backend used by Service, buffers, and pipelines to persist telemetry records.
type Flusher interface {
	WriteTraces(ctx context.Context, records []segment.TraceRecord) error
	WriteLogs(ctx context.Context, records []segment.LogRecord) error
	WriteMetrics(ctx context.Context, records []segment.MetricPointRecord) error
	WriteGuardianEvents(ctx context.Context, events []segment.GuardianEvent) error
}

type Service struct {
	tenantHeader   string
	defaultTenant  string
	allowedTenants map[string]struct{}
	writer         Flusher
	pipeline       *Pipeline
	traceBuffer    *TraceBuffer
	logBuffer      *LogBuffer
	metricBuffer   *MetricBuffer
	privacy        *privacy.Engine
	quota          *quota.Engine
	// allowUnscopedMetrics keeps the historical behavior of accepting metric
	// records without a canonical guardian_partition. Defaults to true; set
	// DOCTOR_ALLOW_UNSCOPED_METRICS=false to reject them.
	allowUnscopedMetrics bool
}

func NewService(tenantHeader, defaultTenant string, writer Flusher, privacyEngine *privacy.Engine) *Service {
	return NewServiceWithBuffers(tenantHeader, defaultTenant, writer, nil, nil, nil, nil, privacyEngine)
}

func NewServiceWithTraceBuffer(tenantHeader, defaultTenant string, writer Flusher, traceBuffer *TraceBuffer, privacyEngine *privacy.Engine) *Service {
	return NewServiceWithBuffers(tenantHeader, defaultTenant, writer, nil, traceBuffer, nil, nil, privacyEngine)
}

func NewServiceWithPipeline(tenantHeader, defaultTenant string, writer Flusher, pipeline *Pipeline, privacyEngine *privacy.Engine) *Service {
	return NewServiceWithBuffers(tenantHeader, defaultTenant, writer, pipeline, nil, nil, nil, privacyEngine)
}

func NewServiceWithBuffers(tenantHeader, defaultTenant string, writer Flusher, pipeline *Pipeline, traceBuffer *TraceBuffer, logBuffer *LogBuffer, metricBuffer *MetricBuffer, privacyEngine *privacy.Engine) *Service {
	primeAcceptedIngestMetrics()
	return &Service{
		tenantHeader:         tenantHeader,
		defaultTenant:        defaultTenant,
		writer:               writer,
		pipeline:             pipeline,
		traceBuffer:          traceBuffer,
		logBuffer:            logBuffer,
		metricBuffer:         metricBuffer,
		privacy:              privacyEngine,
		allowUnscopedMetrics: true,
	}
}

// SetAllowedTenants restricts accepted tenants. An empty list keeps the
// historical behavior of accepting any tenant, but the ingest binary always
// configures a non-empty list when DOCTOR_INGEST_ALLOWED_TENANTS is set.
func (s *Service) SetAllowedTenants(tenants []string) {
	if s == nil {
		return
	}
	if len(tenants) == 0 {
		s.allowedTenants = nil
		return
	}
	s.allowedTenants = make(map[string]struct{}, len(tenants))
	for _, tenant := range tenants {
		if trimmed := strings.TrimSpace(tenant); trimmed != "" {
			s.allowedTenants[trimmed] = struct{}{}
		}
	}
}

// SetAllowUnscopedMetrics controls whether metric records without a canonical
// guardian_partition are accepted. It defaults to true (historical behavior);
// set DOCTOR_ALLOW_UNSCOPED_METRICS=false to reject them.
func (s *Service) SetAllowUnscopedMetrics(allow bool) {
	if s == nil {
		return
	}
	s.allowUnscopedMetrics = allow
}

func (s *Service) tenantAllowed(tenant string) bool {
	if s == nil || len(s.allowedTenants) == 0 {
		return true
	}
	_, ok := s.allowedTenants[strings.TrimSpace(tenant)]
	return ok
}

// tenantAllowedForContext applies both the deployment-wide tenant allowlist and
// the collector token's tenant groups. Requests without a verified identity
// (direct callers and tests) keep the pre-token-scoping behavior; the HTTP and
// gRPC entrypoints always attach an identity from the auth middleware.
func (s *Service) tenantAllowedForContext(ctx context.Context, tenant string) bool {
	if !s.tenantAllowed(tenant) {
		return false
	}
	identity, ok := authz.IdentityFromContext(ctx)
	if !ok || identity.IsAnonymous() {
		return true
	}
	return IdentityTenantAllowed(identity, tenant)
}

// SetQuotaEngine installs partition quota enforcement. A nil engine disables
// quota checks (the pre-quota behavior).
func (s *Service) SetQuotaEngine(engine *quota.Engine) {
	if s == nil {
		return
	}
	s.quota = engine
}

func (s *Service) RegisterGRPC(server *grpc.Server) {
	coltracepb.RegisterTraceServiceServer(server, &traceServer{svc: s})
	collogspb.RegisterLogsServiceServer(server, &logsServer{svc: s})
	colmetricspb.RegisterMetricsServiceServer(server, &metricsServer{svc: s})
}

func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/api/v1/status/buildinfo", s.handleBuildInfo)
	mux.Handle("/metrics", promhttp.Handler())
	mux.HandleFunc("/v1/traces", s.handleHTTPTraces)
	mux.HandleFunc("/v1/logs", s.handleHTTPLogs)
	mux.HandleFunc("/v1/metrics", s.handleHTTPMetrics)
	mux.HandleFunc("/v1/guardian/events", s.handleGuardianEvents)
	mux.HandleFunc("/v1/quota/usage", s.handleQuotaUsage)
	mux.HandleFunc("/v1/ingest/metrics/rejected", s.handleRejectedMetrics)
	return auditlog.MutationMiddleware("doctor-ingest", "/v1/guardian/events")(mux)
}

func (s *Service) handleRejectedMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	limit := 50
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"rejected": RecentRejectedMetrics(strings.TrimSpace(r.URL.Query().Get("tenant")), limit),
	})
}

func (s *Service) handleQuotaUsage(w http.ResponseWriter, _ *http.Request) {
	payload := map[string]any{"enabled": s.quota != nil}
	if s.quota != nil {
		payload["usage"] = s.quota.Snapshot("")
		payload["policy_ready"] = s.quota.Provider().Ready()
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Service) ingestTraces(ctx context.Context, tenant string, req *coltracepb.ExportTraceServiceRequest) error {
	if !s.tenantAllowedForContext(ctx, tenant) {
		return ErrTenantDenied
	}
	records := otlp.FlattenTraces(req, tenant, s.privacy)
	if err := s.checkIngestQuota(ctx, tenant, "traces", tracePartitionCounts(records), nil); err != nil {
		return err
	}
	if s.pipeline != nil {
		if err := s.pipeline.SubmitTraces(ctx, records); err != nil {
			return err
		}
		recordAcceptedIngest(ctx, "traces", len(records))
		return nil
	}
	if s.traceBuffer != nil {
		if err := s.traceBuffer.Append(ctx, records); err != nil {
			return err
		}
		recordAcceptedIngest(ctx, "traces", len(records))
		return nil
	}
	if err := s.writer.WriteTraces(ctx, records); err != nil {
		return err
	}
	recordAcceptedIngest(ctx, "traces", len(records))
	return nil
}

func (s *Service) ingestLogs(ctx context.Context, tenant string, req *collogspb.ExportLogsServiceRequest) error {
	if !s.tenantAllowedForContext(ctx, tenant) {
		return ErrTenantDenied
	}
	records := otlp.FlattenLogs(req, tenant, s.privacy)
	if err := s.checkIngestQuota(ctx, tenant, "logs", logPartitionCounts(records), nil); err != nil {
		return err
	}
	if s.pipeline != nil {
		if err := s.pipeline.SubmitLogs(ctx, records); err != nil {
			return err
		}
		recordAcceptedIngest(ctx, "logs", len(records))
		return nil
	}
	if s.logBuffer != nil {
		if err := s.logBuffer.Append(ctx, records); err != nil {
			return err
		}
		recordAcceptedIngest(ctx, "logs", len(records))
		return nil
	}
	if err := s.writer.WriteLogs(ctx, records); err != nil {
		return err
	}
	recordAcceptedIngest(ctx, "logs", len(records))
	return nil
}

func (s *Service) ingestMetrics(ctx context.Context, tenant string, req *colmetricspb.ExportMetricsServiceRequest) error {
	if !s.tenantAllowedForContext(ctx, tenant) {
		return ErrTenantDenied
	}
	records := otlp.FlattenMetrics(req, tenant, s.privacy)
	if !s.allowUnscopedMetrics {
		kept, rejected := filterUnscopedMetrics(records)
		if len(rejected) > 0 {
			recordUnscopedMetricsRejected(ctx, len(rejected))
			recordRejectedMetrics(unscopedMetricRejections(rejected, "rejected", "missing guardian_partition"))
		}
		records = kept
	} else if len(records) > 0 {
		// Permissive mode still surfaces unscoped producers so the operator
		// can fix the label before enforcement is turned on.
		recordRejectedMetrics(unscopedMetricRejections(records, "accepted", "missing guardian_partition (accepted)"))
	}
	if err := s.checkIngestQuota(ctx, tenant, "metrics", metricPartitionCounts(records), records); err != nil {
		return err
	}
	if s.pipeline != nil {
		if err := s.pipeline.SubmitMetrics(ctx, records); err != nil {
			return err
		}
		recordAcceptedIngest(ctx, "metrics", len(records))
		return nil
	}
	if s.metricBuffer != nil {
		if err := s.metricBuffer.Append(ctx, records); err != nil {
			return err
		}
		recordAcceptedIngest(ctx, "metrics", len(records))
		return nil
	}
	if err := s.writer.WriteMetrics(ctx, records); err != nil {
		return err
	}
	recordAcceptedIngest(ctx, "metrics", len(records))
	return nil
}

func (s *Service) tenantFromHeader(r *http.Request) string {
	tenant := ""
	if r != nil {
		tenant = strings.TrimSpace(r.Header.Get(s.tenantHeader))
	}
	return s.fallbackTenant(tenant)
}

func (s *Service) tenantFromContext(ctx context.Context) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return s.fallbackTenant("")
	}
	values := md.Get(strings.ToLower(s.tenantHeader))
	if len(values) == 0 {
		values = md.Get(s.tenantHeader)
	}
	if len(values) == 0 {
		return s.fallbackTenant("")
	}
	return s.fallbackTenant(values[0])
}

func (s *Service) fallbackTenant(tenant string) string {
	tenant = strings.TrimSpace(tenant)
	if tenant == "" {
		tenant = s.defaultTenant
	}
	if tenant == "" {
		return "default"
	}
	return tenant
}

func (s *Service) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Service) handleBuildInfo(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "success",
		"data":   buildinfo.Current().StatusFields(),
	})
}

func (s *Service) handleHTTPTraces(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 10<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req coltracepb.ExportTraceServiceRequest
	jsonBody, err := unmarshalOTLP(r, raw, &req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.ingestTraces(quota.WithRequestBytes(r.Context(), int64(len(raw))), s.tenantFromHeader(r), &req); err != nil {
		writeIngestError(w, err)
		return
	}
	writeOTLPResponse(w, http.StatusAccepted, jsonBody, &coltracepb.ExportTraceServiceResponse{})
}

func (s *Service) handleHTTPLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 10<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req collogspb.ExportLogsServiceRequest
	jsonBody, err := unmarshalOTLP(r, raw, &req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.ingestLogs(quota.WithRequestBytes(r.Context(), int64(len(raw))), s.tenantFromHeader(r), &req); err != nil {
		writeIngestError(w, err)
		return
	}
	writeOTLPResponse(w, http.StatusAccepted, jsonBody, &collogspb.ExportLogsServiceResponse{})
}

func (s *Service) handleHTTPMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 10<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req colmetricspb.ExportMetricsServiceRequest
	jsonBody, err := unmarshalOTLP(r, raw, &req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.ingestMetrics(quota.WithRequestBytes(r.Context(), int64(len(raw))), s.tenantFromHeader(r), &req); err != nil {
		writeIngestError(w, err)
		return
	}
	writeOTLPResponse(w, http.StatusAccepted, jsonBody, &colmetricspb.ExportMetricsServiceResponse{})
}

func (s *Service) handleGuardianEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 10<<20)) // 10 MB limit
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var events []segment.GuardianEvent
	if err := json.Unmarshal(raw, &events); err != nil {
		http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	if len(events) == 0 {
		http.Error(w, "empty event list", http.StatusBadRequest)
		return
	}
	tenant := s.tenantFromHeader(r)
	if !s.tenantAllowedForContext(r.Context(), tenant) {
		http.Error(w, ErrTenantDenied.Error(), http.StatusForbidden)
		return
	}
	now := time.Now().UTC()
	for i := range events {
		if events[i].Tenant == "" {
			events[i].Tenant = tenant
		}
		if events[i].Timestamp.IsZero() {
			events[i].Timestamp = now
		}
	}
	if err := s.writer.WriteGuardianEvents(r.Context(), events); err != nil {
		if errors.Is(err, ErrGuardianEventsUnsupported) {
			http.Error(w, err.Error(), http.StatusNotImplemented)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"accepted": len(events),
	})
}

func writeProto(w http.ResponseWriter, statusCode int, msg proto.Message) {
	payload, err := proto.Marshal(msg)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/x-protobuf")
	w.WriteHeader(statusCode)
	_, _ = w.Write(payload)
}

// isJSONOTLP reports whether the request uses the OTLP/HTTP JSON encoding.
// Guardian pushers (including synthetic probes) send application/json, while
// Grafana/Collector typically send application/x-protobuf.
func isJSONOTLP(r *http.Request) bool {
	contentType := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	return strings.Contains(contentType, "json")
}

func unmarshalOTLP(r *http.Request, raw []byte, msg proto.Message) (bool, error) {
	if isJSONOTLP(r) {
		raw = normalizeOTLPJSONIDs(raw)
		return true, protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(raw, msg)
	}
	return false, proto.Unmarshal(raw, msg)
}

// normalizeOTLPJSONIDs rewrites the hex-encoded trace/span IDs used by the
// OTLP/JSON specification into the base64 form expected by protojson. Guardian
// pushers emit hex IDs (for example "traceId": "4bf9…"), while protojson's
// generic bytes mapping only accepts base64.
func normalizeOTLPJSONIDs(raw []byte) []byte {
	var payload any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return raw
	}
	if !rewriteOTLPIDs(payload) {
		return raw
	}
	normalized, err := json.Marshal(payload)
	if err != nil {
		return raw
	}
	return normalized
}

func rewriteOTLPIDs(value any) bool {
	changed := false
	switch node := value.(type) {
	case map[string]any:
		for key, child := range node {
			switch key {
			case "traceId", "trace_id", "spanId", "span_id", "parentSpanId", "parent_span_id":
				encoded, ok := child.(string)
				if !ok || encoded == "" {
					continue
				}
				decoded, err := hex.DecodeString(encoded)
				if err != nil {
					// Already base64 (or another accepted encoding).
					continue
				}
				node[key] = base64.StdEncoding.EncodeToString(decoded)
				changed = true
			default:
				if rewriteOTLPIDs(child) {
					changed = true
				}
			}
		}
	case []any:
		for _, child := range node {
			if rewriteOTLPIDs(child) {
				changed = true
			}
		}
	}
	return changed
}

func writeOTLPResponse(w http.ResponseWriter, statusCode int, jsonBody bool, msg proto.Message) {
	if !jsonBody {
		writeProto(w, statusCode, msg)
		return
	}
	payload, err := protojson.Marshal(msg)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_, _ = w.Write(payload)
}

func writeJSON(w http.ResponseWriter, statusCode int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(value)
}

type traceServer struct {
	coltracepb.UnimplementedTraceServiceServer
	svc *Service
}

func (s *traceServer) Export(ctx context.Context, req *coltracepb.ExportTraceServiceRequest) (*coltracepb.ExportTraceServiceResponse, error) {
	ctx = quota.WithRequestBytes(ctx, int64(proto.Size(req)))
	if err := s.svc.ingestTraces(ctx, s.svc.tenantFromContext(ctx), req); err != nil {
		return nil, grpcIngestError(err)
	}
	return &coltracepb.ExportTraceServiceResponse{}, nil
}

type logsServer struct {
	collogspb.UnimplementedLogsServiceServer
	svc *Service
}

func (s *logsServer) Export(ctx context.Context, req *collogspb.ExportLogsServiceRequest) (*collogspb.ExportLogsServiceResponse, error) {
	ctx = quota.WithRequestBytes(ctx, int64(proto.Size(req)))
	if err := s.svc.ingestLogs(ctx, s.svc.tenantFromContext(ctx), req); err != nil {
		return nil, grpcIngestError(err)
	}
	return &collogspb.ExportLogsServiceResponse{}, nil
}

type metricsServer struct {
	colmetricspb.UnimplementedMetricsServiceServer
	svc *Service
}

func (s *metricsServer) Export(ctx context.Context, req *colmetricspb.ExportMetricsServiceRequest) (*colmetricspb.ExportMetricsServiceResponse, error) {
	ctx = quota.WithRequestBytes(ctx, int64(proto.Size(req)))
	if err := s.svc.ingestMetrics(ctx, s.svc.tenantFromContext(ctx), req); err != nil {
		return nil, grpcIngestError(err)
	}
	return &colmetricspb.ExportMetricsServiceResponse{}, nil
}

// checkIngestQuota enforces the partition envelope for a flattened batch.
func (s *Service) checkIngestQuota(ctx context.Context, tenant, signal string, records map[string]int64, metrics []segment.MetricPointRecord) error {
	if s == nil || s.quota == nil {
		return nil
	}
	return s.quota.CheckIngest(ctx, quota.IngestBatch{
		Tenant:  tenant,
		Signal:  signal,
		Bytes:   quota.RequestBytes(ctx),
		Records: records,
		Metrics: metrics,
	})
}

func partitionKey(value string) string {
	if strings.TrimSpace(value) == "" {
		return quota.UnknownPartition
	}
	return strings.TrimSpace(value)
}

func tracePartitionCounts(records []segment.TraceRecord) map[string]int64 {
	out := make(map[string]int64, len(records))
	for _, rec := range records {
		out[partitionKey(rec.Partition)]++
	}
	return out
}

func logPartitionCounts(records []segment.LogRecord) map[string]int64 {
	out := make(map[string]int64, len(records))
	for _, rec := range records {
		out[partitionKey(rec.Partition)]++
	}
	return out
}

func metricPartitionCounts(records []segment.MetricPointRecord) map[string]int64 {
	out := make(map[string]int64, len(records))
	for _, rec := range records {
		out[partitionKey(rec.Partition)]++
	}
	return out
}

func writeIngestError(w http.ResponseWriter, err error) {
	var limitErr *quota.LimitError
	if errors.As(err, &limitErr) {
		retry := int(limitErr.RetryAfter.Seconds())
		if retry < 1 {
			retry = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		w.Header().Set("X-RateLimit-Limit", strconv.FormatFloat(limitErr.Limit, 'f', -1, 64))
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-Doctor-Quota-Bucket", limitErr.Key)
	}
	status := httpIngestStatus(err)
	if status == http.StatusTooManyRequests && w.Header().Get("Retry-After") == "" {
		w.Header().Set("Retry-After", "1")
	}
	http.Error(w, err.Error(), status)
}

// grpcIngestError maps ingest errors to appropriate gRPC status codes so OTLP
// clients apply the correct retry/backoff policy.
func grpcIngestError(err error) error {
	if errors.Is(err, ErrBufferFull) || errors.Is(err, quota.ErrQuotaExceeded) {
		return status.Error(codes.ResourceExhausted, err.Error())
	}
	if errors.Is(err, quota.ErrUnknownPartition) {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	if errors.Is(err, ErrTenantDenied) {
		return status.Error(codes.PermissionDenied, err.Error())
	}
	return err
}

// httpIngestStatus maps ingest errors to the appropriate HTTP status code.
func httpIngestStatus(err error) int {
	if errors.Is(err, ErrBufferFull) || errors.Is(err, quota.ErrQuotaExceeded) {
		return http.StatusTooManyRequests
	}
	if errors.Is(err, quota.ErrUnknownPartition) {
		return http.StatusBadRequest
	}
	if errors.Is(err, ErrTenantDenied) {
		return http.StatusForbidden
	}
	return http.StatusInternalServerError
}
