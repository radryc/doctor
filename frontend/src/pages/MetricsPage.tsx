import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { useSearchParams } from "react-router-dom";
import {
  Activity,
  AlertTriangle,
  Check,
  Clock,
  Copy,
  Gauge,
  Loader2,
  RefreshCw,
  Search,
  Sparkles,
  X,
} from "lucide-react";
import { api } from "../api/client";
import { useConfig } from "../context/ConfigContext";
import { useTimeRange } from "../context/TimeRangeContext";
import { copyText } from "../lib/clipboard";
import { formatCacheHeaderBadge, type CacheBadge } from "../lib/cacheStats";
import MetricLineChart from "../components/charts/MetricLineChart";
import ChartExpandModal from "../components/charts/ChartExpandModal";
import { formatDateTimeFull } from "../components/charts/TimeSeriesChart";
import type { ChartDisplayMode } from "../components/charts/TimeSeriesChart";
import DataTable from "../components/ui/DataTable";
import Tabs from "../components/ui/Tabs";
import type {
  MetricLabelFilter,
  MetricPoint,
  MetricSeries,
  PrometheusMatrixResult,
  PrometheusQueryResponse,
  PrometheusSeriesMetric,
  PrometheusVectorResult,
} from "../types/api";

type ViewMode = "graph" | "table" | "json";
type QueryMode = "range" | "instant";
type StatusKind = "idle" | "loading" | "ok" | "error";
type MetricSource = "all" | "doctor" | "aws" | "gcp";

const METRIC_SOURCES: { value: MetricSource; label: string }[] = [
  { value: "all", label: "All sources" },
  { value: "doctor", label: "Doctor" },
  { value: "aws", label: "AWS" },
  { value: "gcp", label: "GCP" },
];

// The browser never receives the whole federated catalog: Cloud Monitoring
// alone exposes tens of thousands of metric names. The backend searches and
// limits before responding.
const METRIC_CATALOG_LIMIT = 300;

// Native and CloudWatch metric names are valid PromQL identifiers. GCP names
// contain dots/slashes, so they must be referenced through __name__.
const PROMQL_METRIC_NAME = /^[a-zA-Z_:][a-zA-Z0-9_:]*$/;

function metricQueryExpression(name: string): string {
  if (PROMQL_METRIC_NAME.test(name)) return name;
  const escaped = name.replaceAll("\\", "\\\\").replaceAll('"', '\\"');
  // Non-identifier names are Cloud Monitoring metrics today. Route explicitly
  // so the query does not fan out to every fallback backend.
  return `{__name__="${escaped}", source="gcp"}`;
}

function metricSourceFromParam(value: string | null): MetricSource {
  return value === "doctor" || value === "aws" || value === "gcp" ? value : "all";
}

const METRIC_HELPERS = [
  {
    group: "Doctor and HTTP",
    items: [
      { name: "doctor_component_up", hint: "1 when a Doctor component is reporting. Labels identify component, instance, partition, and build." },
      { name: "doctor_ingest_requests_accepted", hint: "Ingest requests accepted by source and result." },
      { name: "http_server_request_duration_count", hint: "HTTP request count by service, method, and status code." },
      { name: "http_server_request_duration_bucket", hint: "HTTP latency histogram buckets. Use histogram_quantile with sum by (le) for p95/p99." },
      { name: "http_server_request_body_size_bucket", hint: "Request body size histogram buckets. Aggregate with sum by (le) instead of plotting every label set." },
    ],
  },
  {
    group: "Guardian runtime",
    items: [
      { name: "guardian_runtime_partition_loads_total", hint: "Partition runtime reloads by source." },
      { name: "guardian_runtime_partition_intent_states_loaded_total", hint: "Intent states materialized during runtime loads." },
      { name: "guardian_dispatcher_writes_total", hint: "Dispatcher writes by partition/intent/result." },
      { name: "guardian_dispatcher_skipped_writes_total", hint: "Writes skipped because output did not change." },
      { name: "guardian_dispatcher_partition_status_current", hint: "Current partition status gauge." },
      { name: "guardian_dispatcher_intent_status_current", hint: "Current intent status gauge." },
      { name: "guardian_registry_pusher_info", hint: "Registry pusher identity (value always 1). Labels show pusher, provider, cluster, partition, and status." },
      { name: "guardian_registry_pusher_heartbeat_age_seconds", hint: "Seconds since the registry pusher last reported a heartbeat." },
    ],
  },
  {
    group: "MonoFS router and storage",
    items: [
      { name: "monofs_server_ops_total", hint: "Server operations by operation type." },
      { name: "monofs_server_read_bytes_total", hint: "Bytes read from MonoFS server paths." },
      { name: "monofs_server_ingest_bytes_total", hint: "Bytes written through MonoFS server paths." },
      { name: "monofs_router_guardian_upsert_files_total", hint: "Guardian upsert file count through the router." },
      { name: "monofs_router_guardian_upsert_bytes_total", hint: "Guardian upsert bytes through the router." },
      { name: "monofs_router_native_read_ops_total", hint: "Native router read operations." },
      { name: "monofs_logengine_query_duration_seconds", hint: "Log engine query latency histogram." },
      { name: "monofs_logengine_query_returned_records_total", hint: "Records returned by log engine queries." },
    ],
  },
  {
    group: "KVS",
    items: [
      { name: "kvs_active_keys", hint: "Current live key count." },
      { name: "kvs_write_files_total", hint: "Logical file writes by operation." },
      { name: "kvs_write_bytes_total", hint: "Raw blob bytes written." },
      { name: "kvs_read_ops_total", hint: "Read operations by operation type." },
      { name: "kvs_read_bytes_total", hint: "Bytes returned by reads." },
      { name: "kvs_pebble_batch_commits_total", hint: "Pebble batch commits by operation." },
    ],
  },
] as const;

const PREFERRED_METRIC_NAMES: string[] = [
  // High-frequency metrics first: they are the most likely to produce a
  // graphable series in a short default window.
  "guardian_results_executions",
  "guardian_reconciler_partition_executions",
  "guardian_pusher_task_executions",
  "guardian_dispatcher_writes_total",
  "monofs_server_ops_total",
  "monofs_router_guardian_upsert_bytes_total",
  "k8s_top_pod_cpu_usage_millicores",
  "doctor_ingest_requests_accepted",
  ...METRIC_HELPERS.flatMap((group) => group.items.map((item) => item.name)),
].filter((name, index, all) => all.indexOf(name) === index);

const QUICK_METRIC_ICONS = [Activity, Gauge, Clock, Sparkles, AlertTriangle] as const;
const QUICK_METRIC_TONES = ["sky", "emerald", "violet", "amber", "rose"] as const;

function metricHint(name: string): string {
  for (const group of METRIC_HELPERS) {
    const item = group.items.find((candidate) => candidate.name === name);
    if (item) return item.hint;
  }
  return "Live metric in the selected partition.";
}

const TONE_CLASS: Record<string, string> = {
  sky: "border-sky-500/30 bg-sky-500/10 text-sky-300",
  rose: "border-rose-500/30 bg-rose-500/10 text-rose-300",
  violet: "border-violet-500/30 bg-violet-500/10 text-violet-300",
  amber: "border-amber-500/30 bg-amber-500/10 text-amber-300",
  emerald: "border-emerald-500/30 bg-emerald-500/10 text-emerald-300",
};

function toISOStringOrEmpty(value: string): string {
  const date = new Date(value);
  return Number.isNaN(date.getTime()) ? "" : date.toISOString();
}

function metricLabel(metric: PrometheusSeriesMetric): string {
  const name = metric.__name__ || "";
  const labels = Object.entries(metric)
    .filter(([key]) => key !== "__name__")
    .sort(([left], [right]) => left.localeCompare(right));
  if (labels.length === 0) return name || "value";
  const renderedLabels = `{${labels.map(([key, value]) => `${key}="${value}"`).join(",")}}`;
  if (!name) return renderedLabels;
  return `${name}${renderedLabels}`;
}

function formatNumber(value: number): string {
  if (!Number.isFinite(value)) return "-";
  if (value === 0) return "0";
  if (Math.abs(value) >= 1000 || Math.abs(value) < 0.01) return value.toExponential(2);
  if (Math.abs(value) >= 100) return value.toFixed(1);
  return value.toFixed(3).replace(/\.?0+$/, "");
}

function histogramScalar(histogram?: { count?: string; sum?: string }): number | null {
  if (!histogram) return null;
  const count = Number(histogram.count);
  const sum = Number(histogram.sum);
  if (Number.isFinite(sum) && Number.isFinite(count) && count > 0) return sum / count;
  if (Number.isFinite(sum)) return sum;
  if (Number.isFinite(count)) return count;
  return null;
}

function histogramSummary(histogram?: { count?: string; sum?: string }): string {
  if (!histogram) return "histogram";
  const parts: string[] = [];
  if (histogram.count !== undefined) parts.push(`count=${histogram.count}`);
  if (histogram.sum !== undefined) parts.push(`sum=${histogram.sum}`);
  return parts.length > 0 ? `histogram(${parts.join(", ")})` : "histogram";
}

function matrixToSeries(result?: PrometheusMatrixResult[]): MetricSeries[] {
  if (!result) return [];
  return result
    .map((series) => {
      const points: MetricPoint[] = (series.values ?? []).map(([timestamp, value]) => ({
        timestamp: new Date(timestamp * 1000).toISOString(),
        value: Number(value),
        labels: series.metric,
      }));
      for (const [timestamp, histogram] of series.histograms ?? []) {
        const value = histogramScalar(histogram);
        if (value === null) continue;
        points.push({
          timestamp: new Date(timestamp * 1000).toISOString(),
          value,
          labels: series.metric,
        });
      }
      return {
        label: metricLabel(series.metric),
        labels: series.metric,
        points,
      };
    })
    .sort((left, right) => left.label.localeCompare(right.label));
}

/** Instant vectors become one-point series so bar and gauge views work too. */
function vectorToSeries(result?: PrometheusVectorResult[]): MetricSeries[] {
  if (!result) return [];
  return result
    .map((sample) => {
      const timestamp = sample.value?.[0] ?? sample.histogram?.[0];
      const value = sample.value
        ? Number(sample.value[1])
        : histogramScalar(sample.histogram?.[1]);
      const points: MetricPoint[] =
        timestamp !== undefined && value !== null && Number.isFinite(value)
          ? [
              {
                timestamp: new Date(timestamp * 1000).toISOString(),
                value,
                labels: sample.metric,
              },
            ]
          : [];
      return {
        label: metricLabel(sample.metric),
        labels: sample.metric,
        points,
      };
    })
    .sort((left, right) => left.label.localeCompare(right.label));
}

function resultStats(response: PrometheusQueryResponse | null) {
  if (!response) return { series: 0, samples: 0 };
  const data = response.data;
  if (data.resultType === "matrix") {
    return {
      series: data.result.length,
      samples: data.result.reduce(
        (total, series) => total + (series.values?.length ?? 0) + (series.histograms?.length ?? 0),
        0
      ),
    };
  }
  if (data.resultType === "vector") return { series: data.result.length, samples: data.result.length };
  return { series: 1, samples: 1 };
}

function metricLabelFields(metric: PrometheusSeriesMetric): Record<string, string> {
  const fields: Record<string, string> = {};
  for (const [key, value] of Object.entries(metric)) {
    if (key === "__name__") continue;
    fields[`label_${key}`] = value;
  }
  return fields;
}

function metricMatchesLabelFilters(
  metric: PrometheusSeriesMetric,
  filters: MetricLabelFilter[]
): boolean {
  return filters.every((filter) => metric[filter.key] === filter.value);
}

function tableRows(
  response: PrometheusQueryResponse | null,
  filters: MetricLabelFilter[] = []
): Record<string, unknown>[] {
  if (!response) return [];
  const data = response.data;
  if (data.resultType === "matrix") {
    return data.result
      .filter((series) => metricMatchesLabelFilters(series.metric, filters))
      .flatMap((series) => {
        const labels = metricLabelFields(series.metric);
        const metric = series.metric.__name__ ?? "";
        const rows = (series.values ?? []).map(([timestamp, value]) => ({
          time: new Date(timestamp * 1000).toLocaleString(),
          metric,
          series: metricLabel(series.metric),
          value: formatNumber(Number(value)),
          ...labels,
        }));
        for (const [timestamp, histogram] of series.histograms ?? []) {
          rows.push({
            time: new Date(timestamp * 1000).toLocaleString(),
            metric,
            series: metricLabel(series.metric),
            value: histogramSummary(histogram),
            ...labels,
          });
        }
        return rows;
      });
  }
  if (data.resultType === "vector") {
    return data.result
      .filter((sample) => metricMatchesLabelFilters(sample.metric, filters))
      .map((sample: PrometheusVectorResult) => ({
        time: new Date((sample.value?.[0] ?? sample.histogram?.[0] ?? 0) * 1000).toLocaleString(),
        metric: sample.metric.__name__ ?? "",
        series: metricLabel(sample.metric),
        value: sample.value
          ? formatNumber(Number(sample.value[1]))
          : histogramSummary(sample.histogram?.[1]),
        ...metricLabelFields(sample.metric),
      }));
  }
  return [
    {
      time: new Date(data.result[0] * 1000).toLocaleString(),
      metric: data.resultType,
      series: data.resultType,
      value: data.result[1],
    },
  ];
}

function tableColumns(
  response: PrometheusQueryResponse | null,
  filters: MetricLabelFilter[],
  onToggleLabel?: (key: string, value: string) => void
): { label: string; key: string; render?: (row: Record<string, unknown>) => ReactNode }[] {
  const columns: { label: string; key: string; render?: (row: Record<string, unknown>) => ReactNode }[] = [
    { label: "Time", key: "time" },
    { label: "Metric", key: "metric" },
  ];
  const data = response?.data;
  const labelKeys = new Set<string>();
  if (data && (data.resultType === "matrix" || data.resultType === "vector")) {
    for (const item of data.result) {
      for (const key of Object.keys(item.metric ?? {})) {
        if (key !== "__name__") labelKeys.add(key);
      }
    }
  }
  for (const key of [...labelKeys].sort()) {
    columns.push({
      label: key,
      key: `label_${key}`,
      render: (row) => {
        const value = String(row[`label_${key}`] ?? "");
        if (!value) return "–";
        const active = filters.some((filter) => filter.key === key && filter.value === value);
        return (
          <button
            type="button"
            className={"table-label-cell" + (active ? " is-active" : "")}
            title={`${key}="${value}"${onToggleLabel ? " — click to filter by this label" : ""}`}
            aria-pressed={active}
            disabled={!onToggleLabel}
            onClick={() => onToggleLabel?.(key, value)}
          >
            {value}
          </button>
        );
      },
    });
  }
  columns.push({ label: "Value", key: "value" });
  columns.push({ label: "Series", key: "series" });
  return columns;
}

function rangeLabel(from: string, to: string): string {
  const start = new Date(from).getTime();
  const end = new Date(to).getTime();
  if (Number.isNaN(start) || Number.isNaN(end) || end <= start) return "custom range";
  const minutes = Math.round((end - start) / 60_000);
  if (minutes < 60) return `last ${minutes}m`;
  if (minutes < 60 * 24) return `last ${minutes / 60}h`;
  return `last ${minutes / (60 * 24)}d`;
}

export default function MetricsPage() {
  const { config, loaded } = useConfig();
  const tr = useTimeRange();
  const [searchParams, setSearchParams] = useSearchParams();
  const initialized = useRef(false);
  const bootstrapped = useRef(false);
  // True once the user has explicitly run a query. Time-range refreshes only
  // re-run after that point; selecting a partition never auto-runs.
  const hasRun = useRef(false);
  const lastGlobalRange = useRef("");

  const [tenant, setTenant] = useState(searchParams.get("tenant") ?? config.default_tenant ?? "default");
  const [partition, setPartition] = useState(searchParams.get("partition") ?? "");
  const [metricIntent, setMetricIntent] = useState(searchParams.get("intent") ?? "");
  const [metricAsset, setMetricAsset] = useState(searchParams.get("asset") ?? "");
  const [intentValues, setIntentValues] = useState<string[]>([]);
  const [assetValues, setAssetValues] = useState<string[]>([]);
  const [partitions, setPartitions] = useState<string[]>([]);
  const [metricNames, setMetricNames] = useState<string[]>([]);
  // Native metric names used for quick cards and the automatic first graph.
  // Kept separate from the source-filtered catalog so a GCP/AWS selection does
  // not change what "live metrics in this partition" means.
  const [quickMetricNames, setQuickMetricNames] = useState<string[]>([]);
  const quickLoadSeq = useRef(0);
  const [metricTotal, setMetricTotal] = useState(0);
  const [metricTruncated, setMetricTruncated] = useState(false);
  const [metricPartial, setMetricPartial] = useState("");
  const [metricLoading, setMetricLoading] = useState(true);
  const [metricError, setMetricError] = useState("");
  const [metricsPreview, setMetricsPreview] = useState<{
    enforced: boolean;
    restricted: boolean;
    unrestricted: boolean;
    partitions?: string[];
  } | null>(null);

  useEffect(() => {
    api.getMetricsAccessPreview()
      .then(setMetricsPreview)
      .catch(() => setMetricsPreview(null));
  }, [tenant]);
  const [rejectedMetrics, setRejectedMetrics] = useState<
    {
      tenant: string;
      metric: string;
      reason: string;
      mode: "rejected" | "accepted";
      count: number;
      firstSeen: string;
      lastSeen: string;
    }[]
  >([]);
  useEffect(() => {
    api.getRejectedMetrics(tenant)
      .then((result) => setRejectedMetrics(result.rejected ?? []))
      .catch(() => setRejectedMetrics([]));
  }, [tenant]);
  const [rejectedOpen, setRejectedOpen] = useState(() => {
    try {
      return localStorage.getItem("strata.metrics.rejectedOpen") === "true";
    } catch {
      return false;
    }
  });
  const toggleRejected = () => {
    setRejectedOpen((open) => {
      try {
        localStorage.setItem("strata.metrics.rejectedOpen", String(!open));
      } catch {
        // storage can be disabled; the toggle still works for this session
      }
      return !open;
    });
  };
  const rejectedSummary = useMemo(() => {
    let records = 0;
    let accepted = 0;
    let rejected = 0;
    for (const row of rejectedMetrics) {
      records += row.count;
      if (row.mode === "rejected") rejected += 1;
      else accepted += 1;
    }
    return { records, accepted, rejected };
  }, [rejectedMetrics]);
  const [metricFilter, setMetricFilter] = useState("");
  const [metricSearch, setMetricSearch] = useState("");
  const [metricSource, setMetricSource] = useState<MetricSource>(() =>
    metricSourceFromParam(searchParams.get("source"))
  );
  const metricLoadSeq = useRef(0);
  const [selectedMetric, setSelectedMetric] = useState(searchParams.get("metric") ?? "");
  const [query, setQuery] = useState(searchParams.get("query") ?? searchParams.get("metric") ?? "");
  const [from, setFrom] = useState(() => tr.resolve().from.toISOString());
  const [to, setTo] = useState(() => tr.resolve().to.toISOString());
  const [step, setStep] = useState(searchParams.get("step") ?? "30s");
  const [mode, setMode] = useState<QueryMode>((searchParams.get("mode") as QueryMode) || "range");
  const [queryTimeout, setQueryTimeout] = useState(searchParams.get("timeout") ?? "");
  const [view, setView] = useState<ViewMode>("graph");
  const [chartExpanded, setChartExpanded] = useState(false);
  const [response, setResponse] = useState<PrometheusQueryResponse | null>(null);
  const [requestUrl, setRequestUrl] = useState("");
  const [rawJson, setRawJson] = useState("{}");
  const [statusKind, setStatusKind] = useState<StatusKind>("idle");
  const [statusMsg, setStatusMsg] = useState("Choose a quick start, a metric, or write a PromQL expression.");
  const [cacheBadge, setCacheBadge] = useState<CacheBadge | null>(null);
  const [copiedQuery, setCopiedQuery] = useState(false);
  const [showAdvanced, setShowAdvanced] = useState(false);
  const [chartMode, setChartMode] = useState<ChartDisplayMode>("line");
  const [labelFilters, setLabelFilters] = useState<MetricLabelFilter[]>([]);
  // Guards against out-of-order responses: a slower query for a previous time
  // window must not overwrite the result for the current one.
  const executeSeq = useRef(0);

  const loadMetricNames = useCallback(async (
    targetTenant = tenant,
    targetPartition = partition,
    rangeStart = from,
    rangeEnd = to,
    search = metricSearch,
    source = metricSource
  ) => {
    let end = new Date(rangeEnd);
    let start = new Date(rangeStart);
    if (Number.isNaN(end.getTime()) || Number.isNaN(start.getTime()) || end <= start) {
      end = new Date();
      start = new Date(end.getTime() - 60 * 60_000);
    }
    const params = new URLSearchParams({
      tenant: targetTenant,
      start: start.toISOString(),
      end: end.toISOString(),
      source,
      limit: String(METRIC_CATALOG_LIMIT),
    });
    if (targetPartition) params.set("partition", targetPartition);
    if (search.trim()) params.set("q", search.trim());

    const seq = ++metricLoadSeq.current;
    setMetricLoading(true);
    setMetricError("");
    try {
      const catalog = await api.getMetricCatalog(params);
      if (seq !== metricLoadSeq.current) return;
      const names = catalog.data ?? [];
      setMetricNames(names);
      setMetricTotal(catalog.total ?? names.length);
      setMetricTruncated(Boolean(catalog.truncated));
      setMetricPartial(catalog.partial ?? "");
    } catch (err) {
      if (seq !== metricLoadSeq.current) return;
      setMetricNames([]);
      setMetricTotal(0);
      setMetricTruncated(false);
      setMetricPartial("");
      setMetricError(err instanceof Error ? err.message : "Metric discovery failed");
    } finally {
      if (seq === metricLoadSeq.current) setMetricLoading(false);
    }
  }, [tenant, partition, from, to, metricSearch, metricSource]);

  // The quick-start cards and auto-selected graph always use native metrics.
  // This catalog is small and bounded, so it is fetched without a limit.
  const loadQuickMetricNames = useCallback(async (
    targetTenant = tenant,
    targetPartition = partition
  ) => {
    const params = new URLSearchParams({ tenant: targetTenant, source: "doctor" });
    if (targetPartition) params.set("partition", targetPartition);
    const seq = ++quickLoadSeq.current;
    try {
      const catalog = await api.getMetricCatalog(params);
      if (seq !== quickLoadSeq.current) return;
      setQuickMetricNames(catalog.data ?? []);
    } catch {
      if (seq !== quickLoadSeq.current) return;
      setQuickMetricNames([]);
    }
  }, [tenant, partition]);

  useEffect(() => {
    if (loaded && !initialized.current) {
      initialized.current = true;
      if (!searchParams.get("tenant") && config.default_tenant) setTenant(config.default_tenant);
    }
  }, [loaded, config.default_tenant, searchParams]);

  useEffect(() => {
    let cancelled = false;
    api
      .guardianOverview()
      .then((overview) => {
        if (cancelled) return;
        const names = overview.partitions?.map((p) => p.name).filter(Boolean) ?? [];
        setPartitions(names);
      })
      .catch(() => {});
    return () => {
      cancelled = true;
    };
  }, []);

  // Debounce the catalog search so typing does not hit the federated
  // providers on every keystroke.
  useEffect(() => {
    const timer = window.setTimeout(() => setMetricSearch(metricFilter.trim()), 300);
    return () => window.clearTimeout(timer);
  }, [metricFilter]);

  useEffect(() => {
    void loadMetricNames(tenant, partition, from, to, metricSearch, metricSource);
  }, [tenant, partition, from, to, metricSearch, metricSource, loadMetricNames]);

  useEffect(() => {
    void loadQuickMetricNames(tenant, partition);
  }, [tenant, partition, loadQuickMetricNames]);

  // Canonical identity filters are label dimensions on metric series.
  useEffect(() => {
    let cancelled = false;
    const params = new URLSearchParams({ tenant });
    if (partition) params.set("partition", partition);
    void Promise.all([
      api.getMetricLabelValues("guardian_intent", params).then((r) => r.data ?? []).catch(() => []),
      api.getMetricLabelValues("guardian_asset", params).then((r) => r.data ?? []).catch(() => []),
    ]).then(([intents, assets]) => {
      if (cancelled) return;
      setIntentValues(intents);
      setAssetValues(assets);
    });
    return () => {
      cancelled = true;
    };
  }, [tenant, partition]);

  // Augment the Guardian-derived partition list with partitions that actually
  // appear in telemetry, so the metrics picker works even when Guardian is not
  // reachable.
  useEffect(() => {
    api
      .getLogServices(config.default_tenant)
      .then((d) => {
        setPartitions((prev) => [...new Set([...prev, ...(d.partitions ?? [])])].sort());
      })
      .catch(() => {});
  }, [config.default_tenant]);

  useEffect(() => {
    const next = new URLSearchParams();
    if (tenant) next.set("tenant", tenant);
    if (partition) next.set("partition", partition);
    if (metricIntent) next.set("intent", metricIntent);
    if (metricAsset) next.set("asset", metricAsset);
    if (selectedMetric) next.set("metric", selectedMetric);
    if (query) next.set("query", query);
    if (step) next.set("step", step);
    next.set("mode", mode);
    next.set("source", metricSource);
    if (queryTimeout) next.set("timeout", queryTimeout);
    if (next.toString() !== searchParams.toString()) setSearchParams(next, { replace: true });
  }, [tenant, partition, metricIntent, metricAsset, selectedMetric, query, step, mode, metricSource, queryTimeout, searchParams, setSearchParams]);

  const execute = useCallback(
    async (
      expression: string,
      options?: {
        mode?: QueryMode;
        tenant?: string;
        partition?: string;
        intent?: string;
        asset?: string;
        from?: string;
        to?: string;
        step?: string;
        /** Keep the current label filters (time-range refresh of the same query). */
        keepFilters?: boolean;
      }
    ) => {
      const expr = expression.trim();
      if (!expr) {
        setStatusKind("idle");
        setStatusMsg("Enter a PromQL expression first.");
        return;
      }

      const nextMode = options?.mode ?? mode;
      const nextTenant = options?.tenant ?? tenant;
      const nextPartition = options?.partition ?? partition;
      const nextIntent = options?.intent ?? metricIntent;
      const nextAsset = options?.asset ?? metricAsset;
      const nextFrom = options?.from ?? from;
      const nextTo = options?.to ?? to;
      const nextStep = options?.step ?? step;

      const params = new URLSearchParams({ tenant: nextTenant, query: expr });
      if (nextPartition) params.set("partition", nextPartition);
      if (nextIntent) params.set("intent", nextIntent);
      if (nextAsset) params.set("asset", nextAsset);
      if (queryTimeout) params.set("timeout", queryTimeout);
      let url = "/api/v1/query";
      if (nextMode === "range") {
        const fromISO = toISOStringOrEmpty(nextFrom);
        const toISO = toISOStringOrEmpty(nextTo);
        if (fromISO) params.set("start", fromISO);
        if (toISO) params.set("end", toISO);
        params.set("step", nextStep.trim() || "30s");
        url = "/api/v1/query_range";
      } else {
        const toISO = toISOStringOrEmpty(nextTo);
        if (toISO) params.set("time", toISO);
      }

      setRequestUrl(`${url}?${params}`);
      if (!options?.keepFilters) setLabelFilters([]);
      setStatusKind("loading");
      setStatusMsg(
        queryTimeout
          ? `Executing PromQL query with a ${queryTimeout} timeout…`
          : "Executing PromQL query…"
      );
      if (nextMode === "instant") setView("table");
      hasRun.current = true;

      const seq = ++executeSeq.current;
      try {
        const { data, cacheStatus, cacheTier } =
          nextMode === "range"
            ? await api.queryPrometheusRangeWithMeta(params)
            : await api.queryPrometheusWithMeta(params);
        if (seq !== executeSeq.current) return;
        setResponse(data);
        setCacheBadge(formatCacheHeaderBadge(cacheStatus, cacheTier));
        setRawJson(JSON.stringify(data, null, 2));
        const nextStats = resultStats(data);
        setStatusKind("ok");
        setStatusMsg(
          `${data.data.resultType} result: ${nextStats.series} series, ${nextStats.samples} samples.`
        );
      } catch (err) {
        if (seq !== executeSeq.current) return;
        setResponse(null);
        setCacheBadge(null);
        const message = err instanceof Error ? err.message : "Query failed";
        setRawJson(JSON.stringify({ error: message }, null, 2));
        setStatusKind("error");
        setStatusMsg(
          /deadline exceeded|timed out|timeout/i.test(message)
            ? `${message} — choose a longer Timeout and run again.`
            : message
        );
      }
    },
    [mode, tenant, partition, metricIntent, metricAsset, from, to, step, queryTimeout]
  );

  // If the page was opened from a dashboard link with a query/metric, run it
  // once so the graph is populated without an extra click.
  useEffect(() => {
    if (bootstrapped.current) return;
    const initial = searchParams.get("query") ?? searchParams.get("metric") ?? "";
    if (!initial.trim()) return;
    bootstrapped.current = true;
    void execute(initial);
  }, [execute, searchParams]);

  // The global time picker owns the query window. Once the user has run a
  // query, changing the window re-runs it; before that, changing the range
  // only updates the form (no implicit fetch).
  useEffect(() => {
    const { from: globalFrom, to: globalTo } = tr.resolve();
    const key = `${globalFrom.getTime()}-${globalTo.getTime()}-${tr.refreshTick}`;
    if (!lastGlobalRange.current) {
      lastGlobalRange.current = key;
      return;
    }
    if (lastGlobalRange.current === key) return;
    lastGlobalRange.current = key;
    const nextFrom = globalFrom.toISOString();
    const nextTo = globalTo.toISOString();
    setFrom(nextFrom);
    setTo(nextTo);
    if (!hasRun.current) return;
    const expression = query.trim() || (selectedMetric ? metricQueryExpression(selectedMetric) : "");
    if (expression) void execute(expression, { from: nextFrom, to: nextTo, keepFilters: true });
  }, [tr, execute, query, selectedMetric]);

  const toggleLabelFilter = useCallback((key: string, value: string) => {
    setLabelFilters((previous) => {
      const exists = previous.some((filter) => filter.key === key && filter.value === value);
      if (exists) {
        return previous.filter((filter) => !(filter.key === key && filter.value === value));
      }
      // A label dimension can only have one value at a time, so choosing a
      // different value for an already-filtered key replaces that matcher
      // instead of stacking an impossible AND.
      return [...previous.filter((filter) => filter.key !== key), { key, value }];
    });
  }, []);

  const clearLabelFilters = useCallback(() => setLabelFilters([]), []);

  const filteredMetricNames = useMemo(() => {
    const needle = metricFilter.trim().toLowerCase();
    const names = needle
      ? metricNames.filter((name) => name.toLowerCase().includes(needle))
      : metricNames;
    return names.slice(0, METRIC_CATALOG_LIMIT);
  }, [metricNames, metricFilter]);

  const quickMetrics = useMemo(() => {
    // Quick-start cards run a bare metric name; GCP names are not valid
    // PromQL identifiers and stay in the catalog instead.
    const simpleNames = quickMetricNames.filter((name) => PROMQL_METRIC_NAME.test(name));
    const available = new Set(simpleNames);
    const preferred = PREFERRED_METRIC_NAMES.filter((name) => available.has(name));
    const preferredSet = new Set(preferred);
    const rest = simpleNames.filter((name) => !preferredSet.has(name));
    return [...preferred, ...rest].slice(0, 5);
  }, [quickMetricNames]);

  const stats = resultStats(response);
  const allGraphSeries = useMemo(() => {
    if (!response) return [];
    if (response.data.resultType === "matrix") return matrixToSeries(response.data.result);
    if (response.data.resultType === "vector") return vectorToSeries(response.data.result);
    return [];
  }, [response]);
  const graphSeries = useMemo(
    () =>
      labelFilters.length === 0
        ? allGraphSeries
        : allGraphSeries.filter((series) =>
            labelFilters.every((filter) => series.labels?.[filter.key] === filter.value)
          ),
    [allGraphSeries, labelFilters]
  );
  const hasGraphSeries = graphSeries.some((series) => series.points.length > 0);
  const rows = tableRows(response, labelFilters);
  const tableRowLimit = 2000;
  const visibleRows = rows.length > tableRowLimit ? rows.slice(0, tableRowLimit) : rows;
  const activeExpression = query.trim() || (selectedMetric ? metricQueryExpression(selectedMetric) : "");
  const currentRange = rangeLabel(from, to);
  const parsedFrom = new Date(from);
  const parsedTo = new Date(to);
  const chartFrom = Number.isNaN(parsedFrom.getTime()) ? new Date(Date.now() - 60 * 60_000) : parsedFrom;
  const chartTo = Number.isNaN(parsedTo.getTime()) ? new Date() : parsedTo;
  // When the user shifts into the past, "last 5m" is misleading — show the
  // actual window instead of implying the data is current.
  const rangeSummary =
    tr.mode === "absolute"
      ? `${formatDateTimeFull(chartFrom)} → ${formatDateTimeFull(chartTo)}`
      : currentRange;
  const activeDescription = selectedMetric
    ? metricHint(selectedMetric)
    : "Custom PromQL expression. Click a legend item to show only that series; click it again (or Ctrl/Cmd-click to toggle) to change the view.";
  const intentOptions = metricIntent && !intentValues.includes(metricIntent)
    ? [metricIntent, ...intentValues]
    : intentValues;
  const assetOptions = metricAsset && !assetValues.includes(metricAsset)
    ? [metricAsset, ...assetValues]
    : assetValues;
  const metricSourceLabel =
    METRIC_SOURCES.find((source) => source.value === metricSource)?.label ?? "All sources";

  const chooseMetric = (metricName: string) => {
    const expression = metricQueryExpression(metricName);
    setSelectedMetric(metricName);
    setQuery(expression);
    void execute(expression);
  };

  const changePartition = (nextPartition: string) => {
    setPartition(nextPartition);
    setMetricIntent("");
    setMetricAsset("");
  };

  const changeIntent = (nextIntent: string) => {
    setMetricIntent(nextIntent);
  };

  const changeAsset = (nextAsset: string) => {
    setMetricAsset(nextAsset);
  };

  const changeMode = (nextMode: QueryMode) => {
    setMode(nextMode);
  };

  const copyQuery = () => {
    if (!activeExpression) return;
    void copyText(activeExpression).then((ok) => {
      if (!ok) return;
      setCopiedQuery(true);
      window.setTimeout(() => setCopiedQuery(false), 1600);
    });
  };

  return (
    <div className="tab-panel">
      <div className="panel-header">
        <div className="panel-header__left">
          <h2>Metrics</h2>
          <p>
            {query
              ? `${partition || "all partitions"} · ${rangeSummary} · ${mode === "range" ? "range query" : "instant query"}`
              : "Explore live Prometheus-compatible metrics. Pick a partition to narrow the metric catalog and graphs."}
          </p>
        </div>
        <div className="xp-toolbar">
          <label className="filter-label">
            Source
            <select
              className="xp-select"
              value={metricSource}
              onChange={(event) => setMetricSource(event.target.value as MetricSource)}
              title="Which metric catalog to browse"
            >
              {METRIC_SOURCES.map((source) => (
                <option key={source.value} value={source.value}>{source.label}</option>
              ))}
            </select>
          </label>
          <label className="filter-label">
            Partition
            <select
              className="xp-select"
              value={partition}
              onChange={(event) => changePartition(event.target.value)}
            >
              <option value="">All partitions</option>
              {partitions.map((name) => (
                <option key={name} value={name}>{name}</option>
              ))}
            </select>
          </label>
          <label className="filter-label">
            Intent
            <select
              className="xp-select"
              value={metricIntent}
              onChange={(event) => changeIntent(event.target.value)}
            >
              <option value="">All</option>
              {intentOptions.map((intent) => (
                <option key={intent} value={intent}>{intent}</option>
              ))}
            </select>
          </label>
          <label className="filter-label">
            Asset
            <select
              className="xp-select"
              value={metricAsset}
              onChange={(event) => changeAsset(event.target.value)}
            >
              <option value="">All</option>
              {assetOptions.map((asset) => (
                <option key={asset} value={asset}>{asset}</option>
              ))}
            </select>
          </label>
          <button
            type="button"
            className="rounded-lg bg-accent-blue px-3.5 py-1.5 text-xs font-bold text-white transition-colors hover:bg-accent-blue/85 disabled:cursor-not-allowed disabled:opacity-50"
            onClick={() => {
              if (activeExpression) void execute(activeExpression);
            }}
            disabled={!activeExpression || statusKind === "loading"}
            title="Run the current query with the selected source, partition, and time range"
          >
            Run
          </button>
          <button
            type="button"
            className="xp-live-btn"
            onClick={() => {
              void loadMetricNames(tenant, partition);
              void loadQuickMetricNames(tenant, partition);
              if (!hasRun.current) return;
              const expression = query.trim() || (selectedMetric ? metricQueryExpression(selectedMetric) : "");
              if (expression) void execute(expression, { keepFilters: true });
            }}
            disabled={metricLoading}
            title="Reload the metric catalog and refresh the current query"
          >
            {metricLoading ? <Loader2 size={12} className="animate-spin" /> : <RefreshCw size={12} />}
            {metricLoading ? "Loading…" : "Refresh"}
          </button>
        </div>
      </div>

      <div className="flex flex-1 min-h-0 flex-col gap-5 overflow-y-auto p-5">
        {metricsPreview?.enforced && metricsPreview.restricted && (metricsPreview.partitions?.length ?? 0) === 0 && (
          <div className="flex items-center gap-3 rounded-xl border border-amber-500/30 bg-amber-500/10 px-4 py-3 text-sm text-amber-200">
            <AlertTriangle size={16} className="shrink-0" />
            <span>Metrics are not available for your identity. Ask an administrator for a <code>metrics</code> grant on a partition.</span>
          </div>
        )}
        {metricsPreview?.enforced && (metricsPreview.partitions?.length ?? 0) > 0 && (
          <div className="rounded-xl border border-dark-600 bg-dark-800 px-4 py-2 text-xs text-gray-400">
            Metrics are scoped to: <span className="font-mono text-gray-200">{(metricsPreview.partitions ?? []).join(", ")}</span>
          </div>
        )}
        {metricsPreview && !metricsPreview.enforced && (
          <div className="rounded-xl border border-sky-500/20 bg-sky-500/5 px-4 py-2 text-xs text-sky-200">
            Metrics ACL is in observe mode. Queries are not filtered yet.
          </div>
        )}
        {metricError && (
          <div className="flex items-center gap-3 rounded-xl border border-rose-500/30 bg-rose-500/10 px-4 py-3 text-sm text-rose-300">
            <AlertTriangle size={16} className="shrink-0" />
            <span className="min-w-0 flex-1">Could not load metric names: {metricError}</span>
            <button
              type="button"
              className="shrink-0 rounded-md border border-rose-400/40 px-2.5 py-1 text-xs font-semibold hover:bg-rose-500/10"
              onClick={() => void loadMetricNames(tenant, partition)}
            >
              Retry
            </button>
          </div>
        )}

        <section>
          <div className="mb-2 flex items-center gap-2">
            <Sparkles size={14} className="text-amber-300" />
            <h3 className="text-[11px] font-bold uppercase tracking-[0.14em] text-gray-500">
              Quick metrics
            </h3>
            <span className="text-[10px] text-gray-600">
              {partition || "all partitions"} · {quickMetrics.length} suggested · {metricSourceLabel}
            </span>
          </div>
          {quickMetrics.length === 0 ? (
            <div className="rounded-xl border border-dark-600 bg-dark-800 px-4 py-3 text-xs text-gray-500">
              {metricLoading
                ? "Discovering metrics with data…"
                : quickMetricNames.length > 0
                  ? "Quick cards show native/CloudWatch identifiers only — pick a metric from the catalog below."
                  : "No metrics with data found for this partition in the last 24h."}
            </div>
          ) : (
            <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 xl:grid-cols-3 2xl:grid-cols-5">
              {quickMetrics.map((metricName, index) => {
                const Icon = QUICK_METRIC_ICONS[index % QUICK_METRIC_ICONS.length];
                const tone = QUICK_METRIC_TONES[index % QUICK_METRIC_TONES.length];
                return (
                  <button
                    key={metricName}
                    type="button"
                    onClick={() => chooseMetric(metricName)}
                    className="group rounded-xl border border-dark-600 bg-dark-800 p-3 text-left transition-colors hover:border-accent-blue/50 hover:bg-dark-700"
                    title={`Query ${metricName}`}
                  >
                    <span className={`inline-flex h-7 w-7 items-center justify-center rounded-lg border ${TONE_CLASS[tone]}`}>
                      <Icon size={14} />
                    </span>
                    <span className="mt-2 block truncate font-mono text-[11px] font-semibold text-gray-100">{metricName}</span>
                    <span className="mt-0.5 block truncate text-[11px] text-gray-500">{metricHint(metricName)}</span>
                  </button>
                );
              })}
            </div>
          )}
        </section>

        <div className="grid grid-cols-1 gap-4 xl:grid-cols-[320px_minmax(0,1fr)]">
          <aside className="flex min-h-[320px] flex-col overflow-hidden rounded-xl border border-dark-600 bg-dark-800">
            <div className="flex items-center justify-between gap-2 border-b border-dark-600 px-4 py-3">
              <div>
                <h3 className="text-sm font-semibold text-gray-100">Metric catalog</h3>
                <p className="mt-0.5 text-[11px] text-gray-500">
                  {metricLoading
                    ? "Discovering metrics…"
                    : `${metricNames.length}${metricTruncated ? ` of ${metricTotal}` : ""} metric${
                        metricTotal === 1 ? "" : "s"
                      } · ${metricSourceLabel}`}
                </p>
              </div>
              {metricLoading && <Loader2 size={15} className="animate-spin text-gray-500" />}
            </div>
            <div className="relative border-b border-dark-600 p-3">
              <Search size={13} className="pointer-events-none absolute left-5 top-1/2 -translate-y-1/2 text-gray-500" />
              <input
                type="text"
                value={metricFilter}
                onChange={(event) => setMetricFilter(event.target.value)}
                placeholder="Search metric names… (e.g. guardian_, run.)"
                className="w-full rounded-lg border border-dark-600 bg-dark-900 py-1.5 pl-8 pr-3 text-xs text-gray-200 placeholder:text-gray-600 focus:border-accent-blue focus:outline-none focus:ring-1 focus:ring-accent-blue/40"
              />
              {metricTruncated && (
                <p className="mt-1.5 text-[10px] leading-relaxed text-gray-600">
                  Showing the first {metricNames.length} of {metricTotal} names — refine the search or pick a
                  source to narrow the catalog.
                </p>
              )}
              {metricPartial && (
                <p className="mt-1.5 text-[10px] leading-relaxed text-amber-300/90" title={metricPartial}>
                  Some sources failed: {metricPartial}
                </p>
              )}
            </div>

            <div className="min-h-0 flex-1 overflow-y-auto p-2">
              {metricLoading && metricNames.length === 0 ? (
                <div className="flex items-center gap-2 px-2 py-6 text-xs text-gray-500">
                  <Loader2 size={13} className="animate-spin" /> Loading metrics…
                </div>
              ) : filteredMetricNames.length === 0 ? (
                <div className="space-y-3 px-1 py-2">
                  <p className="text-xs leading-relaxed text-gray-500">
                    {metricNames.length === 0
                      ? "No live metric names found in the last 24h."
                      : "No metric names match this filter."}
                  </p>
                  <details className="rounded-lg border border-dark-600 bg-dark-900/60 p-2" open={metricNames.length === 0}>
                    <summary className="cursor-pointer text-[11px] font-bold uppercase tracking-wide text-gray-500">
                      Known useful metrics
                    </summary>
                    <div className="mt-2 space-y-2">
                      {METRIC_HELPERS.map((group) => (
                        <div key={group.group}>
                          <div className="mb-1 text-[10px] font-bold uppercase tracking-wide text-gray-600">
                            {group.group}
                          </div>
                          {group.items.map((item) => (
                            <button
                              key={item.name}
                              type="button"
                              className="block w-full rounded-md px-2 py-1.5 text-left hover:bg-dark-700"
                              onClick={() => chooseMetric(item.name)}
                              title={item.hint}
                            >
                              <code className="block truncate text-[11px] text-gray-300">{item.name}</code>
                              <span className="block truncate text-[10px] text-gray-600">{item.hint}</span>
                            </button>
                          ))}
                        </div>
                      ))}
                    </div>
                  </details>
                </div>
              ) : (
                filteredMetricNames.map((metricName) => (
                  <button
                    key={metricName}
                    type="button"
                    onClick={() => chooseMetric(metricName)}
                    title={`Query ${metricName}`}
                    className={`block w-full truncate rounded-md px-2.5 py-2 text-left font-mono text-[11px] transition-colors ${
                      selectedMetric === metricName
                        ? "bg-accent-blue/15 text-sky-200"
                        : "text-gray-400 hover:bg-dark-700 hover:text-gray-200"
                    }`}
                  >
                    {metricName}
                  </button>
                ))
              )}
            </div>
          </aside>

          <section className="min-w-0 space-y-4">
            <form
              className="rounded-xl border border-dark-600 bg-dark-800 p-4"
              onSubmit={(event) => {
                event.preventDefault();
                void execute(activeExpression);
              }}
            >
              <div className="mb-2 flex flex-wrap items-center justify-between gap-2">
                <label htmlFor="metrics-expression" className="text-sm font-semibold text-gray-100">
                  PromQL expression
                </label>
                <div className="flex items-center gap-2">
                  <label
                    className="filter-label"
                    title="Default queries stop after 15 seconds. Choose a longer timeout for expensive range queries."
                  >
                    Timeout
                    <select
                      className="xp-select"
                      value={queryTimeout}
                      onChange={(event) => setQueryTimeout(event.target.value)}
                    >
                      <option value="">15s</option>
                      <option value="60s">1m</option>
                      <option value="120s">2m</option>
                      <option value="300s">5m</option>
                    </select>
                  </label>
                  <button
                    type="button"
                    className="xp-live-btn"
                    onClick={copyQuery}
                    disabled={!activeExpression}
                    title="Copy the current expression"
                  >
                    {copiedQuery ? <Check size={12} /> : <Copy size={12} />}
                    {copiedQuery ? "Copied" : "Copy"}
                  </button>
                  <button
                    type="button"
                    className="xp-live-btn"
                    onClick={() => setShowAdvanced((value) => !value)}
                  >
                    {showAdvanced ? "Hide options" : "Options"}
                  </button>
                  <button type="submit" className="rounded-lg bg-accent-blue px-3.5 py-1.5 text-xs font-bold text-white transition-colors hover:bg-accent-blue/85">
                    Run query
                  </button>
                </div>
              </div>
              <textarea
                id="metrics-expression"
                className="min-h-[72px] w-full resize-y rounded-lg border border-dark-600 bg-dark-900 px-3 py-2 font-mono text-xs leading-relaxed text-gray-200 placeholder:text-gray-600 focus:border-accent-blue focus:outline-none focus:ring-1 focus:ring-accent-blue/40"
                value={query}
                onChange={(event) => {
                  setQuery(event.target.value);
                  setSelectedMetric("");
                }}
                placeholder='e.g. sum(rate(http_requests_total[5m]))'
                spellCheck={false}
              />

              {showAdvanced && (
                <div className="mt-3 flex flex-wrap items-end gap-3 border-t border-dark-600 pt-3">
                  <div className="flex items-center gap-1" role="group" aria-label="Query mode">
                    <button
                      type="button"
                      className={"xp-preset" + (mode === "range" ? " xp-active" : "")}
                      onClick={() => changeMode("range")}
                    >
                      Range
                    </button>
                    <button
                      type="button"
                      className={"xp-preset" + (mode === "instant" ? " xp-active" : "")}
                      onClick={() => changeMode("instant")}
                    >
                      Instant
                    </button>
                  </div>
                  <label className="filter-label">
                    Step
                    <input value={step} onChange={(event) => setStep(event.target.value)} disabled={mode === "instant"} />
                  </label>
                  <span className="text-[11px] text-gray-500">
                    Window follows the global time picker in the top bar.
                  </span>
                </div>
              )}

              <div className={`mt-3 flex flex-wrap items-center gap-2 text-xs ${statusKind === "error" ? "text-rose-300" : statusKind === "ok" ? "text-emerald-300" : "text-gray-500"}`}>
                <span>{statusMsg}</span>
                {cacheBadge && statusKind === "ok" && (
                  <span
                    className={`inline-flex items-center rounded-full border px-2 py-0.5 text-[10px] font-semibold uppercase tracking-wide ${
                      cacheBadge.tone === "prefetch"
                        ? "border-emerald-400/50 bg-emerald-500/15 text-emerald-300"
                        : cacheBadge.tone === "cached"
                          ? "border-sky-400/50 bg-sky-500/15 text-sky-300"
                          : "border-slate-500/40 bg-slate-500/10 text-slate-300"
                    }`}
                  >
                    {cacheBadge.label}
                  </span>
                )}
              </div>
            </form>

            <div className="overflow-hidden rounded-xl border border-dark-600 bg-dark-800">
              <div className="flex flex-wrap items-center gap-3 border-b border-dark-600 px-4 py-2.5">
                <Tabs
                  className="s-tabs--flush"
                  items={[
                    { key: "graph", label: "Graph" },
                    { key: "table", label: "Table" },
                    { key: "json", label: "JSON" },
                  ] as const}
                  value={view}
                  onChange={setView}
                  ariaLabel="Metric result view"
                />
                <div className="flex flex-1 flex-wrap items-center justify-end gap-1.5">
                  <span className="pill">series: {stats.series}</span>
                  <span className="pill">samples: {stats.samples}</span>
                  {response?.data.resultType && <span className="pill">type: {response.data.resultType}</span>}
                  {labelFilters.length > 0 && (
                    <span className="pill">
                      filtered: {response?.data.resultType === "matrix" ? `${graphSeries.length}/${allGraphSeries.length}` : `${rows.length}`}
                    </span>
                  )}
                  <span className="pill">step: {step}</span>
                  <span className="pill">{formatDateTimeFull(chartFrom)} → {formatDateTimeFull(chartTo)}</span>
                </div>
              </div>

              {labelFilters.length > 0 && (
                <div className="metric-active-filters metric-active-filters--panel" aria-label="Active label filters">
                  <span className="metric-active-filters__label">Filtered by</span>
                  {labelFilters.map((filter) => (
                    <button
                      key={`${filter.key}=${filter.value}`}
                      type="button"
                      className="metric-filter-chip"
                      title={`Remove filter ${filter.key}="${filter.value}"`}
                      onClick={() => toggleLabelFilter(filter.key, filter.value)}
                    >
                      <span className="metric-filter-chip__key">{filter.key}</span>=<span>{filter.value}</span>
                      <X size={10} />
                    </button>
                  ))}
                  <button type="button" className="metric-active-filters__clear" onClick={clearLabelFilters}>
                    Clear all
                  </button>
                </div>
              )}

              <div className="min-h-[340px] p-4">
                {statusKind === "loading" ? (
                  <div className="flex h-[300px] items-center justify-center gap-2 text-xs text-gray-500">
                    <Loader2 size={15} className="animate-spin" /> Running query…
                  </div>
                ) : !response ? (
                  <div className="flex h-[300px] flex-col items-center justify-center gap-2 rounded-lg border border-dashed border-dark-600 bg-dark-900/40 px-6 text-center">
                    <Activity size={22} className="text-gray-600" />
                    <p className="text-sm font-medium text-gray-300">Nothing plotted yet</p>
                    <p className="max-w-md text-xs leading-relaxed text-gray-500">
                      Select a source and partition, pick a quick metric or a name from the catalog, then press Run.
                      Nothing is queried until you run it.
                    </p>
                  </div>
                ) : view === "graph" ? (
                  hasGraphSeries ? (
                    <MetricLineChart
                      series={graphSeries}
                      metricName={activeExpression}
                      onExpand={() => setChartExpanded(true)}
                      from={chartFrom}
                      to={chartTo}
                      step={step}
                      description={activeDescription}
                      displayMode={chartMode}
                      onDisplayModeChange={setChartMode}
                      labelFilters={labelFilters}
                      onToggleLabel={toggleLabelFilter}
                      totalSeries={allGraphSeries.length}
                      labelSeries={allGraphSeries}
                    />
                  ) : labelFilters.length > 0 && allGraphSeries.length > 0 ? (
                    <div className="flex h-[300px] flex-col items-center justify-center gap-2 text-center">
                      <p className="text-sm font-medium text-gray-300">No series match the selected labels</p>
                      <p className="max-w-md text-xs leading-relaxed text-gray-500">
                        {allGraphSeries.length} series were returned, but none carry every selected label value.
                      </p>
                      <button
                        type="button"
                        className="rounded-md border border-dark-600 px-3 py-1.5 text-xs font-semibold text-gray-300 hover:bg-dark-700"
                        onClick={clearLabelFilters}
                      >
                        Clear label filters
                      </button>
                    </div>
                  ) : (
                    <div className="flex h-[300px] flex-col items-center justify-center gap-2 text-center">
                      <p className="text-sm font-medium text-gray-300">No graphable series</p>
                      <p className="max-w-md text-xs leading-relaxed text-gray-500">
                        The query returned {stats.series} series without numeric samples. Try another query or widen the
                        time range and run it again.
                      </p>
                    </div>
                  )
                ) : view === "table" ? (
                  <DataTable
                    title={`Samples${rows.length > tableRowLimit ? ` (first ${tableRowLimit} of ${rows.length})` : ""}${labelFilters.length > 0 ? " · filtered by labels" : ""}`}
                    columns={tableColumns(response, labelFilters, toggleLabelFilter)}
                    rows={visibleRows}
                  />
                ) : (
                  <pre className="max-h-[520px] overflow-auto rounded-lg bg-dark-900 p-3 text-[11px] leading-relaxed text-gray-300">
                    {rawJson}
                  </pre>
                )}
              </div>

              {requestUrl && (
                <details className="border-t border-dark-600 px-4 py-2 text-[11px] text-gray-500">
                  <summary className="cursor-pointer select-none hover:text-gray-300">Request details</summary>
                  <a className="mt-1 block break-all font-mono text-sky-300 hover:text-sky-200" href={requestUrl} target="_blank" rel="noreferrer">
                    GET {requestUrl}
                  </a>
                </details>
              )}
            </div>
            <ChartExpandModal
              open={chartExpanded}
              title={activeExpression || "Metric chart"}
              description={activeDescription}
              series={graphSeries}
              queries={activeExpression ? [activeExpression] : []}
              from={chartFrom}
              to={chartTo}
              displayMode={chartMode}
              maxSeries={30}
              labelFilters={labelFilters}
              onToggleLabel={toggleLabelFilter}
              onClose={() => setChartExpanded(false)}
            />
          </section>
        </div>
      </div>
      {rejectedMetrics.length > 0 && (
        <section className="mt-4 rounded-lg border border-amber-500/30 bg-amber-500/5">
          <button
            type="button"
            className="flex w-full items-center justify-between gap-3 px-4 py-2 text-left"
            aria-expanded={rejectedOpen}
            onClick={toggleRejected}
          >
            <span className="flex min-w-0 flex-wrap items-center gap-2">
              <span className="text-sm font-semibold text-amber-200">Unscoped / rejected series</span>
              <span className="text-[10px] text-amber-200/70">
                {rejectedMetrics.length} producer{rejectedMetrics.length === 1 ? "" : "s"} ·{" "}
                {rejectedSummary.records.toLocaleString()} records
                {rejectedSummary.rejected > 0 && ` · ${rejectedSummary.rejected} rejected`}
                {rejectedSummary.accepted > 0 && ` · ${rejectedSummary.accepted} accepted`}
              </span>
            </span>
            <span className="shrink-0 text-[10px] font-medium text-amber-200/80">
              {rejectedOpen ? "Hide" : "Show"}
            </span>
          </button>
          {rejectedOpen && (
          <div className="px-4 pb-4">
          <p className="mt-1 text-xs text-amber-200/70">
            These metric records have no <code className="mx-1 rounded bg-amber-500/10 px-1">guardian.partition</code>
            (or <code className="mx-1 rounded bg-amber-500/10 px-1">guardian_partition</code>)
            OTLP resource attribute. <strong>accepted</strong> rows are stored (permissive
            mode) but cannot be scoped by the metrics ACL; <strong>rejected</strong> rows were
            dropped. Fix the producer, not this table: k8s-top reads the pod&apos;s
            <code className="mx-1 rounded bg-amber-500/10 px-1">guardian.partition</code>
            label; custom exporters must attach the same resource attribute.
          </p>
          <div className="mt-3 max-h-56 overflow-auto">
            <table className="w-full text-[12px]">
              <thead className="sticky top-0 z-10 bg-slate-950">
                <tr className="border-b border-amber-500/20 text-left text-[10px] uppercase tracking-wide text-amber-200/60">
                  <th className="bg-slate-950 px-2 py-1">Metric</th>
                  <th className="bg-slate-950 px-2 py-1">Tenant</th>
                  <th className="bg-slate-950 px-2 py-1">Reason</th>
                  <th className="bg-slate-950 px-2 py-1">Mode</th>
                  <th className="bg-slate-950 px-2 py-1">Count</th>
                  <th className="bg-slate-950 px-2 py-1">Last seen</th>
                </tr>
              </thead>
              <tbody>
                {rejectedMetrics.map((row) => (
                  <tr key={`${row.tenant}-${row.metric}-${row.reason}`} className="border-t border-amber-500/10 text-amber-100/80">
                    <td className="px-2 py-1 font-mono">{row.metric}</td>
                    <td className="px-2 py-1">{row.tenant}</td>
                    <td className="px-2 py-1">{row.reason}</td>
                    <td className="px-2 py-1">
                      <span className={`rounded px-1.5 py-0.5 text-[10px] ${row.mode === "rejected" ? "bg-rose-500/20 text-rose-200" : "bg-amber-500/20 text-amber-200"}`}>
                        {row.mode}
                      </span>
                    </td>
                    <td className="px-2 py-1">{row.count}</td>
                    <td className="px-2 py-1">{new Date(row.lastSeen).toLocaleString()}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
          </div>
          )}
        </section>
      )}
    </div>
  );
}
