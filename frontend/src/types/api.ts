// ── UI Config ────────────────────────────────────────────────────────────────
export interface UIConfig {
  default_tenant: string;
  guardian_url: string;
  default_partition: string;
  /**
   * Partitions the signed-in identity may read at all. Present only for
   * restricted identities; absence means unrestricted (admin / policy off).
   */
  accessible_partitions?: string[];
}

export interface UIUser {
  authenticated: boolean;
  subject?: string;
  email?: string;
  groups?: string[];
  client_id?: string;
  display?: string;
}

// ── Traces ────────────────────────────────────────────────────────────────────
export interface TraceRecord {
  tenant: string;
  trace_id: string;
  span_id: string;
  parent_span_id?: string;
  name: string;
  kind: string;
  service: string;
  partition?: string;
  intent?: string;
  asset?: string;
  start_time: string;
  end_time: string;
  status_code?: string;
  status_message?: string;
  resource_attributes?: Record<string, string>;
  attributes?: Record<string, string>;
  events?: TraceEvent[];
  // computed client-side
  duration_ms?: string;
}

export interface TraceEvent {
  name: string;
  timestamp: string;
  attributes?: Record<string, string>;
}

export interface TraceResponse {
  trace_id: string;
  spans: TraceRecord[];
}

export interface TraceSummary {
  trace_id: string;
  service: string;
  partition?: string;
  intent?: string;
  asset?: string;
  span_count: number;
  min_time: string;
  max_time: string;
  duration_ms?: number;
}

export interface RecentTracesResponse {
  traces: TraceSummary[];
  returned?: number;
  has_more?: boolean;
  next_cursor?: string;
  page_size?: number;
}

// ── Logs ──────────────────────────────────────────────────────────────────────
export interface LogRecord {
  tenant: string;
  service: string;
  partition?: string;
  intent?: string;
  asset?: string;
  timestamp: string;
  severity_number?: number;
  severity_text?: string;
  body: string;
  trace_id?: string;
  span_id?: string;
  resource_attributes?: Record<string, string>;
  attributes?: Record<string, string>;
}

export interface LogSearchResponse {
  results: LogRecord[];
}

export interface LogIdentityInfo {
  partition?: string;
  intent?: string;
  asset?: string;
  service?: string;
}

export interface LogServicesResponse {
  services: string[];
  partitions: string[];
  identities?: LogIdentityInfo[];
  log_groups?: string[];
}

// ── Metrics ───────────────────────────────────────────────────────────────────
export interface MetricPoint {
  timestamp: string;
  value: number;
  labels?: Record<string, string>;
}

export interface MetricSeries {
  label: string;
  points: MetricPoint[];
  labels?: Record<string, string>;
}

/** A key/value label matcher selected from a metric result. */
export interface MetricLabelFilter {
  key: string;
  value: string;
}

export interface MetricRangeResponse {
  metric: string;
  points: MetricPoint[];
}

// ── Status / Prometheus compatibility ───────────────────────────────────────
export interface HealthResponse {
  status: string;
}

export interface PrometheusEnvelope<T> {
  status: "success" | "error";
  data: T;
  errorType?: string;
  error?: string;
}

export type PrometheusBuildInfoResponse = PrometheusEnvelope<{
  version?: string;
  revision?: string;
  branch?: string;
  buildUser?: string;
  buildDate?: string;
  goVersion?: string;
}>;

export type PrometheusLabelValuesResponse = PrometheusEnvelope<string[]>;

/** Metric-name discovery with server-side search/limit metadata. */
export interface MetricNameCatalog {
  data: string[];
  total: number;
  truncated: boolean;
  /** Partial-failure details from X-Doctor-Partial (e.g. an unhealthy source). */
  partial: string;
}

export interface PrometheusSeriesMetric {
  [key: string]: string;
}

export interface PrometheusHistogram {
  count?: string;
  sum?: string;
  buckets?: unknown[];
}

export type PrometheusHistogramPoint = [number, PrometheusHistogram];

export interface PrometheusVectorResult {
  metric: PrometheusSeriesMetric;
  value?: [number, string];
  // Native Prometheus histograms use `histogram` instead of `value`.
  histogram?: PrometheusHistogramPoint;
}

export interface PrometheusMatrixResult {
  metric: PrometheusSeriesMetric;
  values?: Array<[number, string]>;
  // Native Prometheus histograms use `histograms` instead of `values`.
  histograms?: PrometheusHistogramPoint[];
}

export interface PrometheusScalarData {
  resultType: "scalar" | "string";
  result: [number, string];
}

export interface PrometheusVectorData {
  resultType: "vector";
  result: PrometheusVectorResult[];
}

export interface PrometheusMatrixData {
  resultType: "matrix";
  result: PrometheusMatrixResult[];
}

export type PrometheusQueryResponse = PrometheusEnvelope<
  PrometheusScalarData | PrometheusVectorData | PrometheusMatrixData
>;

export interface GuardianHealthResponse {
  partition?: string;
  intent?: string;
  overall_health?: {
    score?: number;
    level?: string;
    reason?: string;
    check_at?: string;
  };
  recent_failures?: number;
  recent_drifts?: number;
  recommendation?: string;
  window?: string;
  computed_at?: string;
}

export interface GuardianTopologyHealth {
  score?: number;
  level?: string;
}

export interface GuardianTopologyNode {
  id: string;
  type: "partition" | "intent" | "asset" | string;
  name: string;
  partition?: string;
  parent_id?: string;
  intent?: string;
  asset?: string;
  status?: string;
  flow_state?: string;
  flow_source?: string;
  flow_updated_at?: string;
  health?: GuardianTopologyHealth;
  meta?: Record<string, string>;
}

export interface GuardianTopologyEdge {
  from: string;
  to: string;
  relation?: string;
}

export interface GuardianTopologyResponse {
  tenant?: string;
  partition?: string;
  nodes: GuardianTopologyNode[];
  edges: GuardianTopologyEdge[];
  built_at?: string;
}

export interface GuardianEventRecord {
  kind?: string;
  partition?: string;
  intent?: string;
  asset?: string;
  timestamp?: string;
  status?: string;
  message?: string;
}

export interface GuardianEventsResponse {
  tenant?: string;
  partition?: string;
  intent?: string;
  events: GuardianEventRecord[];
  returned?: number;
}

export type GuardianOverview = {
  generatedAt: string;
  summary: {
    partitions: number;
    intents: number;
    assets: number;
    healthyAssets: number;
    attentionAssets: number;
    failingAssets: number;
    healthyIntents: number;
    driftedIntents: number;
    failedIntents: number;
    servicesHealthy: number;
    servicesAttention: number;
  };
  partitions: Array<{
    name: string;
    status: string;
    displayStatus: string;
    health: string;
    intentCount: number;
    assetCount: number;
    healthyAssets: number;
    attentionAssets: number;
    failingAssets: number;
    healthyIntents: number;
    driftedIntents: number;
    failedIntents: number;
    lastReconciledAt: string;
  }>;
};

// ── Proxy Endpoints ──────────────────────────────────────────────────────────
export interface ProxyEndpointSummary {
  total: number;
  healthy: number;
  unhealthy: number;
  byKind?: Record<string, number>;
  byStatus?: Record<string, number>;
  byRegion?: Record<string, number>;
  byAccount?: Record<string, number>;
  byCluster?: Record<string, number>;
  byVersion?: Record<string, number>;
}

export interface ProxyEndpointInfo {
  name: string;
  kind: string;
  /** Storage engine for monofs backends: logengine or clickhouse. */
  engine?: string;
  signals: string[];
  ownersPath?: string;
  origin?: string;
  public?: boolean;
  healthy?: boolean;
  allowed?: boolean;
  resolver?: string;
  reason?: string;
  provider?: string;
  version?: string;
  cluster?: string;
  account?: string;
  region?: string;
  capabilities?: string[];
  status?: string;
  lastHeartbeat?: string;
  // Optional UI-facing fields retained for forward compatibility with older
  // Doctor responses.
  health?: "healthy" | "degraded" | "offline" | string;
  circuit_open?: boolean;
  latency_ms?: number;
  policy?: string;
}

export interface ProxyEndpointsResponse {
  endpoints: ProxyEndpointInfo[];
  summary?: ProxyEndpointSummary;
  nextCursor?: string;
  totalMatched?: number;
}

// ── Federation Catalog ──────────────────────────────────────────────────────
export interface FederationCircuit {
  target: string;
  open: boolean;
  half_open?: boolean;
  failures: number;
  open_until?: string;
  last_error?: string;
  last_error_at?: string;
}

export interface FederationTarget {
  id: string;
  account: string;
  region: string;
  provider?: string;
  partitions: string[];
  endpoint: string;
  version?: string;
  capabilities?: string[];
  labels?: Record<string, string> | null;
  healthy: boolean;
  circuit?: FederationCircuit;
  metric_count: number;
  log_group_count: number;
  xray_service_count: number;
  metadata_fetched_at?: string;
  metric_names?: string[];
  log_groups?: string[];
  xray_services?: string[];
  service_partitions?: Record<string, string>;
  tenant?: string;
  priority?: number;
}

export interface FederationTargetsResponse {
  targets: FederationTarget[];
  total: number;
  matched: number;
  nextCursor?: string;
  hasMore: boolean;
}

export interface FederationStatus {
  enabled: boolean;
  targets?: number;
  accounts?: Record<string, number>;
  account_count?: number;
  accounts_truncated?: boolean;
  max_fanout?: number;
  version?: string;
  source?: string;
  loaded_at?: string;
  stale?: boolean;
  regions?: Record<string, number>;
  partitions?: Record<string, number>;
  partition_count?: number;
  partitions_truncated?: boolean;
  open_circuits?: number;
  circuits?: FederationCircuit[];
  recent_errors?: string[];
  client_pool_size?: number;
}

// ── Guardian Synthetic Probes ───────────────────────────────────────────────
export interface ProbeResult {
  probeID: string;
  service: string;
  fullName?: string;
  pusher: string;
  cluster?: string;
  partition: string;
  intent: string;
  asset: string;
  name: string;
  type: string;
  mode: string;
  target: string;
  status: string;
  success: boolean;
  durationMs: number;
  statusCode?: number;
  error?: string;
  checkedAt: string;
  lastSuccessAt?: string;
  lastFailureAt?: string;
  consecutiveFailures: number;
  path?: string;
  failedStep?: string;
  steps?: ProbeStepResult[];
  labels?: Record<string, string>;
}

export interface ProbeStepResult {
  name: string;
  type?: string;
  method?: string;
  target?: string;
  path?: string;
  status: string;
  success: boolean;
  durationMs: number;
  statusCode?: number;
  error?: string;
  captured?: string[];
}

export interface ProbesResponse {
  probes: ProbeResult[];
}

// ── Tempo search & TraceQL metrics ──────────────────────────────────────────
export interface TempoSearchTrace {
  traceID: string;
  rootServiceName?: string;
  rootTraceName?: string;
  startTimeUnixNano?: string;
  durationMs?: number;
}

export interface TempoSearchResponse {
  traces: TempoSearchTrace[];
}

export interface TempoMetricLabelValue {
  stringValue?: string;
  intValue?: string;
  doubleValue?: number;
  boolValue?: boolean;
}

export interface TempoMetricLabel {
  key: string;
  value: TempoMetricLabelValue;
}

export interface TempoMetricSample {
  timestampMs: number;
  value: number;
}

export interface TempoTimeSeries {
  labels?: TempoMetricLabel[];
  samples: TempoMetricSample[];
}

export interface TempoQueryRangeResponse {
  series: TempoTimeSeries[];
}

// ── Loki range query ────────────────────────────────────────────────────────
export interface LokiStream {
  stream: Record<string, string>;
  values: Array<[string, string]>;
}

export interface LokiMatrixSeries {
  metric: Record<string, string>;
  values: Array<[number, string]>;
}

export interface LokiQueryResponse {
  status: "success" | "error";
  data: {
    resultType: "streams" | "matrix" | string;
    result: LokiStream[] | LokiMatrixSeries[];
  };
}

// ── Service Discovery ─────────────────────────────────────────────────────────
export interface DiscoveredService {
  /** Canonical service name (matches the backend `name` field). */
  name: string;
  full_name?: string;
  alias?: string;
  kind?: "runtime" | "asset" | string;
  asset_type?: string;
  identity_kind?: string;
  runtime?: boolean;
  truncated?: boolean;
  partition?: string;
  intent?: string;
  asset?: string;
  cluster?: string;
  pusher?: string;
  last_seen?: string;
  has_metrics: boolean;
  has_traces: boolean;
  has_logs: boolean;
  trace_count?: number;
  log_count?: number;
  error_rate?: number;
  metric_names?: string[];
  suggested_dashboards?: string[];
  // Enriched by TraceQL RED metrics (populated client-side or by a separate query)
  rps?: number;
  latency_p95_ms?: number;
  latency_p99_ms?: number;
}

export interface ServiceDiscoveryResponse {
  services: DiscoveredService[];
  total_services?: number;
  include_assets?: boolean;
  window?: string;
  discovered_at?: string;
}

// ── Recording Rules ─────────────────────────────────────────────────────────
export interface RecordingRuleGroupSummary {
  partition: string;
  group: string;
  interval?: string;
  rules: number;
}

export interface RecordingRulesResponse {
  groups: RecordingRuleGroupSummary[];
}

export interface RecordingRulesStatus {
  enabled: boolean;
  rulerId: string;
  leader: boolean;
  lease?: {
    rulerId: string;
    leader: boolean;
    ttl: string;
    renew: string;
    path: string;
    since?: string;
  };
  scheduler?: {
    groups: number;
    due: number;
    evaluated: number;
    lastLoad: string;
    lastError?: string;
  };
}

// ── DuckDB SQL console ───────────────────────────────────────────────────────
export interface DuckDBSQLResult {
  dataset: string;
  columns: string[];
  rows: unknown[][];
  row_count: number;
  truncated: boolean;
  duration_ms: number;
}

export interface DuckDBSQLNodeResult {
  node_id: string;
  address: string;
  result?: DuckDBSQLResult;
  error?: string;
}

export interface DuckDBSQLResponse {
  dataset: string;
  nodes: DuckDBSQLNodeResult[];
  restricted: boolean;
  visible_partitions?: string[];
}

// ── Partition quotas ────────────────────────────────────────────────────────
export interface QuotaSignalIngest {
  bytes_per_second?: number;
  records_per_second?: number;
  max_batch_bytes?: number;
}

export interface QuotaMetricsIngest extends QuotaSignalIngest {
  samples_per_second?: number;
  max_metric_names?: number;
  max_active_series?: number;
  max_series_per_metric?: number;
  max_labels_per_series?: number;
}

export interface QuotaIngest {
  traces?: QuotaSignalIngest;
  logs?: QuotaSignalIngest;
  metrics?: QuotaMetricsIngest;
}

export interface QuotaQuery {
  requests_per_second?: number;
  max_concurrent?: number;
  budget_per_second?: number;
  max_range?: string;
  max_samples?: number;
  max_series?: number;
  max_partitions?: number;
}

export interface QuotaRules {
  max_groups?: number;
  max_rules?: number;
  max_rules_per_group?: number;
  max_evaluation_cost_per_second?: number;
}

export interface QuotaStorage {
  max_bytes?: number;
  retention_traces?: string;
  retention_logs?: string;
  retention_metrics?: string;
}

export interface Quota {
  profile?: string;
  enforcement?: string;
  blocked?: boolean;
  ingest?: QuotaIngest;
  query?: QuotaQuery;
  rules?: QuotaRules;
  storage?: QuotaStorage;
}

export interface QuotaUsage {
  key: string;
  scope: string;
  resource: string;
  limit: number;
  used: number;
  remaining?: number;
  inflight?: number;
  accepted: number;
  rejected: number;
}

export interface ScopedQuota {
  key: string;
  quota: Quota;
  usage?: QuotaUsage[];
}

export interface QuotaPartition {
  name: string;
  profile?: string;
  enforcement: string;
  blocked?: boolean;
  quota: Quota;
  usage?: QuotaUsage[];
}

export interface IngestQuotaUsage {
  configured: boolean;
  enabled?: boolean;
  policy_ready?: boolean;
  usage?: QuotaUsage[];
  error?: string;
}

export interface QuotaDashboardResponse {
  enabled: boolean;
  policy_ready: boolean;
  policy_version?: string;
  mode: string;
  defaults: Quota;
  subject?: ScopedQuota[];
  partitions: QuotaPartition[];
  ingest?: IngestQuotaUsage;
  truncated?: boolean;
  generated_at: string;
}

export interface CacheWindowStats {
  overallHitRate: number;
  prefetchPrecision: number;
  savedLatencyMs: number;
  wastedLatencyMs: number;
  hitsNormal: number;
  hitsPrefetch: number;
  misses: number;
  expiredUnused: number;
}

export interface CacheTierStats {
  enabled: boolean;
  backend?: string;
  connected?: boolean;
  latencyMs?: number;
  entries: number;
  usedBytes: number;
  maxBytes: number;
  evictions: number;
}

export interface BrainPerfStats {
  issued: number;
  hits: number;
  precision: number;
}

export interface TopPrefetchedTemplate {
  templateHash: string;
  queryTemplate: string;
  brain: string;
  hitsPrefetch: number;
  avgDurationMs: number;
  savedMs: number;
}

export interface DriftEvent {
  timestamp: string;
  tenant: string;
  fromState: string;
  toState: string;
  reason: string;
  hitRate: number;
  modelRevision?: string;
}

export interface CacheStatsResponse {
  mode: string;
  llmMode: string;
  store: string;
  driftState: string;
  modelRevision: string;
  halfLifeDays: number;
  activeBudget: number;
  driftEvents: DriftEvent[];
  tenant?: string;
  window15m: CacheWindowStats;
  tiers: Record<string, CacheTierStats>;
  brains: Record<string, BrainPerfStats>;
  topTemplates: TopPrefetchedTemplate[];
}

export interface PrometheusQueryWithMeta {
  data: PrometheusQueryResponse;
  cacheStatus: string;
  cacheTier: string;
}
