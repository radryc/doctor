import type {
  UIConfig,
  RecentTracesResponse,
  TraceResponse,
  LogSearchResponse,
  LogServicesResponse,
  MetricRangeResponse,
  MetricNameCatalog,
  PrometheusBuildInfoResponse,
  PrometheusLabelValuesResponse,
  PrometheusQueryResponse,
  HealthResponse,
  GuardianHealthResponse,
  GuardianOverview,
  GuardianTopologyResponse,
  GuardianEventsResponse,
  RecordingRulesResponse,
  RecordingRulesStatus,
  QuotaDashboardResponse,
  CacheStatsResponse,
  PrometheusQueryWithMeta,
  UIUser,
  ProxyEndpointsResponse,
  ServiceDiscoveryResponse,
  ProbesResponse,
  FederationStatus,
  FederationTargetsResponse,
  TempoSearchResponse,
  TempoQueryRangeResponse,
  LokiQueryResponse,
  DuckDBSQLResponse,
} from "../types/api";
import type { DashboardDocument, DashboardVersion, DashboardBundle } from "../types/dashboard";
import type {
  AlertSet,
  AlertSetListResponse,
  EngineListResponse,
  Incident,
  IncidentListResponse,
  IncidentPolicy,
  Postmortem,
} from "../types/incidents";
import type {
  SLO,
  SLOListResponse,
  SLOSeries,
  SLOView,
  SLOSuggestionListResponse,
} from "../types/slo";
import type {
  Alert,
  AlertListResponse,
  AlertInventoryResponse,
  Capabilities,
  Silence,
  SilenceListResponse,
  AWSPolicy,
  GCPPolicy,
  GuardianPolicy,
  SourceListResponse,
  DeliveryResponse,
  ReceiverConfig,
  SubspaceRequest,
  AlertRuleGroupsResponse,
  AlertRuleFile,
  AlertPreviewResponse,
  AlertSpec,
  RoutingOverviewResponse,
  AlertSummaryResponse,
  LogRuleSpec,
  TraceRuleSpec,
} from "../types/alerts";
import type {
  OnCallResolution,
  OnCallSchedule,
  OnCallScheduleList,
  OnCallOverride,
  OnCallOverrideList,
  OnCallEscalation,
  OnCallEscalationList,
} from "../types/oncall";
import type {
  AtlasCreateKeyRequest,
  AtlasEvent,
  AtlasPlan,
  AtlasPool,
  AtlasPoolSet,
  AtlasVirtualKey,
  AtlasWorkload,
} from "../types/atlas";

// trackedFetch emits request start/end events so the shell can display a
// consistent refresh indicator on every page.
import { displayHeaders } from "../lib/display";

async function trackedFetch(input: RequestInfo | URL, init?: RequestInit): Promise<Response> {
  if (typeof window !== "undefined") {
    window.dispatchEvent(new Event("doctor:request-start"));
  }
  const headers = new Headers(init?.headers ?? {});
  for (const [key, value] of Object.entries(displayHeaders())) headers.set(key, value);
  try {
    return await globalThis.fetch(input, { ...init, headers });
  } finally {
    if (typeof window !== "undefined") {
      window.dispatchEvent(new Event("doctor:request-end"));
    }
  }
}

async function fetchText(url: string): Promise<string> {
  const res = await trackedFetch(url, {
    headers: { Accept: "application/yaml, text/plain, */*" },
    signal: AbortSignal.timeout(60_000),
  });
  const body = await res.text();
  if (!res.ok) {
    throw new Error(body || `HTTP ${res.status}`);
  }
  return body;
}

async function fetchJSONBody<T>(url: string, method: string, body: unknown): Promise<T> {
  const res = await trackedFetch(url, {
    method,
    headers: { Accept: "application/json", "Content-Type": "application/json" },
    body: JSON.stringify(body),
    signal: AbortSignal.timeout(60_000),
  });
  const ct = res.headers.get("content-type") ?? "";
  const data = ct.includes("application/json")
    ? await res.json()
    : { error: await res.text() };
  if (!res.ok)
    throw new Error(
      (data as { error?: string }).error ?? `HTTP ${res.status}`
    );
  return data as T;
}

async function fetchJSONText<T>(
  url: string,
  method: string,
  body: string
): Promise<T> {
  const res = await trackedFetch(url, {
    method,
    headers: { Accept: "application/json", "Content-Type": "application/yaml" },
    body,
    signal: AbortSignal.timeout(60_000),
  });
  const ct = res.headers.get("content-type") ?? "";
  const data = ct.includes("application/json")
    ? await res.json()
    : { error: await res.text() };
  if (!res.ok) {
    throw new Error((data as { error?: string }).error ?? `HTTP ${res.status}`);
  }
  return data as T;
}

async function fetchJSON<T>(url: string, method = "GET"): Promise<T> {
  const { data } = await fetchJSONWithHeaders<T>(url, method);
  return data;
}

async function fetchJSONWithHeaders<T>(
  url: string,
  method = "GET"
): Promise<{ data: T; headers: Headers }> {
  const res = await trackedFetch(url, {
    method,
    headers: { Accept: "application/json" },
    signal: AbortSignal.timeout(60_000),
  });
  const ct = res.headers.get("content-type") ?? "";
  const body = ct.includes("application/json")
    ? await res.json()
    : { error: await res.text() };
  if (!res.ok)
    throw new Error(
      (body as { error?: string }).error ?? `HTTP ${res.status}`
    );
  return { data: body as T, headers: res.headers };
}

async function fetchMetricCatalog(url: string): Promise<MetricNameCatalog> {
  const res = await trackedFetch(url, {
    headers: { Accept: "application/json" },
    signal: AbortSignal.timeout(60_000),
  });
  const ct = res.headers.get("content-type") ?? "";
  const body = ct.includes("application/json")
    ? await res.json()
    : { error: await res.text() };
  if (!res.ok)
    throw new Error(
      (body as { error?: string }).error ?? `HTTP ${res.status}`
    );
  const data = Array.isArray((body as { data?: unknown }).data)
    ? ((body as { data: string[] }).data ?? [])
    : [];
  const rawTotal = Number(res.headers.get("x-doctor-metric-total"));
  return {
    data,
    total: Number.isFinite(rawTotal) && rawTotal >= 0 ? rawTotal : data.length,
    truncated:
      (res.headers.get("x-doctor-metric-truncated") ?? "").toLowerCase() === "true",
    partial: res.headers.get("x-doctor-partial") ?? "",
  };
}

export const api = {
  getConfig: () => fetchJSON<UIConfig>("/v1/ui/config"),

  getUser: () => fetchJSON<UIUser>("/v1/ui/user"),

  getHealth: () => fetchJSON<HealthResponse>("/healthz"),

  getBuildInfo: () =>
    fetchJSON<PrometheusBuildInfoResponse>("/api/v1/status/buildinfo"),

  getRecentTraces: (params: URLSearchParams) =>
    fetchJSON<RecentTracesResponse>(`/v1/traces/recent?${params}`),

  getTrace: (traceId: string, tenant: string) =>
    fetchJSON<TraceResponse>(
      `/v1/traces/${encodeURIComponent(traceId)}?tenant=${encodeURIComponent(tenant)}`
    ),

  getLogServices: (tenant: string, partition = "", includeTraces = false, includeAWS = false) => {
    const params = new URLSearchParams({ tenant });
    if (partition) params.set("partition", partition);
    const include: string[] = [];
    if (includeTraces) include.push("traces");
    if (includeAWS) include.push("aws");
    if (include.length > 0) params.set("include", include.join(","));
    return fetchJSON<LogServicesResponse>(`/v1/logs/services?${params}`);
  },

  searchLogs: (params: URLSearchParams) =>
    fetchJSON<LogSearchResponse>(`/v1/logs/search?${params}`),

  queryDuckDBSQL: (body: {
    dataset: "logs" | "metrics" | "traces";
    query: string;
    from?: string;
    to?: string;
    limit?: number;
  }) => fetchJSONBody<DuckDBSQLResponse>("/v1/sql/query", "POST", body),

  getMetricRange: (params: URLSearchParams) =>
    fetchJSON<MetricRangeResponse>(`/v1/metrics/range?${params}`),

  getMetricsAccessPreview: () =>
    fetchJSON<{
      subject?: string;
      enforced: boolean;
      restricted: boolean;
      unrestricted: boolean;
      partitions?: string[];
    }>("/v1/access/metrics/preview"),

  getMetricNames: (params?: URLSearchParams) => {
    const query = params?.toString();
    return fetchJSON<PrometheusLabelValuesResponse>(
      `/api/v1/label/__name__/values${query ? `?${query}` : ""}`
    );
  },

  /** Metric-name catalog with server-side source filtering, search and limit. */
  getMetricCatalog: (params?: URLSearchParams) => {
    const query = params?.toString();
    return fetchMetricCatalog(
      `/api/v1/label/__name__/values${query ? `?${query}` : ""}`
    );
  },

  getMetricLabelValues: (label: string, params?: URLSearchParams) => {
    const query = params?.toString();
    return fetchJSON<PrometheusLabelValuesResponse>(
      `/api/v1/label/${encodeURIComponent(label)}/values${query ? `?${query}` : ""}`
    );
  },

  getMetricLabels: (params?: URLSearchParams) => {
    const query = params?.toString();
    return fetchJSON<{ status: string; data: string[] }>(
      `/api/v1/labels${query ? `?${query}` : ""}`
    );
  },

  getMetricMetadata: (metric?: string) => {
    const query = metric ? `?metric=${encodeURIComponent(metric)}` : "";
    return fetchJSON<{
      status: string;
      data: Record<string, { type?: string; help?: string; unit?: string }>;
    }>(`/api/v1/metadata${query}`);
  },

  queryPrometheus: (params: URLSearchParams) =>
    fetchJSON<PrometheusQueryResponse>(`/api/v1/query?${params}`),

  queryPrometheusRange: (params: URLSearchParams) =>
    fetchJSON<PrometheusQueryResponse>(`/api/v1/query_range?${params}`),

  queryPrometheusWithMeta: async (
    params: URLSearchParams
  ): Promise<PrometheusQueryWithMeta> => {
    const { data, headers } = await fetchJSONWithHeaders<PrometheusQueryResponse>(
      `/api/v1/query?${params}`
    );
    return {
      data,
      cacheStatus: headers.get("x-strata-cache") ?? "",
      cacheTier: headers.get("x-strata-cache-tier") ?? "",
    };
  },

  queryPrometheusRangeWithMeta: async (
    params: URLSearchParams
  ): Promise<PrometheusQueryWithMeta> => {
    const { data, headers } = await fetchJSONWithHeaders<PrometheusQueryResponse>(
      `/api/v1/query_range?${params}`
    );
    return {
      data,
      cacheStatus: headers.get("x-strata-cache") ?? "",
      cacheTier: headers.get("x-strata-cache-tier") ?? "",
    };
  },

  getCacheStats: (tenant?: string) => {
    const q = tenant ? `?tenant=${encodeURIComponent(tenant)}` : "";
    return fetchJSON<CacheStatsResponse>(`/v1/cache/stats${q}`);
  },

  getGuardianHealth: (params: URLSearchParams) =>
    fetchJSON<GuardianHealthResponse>(`/v1/guardian/health?${params}`),

  getGuardianTopology: (params: URLSearchParams) =>
    fetchJSON<GuardianTopologyResponse>(`/v1/guardian/topology?${params}`),

  getGuardianEvents: (params: URLSearchParams) =>
    fetchJSON<GuardianEventsResponse>(`/v1/guardian/events?${params}`),

  guardianOverview: () =>
    fetchJSON<GuardianOverview>("/v1/guardian/overview"),

  getQuota: () => fetchJSON<QuotaDashboardResponse>("/v1/quota"),

  getRecordingRuleGroups: () =>
    fetchJSON<RecordingRulesResponse>("/v1/rules"),

  getRecordingRuleStatus: () =>
    fetchJSON<RecordingRulesStatus>("/v1/rules/status"),

  getRecordingRuleGroup: (partition: string, group: string) =>
    fetchText(`/v1/rules/${encodeURIComponent(partition)}/${encodeURIComponent(group)}`),

  putRecordingRuleGroup: (partition: string, group: string, body: string) =>
    fetchJSONText<unknown>(
      `/v1/rules/${encodeURIComponent(partition)}/${encodeURIComponent(group)}`,
      "PUT",
      body
    ),

  deleteRecordingRuleGroup: (partition: string, group: string) =>
    fetchJSON<unknown>(
      `/v1/rules/${encodeURIComponent(partition)}/${encodeURIComponent(group)}`,
      "DELETE"
    ),

  evaluateRecordingRuleGroup: (partition: string, group: string) => {
    const params = new URLSearchParams({ partition, group });
    return fetchJSON<unknown>(`/v1/rules/evaluate?${params}`, "POST");
  },

  // ── Proxy Endpoints ─────────────────────────────────────────────────────────
  getProxyEndpoints: (params?: URLSearchParams) => {
    const query = params?.toString();
    return fetchJSON<ProxyEndpointsResponse>(
      `/v1/proxy/endpoints${query ? `?${query}` : ""}`
    );
  },

  // ── Federation Catalog ──────────────────────────────────────────────────────
  getFederationStatus: () => fetchJSON<FederationStatus>("/v1/federation/status"),

  getFederationTargets: (params: URLSearchParams) =>
    fetchJSON<FederationTargetsResponse>(`/v1/federation/targets?${params}`),

  // Generic native API GET used by dashboard table widgets.
  getNativeJSON: <T>(path: string) => fetchJSON<T>(path),

  // ── Guardian Synthetic Probes ───────────────────────────────────────────────
  getProbes: (params?: URLSearchParams) => {
    const query = params?.toString();
    return fetchJSON<ProbesResponse>(
      `/v1/guardian/probes${query ? `?${query}` : ""}`
    );
  },

  // ── SLOs ───────────────────────────────────────────────────────────────────
  listSLOs: (params?: URLSearchParams) => {
    const query = params?.toString();
    return fetchJSON<SLOListResponse>(`/v1/slos${query ? `?${query}` : ""}`);
  },

  getSLO: (id: string, params?: URLSearchParams) => {
    const query = params?.toString();
    return fetchJSON<SLOView>(`/v1/slos/${encodeURIComponent(id)}${query ? `?${query}` : ""}`);
  },

  getSLOSeries: (id: string, params: URLSearchParams) => {
    const query = params.toString();
    return fetchJSON<SLOSeries>(`/v1/slos/${encodeURIComponent(id)}/series${query ? `?${query}` : ""}`);
  },

  createSLO: (slo: SLO, params?: URLSearchParams) => {
    const query = params?.toString();
    return fetchJSONBody<SLO>(`/v1/slos${query ? `?${query}` : ""}`, "POST", slo);
  },

  updateSLO: (id: string, slo: SLO, params?: URLSearchParams) => {
    const query = params?.toString();
    return fetchJSONBody<SLO>(
      `/v1/slos/${encodeURIComponent(id)}${query ? `?${query}` : ""}`,
      "PUT",
      slo
    );
  },

  deleteSLO: (id: string, params?: URLSearchParams) => {
    const query = params?.toString();
    return fetchJSON<{ status: string; id: string }>(
      `/v1/slos/${encodeURIComponent(id)}${query ? `?${query}` : ""}`,
      "DELETE"
    );
  },

  listSLOSuggestions: (params?: URLSearchParams) => {
    const query = params?.toString();
    return fetchJSON<SLOSuggestionListResponse>(
      `/v1/slos/suggestions${query ? `?${query}` : ""}`
    );
  },

  dismissSLOSuggestion: (key: string, params?: URLSearchParams) => {
    const query = params?.toString();
    return fetchJSONBody<{ status: string; key: string }>(
      `/v1/slos/suggestions/dismiss${query ? `?${query}` : ""}`,
      "POST",
      { key }
    );
  },

  // ── Tempo search & TraceQL metrics ─────────────────────────────────────────
  searchTraces: (params: URLSearchParams) =>
    fetchJSON<TempoSearchResponse>(`/api/search?${params}`),

  queryTempoMetricsRange: (params: URLSearchParams) =>
    fetchJSON<TempoQueryRangeResponse>(`/api/metrics/query_range?${params}`),

  // ── Loki range search ───────────────────────────────────────────────────────
  queryLokiRange: (params: URLSearchParams) =>
    fetchJSON<LokiQueryResponse>(`/loki/api/v1/query_range?${params}`),

  // ── Service Discovery ────────────────────────────────────────────────────────
  discoverServices: (params: URLSearchParams) =>
    fetchJSON<ServiceDiscoveryResponse>(`/v1/services/discover?${params}`),

  suggestServices: (params: URLSearchParams) =>
    fetchJSON<{ suggestions: string[] }>(`/v1/services/suggest?${params}`),

  // ── Loki ─────────────────────────────────────────────────────────────────────
  lokiLabels: (params: URLSearchParams) =>
    fetchJSON<{ status: string; data: string[] }>(`/loki/api/v1/labels?${params}`),

  lokiLabelValues: (label: string, params: URLSearchParams) =>
    fetchJSON<{ status: string; data: string[] }>(
      `/loki/api/v1/label/${encodeURIComponent(label)}/values?${params}`
    ),

  lokiVolumeRange: (params: URLSearchParams) =>
    fetchJSON<unknown>(`/loki/api/v1/index/volume_range?${params}`),

  lokiStats: (params: URLSearchParams) =>
    fetchJSON<unknown>(`/loki/api/v1/index/stats?${params}`),

  // ── Sentinel alerts ─────────────────────────────────────────────────────────
  getAlerts: (params: URLSearchParams) =>
    fetchJSON<AlertListResponse>(`/v1/alerts?${params}`),

  getAlertInventory: (tenant: string, partition: string) =>
    fetchJSON<AlertInventoryResponse>(
      `/v1/alerts/inventory?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`
    ),

  getAlert: (tenant: string, partition: string, fingerprint: string) =>
    fetchJSON<Alert>(
      `/v1/alerts/${encodeURIComponent(fingerprint)}?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`
    ),

  ackAlert: (tenant: string, partition: string, fingerprint: string, acked = true) =>
    fetchJSON<Alert>(
      `/v1/alerts/${encodeURIComponent(fingerprint)}/ack?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`,
      acked ? "POST" : "DELETE"
    ),

  getSilences: (params: URLSearchParams) =>
    fetchJSON<SilenceListResponse>(`/v1/alerts/silences?${params}`),

  createSilence: (tenant: string, partition: string, silence: Partial<Silence>) =>
    fetchJSONBody<Silence>(
      `/v1/alerts/silences?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`,
      "POST",
      silence
    ),

  deleteSilence: (tenant: string, partition: string, id: string) =>
    fetchJSON<{ status: string }>(
      `/v1/alerts/silences/${encodeURIComponent(tenant)}/${encodeURIComponent(partition)}/${encodeURIComponent(id)}`,
      "DELETE"
    ),

  getAlertCapabilities: (tenant: string, partition: string) =>
    fetchJSON<Capabilities>(
      `/v1/alerts/capabilities?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`
    ),

  getSources: (params: URLSearchParams) =>
    fetchJSON<SourceListResponse>(`/v1/alerts/sources?${params}`),

  getAWSPolicy: (params: URLSearchParams) =>
    fetchJSON<AWSPolicy>(`/v1/alerts/sources/aws/policy?${params}`),

  putAWSPolicy: (params: URLSearchParams, policy: AWSPolicy) =>
    fetchJSONBody<{ status: string; policy: AWSPolicy }>(
      `/v1/alerts/sources/aws/policy?${params}`,
      "PUT",
      policy
    ),

  getGCPPolicy: (params: URLSearchParams) =>
    fetchJSON<GCPPolicy>(`/v1/alerts/sources/gcp/policy?${params}`),

  putGCPPolicy: (params: URLSearchParams, policy: GCPPolicy) =>
    fetchJSONBody<{ status: string; policy: GCPPolicy }>(
      `/v1/alerts/sources/gcp/policy?${params}`,
      "PUT",
      policy
    ),

  getGuardianPolicy: (params: URLSearchParams) =>
    fetchJSON<GuardianPolicy>(`/v1/alerts/sources/guardian/policy?${params}`),

  putGuardianPolicy: (params: URLSearchParams, policy: GuardianPolicy) =>
    fetchJSONBody<{ status: string; policy: GuardianPolicy }>(
      `/v1/alerts/sources/guardian/policy?${params}`,
      "PUT",
      policy
    ),

  getDelivery: (params: URLSearchParams) =>
    fetchJSON<DeliveryResponse>(`/v1/alerts/delivery?${params}`),

  createSubspaceAlert: (tenant: string, req: SubspaceRequest) =>
    fetchJSONBody<{ status: string; alert: Alert }>(
      `/v1/alerts/subspace?tenant=${encodeURIComponent(tenant)}`,
      "POST",
      req
    ),

  resolveSubspaceAlert: (tenant: string, id: string) =>
    fetchJSON<Alert>(
      `/v1/alerts/subspace/${encodeURIComponent(id)}/resolve?tenant=${encodeURIComponent(tenant)}`,
      "POST"
    ),

  getAlertRuleCost: (tenant: string) =>
    fetchJSON<{
      groups: { tenant: string; partition: string; group: string; interval: string; rules: number; evaluationsPerMonth: number; estimatedMonthlyUsd: number }[];
      estimatedMonthlyUsd: number;
      unitUsd: number;
    }>(`/v1/alerts/rules/cost?tenant=${encodeURIComponent(tenant)}`),

  getAlertRuleGroups: (tenant: string, partition: string) =>
    fetchJSON<AlertRuleGroupsResponse>(
      `/v1/alerts/rules?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`
    ),

  previewAlertRule: (
    tenant: string,
    partition: string,
    body: {
      kind?: string;
      spec?: AlertSpec;
      expr?: string;
      log?: LogRuleSpec;
      trace?: TraceRuleSpec;
    }
  ) =>
    fetchJSONBody<AlertPreviewResponse>(
      `/v1/alerts/rules/preview?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`,
      "POST",
      body
    ),

  compileAlertRule: (tenant: string, partition: string, spec: AlertSpec) =>
    fetchJSONBody<{ expr: string }>(
      `/v1/alerts/rules/compile?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`,
      "POST",
      { spec }
    ),

  getRoutingOverview: (tenant: string) =>
    fetchJSON<RoutingOverviewResponse>(
      `/v1/alerts/routing/overview?tenant=${encodeURIComponent(tenant)}`
    ),

  getAlertSummary: (tenant: string) =>
    fetchJSON<AlertSummaryResponse>(
      `/v1/alerts/summary?tenant=${encodeURIComponent(tenant)}`
    ),

  getAlertRuleGroup: (tenant: string, partition: string, group: string) =>
    fetchJSON<AlertRuleFile>(
      `/v1/alerts/rules/${encodeURIComponent(tenant)}/${encodeURIComponent(partition)}/${encodeURIComponent(group)}`
    ),

  putAlertRuleGroup: (
    tenant: string,
    partition: string,
    group: string,
    file: AlertRuleFile | string
  ) => {
    if (typeof file === "string") {
      return fetchJSONText<{ status: string }>(
        `/v1/alerts/rules/${encodeURIComponent(tenant)}/${encodeURIComponent(partition)}/${encodeURIComponent(group)}`,
        "PUT",
        file
      );
    }
    return fetchJSONBody<{ status: string }>(
      `/v1/alerts/rules/${encodeURIComponent(tenant)}/${encodeURIComponent(partition)}/${encodeURIComponent(group)}`,
      "PUT",
      file
    );
  },

  deleteAlertRuleGroup: (tenant: string, partition: string, group: string) =>
    fetchJSON<{ status: string }>(
      `/v1/alerts/rules/${encodeURIComponent(tenant)}/${encodeURIComponent(partition)}/${encodeURIComponent(group)}`,
      "DELETE"
    ),

  testAlertRuleGroup: (tenant: string, partition: string, group: string) =>
    fetchJSON<unknown>(
      `/v1/alerts/rules/test?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}&group=${encodeURIComponent(group)}`,
      "POST"
    ),

  resolveOnCall: (tenant: string, partition: string) =>
    fetchJSON<OnCallResolution>(
      `/v1/oncall/resolve?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`
    ),

  getRUMSummary: () =>
    fetchJSON<{
      from: string;
      to: string;
      summary: {
        pageViews: number;
        errorCount: number;
        errorRate: number;
        vitals: Record<string, { count: number; p50: number; p75: number; p95: number }>;
        topPages: { url: string; count: number }[];
      };
    }>("/v1/rum/summary"),

  getRejectedMetrics: (tenant: string, limit = 50) =>
    fetchJSON<{
      rejected: {
        tenant: string;
        metric: string;
        reason: string;
        mode: "rejected" | "accepted";
        count: number;
        firstSeen: string;
        lastSeen: string;
      }[];
    }>(`/v1/access/metrics/rejected?tenant=${encodeURIComponent(tenant)}&limit=${limit}`),

  getProfileServices: (partition?: string) =>
    fetchJSON<{ services: string[] }>(
      `/v1/profiles/services${partition ? `?partition=${encodeURIComponent(partition)}` : ""}`
    ),

  getProfileSummary: (partition?: string) =>
    fetchJSON<{
      summary: { service: string; type: string; partition?: string; date: string; count: number; bytes: number }[];
    }>(`/v1/profiles/summary${partition ? `?partition=${encodeURIComponent(partition)}` : ""}`),

  getProfileQuery: (params: { partition?: string; service?: string; type?: string; from?: string; to?: string }) => {
    const query = new URLSearchParams();
    for (const [key, value] of Object.entries(params)) if (value) query.set(key, value);
    return fetchJSON<{
      profiles: {
        id: string;
        partition?: string;
        bytes: number;
        createdAt: string;
        meta: { service: string; type: string; at: string; pod?: string; version?: string };
      }[];
    }>(`/v1/profiles/query?${query.toString()}`);
  },

  getProfileFlamegraph: (id: string, top = 200) =>
    fetchJSON<{ id: string; total: number; stacks: { stack: string; value: number }[] }>(
      `/v1/profiles/flamegraph?id=${encodeURIComponent(id)}&format=json&top=${top}`
    ),

  getProfileDiff: (id: string, diff: string, top = 200) =>
    fetchJSON<{
      currentId: string;
      baselineId: string;
      currentTotal: number;
      baselineTotal: number;
      stacks: { stack: string; current: number; baseline: number; delta: number }[];
    }>(
      `/v1/profiles/flamegraph?id=${encodeURIComponent(id)}&diff=${encodeURIComponent(diff)}&top=${top}`
    ),

  profileRawUrl: (id: string) => `/v1/profiles/flamegraph?id=${encodeURIComponent(id)}`,

  getBackupCatalog: () =>
    fetchJSON<{
      catalog: { component: string; rpo: number; rto: number; method: string; cadence: string }[];
      restoreOrder: string[];
    }>("/v1/backup/catalog"),

  getErrors: (tenant: string, partition: string, status?: string) =>
    fetchJSON<{ tenant: string; partition: string; issues: ErrorIssue[] }>(
      `/v1/errors?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}${
        status ? `&status=${encodeURIComponent(status)}` : ""
      }`
    ),

  getError: (id: string, tenant: string, partition: string) =>
    fetchJSON<ErrorIssue>(
      `/v1/errors/${encodeURIComponent(id)}?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`
    ),

  updateErrorStatus: (
    id: string,
    tenant: string,
    partition: string,
    body: { status: "open" | "resolved" | "ignored"; assignee?: string; release?: string }
  ) =>
    fetchJSONBody<ErrorIssue>(
      `/v1/errors/${encodeURIComponent(id)}/status?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`,
      "POST",
      body
    ),

  getOnCallSchedules: (tenant: string, partition: string) =>
    fetchJSON<OnCallScheduleList>(
      `/v1/oncall/schedules?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`
    ),

  putOnCallSchedule: (tenant: string, partition: string, schedule: OnCallSchedule) =>
    fetchJSONBody<OnCallSchedule>(
      `/v1/oncall/schedules/${encodeURIComponent(schedule.id)}?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`,
      "PUT",
      schedule
    ),

  importOnCallSchedules: (
    tenant: string,
    partition: string,
    body: { provider: string; baseUrl?: string; token?: string; dryRun?: boolean }
  ) =>
    fetchJSONBody<{
      provider: string;
      dryRun: boolean;
      imported: { id: string; name: string; created: boolean }[];
      skipped?: string[];
      schedules: OnCallSchedule[];
    }>(
      `/v1/oncall/import?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`,
      "POST",
      body
    ),

  deleteOnCallSchedule: (tenant: string, partition: string, id: string) =>
    fetchJSON<{ ok: boolean; id: string }>(
      `/v1/oncall/schedules/${encodeURIComponent(id)}?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`,
      "DELETE"
    ),

  getOnCallOverrides: (tenant: string, partition: string) =>
    fetchJSON<OnCallOverrideList>(
      `/v1/oncall/overrides?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`
    ),

  createOnCallOverride: (tenant: string, partition: string, override: OnCallOverride) =>
    fetchJSONBody<OnCallOverride>(
      `/v1/oncall/overrides?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`,
      "POST",
      override
    ),

  deleteOnCallOverride: (tenant: string, partition: string, id: string) =>
    fetchJSON<{ ok: boolean; id: string }>(
      `/v1/oncall/overrides/${encodeURIComponent(id)}?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`,
      "DELETE"
    ),

  getOnCallEscalations: (tenant: string, partition: string) =>
    fetchJSON<OnCallEscalationList>(
      `/v1/oncall/escalations?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`
    ),

  putOnCallEscalation: (tenant: string, partition: string, escalation: OnCallEscalation) =>
    fetchJSONBody<OnCallEscalation>(
      `/v1/oncall/escalations/${encodeURIComponent(escalation.id)}?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`,
      "PUT",
      escalation
    ),

  deleteOnCallEscalation: (tenant: string, partition: string, id: string) =>
    fetchJSON<{ ok: boolean; id: string }>(
      `/v1/oncall/escalations/${encodeURIComponent(id)}?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`,
      "DELETE"
    ),

  getReceivers: (params: URLSearchParams) =>
    fetchJSON<ReceiverConfig>(`/v1/alerts/receivers?${params}`),

  putReceivers: (params: URLSearchParams, config: ReceiverConfig) =>
    fetchJSONBody<{ status: string }>(`/v1/alerts/receivers?${params}`, "PUT", config),


  // ── Incidents ───────────────────────────────────────────────────────────────
  getIncidents: (params: URLSearchParams) =>
    fetchJSON<IncidentListResponse>(`/v1/incidents?${params}`),

  getIncident: (tenant: string, partition: string, id: string) =>
    fetchJSON<Incident>(
      `/v1/incidents/${encodeURIComponent(id)}?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`
    ),

  ackIncident: (tenant: string, partition: string, id: string) =>
    fetchJSON<Incident>(
      `/v1/incidents/${encodeURIComponent(id)}/ack?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`,
      "POST"
    ),

  unackIncident: (tenant: string, partition: string, id: string) =>
    fetchJSON<Incident>(
      `/v1/incidents/${encodeURIComponent(id)}/unack?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`,
      "POST"
    ),

  mitigateIncident: (
    tenant: string,
    partition: string,
    id: string,
    body: { note?: string; override?: boolean }
  ) =>
    fetchJSONBody<Incident>(
      `/v1/incidents/${encodeURIComponent(id)}/mitigate?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`,
      "POST",
      body
    ),

  resolveIncident: (tenant: string, partition: string, id: string, resolution: string) =>
    fetchJSONBody<Incident>(
      `/v1/incidents/${encodeURIComponent(id)}/resolve?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`,
      "POST",
      { resolution }
    ),

  reopenIncident: (tenant: string, partition: string, id: string) =>
    fetchJSON<Incident>(
      `/v1/incidents/${encodeURIComponent(id)}/reopen?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`,
      "POST"
    ),

  noteIncident: (tenant: string, partition: string, id: string, message: string) =>
    fetchJSONBody<Incident>(
      `/v1/incidents/${encodeURIComponent(id)}/notes?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`,
      "POST",
      { message }
    ),

  getAlertSets: (tenant: string, partition: string) =>
    fetchJSON<AlertSetListResponse>(
      `/v1/alert-sets?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`
    ),

  createAlertSet: (tenant: string, partition: string, set: AlertSet) =>
    fetchJSONBody<AlertSet>(
      `/v1/alert-sets?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`,
      "POST",
      set
    ),

  updateAlertSet: (tenant: string, partition: string, name: string, set: AlertSet) =>
    fetchJSONBody<AlertSet>(
      `/v1/alert-sets/${encodeURIComponent(name)}?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`,
      "PUT",
      set
    ),

  deleteAlertSet: (tenant: string, partition: string, name: string) =>
    fetchJSON<{ status: string }>(
      `/v1/alert-sets/${encodeURIComponent(name)}?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`,
      "DELETE"
    ),

  previewAlertSet: (tenant: string, partition: string, set: AlertSet) =>
    fetchJSONBody<{ matchedAlerts: number; groups: Array<Record<string, unknown>> }>(
      `/v1/alert-sets/preview?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`,
      "POST",
      set
    ),

  getIncidentPolicy: (tenant: string, partition: string) =>
    fetchJSON<IncidentPolicy>(
      `/v1/incident-policy?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`
    ),

  putIncidentPolicy: (tenant: string, partition: string, policy: IncidentPolicy) =>
    fetchJSONBody<IncidentPolicy>(
      `/v1/incident-policy?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`,
      "PUT",
      policy
    ),

  getIncidentPostmortem: (tenant: string, partition: string, id: string) =>
    fetchJSON<Postmortem>(
      `/v1/incidents/${encodeURIComponent(id)}/postmortem?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`
    ),

  updateIncidentPostmortem: (
    tenant: string,
    partition: string,
    id: string,
    markdown: string
  ) =>
    fetchJSONBody<Postmortem>(
      `/v1/incidents/${encodeURIComponent(id)}/postmortem?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`,
      "PUT",
      { markdown }
    ),

  analyzeIncidentPostmortem: (tenant: string, partition: string, id: string) =>
    fetchJSON<Postmortem>(
      `/v1/incidents/${encodeURIComponent(id)}/postmortem/analyze?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`,
      "POST"
    ),

  publishIncidentPostmortem: (tenant: string, partition: string, id: string) =>
    fetchJSON<Postmortem>(
      `/v1/incidents/${encodeURIComponent(id)}/postmortem/publish?tenant=${encodeURIComponent(tenant)}&partition=${encodeURIComponent(partition)}`,
      "POST"
    ),

  getPostmortemEngines: () =>
    fetchJSON<EngineListResponse>("/v1/postmortem-engines"),

  // ── Dashboards ───────────────────────────────────────────────────────────────
  listDashboards: (params: URLSearchParams) =>
    fetchJSON<{ dashboards: DashboardDocument[] }>(`/v1/dashboards?${params}`),

  getDashboard: (tenant: string, id: string) =>
    fetchJSON<DashboardDocument>(
      `/v1/dashboards/${encodeURIComponent(tenant)}/${encodeURIComponent(id)}`
    ),

  putDashboard: (tenant: string, id: string, doc: DashboardDocument, ifMatch?: string) => {
    const url = `/v1/dashboards/${encodeURIComponent(tenant)}/${encodeURIComponent(id)}`;
    return trackedFetch(url, {
      method: "PUT",
      headers: {
        "Content-Type": "application/json",
        Accept: "application/json",
        ...(ifMatch ? { "If-Match": ifMatch } : {}),
      },
      body: JSON.stringify(doc),
    }).then(async (res) => {
      const data = await res.json().catch(() => ({ error: `HTTP ${res.status}` }));
      if (!res.ok) throw new Error(data?.error ?? `HTTP ${res.status}`);
      return data as { status: string };
    });
  },

  deleteDashboard: (tenant: string, id: string) =>
    fetchJSON<{ status: string }>(
      `/v1/dashboards/${encodeURIComponent(tenant)}/${encodeURIComponent(id)}`,
      "DELETE"
    ),

  getDashboardVersions: (tenant: string, id: string) =>
    fetchJSON<{ versions: DashboardVersion[] }>(
      `/v1/dashboards/${encodeURIComponent(tenant)}/${encodeURIComponent(id)}/versions`
    ),

  importDashboards: (body: DashboardDocument | DashboardBundle, tenant?: string) => {
    const params = tenant ? `?tenant=${encodeURIComponent(tenant)}` : "";
    return fetchJSONBody<{ imported: number }>(`/v1/dashboards/import${params}`, "POST", body);
  },

  importDashboardsText: (text: string, tenant?: string, contentType = "application/json") => {
    const params = tenant ? `?tenant=${encodeURIComponent(tenant)}` : "";
    return trackedFetch(`/v1/dashboards/import${params}`, {
      method: "POST",
      headers: { "Content-Type": contentType, Accept: "application/json" },
      body: text,
    }).then(async (res) => {
      const data = await res.json().catch(() => ({ error: `HTTP ${res.status}` }));
      if (!res.ok) throw new Error(data?.error ?? `HTTP ${res.status}`);
      return data as { imported: number };
    });
  },

  dashboardDownloadURL: (tenant: string, id: string, format: "json" | "yaml") =>
    `/v1/dashboards/${encodeURIComponent(tenant)}/${encodeURIComponent(id)}?format=${format}&download=1`,

  exportDashboards: (params: URLSearchParams) =>
    `/v1/dashboards/export?${params}`,

  // ── Atlas capacity management (P0-32) ──────────────────────────────────────
  getAtlasPools: () => fetchJSON<AtlasPool[]>("/v1/atlas/pools"),
  getAtlasPoolSets: () => fetchJSON<AtlasPoolSet[]>("/v1/atlas/poolsets"),
  getAtlasWorkloads: () => fetchJSON<AtlasWorkload[]>("/v1/atlas/workloads"),
  getAtlasPlan: (tenant: string, partition: string, service: string) =>
    fetchJSON<AtlasPlan>(
      `/v1/atlas/plans/${encodeURIComponent(tenant)}/${encodeURIComponent(partition)}/${encodeURIComponent(service)}`
    ),
  getAtlasDecision: (
    tenant: string,
    partition: string,
    service: string,
    epoch?: number
  ) =>
    fetchJSON<AtlasPlan["trace"]>(
      `/v1/atlas/decisions/${encodeURIComponent(tenant)}/${encodeURIComponent(partition)}/${encodeURIComponent(service)}${epoch ? `?epoch=${epoch}` : ""}`
    ),
  listAtlasKeys: () => fetchJSON<AtlasVirtualKey[]>("/v1/atlas/keys"),
  createAtlasKey: (body: AtlasCreateKeyRequest) =>
    fetchJSONBody<AtlasVirtualKey>("/v1/atlas/keys", "POST", body),
  revokeAtlasKey: (tenant: string, keyId: string) =>
    fetchJSON<unknown>(
      `/v1/atlas/keys/${encodeURIComponent(tenant)}/${encodeURIComponent(keyId)}`,
      "DELETE"
    ),
  listAtlasEvents: (params?: URLSearchParams) =>
    fetchJSON<{ events: AtlasEvent[]; count: number }>(
      `/v1/atlas/events${params && params.toString() ? `?${params}` : ""}`
    ),
  simulateAtlas: (body: {
    tenant: string;
    partition: string;
    service: string;
    failPools?: string[];
    replicas?: number;
    freeze?: boolean;
  }) => fetchJSONBody<AtlasPlan>("/v1/atlas/simulate", "POST", body),
  drainAtlasPool: (pool: string, reason: string, ttl?: string) =>
    fetchJSONBody<unknown>(
      `/v1/atlas/pools/${encodeURIComponent(pool)}/drain`,
      "POST",
      { reason, ...(ttl ? { ttl } : {}) }
    ),
  restoreAtlasPool: (pool: string) =>
    fetchJSONBody<unknown>(
      `/v1/atlas/pools/${encodeURIComponent(pool)}/restore`,
      "POST",
      {}
    ),
  freezeAtlas: (reason: string, partition?: string) =>
    fetchJSONBody<unknown>("/v1/atlas/freeze", "POST", {
      reason,
      ...(partition ? { partition } : {}),
    }),
  unfreezeAtlas: (partition?: string) =>
    fetchJSONBody<unknown>("/v1/atlas/unfreeze", "POST", {
      ...(partition ? { partition } : {}),
    }),
};export interface ErrorIssue {
  id: string;
  tenant: string;
  partition?: string;
  service?: string;
  type: string;
  fingerprint: string;
  firstSeen: string;
  lastSeen: string;
  count: number;
  status: "open" | "resolved" | "ignored";
  owner?: string;
  assignee?: string;
  release?: string;
  regression?: boolean;
  resolvedAt?: string;
}


