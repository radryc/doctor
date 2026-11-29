import { useCallback, useEffect, useState } from "react";
import { Activity, Brain, Database, RefreshCw, Zap } from "lucide-react";
import { api } from "../api/client";
import type { CacheStatsResponse } from "../types/api";
import {
  driftStateTone,
  formatCacheBytes,
  formatPercent,
  formatSavedDuration,
} from "../lib/cacheStats";
import "./quota.css";
import "./cache.css";

export default function CacheStatsPage() {
  const [data, setData] = useState<CacheStatsResponse | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const [tenantFilter, setTenantFilter] = useState("");

  const load = useCallback(() => {
    setLoading(true);
    setError("");
    api
      .getCacheStats(tenantFilter.trim() || undefined)
      .then(setData)
      .catch((err) =>
        setError(err instanceof Error ? err.message : "Failed to load cache telemetry")
      )
      .finally(() => setLoading(false));
  }, [tenantFilter]);

  useEffect(() => {
    void load();
    const timer = window.setInterval(() => void load(), 15_000);
    return () => window.clearInterval(timer);
  }, [load]);

  const l1 = data?.tiers?.l1;
  const l2 = data?.tiers?.l2;
  const l1Ratio = l1 && l1.maxBytes > 0 ? Math.min(1, l1.usedBytes / l1.maxBytes) : 0;
  const l2Ratio = l2 && l2.maxBytes > 0 ? Math.min(1, l2.usedBytes / l2.maxBytes) : 0;
  const driftTone = driftStateTone(data?.driftState ?? "HEALTHY");
  const habit = data?.brains?.habit;
  const eventLlm = data?.brains?.event_llm;

  return (
    <div className="tab-panel cache-page">
      <div className="panel-header">
        <div className="panel-header__left">
          <h2>Metric Cache &amp; Self-Learning Prefetch</h2>
          <p>
            {loading && !data
              ? "Loading cache & prefetch telemetry…"
              : data
                ? `Mode: ${data.mode} · LLM: ${data.llmMode} · Store: ${data.store} · Budget: ${data.activeBudget}/cycle`
                : "Cache telemetry unavailable."}
          </p>
        </div>
        <div className="xp-toolbar">
          <input
            type="text"
            className="xp-search"
            placeholder="Filter tenant…"
            value={tenantFilter}
            onChange={(e) => setTenantFilter(e.target.value)}
          />
          {data && (
            <span className={`cache-badge cache-badge--${driftTone}`}>
              {data.driftState}
            </span>
          )}
          <button className="xp-live-btn" onClick={load} disabled={loading}>
            <RefreshCw size={12} className={loading ? "animate-spin" : ""} /> Refresh
          </button>
        </div>
      </div>

      {error && <div className="quota-error">{error}</div>}

      {data && (
        <>
          <div className="quota-summary">
            <div className="quota-card">
              <div className="quota-card__label">Overall Hit Rate (15m)</div>
              <div className="quota-card__value">{formatPercent(data.window15m.overallHitRate)}</div>
              <div className="quota-card__sub">
                {data.window15m.hitsNormal + data.window15m.hitsPrefetch} hits / {data.window15m.misses} misses
              </div>
            </div>
            <div className="quota-card">
              <div className="quota-card__label">Prefetch Precision</div>
              <div className="quota-card__value">{formatPercent(data.window15m.prefetchPrecision)}</div>
              <div className="quota-card__sub">
                {data.window15m.hitsPrefetch} used · {data.window15m.expiredUnused} expired
              </div>
            </div>
            <div className="quota-card">
              <div className="quota-card__label">Saved Latency (15m)</div>
              <div className="quota-card__value">{formatSavedDuration(data.window15m.savedLatencyMs)}</div>
              <div className="quota-card__sub">
                Waste: {formatSavedDuration(data.window15m.wastedLatencyMs)}
              </div>
            </div>
            <div className="quota-card">
              <div className="quota-card__label">L1 RAM Cache</div>
              <div className="quota-card__value">
                {l1?.enabled ? formatCacheBytes(l1.usedBytes) : "Disabled"}
              </div>
              <div className="quota-card__sub">
                {l1?.enabled
                  ? `${l1.entries} entries · ${Math.round(l1Ratio * 100)}% of ${formatCacheBytes(l1.maxBytes)}`
                  : "Set PREFETCH_CACHE_L1_MAX_MB"}
              </div>
            </div>
            <div className="quota-card">
              <div className="quota-card__label">L2 Shared Cache</div>
              <div className="quota-card__value">
                {l2?.enabled ? formatCacheBytes(l2.usedBytes) : "Off (L1 Only)"}
              </div>
              <div className="quota-card__sub">
                {l2?.enabled
                  ? `${l2.backend ?? "valkey"} · ${Math.round(l2Ratio * 100)}% · ${l2.latencyMs ?? 0}ms`
                  : "Optional Valkey L2"}
              </div>
            </div>
          </div>

          <div className="quota-section">
            <div className="quota-section__header">
              <div>
                <h3>
                  <Brain size={13} className="inline mr-1" /> Two-Brain &amp; Drift Health
                </h3>
                <p>
                  Half-life: {data.halfLifeDays}d · Active budget: {data.activeBudget} · Model rev:{" "}
                  {data.modelRevision || "in-memory"}
                </p>
              </div>
              <span className={`cache-badge cache-badge--${driftTone}`}>{data.driftState}</span>
            </div>
            <div className="cache-brains">
              <div className="cache-brain-card">
                <div className="cache-brain-card__title">
                  <span>Brain 1 · Habit Engine</span>
                  <Zap size={13} />
                </div>
                <div className="cache-brain-card__metrics">
                  <div>
                    Issued<strong>{habit?.issued ?? 0}</strong>
                  </div>
                  <div>
                    Hits<strong>{habit?.hits ?? 0}</strong>
                  </div>
                  <div>
                    Precision<strong>{formatPercent(habit?.precision)}</strong>
                  </div>
                </div>
              </div>
              <div className="cache-brain-card">
                <div className="cache-brain-card__title">
                  <span>Brain 2 · Event LLM ({data.llmMode})</span>
                  <Activity size={13} />
                </div>
                <div className="cache-brain-card__metrics">
                  <div>
                    Issued<strong>{eventLlm?.issued ?? 0}</strong>
                  </div>
                  <div>
                    Hits<strong>{eventLlm?.hits ?? 0}</strong>
                  </div>
                  <div>
                    Precision<strong>{formatPercent(eventLlm?.precision)}</strong>
                  </div>
                </div>
              </div>
            </div>
            {data.driftEvents && data.driftEvents.length > 0 && (
              <div className="overflow-x-auto">
                <table className="quota-table">
                  <thead>
                    <tr>
                      <th>Time</th>
                      <th>Transition</th>
                      <th>Reason</th>
                      <th>Hit Rate</th>
                    </tr>
                  </thead>
                  <tbody>
                    {data.driftEvents.map((ev, idx) => (
                      <tr key={`${ev.timestamp}-${idx}`}>
                        <td className="quota-mono">{new Date(ev.timestamp).toLocaleTimeString()}</td>
                        <td>
                          {ev.fromState} → <strong>{ev.toState}</strong>
                        </td>
                        <td>{ev.reason}</td>
                        <td>{formatPercent(ev.hitRate)}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
          </div>

          <div className="quota-section">
            <div className="quota-section__header">
              <div>
                <h3>
                  <Database size={13} className="inline mr-1" /> Top Prefetched Templates (15m)
                </h3>
                <p>Slow queries warmed ahead of user demand ranked by saved latency.</p>
              </div>
            </div>
            {!data.topTemplates || data.topTemplates.length === 0 ? (
              <div className="quota-empty">
                No prefetched cache hits recorded in the current 15-minute window yet.
              </div>
            ) : (
              <div className="overflow-x-auto">
                <table className="quota-table">
                  <thead>
                    <tr>
                      <th>Query Template</th>
                      <th>Brain</th>
                      <th>Hits</th>
                      <th>Avg Latency</th>
                      <th>Total Saved</th>
                    </tr>
                  </thead>
                  <tbody>
                    {data.topTemplates.map((tpl) => (
                      <tr key={tpl.templateHash}>
                        <td>
                          <div className="cache-tpl" title={tpl.queryTemplate}>
                            {tpl.queryTemplate || tpl.templateHash}
                          </div>
                        </td>
                        <td>{tpl.brain}</td>
                        <td>{tpl.hitsPrefetch}</td>
                        <td>{formatSavedDuration(tpl.avgDurationMs)}</td>
                        <td>
                          <strong>{formatSavedDuration(tpl.savedMs)}</strong>
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
          </div>
        </>
      )}
    </div>
  );
}
