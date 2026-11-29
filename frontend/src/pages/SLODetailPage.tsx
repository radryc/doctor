import { useCallback, useEffect, useMemo, useState } from "react";
import { Link, useParams, useSearchParams } from "react-router-dom";
import {
  ArrowLeft,
  ArrowUpRight,
  Clock,
  Pencil,
  RefreshCw,
  Target,
  TriangleAlert,
} from "lucide-react";
import type { EChartsCoreOption } from "echarts/core";
import { api } from "../api/client";
import EChart from "../components/charts/EChart";
import SLOObjectiveModal from "../components/slo/SLOObjectiveModal";
import { useConfig } from "../context/ConfigContext";
import { useChartTheme } from "../lib/chartTheme";
import type { Incident } from "../types/incidents";
import type { SLO, SLOSeries, SLOView } from "../types/slo";
import "./slos.css";

type RangeKey = "24h" | "7d" | "28d";

const RANGES: Record<RangeKey, { label: string; hours: number; step: string }> = {
  "24h": { label: "24h", hours: 24, step: "5m" },
  "7d": { label: "7d", hours: 24 * 7, step: "30m" },
  "28d": { label: "28d", hours: 24 * 28, step: "2h" },
};

function stateClass(state?: string): string {
  switch (state) {
    case "healthy":
      return "slo-state slo-state--ok";
    case "fast_burn":
    case "exhausted":
      return "slo-state slo-state--err";
    case "slow_burn":
      return "slo-state slo-state--warn";
    case "no_data":
      return "slo-state slo-state--muted";
    default:
      return "slo-state";
  }
}

function percent(value?: number, digits = 3): string {
  if (value === undefined || !Number.isFinite(value)) return "–";
  return `${(value * 100).toFixed(digits)}%`;
}

function shortTime(value?: string | null): string {
  if (!value) return "—";
  return new Date(value).toLocaleString();
}

function durationBetween(from: string, to?: string | null): string {
  const end = to ? new Date(to).getTime() : Date.now();
  const ms = end - new Date(from).getTime();
  if (!Number.isFinite(ms) || ms < 0) return "—";
  const minutes = Math.floor(ms / 60_000);
  if (minutes < 60) return `${minutes}m`;
  const hours = Math.floor(minutes / 60);
  const rem = minutes % 60;
  return hours < 48 ? `${hours}h ${rem}m` : `${Math.floor(hours / 24)}d ${hours % 24}h`;
}

function matchesService(incident: Incident, service?: string): boolean {
  const needle = (service || "").trim().toLowerCase();
  if (!needle) return false;
  const haystacks = [
    incident.groupKey,
    incident.title,
    ...((incident.memberAlerts ?? []).map((alert) => alert.labels?.service ?? "")),
    ...((incident.memberAlerts ?? []).map((alert) => alert.labels?.alertname ?? "")),
  ];
  return haystacks.some((value) => (value || "").toLowerCase().includes(needle));
}

export default function SLODetailPage() {
  const { id = "" } = useParams();
  const [params] = useSearchParams();
  const { config } = useConfig();
  const theme = useChartTheme();
  const tenant = params.get("tenant") || config.default_tenant || "default";
  const partition =
    params.get("partition") || config.default_partition || "default";
  const [range, setRange] = useState<RangeKey>("24h");
  const [view, setView] = useState<SLOView | null>(null);
  const [series, setSeries] = useState<SLOSeries | null>(null);
  const [incidents, setIncidents] = useState<Incident[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const [editing, setEditing] = useState(false);

  const load = useCallback(async () => {
    if (!id || !partition) return;
    setLoading(true);
    setError("");
    const to = new Date();
    const from = new Date(to.getTime() - RANGES[range].hours * 3600_000);
    const seriesParams = new URLSearchParams({
      tenant,
      partition,
      from: from.toISOString(),
      to: to.toISOString(),
      step: RANGES[range].step,
    });
    const sloParams = new URLSearchParams({ tenant, partition });
    try {
      const [sloResult, seriesResult, incidentResult] = await Promise.all([
        api.getSLO(id, sloParams),
        api.getSLOSeries(id, seriesParams),
        api
          .getIncidents(new URLSearchParams({ tenant, partition }))
          .catch(() => ({ incidents: [] as Incident[], returned: 0 })),
      ]);
      setView(sloResult);
      setSeries(seriesResult);
      setIncidents(incidentResult.incidents ?? []);
    } catch (e: unknown) {
      setError(e instanceof Error ? e.message : "Failed to load SLO");
    } finally {
      setLoading(false);
    }
  }, [id, partition, range, tenant]);

  useEffect(() => {
    void load();
  }, [load]);

  const windowIncidents = useMemo(() => {
    if (!series) return [];
    const from = new Date(series.from).getTime();
    const to = new Date(series.to).getTime();
    const now = Date.now();
    return incidents
      .filter((incident) => {
        const opened = new Date(incident.openedAt).getTime();
        const closed = incident.resolvedAt
          ? new Date(incident.resolvedAt).getTime()
          : now;
        return opened <= to && closed >= from;
      })
      .sort(
        (a, b) =>
          new Date(a.openedAt).getTime() - new Date(b.openedAt).getTime()
      );
  }, [incidents, series]);

  const service = view?.slo.service || view?.slo.sli.service;
  const status = view?.status;
  const objective = series?.objective ?? view?.slo.objective ?? 99;
  const latestPoint = series?.points?.[series.points.length - 1];

  const incidentMarks = useMemo(() => {
    if (!series || windowIncidents.length === 0) return undefined;
    return {
      silent: true,
      label: { show: false },
      itemStyle: { color: "rgba(238,95,84,0.12)" },
      data: windowIncidents.map((incident) => [
        { xAxis: incident.openedAt },
        { xAxis: incident.resolvedAt ?? series.to },
      ]),
    };
  }, [series, windowIncidents]);

  const sliOption = useMemo<EChartsCoreOption>(() => {
    const points = series?.points ?? [];
    const yMin = Math.max(0, Math.floor(objective - 5));
    return {
      animation: false,
      grid: { left: 52, right: 18, top: 18, bottom: 34 },
      tooltip: {
        trigger: "axis",
        confine: true,
        backgroundColor: theme.elevated,
        borderColor: theme.borderStrong,
        textStyle: { color: theme.text, fontSize: 11 },
        formatter: (raw: unknown) => {
          const paramsList = Array.isArray(raw) ? raw : [raw];
          const first = paramsList[0] as { dataIndex?: number } | undefined;
          const point = points[first?.dataIndex ?? -1];
          if (!point) return "";
          return [
            `<strong>${new Date(point.t).toLocaleString()}</strong>`,
            `SLI ${percent(point.sli)}`,
            `good ${Math.round(point.good)} / valid ${Math.round(point.valid)}`,
            `failed ${Math.round(point.bad)}`,
            `burn ${point.burn.toFixed(2)}x`,
          ].join("<br/>");
        },
      },
      xAxis: {
        type: "time",
        axisLabel: { color: theme.muted, fontSize: 10 },
        axisLine: { lineStyle: { color: theme.border } },
        splitLine: { show: false },
      },
      yAxis: {
        type: "value",
        min: yMin,
        max: 100,
        axisLabel: { formatter: "{value}%", color: theme.muted, fontSize: 10 },
        splitLine: { lineStyle: { color: theme.grid } },
      },
      series: [
        {
          name: "SLI",
          type: "line",
          showSymbol: false,
          connectNulls: false,
          lineStyle: { width: 2, color: theme.green },
          itemStyle: { color: theme.green },
          areaStyle: { color: "rgba(0,195,105,0.10)" },
          data: points.map((point) => [
            point.t,
            point.sli === undefined ? null : Number((point.sli * 100).toFixed(3)),
          ]),
          markLine: {
            silent: true,
            symbol: "none",
            lineStyle: { color: theme.amber, type: "dashed", width: 1 },
            label: {
              formatter: `objective ${objective}%`,
              color: theme.amber,
              fontSize: 10,
            },
            data: [{ yAxis: objective }],
          },
          markArea: incidentMarks,
        },
      ],
    };
  }, [series, objective, theme, incidentMarks]);

  const failuresOption = useMemo<EChartsCoreOption>(() => {
    const points = series?.points ?? [];
    return {
      animation: false,
      grid: { left: 52, right: 18, top: 18, bottom: 34 },
      tooltip: {
        trigger: "axis",
        confine: true,
        backgroundColor: theme.elevated,
        borderColor: theme.borderStrong,
        textStyle: { color: theme.text, fontSize: 11 },
        formatter: (raw: unknown) => {
          const paramsList = Array.isArray(raw) ? raw : [raw];
          const first = paramsList[0] as { dataIndex?: number } | undefined;
          const point = points[first?.dataIndex ?? -1];
          if (!point) return "";
          return [
            `<strong>${new Date(point.t).toLocaleString()}</strong>`,
            `failed ${Math.round(point.bad)} of ${Math.round(point.valid)}`,
            `SLI ${percent(point.sli)}`,
            `burn ${point.burn.toFixed(2)}x`,
          ].join("<br/>");
        },
      },
      xAxis: {
        type: "time",
        axisLabel: { color: theme.muted, fontSize: 10 },
        axisLine: { lineStyle: { color: theme.border } },
        splitLine: { show: false },
      },
      yAxis: {
        type: "value",
        axisLabel: { color: theme.muted, fontSize: 10 },
        splitLine: { lineStyle: { color: theme.grid } },
      },
      series: [
        {
          name: "Failed checks",
          type: "bar",
          barMaxWidth: 18,
          itemStyle: { color: theme.red, borderRadius: [2, 2, 0, 0] },
          data: points.map((point) => [point.t, Math.round(point.bad)]),
          markArea: incidentMarks,
        },
      ],
    };
  }, [series, theme, incidentMarks]);

  if (!id || (!loading && !view && error)) {
    return (
      <div className="tab-panel slo-detail">
        <Link className="slo-back" to="/slos">
          <ArrowLeft size={13} /> Back to SLOs
        </Link>
        <div className="dash-error">{error || "SLO not found"}</div>
      </div>
    );
  }

  return (
    <div className="tab-panel slo-detail">
      <div className="slo-detail__head">
        <div>
          <Link className="slo-back" to="/slos">
            <ArrowLeft size={13} /> SLOs
          </Link>
          <h2>
            {view?.slo.name || id}
            {status?.state && (
              <span className={stateClass(status.state)}>{status.state}</span>
            )}
          </h2>
          <p>
            {partition} · {service || "all services"} · target{" "}
            {objective.toFixed(2)}% /{" "}
            {view?.slo.window || series?.window || "672h"}
          </p>
        </div>
        <div className="slo-detail__actions">
          <div className="slo-range">
            {(Object.keys(RANGES) as RangeKey[]).map((key) => (
              <button
                key={key}
                type="button"
                className={range === key ? "is-active" : ""}
                onClick={() => setRange(key)}
              >
                {RANGES[key].label}
              </button>
            ))}
          </div>
          <button
            className="slo-ghost"
            onClick={() => setEditing(true)}
            disabled={!view}
            title="Edit the objective and evaluation window"
          >
            <Pencil size={12} /> Edit objective
          </button>
          <button className="xp-live-btn" onClick={() => void load()} disabled={loading}>
            <RefreshCw size={12} className={loading ? "animate-spin" : ""} /> Refresh
          </button>
        </div>
      </div>

      <SLOObjectiveModal
        slo={editing ? view?.slo ?? null : null}
        tenant={tenant}
        partition={partition}
        onClose={() => setEditing(false)}
        onSaved={(updated: SLO) => {
          setView((current) => (current ? { ...current, slo: updated } : current));
          void load();
        }}
      />

      {error && <div className="dash-error">{error}</div>}

      <div className="slo-detail__cards">
        <article>
          <span>Current SLI</span>
          <strong>{percent(status?.sli ?? latestPoint?.sli)}</strong>
          <small>objective {objective.toFixed(2)}%</small>
        </article>
        <article>
          <span>Budget remaining</span>
          <strong>{percent(status?.budgetRemaining, 1)}</strong>
          <small>{status?.partial ? "partial window" : "rolling window"}</small>
        </article>
        <article>
          <span>Burn rate</span>
          <strong>{status ? `${status.burnFast.toFixed(2)}x` : "–"}</strong>
          <small>
            {status ? `fast ${status.burnFast.toFixed(2)}x · slow ${status.burnSlow.toFixed(2)}x` : "pending"}
          </small>
        </article>
        <article>
          <span>Last evaluated</span>
          <strong>{status ? new Date(status.evaluatedAt).toLocaleTimeString() : "–"}</strong>
          <small>{status?.error || (status?.state ?? "pending")}</small>
        </article>
      </div>

      <section className="slo-chart">
        <header>
          <h3>
            <Target size={15} /> Availability by {RANGES[range].label === "24h" ? "hour" : "bucket"}
          </h3>
          <span>
            {series?.points.length ?? 0} buckets · step {series?.step || RANGES[range].step} ·
            shaded bands are incidents
          </span>
        </header>
        {series?.points.length ? (
          <div className="slo-chart__body">
            <EChart option={sliOption} ariaLabel="SLO availability over time" />
          </div>
        ) : (
          <div className="xp-empty">
            {loading ? "Loading samples…" : "No samples in this range yet."}
          </div>
        )}
      </section>

      <section className="slo-chart">
        <header>
          <h3>
            <TriangleAlert size={15} /> Failed checks per bucket
          </h3>
          <span>which bucket contributed the errors</span>
        </header>
        {series?.points.length ? (
          <div className="slo-chart__body slo-chart__body--short">
            <EChart option={failuresOption} ariaLabel="Failed checks per bucket" />
          </div>
        ) : (
          <div className="xp-empty">No samples in this range yet.</div>
        )}
      </section>

      <section className="slo-timeline">
        <header>
          <h3>
            <Clock size={15} /> Incidents in this range
          </h3>
          <span>{windowIncidents.length} overlapping</span>
        </header>
        {windowIncidents.length === 0 ? (
          <div className="xp-empty">No incidents overlap the selected range.</div>
        ) : (
          <ol>
            {windowIncidents.map((incident) => {
              const related = matchesService(incident, service);
              return (
                <li key={incident.id} className={related ? "is-related" : ""}>
                  <span className="slo-timeline__dot" />
                  <div className="slo-timeline__body">
                    <div className="slo-timeline__title">
                      <Link
                        to={`/incidents/${encodeURIComponent(incident.id)}?partition=${encodeURIComponent(incident.partition)}`}
                      >
                        {incident.title || incident.set} <ArrowUpRight size={11} />
                      </Link>
                      <span className={`slo-state ${incident.state === "resolved" ? "slo-state--ok" : "slo-state--err"}`}>
                        {incident.state}
                      </span>
                      {related && <span className="slo-timeline__related">related</span>}
                    </div>
                    <p>
                      {shortTime(incident.openedAt)} →{" "}
                      {incident.resolvedAt ? shortTime(incident.resolvedAt) : "ongoing"} ·{" "}
                      {durationBetween(incident.openedAt, incident.resolvedAt)} ·{" "}
                      {incident.severity}
                    </p>
                  </div>
                </li>
              );
            })}
          </ol>
        )}
      </section>
    </div>
  );
}
