package monofs

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/radryc/doctor/internal/segment"
	pb "github.com/radryc/monofs/api/proto"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
)

// LogEngineClient wraps the MonoFSRouter gRPC client specifically for
// Doctor telemetry ingest and query operations (logs, metrics, traces).
// It talks directly to the monofs router which forwards to the best healthy node.
type LogEngineClient struct {
	conn   *grpc.ClientConn
	router pb.MonoFSRouterClient
}

// bearerToken attaches the MonoFS service token to gRPC calls. The MonoFS
// router authenticates gRPC callers from the authorization metadata; without
// it the SQL console sees an anonymous identity and denies every partition.
type bearerToken struct {
	token      string
	requireTLS bool
}

func (b bearerToken) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + b.token}, nil
}

func (b bearerToken) RequireTransportSecurity() bool { return b.requireTLS }

// DuckDBSQLResult is the row result returned by one MonoFS node.
type DuckDBSQLResult struct {
	Dataset    string   `json:"dataset"`
	Columns    []string `json:"columns"`
	Rows       [][]any  `json:"rows"`
	RowCount   int      `json:"row_count"`
	Truncated  bool     `json:"truncated"`
	DurationMs int64    `json:"duration_ms"`
}

// DuckDBSQLNodeResult is the per-node envelope returned by the router.
type DuckDBSQLNodeResult struct {
	NodeID  string           `json:"node_id"`
	Address string           `json:"address"`
	Result  *DuckDBSQLResult `json:"result,omitempty"`
	Error   string           `json:"error,omitempty"`
}

// DuckDBSQLResponse contains results from every healthy MonoFS node.
type DuckDBSQLResponse struct {
	Nodes []DuckDBSQLNodeResult `json:"nodes"`
}

// NewLogEngineClient dials the monofs router and returns a client.
func NewLogEngineClient(ctx context.Context, routerAddr string) (*LogEngineClient, error) {
	return NewLogEngineClientWithToken(ctx, routerAddr, "")
}

// NewLogEngineClientWithToken dials the monofs router with a service bearer
// token so the router can apply the caller's partition scope.
func NewLogEngineClientWithToken(ctx context.Context, routerAddr, token string) (*LogEngineClient, error) {
	return newLogEngineClientWithOptions(ctx, routerAddr, token)
}

// newLogEngineClientWithOptions is the internal dial path. Tests inject a
// bufconn dialer through extraOpts to assert the bearer is attached without a
// live router.
func newLogEngineClientWithOptions(ctx context.Context, routerAddr, token string, extraOpts ...grpc.DialOption) (*LogEngineClient, error) {
	if routerAddr == "" {
		return nil, fmt.Errorf("monofs router address is required")
	}
	creds, err := TLSConfigFromEnv().Credentials()
	if err != nil {
		return nil, fmt.Errorf("configure monofs logengine TLS: %w", err)
	}
	if err := ensureBearerTransport(token, creds); err != nil {
		return nil, err
	}
	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(creds),
		grpc.WithStatsHandler(otelgrpc.NewClientHandler()),
		grpc.WithDefaultCallOptions(
			grpc.MaxCallRecvMsgSize(256*1024*1024),
			grpc.MaxCallSendMsgSize(256*1024*1024),
		),
	}
	opts = append(opts, extraOpts...)
	if strings.TrimSpace(token) != "" {
		opts = append(opts, grpc.WithPerRPCCredentials(bearerToken{
			token:      strings.TrimSpace(token),
			requireTLS: creds.Info().SecurityProtocol == "tls",
		}))
	}
	conn, err := grpc.NewClient(routerAddr, opts...)
	if err != nil {
		return nil, fmt.Errorf("connect to monofs router: %w", err)
	}
	return &LogEngineClient{
		conn:   conn,
		router: pb.NewMonoFSRouterClient(conn),
	}, nil
}

// Close tears down the gRPC connection.
func (c *LogEngineClient) Close() error {
	return c.conn.Close()
}

// TelemetryEngine returns the storage engine selected by the MonoFS router
// (logengine or clickhouse). The router publishes it in the GetClusterInfo node
// metadata so Doctor can describe the local backend accurately.
func (c *LogEngineClient) TelemetryEngine(ctx context.Context) (string, error) {
	resp, err := c.router.GetClusterInfo(ctx, &pb.ClusterInfoRequest{})
	if err != nil {
		return "", err
	}
	for _, node := range resp.GetNodes() {
		if engine := strings.TrimSpace(node.GetMetadata()["span_engine"]); engine != "" {
			return engine, nil
		}
	}
	return "", nil
}

// commonRecordTenant returns the single tenant represented by a chunk. A
// mixed-tenant batch is sent as tenantless so MonoFS can skip it safely.
func commonRecordTenant(values []string) string {
	tenant := ""
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if tenant == "" {
			tenant = value
			continue
		}
		if value != tenant {
			return ""
		}
	}
	return tenant
}

func logRecordTenants(records []segment.LogRecord) []string {
	out := make([]string, len(records))
	for i, record := range records {
		out[i] = record.Tenant
	}
	return out
}

func metricRecordTenants(records []segment.MetricPointRecord) []string {
	out := make([]string, len(records))
	for i, record := range records {
		out[i] = record.Tenant
	}
	return out
}

func traceRecordTenants(records []segment.TraceRecord) []string {
	out := make([]string, len(records))
	for i, record := range records {
		out[i] = record.Tenant
	}
	return out
}

// IngestLogs sends log records to the monofs logengine.
func (c *LogEngineClient) IngestLogs(ctx context.Context, chunkID string, records []segment.LogRecord) error {
	entries := make([]*pb.LogEntry, 0, len(records))
	for _, r := range records {
		entries = append(entries, &pb.LogEntry{
			TimestampUnixNano: r.Timestamp.UnixNano(),
			Level:             r.SeverityText,
			Service:           r.Service,
			TraceId:           r.TraceID,
			SpanId:            r.SpanID,
			RawMessage:        r.Body,
			Labels: mergeLabels(
				r.ResourceAttributes,
				identityLabels(r.Partition, r.Intent, r.Asset),
				r.Attributes,
				correlationLabels(r.TraceID, r.SpanID),
			),
		})
	}
	_, err := c.router.IngestLogs(ctx, &pb.IngestLogsRequest{
		ChunkId: chunkID,
		Tenant:  commonRecordTenant(logRecordTenants(records)),
		Logs:    entries,
	})
	return err
}

// IngestMetrics sends metric records to the monofs logengine.
func (c *LogEngineClient) IngestMetrics(ctx context.Context, chunkID string, records []segment.MetricPointRecord) error {
	entries := make([]*pb.MetricEntry, 0, len(records))
	for _, r := range records {
		entry := &pb.MetricEntry{
			TimestampUnixNano: r.Timestamp.UnixNano(),
			Service:           r.Service,
			MetricName:        r.MetricName,
			Value:             r.Value,
			MetricType:        r.MetricType,
			Temporality:       r.Temporality,
			Unit:              r.Unit,
			Description:       r.Description,
			Labels: filterUnboundedMetricLabels(mergeLabels(
				r.ResourceAttributes,
				identityLabels(r.Partition, r.Intent, r.Asset),
				r.Attributes,
			)),
		}
		if !r.StartTime.IsZero() {
			entry.StartTimeUnixNano = r.StartTime.UnixNano()
		}
		entries = append(entries, entry)
	}
	_, err := c.router.IngestMetrics(ctx, &pb.IngestMetricsRequest{
		ChunkId: chunkID,
		Tenant:  commonRecordTenant(metricRecordTenants(records)),
		Metrics: entries,
	})
	return err
}

// IngestTraces sends trace spans to the monofs logengine.
func (c *LogEngineClient) IngestTraces(ctx context.Context, chunkID string, records []segment.TraceRecord) error {
	entries := make([]*pb.SpanEntry, 0, len(records))
	for _, r := range records {
		entries = append(entries, &pb.SpanEntry{
			StartUnixNano: r.StartTime.UnixNano(),
			EndUnixNano:   r.EndTime.UnixNano(),
			TraceId:       r.TraceID,
			SpanId:        r.SpanID,
			ParentSpanId:  r.ParentSpanID,
			Service:       r.Service,
			Name:          r.Name,
			StatusCode:    r.StatusCode,
			Attributes: mergeLabels(
				r.ResourceAttributes,
				identityLabels(r.Partition, r.Intent, r.Asset),
				r.Attributes,
			),
		})
	}
	_, err := c.router.IngestTraces(ctx, &pb.IngestTracesRequest{
		ChunkId: chunkID,
		Tenant:  commonRecordTenant(traceRecordTenants(records)),
		Spans:   entries,
	})
	return err
}

// QueryLogs executes a LogQL query and returns matching log records.
// The tenant parameter is ignored by monofs (it uses internal partitioning).
func (c *LogEngineClient) QueryLogs(ctx context.Context, tenant, query, service string, from, to time.Time, limit int) ([]segment.LogRecord, error) {
	return c.queryLogs(ctx, buildLogQL(service, query), service, from, to, limit, nil, false)
}

// QueryLogsScoped applies the caller's visible partitions before the storage
// limit so a per-partition user's page is not consumed by other partitions.
func (c *LogEngineClient) QueryLogsScoped(ctx context.Context, tenant, query, service string, from, to time.Time, limit int, visiblePartitions []string, restricted bool) ([]segment.LogRecord, error) {
	return c.queryLogs(ctx, buildLogQL(service, query), service, from, to, limit, visiblePartitions, restricted)
}

// QueryLogsPartition restricts one log read to a single storage partition.
// Service discovery scans partitions individually so a loud partition cannot
// consume the shared result budget and hide quieter ones.
func (c *LogEngineClient) QueryLogsPartition(ctx context.Context, tenant, query, service, partition string, from, to time.Time, limit int) ([]segment.LogRecord, error) {
	return c.QueryLogsScoped(ctx, tenant, query, service, from, to, limit, []string{partition}, true)
}

func (c *LogEngineClient) queryLogs(ctx context.Context, query, service string, from, to time.Time, limit int, visiblePartitions []string, restricted bool) ([]segment.LogRecord, error) {
	req := &pb.QueryLogsRequest{
		Query:        query,
		Service:      service,
		FromUnixNano: timeToNano(from),
		ToUnixNano:   timeToNano(to),
		Limit:        int32(limit),
		BatchSize:    queryResultBatchSize,
	}
	if restricted {
		req.VisiblePartitions = append([]string(nil), visiblePartitions...)
		req.VisiblePartitionsSet = true
	}
	// Stream instead of QueryLogs: the unary response aggregates every result
	// into one ResultsJson payload, which can exceed the router-to-node gRPC
	// receive limit and fail even when the caller asked for only a page. The
	// stream also lets us stop as soon as the requested limit is reached.
	stream, err := c.router.StreamQueryLogs(ctx, req)
	if err != nil {
		return nil, err
	}
	records, err := unmarshalQueryItemsLimit[segment.LogRecord](stream, limit)
	if err != nil {
		return nil, fmt.Errorf("unmarshal log results: %w", err)
	}
	return records, nil
}

// QueryLogsRaw executes a full LogQL expression and returns matching log records.
func (c *LogEngineClient) QueryLogsRaw(ctx context.Context, tenant, query string, from, to time.Time, limit int) ([]segment.LogRecord, error) {
	return c.QueryLogsRawScoped(ctx, tenant, query, from, to, limit, nil, false)
}

// QueryLogsRawScoped is QueryLogsRaw with the caller's partition scope.
func (c *LogEngineClient) QueryLogsRawScoped(ctx context.Context, tenant, query string, from, to time.Time, limit int, visiblePartitions []string, restricted bool) ([]segment.LogRecord, error) {
	req := &pb.QueryLogsRequest{
		Query:        normalizeRawLogQL(query),
		FromUnixNano: timeToNano(from),
		ToUnixNano:   timeToNano(to),
		Limit:        int32(limit),
		BatchSize:    queryResultBatchSize,
	}
	if restricted {
		req.VisiblePartitions = append([]string(nil), visiblePartitions...)
		req.VisiblePartitionsSet = true
	}
	stream, err := c.router.StreamQueryLogs(ctx, req)
	if err != nil {
		return nil, err
	}
	records, err := unmarshalQueryItemsLimit[segment.LogRecord](stream, limit)
	if err != nil {
		return nil, fmt.Errorf("unmarshal log results: %w", err)
	}
	return records, nil
}

// QueryDuckDBSQL runs a read-only SQL statement on every healthy MonoFS node.
// visiblePartitions is the caller's already-authorized partition set; the
// router intersects it with its own policy scope before forwarding.
func (c *LogEngineClient) QueryDuckDBSQL(ctx context.Context, tenant, dataset, query string, from, to time.Time, limit int, visiblePartitions []string, restricted bool) (DuckDBSQLResponse, error) {
	_ = tenant
	req := &pb.QueryDuckDBSQLRequest{
		Dataset:      dataset,
		Query:        query,
		FromUnixNano: timeToNano(from),
		ToUnixNano:   timeToNano(to),
		Limit:        int32(limit),
	}
	if restricted {
		req.VisiblePartitions = append([]string(nil), visiblePartitions...)
		req.VisiblePartitionsSet = true
	}
	resp, err := c.router.QueryDuckDBSQL(ctx, req)
	if err != nil {
		return DuckDBSQLResponse{}, err
	}
	var out DuckDBSQLResponse
	if err := json.Unmarshal([]byte(resp.GetResultsJson()), &out); err != nil {
		return out, fmt.Errorf("unmarshal duckdb sql results: %w", err)
	}
	return out, nil
}

// QueryMetrics returns metric data points for the given query and time range.
// The tenant parameter is ignored by monofs (it uses internal partitioning).
func (c *LogEngineClient) QueryMetrics(ctx context.Context, tenant string, query segment.MetricQuery, from, to time.Time) ([]segment.MetricPointRecord, error) {
	records := make([]segment.MetricPointRecord, 0)
	err := c.StreamMetrics(ctx, tenant, query, from, to, func(record segment.MetricPointRecord) error {
		records = append(records, record)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return records, nil
}

// StreamMetrics streams metric data points for the given query and time range,
// invoking yield for every record as it arrives. Unlike QueryMetrics it never
// buffers the full result set, so callers that only need per-record metadata
// (label/series discovery) stay bounded regardless of the number of samples.
// The tenant parameter is ignored by monofs (it uses internal partitioning).
func (c *LogEngineClient) StreamMetrics(ctx context.Context, tenant string, query segment.MetricQuery, from, to time.Time, yield func(segment.MetricPointRecord) error) error {
	req := &pb.QueryMetricsRequest{
		MetricName:    query.MetricName,
		FromUnixNano:  timeToNano(from),
		ToUnixNano:    timeToNano(to),
		Service:       query.Service,
		LabelMatchers: protoMetricMatchers(query.LabelMatchers),
		BatchSize:     queryResultBatchSize,
	}
	if query.VisiblePartitionsSet {
		req.VisiblePartitions = append([]string(nil), query.VisiblePartitions...)
		req.VisiblePartitionsSet = true
	}
	stream, err := c.router.StreamQueryMetrics(ctx, req)
	if err != nil {
		return err
	}
	for {
		item, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if item == nil {
			continue
		}
		for _, raw := range queryResultRecords(item) {
			var record metricStreamRecord
			if err := json.Unmarshal(raw, &record); err != nil {
				return fmt.Errorf("unmarshal metric results: %w", err)
			}
			if err := yield(metricPointFromStreamRecord(tenant, record)); err != nil {
				return err
			}
		}
	}
}

// queryResultBatchSize is the number of records requested per streamed message.
// Batching cuts the per-record gRPC overhead that otherwise dominates wide
// metric scans.
const queryResultBatchSize = 128

// StreamMetricSeries streams per-series metadata (identity plus first/last
// sample time) from the storage chunk series index without scanning samples.
func (c *LogEngineClient) StreamMetricSeries(ctx context.Context, tenant string, query segment.MetricQuery, from, to time.Time, yield func(segment.MetricSeriesMeta) error) error {
	req := &pb.QueryMetricsRequest{
		MetricName:    query.MetricName,
		FromUnixNano:  timeToNano(from),
		ToUnixNano:    timeToNano(to),
		Service:       query.Service,
		LabelMatchers: protoMetricMatchers(query.LabelMatchers),
	}
	if query.VisiblePartitionsSet {
		req.VisiblePartitions = append([]string(nil), query.VisiblePartitions...)
		req.VisiblePartitionsSet = true
	}
	stream, err := c.router.StreamMetricSeries(ctx, req)
	if err != nil {
		return err
	}
	for {
		item, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if item == nil {
			continue
		}
		if err := yield(metricSeriesMetaFromProto(tenant, item)); err != nil {
			return err
		}
	}
}

func metricSeriesMetaFromProto(tenant string, item *pb.MetricSeriesItem) segment.MetricSeriesMeta {
	labels := item.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	partition, intent, asset := labelsFromIdentity(labels)
	return segment.MetricSeriesMeta{
		Tenant:      tenant,
		Service:     item.GetService(),
		Partition:   partition,
		Intent:      intent,
		Asset:       asset,
		MetricName:  item.GetMetricName(),
		MetricType:  item.GetMetricType(),
		Unit:        item.GetUnit(),
		Description: item.GetDescription(),
		Labels:      labels,
		MinTime:     time.Unix(0, item.GetMinTimeUnixNano()).UTC(),
		MaxTime:     time.Unix(0, item.GetMaxTimeUnixNano()).UTC(),
	}
}

func metricPointFromStreamRecord(tenant string, record metricStreamRecord) segment.MetricPointRecord {
	labels := record.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	partition, intent, asset := labelsFromIdentity(labels)
	return segment.MetricPointRecord{
		Tenant:      tenant,
		Service:     record.Service,
		Partition:   partition,
		Intent:      intent,
		Asset:       asset,
		MetricName:  record.MetricName,
		MetricType:  record.MetricType,
		Description: record.Description,
		Unit:        record.Unit,
		Timestamp:   record.Timestamp.UTC(),
		StartTime:   record.StartTime.UTC(),
		Temporality: record.Temporality,
		TraceID:     labels["trace_id"],
		SpanID:      labels["span_id"],
		Attributes:  labels,
		HasValue:    true,
		Value:       record.Value,
	}
}

func protoMetricMatchers(matchers []segment.MetricLabelMatcher) []*pb.MetricLabelMatcher {
	if len(matchers) == 0 {
		return nil
	}
	out := make([]*pb.MetricLabelMatcher, 0, len(matchers))
	for _, matcher := range matchers {
		out = append(out, &pb.MetricLabelMatcher{
			Name:  matcher.Name,
			Value: matcher.Value,
			Type:  protoMetricMatcherType(matcher.Type),
		})
	}
	return out
}

func protoMetricMatcherType(matchType segment.MetricMatchType) pb.MetricLabelMatcherType {
	switch matchType {
	case segment.MetricMatchNotEqual:
		return pb.MetricLabelMatcherType_METRIC_LABEL_MATCHER_TYPE_NOT_EQUAL
	case segment.MetricMatchRegexp:
		return pb.MetricLabelMatcherType_METRIC_LABEL_MATCHER_TYPE_REGEXP
	case segment.MetricMatchNotRegexp:
		return pb.MetricLabelMatcherType_METRIC_LABEL_MATCHER_TYPE_NOT_REGEXP
	default:
		return pb.MetricLabelMatcherType_METRIC_LABEL_MATCHER_TYPE_EQUAL
	}
}

// QueryServiceDiscovery returns the manifest-backed service catalog for a
// tenant. It is a single index RPC and never scans sample or log records.
func (c *LogEngineClient) QueryServiceDiscovery(ctx context.Context, tenant string, from, to time.Time) (segment.ServiceDiscoverySnapshot, error) {
	resp, err := c.router.QueryServiceDiscovery(ctx, &pb.ServiceDiscoveryRequest{
		Tenant:       tenant,
		FromUnixNano: timeToNano(from),
		ToUnixNano:   timeToNano(to),
	})
	if err != nil {
		return segment.ServiceDiscoverySnapshot{}, err
	}
	out := make([]segment.ServiceDiscoveryRecord, 0, len(resp.GetServices()))
	for _, service := range resp.GetServices() {
		if service == nil || service.GetService() == "" {
			continue
		}
		record := segment.ServiceDiscoveryRecord{
			Service:         service.GetService(),
			Partitions:      append([]string(nil), service.GetPartitions()...),
			Signals:         append([]string(nil), service.GetSignals()...),
			AssetType:       service.GetAssetType(),
			IdentityKind:    service.GetIdentityKind(),
			LogCount:        int(service.GetLogCount()),
			ErrorCount:      int(service.GetErrorCount()),
			TraceCount:      int(service.GetTraceCount()),
			TraceErrorCount: int(service.GetTraceErrorCount()),
			MetricSeries:    int(service.GetMetricSeriesCount()),
		}
		if value := service.GetFirstSeenUnixNano(); value > 0 {
			record.FirstSeen = time.Unix(0, value).UTC()
		}
		if value := service.GetLastSeenUnixNano(); value > 0 {
			record.LastSeen = time.Unix(0, value).UTC()
		}
		out = append(out, record)
	}
	return segment.ServiceDiscoverySnapshot{Services: out, Partial: resp.GetPartial()}, nil
}

// QueryTraceDiscovery returns bounded trace discovery metadata (services,
// tag names, or values for one tag) from MonoFS chunk manifests.
func (c *LogEngineClient) QueryTraceDiscovery(ctx context.Context, tenant, discovery, tag string, from, to time.Time) ([]string, error) {
	_ = tenant
	stream, err := c.router.StreamQueryTraces(ctx, &pb.QueryTracesRequest{
		FromUnixNano: timeToNano(from),
		ToUnixNano:   timeToNano(to),
		Discovery:    discovery,
		DiscoveryTag: tag,
	})
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	for {
		item, recvErr := stream.Recv()
		if recvErr == io.EOF {
			break
		}
		if recvErr != nil {
			return nil, recvErr
		}
		if item == nil {
			continue
		}
		for _, raw := range queryResultRecords(item) {
			var value string
			if err := json.Unmarshal(raw, &value); err != nil {
				return nil, fmt.Errorf("decode trace discovery value: %w", err)
			}
			if value != "" {
				seen[value] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for value := range seen {
		out = append(out, value)
	}
	sort.Strings(out)
	return out, nil
}

// QueryTraces returns trace spans matching traceID and/or service in the time range.
// The tenant parameter is ignored by monofs (it uses internal partitioning).
func (c *LogEngineClient) QueryTraces(ctx context.Context, tenant, traceID, service string, from, to time.Time, limit int) ([]segment.TraceRecord, error) {
	return c.QueryTracesScoped(ctx, tenant, traceID, service, from, to, limit, nil, false)
}

// QueryTracesScoped applies the caller's visible partitions before the storage
// limit so a per-partition user's trace page is not consumed by other
// partitions.
// QueryTracesPartition restricts one trace read to a single storage partition.
// Service discovery scans partitions individually so a loud partition cannot
// consume the shared result budget and hide quieter ones.
func (c *LogEngineClient) QueryTracesPartition(ctx context.Context, tenant, traceID, service, partition string, from, to time.Time, limit int) ([]segment.TraceRecord, error) {
	return c.QueryTracesScoped(ctx, tenant, traceID, service, from, to, limit, []string{partition}, true)
}

func (c *LogEngineClient) QueryTracesScoped(ctx context.Context, tenant, traceID, service string, from, to time.Time, limit int, visiblePartitions []string, restricted bool) ([]segment.TraceRecord, error) {
	req := &pb.QueryTracesRequest{
		TraceId:      traceID,
		Service:      service,
		FromUnixNano: timeToNano(from),
		ToUnixNano:   timeToNano(to),
		Limit:        int32(limit),
		BatchSize:    queryResultBatchSize,
	}
	if restricted {
		req.VisiblePartitions = append([]string(nil), visiblePartitions...)
		req.VisiblePartitionsSet = true
	}
	stream, err := c.router.StreamQueryTraces(ctx, req)
	if err != nil {
		return nil, err
	}
	records, err := unmarshalQueryItemsLimit[segment.TraceRecord](stream, limit)
	if err != nil {
		return nil, fmt.Errorf("unmarshal trace results: %w", err)
	}
	return records, nil
}

type metricStreamRecord struct {
	Timestamp   time.Time         `json:"Timestamp"`
	StartTime   time.Time         `json:"StartTime"`
	Service     string            `json:"Service"`
	MetricName  string            `json:"MetricName"`
	Value       float64           `json:"Value"`
	MetricType  string            `json:"MetricType"`
	Temporality string            `json:"Temporality"`
	Unit        string            `json:"Unit"`
	Description string            `json:"Description"`
	Labels      map[string]string `json:"Labels"`
}

func unmarshalQueryItems[T any](stream grpc.ServerStreamingClient[pb.QueryResultItem]) ([]T, error) {
	return unmarshalQueryItemsLimit[T](stream, 0)
}

// unmarshalQueryItemsLimit stops reading once limit records have been decoded.
// MonoFS streams results in batches; without an early stop a trace search can
// keep scanning long after the UI's requested page is full.
func unmarshalQueryItemsLimit[T any](stream grpc.ServerStreamingClient[pb.QueryResultItem], limit int) ([]T, error) {
	items := make([]T, 0, limit)
	for {
		item, err := stream.Recv()
		if err == io.EOF {
			return items, nil
		}
		if err != nil {
			return nil, err
		}
		if item == nil {
			continue
		}
		for _, raw := range queryResultRecords(item) {
			var decoded T
			if err := json.Unmarshal(raw, &decoded); err != nil {
				return nil, err
			}
			items = append(items, decoded)
			if limit > 0 && len(items) >= limit {
				_ = stream.CloseSend()
				return items, nil
			}
		}
	}
}

// queryResultRecords unwraps a stream item into its record payloads, accepting
// both batched (items_json) and legacy single-record (item_json) messages.
func queryResultRecords(item *pb.QueryResultItem) [][]byte {
	if records := item.GetItemsJson(); len(records) > 0 {
		return records
	}
	if raw := item.GetItemJson(); len(raw) > 0 {
		return [][]byte{raw}
	}
	return nil
}

func timeToNano(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

// mergeLabels flattens several label maps into one, later maps winning and
// empty values skipped.
func mergeLabels(maps ...map[string]string) map[string]string {
	merged := make(map[string]string)
	for _, m := range maps {
		for key, value := range m {
			if value == "" {
				continue
			}
			merged[key] = value
		}
	}
	return merged
}

// filterUnboundedMetricLabels drops per-record correlation identifiers so they
// never become metric series labels (which would explode cardinality).
func filterUnboundedMetricLabels(labels map[string]string) map[string]string {
	for key := range labels {
		if segment.IsUnboundedMetricLabel(key) {
			delete(labels, key)
		}
	}
	return labels
}

// identityLabels exposes the resolved Guardian identity as canonical label keys.
func identityLabels(partition, intent, asset string) map[string]string {
	out := make(map[string]string, 3)
	if partition != "" {
		out["guardian.partition"] = partition
	}
	if intent != "" {
		out["guardian.intent"] = intent
	}
	if asset != "" {
		out["guardian.asset"] = asset
	}
	return out
}

// correlationLabels exposes trace/span identifiers as canonical label keys.
func correlationLabels(traceID, spanID string) map[string]string {
	out := make(map[string]string, 2)
	if traceID != "" {
		out["trace_id"] = traceID
	}
	if spanID != "" {
		out["span_id"] = spanID
	}
	return out
}

// labelsFromIdentity extracts the resolved identity back out of a label map.
func labelsFromIdentity(labels map[string]string) (partition, intent, asset string) {
	partition = labels["guardian.partition"]
	intent = labels["guardian.intent"]
	asset = labels["guardian.asset"]
	return partition, intent, asset
}

// buildLogQL constructs a valid LogQL expression from optional service and text filter.
// service is embedded in the stream selector; textFilter becomes a line filter.
// When no service is given, {service=~".+"} selects all labelled streams.
func buildLogQL(service, textFilter string) string {
	selector := `{service=~".+"}`
	if service != "" {
		selector = fmt.Sprintf(`{service=%q}`, service)
	}
	if textFilter != "" {
		return fmt.Sprintf(`%s |= %q`, selector, textFilter)
	}
	return selector
}

func normalizeRawLogQL(query string) string {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return `{service=~".+"}`
	}
	return trimmed
}
