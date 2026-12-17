import { useCallback, useEffect, useMemo, useState } from "react";
import {
  AlertTriangle,
  Cloud,
  Droplets,
  KeyRound,
  Play,
  RefreshCw,
  Snowflake,
} from "lucide-react";
import { api } from "../api/client";
import {
  formatAtlasUsd,
  generateAtlasRawKey,
  groupAtlasEvents,
  parseAtlasList,
} from "../lib/atlas";
import type {
  AtlasCreateKeyRequest,
  AtlasEvent,
  AtlasPlan,
  AtlasPool,
  AtlasPoolSet,
  AtlasVirtualKey,
  AtlasWorkload,
} from "../types/atlas";
import "./quota.css";
import "./atlas.css";

interface SimForm {
  tenant: string;
  partition: string;
  service: string;
  failPools: string;
  replicas: string;
  freeze: boolean;
}

interface KeyForm {
  tenant: string;
  partition: string;
  poolSets: string;
  models: string;
  rpm: string;
  tpm: string;
  concurrency: string;
  dailyBudget: string;
  monthlyBudget: string;
}

const EMPTY_SIM: SimForm = {
  tenant: "default",
  partition: "prod",
  service: "",
  failPools: "",
  replicas: "",
  freeze: false,
};

const EMPTY_KEY: KeyForm = {
  tenant: "default",
  partition: "prod",
  poolSets: "prod-eu",
  models: "*",
  rpm: "60",
  tpm: "100000",
  concurrency: "4",
  dailyBudget: "0",
  monthlyBudget: "0",
};

const STATE_LABELS: Record<string, string> = {
  STEADY_LOCAL: "Local placement is steady",
  PRE_SCALING_SPILL: "Spill target warming",
  SPILLING_ACTIVE: "Traffic spilling across pools",
  DRAINING_BACK: "Draining back to home",
  FROZEN_GUARDRAIL: "Frozen by guardrail",
  FAIL_STATIC: "Fail-static cached plan",
};

const TRIGGER_LABELS: Record<string, string> = {
  steady: "steady state",
  utilization: "utilization threshold",
  pending_timeout: "pending pod timeout",
  stockout: "capacity stockout",
  preemption: "spot preemption",
  guardrail_freeze: "guardrail freeze",
};

function formatTs(value?: string): string {
  if (!value) return "—";
  const d = new Date(value);
  return Number.isNaN(d.getTime()) ? value : d.toLocaleString();
}

function stateTone(state?: string): string {
  switch (state) {
    case "STEADY_LOCAL":
      return "ok";
    case "SPILLING_ACTIVE":
    case "PRE_SCALING_SPILL":
      return "warn";
    case "FROZEN_GUARDRAIL":
    case "FAIL_STATIC":
      return "danger";
    default:
      return "neutral";
  }
}

function CandidatesTable({ trace }: { trace: AtlasPlan["trace"] }) {
  const candidates = trace?.candidates ?? [];
  return (
    <div className="atlas-table-wrap atlas-table-wrap--nested">
      <table className="atlas-table">
        <thead>
          <tr>
            <th>Pool</th>
            <th>Accepted</th>
            <th>Score</th>
            <th>Rejection reason</th>
          </tr>
        </thead>
        <tbody>
          {candidates.map((c) => (
            <tr key={c.pool} className={c.accepted ? "atlas-row-ok" : "atlas-row-reject"}>
              <td>{c.pool}</td>
              <td>{c.accepted ? "yes" : "no"}</td>
              <td>{Number(c.totalScore || 0).toFixed(4)}</td>
              <td>
                {c.accepted ? (
                  <span className="atlas-muted">—</span>
                ) : (
                  <>
                    <strong>{c.rejectionReason}</strong>
                    {c.rejectionDetail ? ` — ${c.rejectionDetail}` : ""}
                  </>
                )}
              </td>
            </tr>
          ))}
          {candidates.length === 0 && (
            <tr>
              <td colSpan={4} className="atlas-muted">
                No candidate trace
              </td>
            </tr>
          )}
        </tbody>
      </table>
    </div>
  );
}

function PlanDetail({ plan, title }: { plan: AtlasPlan; title: string }) {
  return (
    <div className="atlas-plan-detail">
      <div className="atlas-plan-header">
        <div>
          <h4>{title}</h4>
          <div className="atlas-plan-meta">
            <strong>{plan.workloadKey || "—"}</strong>
            <span className="atlas-pill">epoch {plan.epoch}</span>
            <span className={`atlas-state atlas-state--${stateTone(plan.state)}`}>
              {plan.state || "—"}
            </span>
            <span className="atlas-pill">trigger {plan.trace?.trigger || "—"}</span>
          </div>
          <p className="atlas-muted">
            Estimated spend {formatAtlasUsd(plan.trace?.estimatedSpendUsd)}/hr · dwell
            until {formatTs(plan.dwellUntil)}
          </p>
          {plan.trace?.summary && <p className="atlas-summary">{plan.trace.summary}</p>}
        </div>
      </div>

      <div className="atlas-grid-2">
        <div className="atlas-grid-cell">
          <h5>Allocations</h5>
          <div className="atlas-table-wrap atlas-table-wrap--nested">
            <table className="atlas-table">
              <thead>
                <tr>
                  <th>Pool</th>
                  <th>Target</th>
                  <th>Weight (bps)</th>
                  <th>State</th>
                  <th>$ / hr</th>
                </tr>
              </thead>
              <tbody>
                {(plan.allocations ?? []).map((a) => (
                  <tr key={a.pool}>
                    <td>{a.pool}</td>
                    <td>{a.targetReplicas}</td>
                    <td>{a.trafficWeight}</td>
                    <td>{a.state}</td>
                    <td>{Number(a.estHourlyUsd || 0).toFixed(4)}</td>
                  </tr>
                ))}
                {(plan.allocations ?? []).length === 0 && (
                  <tr>
                    <td colSpan={5} className="atlas-muted">
                      No allocations
                    </td>
                  </tr>
                )}
              </tbody>
            </table>
          </div>
        </div>
        <div className="atlas-grid-cell">
          <h5>Candidate pools</h5>
          <CandidatesTable trace={plan.trace} />
        </div>
      </div>
    </div>
  );
}

export default function AtlasPage() {
  const [pools, setPools] = useState<AtlasPool[]>([]);
  const [poolSets, setPoolSets] = useState<AtlasPoolSet[]>([]);
  const [workloads, setWorkloads] = useState<AtlasWorkload[]>([]);
  const [keys, setKeys] = useState<AtlasVirtualKey[]>([]);
  const [events, setEvents] = useState<AtlasEvent[]>([]);
  const [loading, setLoading] = useState(true);
  const [lastUpdated, setLastUpdated] = useState("");
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const [selectedPlan, setSelectedPlan] = useState<AtlasPlan | null>(null);
  const [selectedTrace, setSelectedTrace] = useState<{
    workload: string;
    trace: AtlasPlan["trace"];
  } | null>(null);
  const [epochInputs, setEpochInputs] = useState<Record<string, string>>({});
  const [simForm, setSimForm] = useState<SimForm>(EMPTY_SIM);
  const [simPlan, setSimPlan] = useState<AtlasPlan | null>(null);
  const [simLoading, setSimLoading] = useState(false);
  const [simError, setSimError] = useState("");
  const [drainTTL, setDrainTTL] = useState("1h");
  const [freezePartition, setFreezePartition] = useState("");
  const [actionBusy, setActionBusy] = useState<string | null>(null);
  const [keyForm, setKeyForm] = useState<KeyForm>(EMPTY_KEY);
  const [newRawKey, setNewRawKey] = useState("");
  const [keyBusy, setKeyBusy] = useState(false);
  const [keyError, setKeyError] = useState("");

  const groupedEvents = useMemo(() => groupAtlasEvents(events), [events]);

  const load = useCallback(() => {
    setLoading(true);
    const atlasRequests = [
      api.getAtlasPools(),
      api.getAtlasPoolSets(),
      api.getAtlasWorkloads(),
      api.listAtlasKeys(),
    ] as const;
    Promise.allSettled([
      ...atlasRequests,
      api.listAtlasEvents(new URLSearchParams({ limit: "50" })),
    ])
      .then((results) => {
        const [p, s, w, k, ev] = results;
        if (p.status === "fulfilled") setPools(Array.isArray(p.value) ? p.value : []);
        if (s.status === "fulfilled") setPoolSets(Array.isArray(s.value) ? s.value : []);
        if (w.status === "fulfilled") setWorkloads(Array.isArray(w.value) ? w.value : []);
        if (k.status === "fulfilled") setKeys(Array.isArray(k.value) ? k.value : []);
        if (ev.status === "fulfilled") setEvents(ev.value?.events ?? []);
        setLastUpdated(new Date().toLocaleTimeString());
        const atlasRejected = [p, s, w, k].find((r) => r.status === "rejected");
        if (atlasRejected && atlasRejected.status === "rejected") {
          const reason = atlasRejected.reason;
          setError(
            reason instanceof Error
              ? `Atlas API unavailable: ${reason.message}`
              : "Atlas API unavailable"
          );
        } else {
          setError("");
        }
      })
      .finally(() => setLoading(false));
  }, []);

  useEffect(() => {
    void load();
    const timer = window.setInterval(() => void load(), 20_000);
    return () => window.clearInterval(timer);
  }, [load]);

  const explainWorkload = async (w: AtlasWorkload) => {
    setNotice("");
    setSelectedTrace(null);
    try {
      const plan = await api.getAtlasPlan(w.spec.tenant, w.spec.partition, w.spec.service);
      setSelectedPlan(plan);
    } catch (err) {
      setNotice(err instanceof Error ? err.message : "Failed to load placement plan");
    }
  };

  const loadDecision = async (w: AtlasWorkload, epochText: string) => {
    setNotice("");
    const epoch = epochText.trim() ? Number(epochText) : undefined;
    if (epoch !== undefined && (!Number.isInteger(epoch) || epoch <= 0)) {
      setNotice("Epoch must be a positive integer");
      return;
    }
    try {
      const trace = await api.getAtlasDecision(
        w.spec.tenant,
        w.spec.partition,
        w.spec.service,
        epoch
      );
      setSelectedTrace({
        workload: `${w.spec.tenant}/${w.spec.partition}/${w.spec.service}`,
        trace,
      });
    } catch (err) {
      setNotice(err instanceof Error ? err.message : "Failed to load decision trace");
    }
  };

  const runSimulation = async () => {
    setSimError("");
    setSimPlan(null);
    if (!simForm.partition.trim() || !simForm.service.trim()) {
      setSimError("Partition and service are required");
      return;
    }
    setSimLoading(true);
    try {
      const body: Parameters<typeof api.simulateAtlas>[0] = {
        tenant: simForm.tenant.trim() || "default",
        partition: simForm.partition.trim(),
        service: simForm.service.trim(),
        freeze: simForm.freeze,
      };
      const failPools = parseAtlasList(simForm.failPools);
      if (failPools.length) body.failPools = failPools;
      if (simForm.replicas.trim()) {
        const n = Number(simForm.replicas);
        if (Number.isFinite(n) && n > 0) body.replicas = Math.floor(n);
      }
      const plan = await api.simulateAtlas(body);
      setSimPlan(plan);
    } catch (err) {
      setSimError(err instanceof Error ? err.message : "Simulation failed");
    } finally {
      setSimLoading(false);
    }
  };

  const requireReason = (action: string): string | null => {
    const reason = window.prompt(`Reason for Atlas ${action}:`, "operator action from Doctor UI");
    if (!reason || !reason.trim()) return null;
    return reason.trim();
  };

  const drainPool = async (pool: string) => {
    const reason = requireReason(`drain ${pool}`);
    if (!reason) return;
    setActionBusy(`drain:${pool}`);
    try {
      await api.drainAtlasPool(pool, reason, drainTTL.trim() || undefined);
      setNotice(
        `Pool ${pool} drained${drainTTL.trim() ? ` for ${drainTTL.trim()}` : ""}`
      );
      void load();
    } catch (err) {
      setNotice(err instanceof Error ? err.message : "Drain failed");
    } finally {
      setActionBusy(null);
    }
  };

  const restorePool = async (pool: string) => {
    if (!window.confirm(`Restore pool "${pool}" to active placement?`)) return;
    setActionBusy(`restore:${pool}`);
    try {
      await api.restoreAtlasPool(pool);
      setNotice(`Pool ${pool} restored`);
      void load();
    } catch (err) {
      setNotice(err instanceof Error ? err.message : "Restore failed");
    } finally {
      setActionBusy(null);
    }
  };

  const freezeAll = async () => {
    const partition = freezePartition.trim();
    const reason = requireReason(partition ? `freeze ${partition}` : "global freeze");
    if (!reason) return;
    setActionBusy("freeze");
    try {
      await api.freezeAtlas(reason, partition || undefined);
      setNotice(
        partition
          ? `Capacity freeze active for partition ${partition}`
          : "Global capacity freeze active"
      );
    } catch (err) {
      setNotice(err instanceof Error ? err.message : "Freeze failed");
    } finally {
      setActionBusy(null);
    }
  };

  const unfreezeAll = async () => {
    const partition = freezePartition.trim();
    const scope = partition ? `partition "${partition}"` : "all partitions";
    if (!window.confirm(`Clear the capacity freeze for ${scope}?`)) return;
    setActionBusy("unfreeze");
    try {
      await api.unfreezeAtlas(partition || undefined);
      setNotice(
        partition
          ? `Capacity freeze cleared for partition ${partition}`
          : "Capacity freeze cleared"
      );
    } catch (err) {
      setNotice(err instanceof Error ? err.message : "Unfreeze failed");
    } finally {
      setActionBusy(null);
    }
  };

  const createKey = async () => {
    setKeyError("");
    setNewRawKey("");
    const tenant = keyForm.tenant.trim();
    const partition = keyForm.partition.trim();
    const allowedPoolSets = parseAtlasList(keyForm.poolSets);
    if (!tenant || !partition) {
      setKeyError("Tenant and partition are required");
      return;
    }
    if (allowedPoolSets.length === 0) {
      setKeyError("At least one allowed pool set is required");
      return;
    }
    const rawKey = generateAtlasRawKey();
    const body: AtlasCreateKeyRequest = {
      tenant,
      partition,
      rawKey,
      allowedPoolSets,
      allowedModels: parseAtlasList(keyForm.models),
      rpmLimit: Math.max(0, Number(keyForm.rpm) || 0),
      tpmLimit: Math.max(0, Number(keyForm.tpm) || 0),
      maxConcurrency: Math.max(0, Number(keyForm.concurrency) || 0),
      dailyBudgetUsd: Math.max(0, Number(keyForm.dailyBudget) || 0),
      monthlyBudgetUsd: Math.max(0, Number(keyForm.monthlyBudget) || 0),
      enabled: true,
    };
    setKeyBusy(true);
    try {
      const created = await api.createAtlasKey(body);
      setNewRawKey(rawKey);
      setNotice(`Virtual key ${created.keyId} created — copy the raw key now`);
      void load();
    } catch (err) {
      setKeyError(err instanceof Error ? err.message : "Key creation failed");
    } finally {
      setKeyBusy(false);
    }
  };

  const revokeKey = async (key: AtlasVirtualKey) => {
    const reason = requireReason(`revoke key ${key.keyId}`);
    if (!reason) return;
    try {
      await api.revokeAtlasKey(key.tenant, key.keyId);
      setNotice(`Virtual key ${key.tenant}/${key.keyId} revoked (${reason})`);
      setNewRawKey("");
      void load();
    } catch (err) {
      setKeyError(err instanceof Error ? err.message : "Key revoke failed");
    }
  };

  return (
    <div className="tab-panel atlas-page">
      <div className="panel-header atlas-header">
        <div className="panel-header__left">
          <h2>
            <Cloud size={18} className="inline mr-2" /> Atlas Capacity Management
          </h2>
          <p>
            Multi-cloud capacity pools, placement plans, decision traces, virtual keys and
            guardrails. Use <code>atlasctl</code> for scripted operations; this page
            proxies atlasd through doctor-query.
          </p>
        </div>
        <div className="atlas-toolbar">
          <div className="atlas-toolbar__group">
            <input
              className="xp-search atlas-toolbar-input"
              placeholder="Filter by partition (optional)"
              list="atlas-partition-options"
              value={freezePartition}
              onChange={(e) => setFreezePartition(e.target.value)}
              aria-label="Freeze partition scope"
            />
            <datalist id="atlas-partition-options">
              {[...new Set(workloads.map((w) => w.spec.partition).filter(Boolean))].map((partition) => (
                <option key={partition} value={partition} />
              ))}
            </datalist>
            <button
              className="xp-live-btn"
              onClick={() => void freezeAll()}
              disabled={actionBusy !== null}
              title="Freeze capacity globally or for one partition"
            >
              <Snowflake size={12} /> {actionBusy === "freeze" ? "Freezing…" : "Freeze"}
            </button>
            <button
              className="xp-live-btn"
              onClick={() => void unfreezeAll()}
              disabled={actionBusy !== null}
              title="Clear capacity freeze"
            >
              {actionBusy === "unfreeze" ? "Unfreezing…" : "Unfreeze"}
            </button>
          </div>
          <button className="xp-live-btn" onClick={load} disabled={loading}>
            <RefreshCw size={12} className={loading ? "animate-spin" : ""} /> Refresh
          </button>
        </div>
      </div>

      <div className="atlas-content">
        {error && <div className="quota-error">{error}</div>}
        {notice && <div className="atlas-notice">{notice}</div>}

        <div className="quota-summary">
          <div className="quota-card">
            <div className="quota-card__label">Capacity Pools</div>
            <div className="quota-card__value">{pools.length}</div>
            <div className="quota-card__sub">
              {pools.filter((p) => p.spec.enabled).length} enabled
            </div>
          </div>
          <div className="quota-card">
            <div className="quota-card__label">Pool Sets</div>
            <div className="quota-card__value">{poolSets.length}</div>
            <div className="quota-card__sub">locality-first waterfall groups</div>
          </div>
          <div className="quota-card">
            <div className="quota-card__label">Workload Intents</div>
            <div className="quota-card__value">{workloads.length}</div>
            <div className="quota-card__sub">bounded by replicas &amp; spend caps</div>
          </div>
          <div className="quota-card">
            <div className="quota-card__label">Virtual Keys</div>
            <div className="quota-card__value">{keys.length}</div>
            <div className="quota-card__sub">
              {keys.filter((k) => k.enabled).length} enabled
            </div>
          </div>
          <div className="quota-card">
            <div className="quota-card__label">Decision Changes</div>
            <div className="quota-card__value">{groupedEvents.length}</div>
            <div className="quota-card__sub">
              {events.length} raw event{events.length === 1 ? "" : "s"} · unchanged collapsed
            </div>
          </div>
        </div>
        {lastUpdated && (
          <p className="atlas-updated">Last refreshed {lastUpdated} · auto-refresh every 20s</p>
        )}

        <section className="quota-section atlas-section">
          <div className="quota-section__header">
            <div>
              <h3>Capacity Pools</h3>
              <p>Kubernetes clusters and API/LLM provider pools available to Atlas.</p>
            </div>
            <div className="atlas-inline-field">
              <label htmlFor="atlas-drain-ttl">Drain TTL</label>
              <input
                id="atlas-drain-ttl"
                className="xp-search atlas-epoch-input"
                value={drainTTL}
                onChange={(e) => setDrainTTL(e.target.value)}
                placeholder="1h"
              />
            </div>
          </div>
          <div className="atlas-table-wrap">
            <table className="atlas-table">
              <thead>
                <tr>
                  <th>Name</th>
                  <th>Kind</th>
                  <th>Cloud / Provider</th>
                  <th>Region</th>
                  <th>Tier</th>
                  <th>Enabled</th>
                  <th>Target</th>
                  <th>Actions</th>
                </tr>
              </thead>
              <tbody>
                {pools.map((p) => (
                  <tr key={p.metadata.name}>
                    <td>
                      <strong>{p.metadata.name}</strong>
                    </td>
                    <td>{p.spec.kind}</td>
                    <td>{p.spec.kind === "api" ? p.spec.api?.provider : p.spec.cloud}</td>
                    <td>{p.spec.region}</td>
                    <td>
                      <span className="atlas-pill">{p.spec.marketTier}</span>
                    </td>
                    <td>{p.spec.enabled ? "yes" : "no"}</td>
                    <td>
                      {p.spec.kind === "api"
                        ? p.spec.api?.baseUrl
                        : `${p.spec.kubernetes?.clusterName || ""} · ${p.spec.kubernetes?.pusherRef || ""}`}
                    </td>
                    <td>
                      <div className="atlas-actions">
                        <button
                          className="atlas-btn atlas-btn--danger"
                          disabled={actionBusy !== null}
                          onClick={() => void drainPool(p.metadata.name)}
                        >
                          <Droplets size={12} /> {actionBusy === `drain:${p.metadata.name}` ? "Draining…" : "Drain"}
                        </button>
                        <button
                          className="atlas-btn atlas-btn--restore"
                          disabled={actionBusy !== null}
                          onClick={() => void restorePool(p.metadata.name)}
                        >
                          {actionBusy === `restore:${p.metadata.name}` ? "Restoring…" : "Restore"}
                        </button>
                      </div>
                    </td>
                  </tr>
                ))}
                {pools.length === 0 && (
                  <tr>
                    <td colSpan={8} className="atlas-muted">
                      No pools (is Atlas enabled and configured?).
                    </td>
                  </tr>
                )}
              </tbody>
            </table>
          </div>
        </section>

        <section className="quota-section atlas-section">
          <div className="quota-section__header">
            <div>
              <h3>Pool Sets</h3>
              <p>Tenant pool membership and tier waterfall ordering.</p>
            </div>
          </div>
          <div className="atlas-table-wrap">
            <table className="atlas-table">
              <thead>
                <tr>
                  <th>Name</th>
                  <th>Tenant</th>
                  <th>Pools</th>
                  <th>Priority</th>
                </tr>
              </thead>
              <tbody>
                {poolSets.map((ps) => (
                  <tr key={ps.metadata.name}>
                    <td>
                      <strong>{ps.metadata.name}</strong>
                    </td>
                    <td>{ps.spec.tenant}</td>
                    <td>
                      {(ps.spec.pools ?? []).join(", ") ||
                        JSON.stringify(ps.spec.selector || {})}
                    </td>
                    <td>
                      {(ps.spec.poolPriority ?? []).join(" → ") || "default"}
                    </td>
                  </tr>
                ))}
                {poolSets.length === 0 && (
                  <tr>
                    <td colSpan={4} className="atlas-muted">
                      No CapacityPoolSets stored.
                    </td>
                  </tr>
                )}
              </tbody>
            </table>
          </div>
        </section>

        <section className="quota-section atlas-section">
          <div className="quota-section__header">
            <div>
              <h3>Workloads &amp; Placement Plans</h3>
              <p>
                Explain current placements, rejected candidate reasons and historical
                decision traces by epoch.
              </p>
            </div>
          </div>
          <div className="atlas-table-wrap">
            <table className="atlas-table">
              <thead>
                <tr>
                  <th>Workload</th>
                  <th>Pool Set</th>
                  <th>Home Pool</th>
                  <th>Bounds</th>
                  <th>Actions</th>
                </tr>
              </thead>
              <tbody>
                {workloads.map((w) => {
                  const wkey = `${w.spec.tenant}/${w.spec.partition}/${w.spec.service}`;
                  return (
                    <tr key={wkey}>
                      <td>
                        <strong>{wkey}</strong>
                      </td>
                      <td>{w.spec.poolSet}</td>
                      <td>{w.spec.homePool}</td>
                      <td>
                        {w.spec.bounds?.minReplicas ?? 0}–
                        {w.spec.bounds?.maxReplicas ?? "?"} replicas
                      </td>
                      <td>
                        <div className="atlas-actions">
                          <button
                            className="atlas-btn"
                            onClick={() => void explainWorkload(w)}
                          >
                            Explain
                          </button>
                          <div className="atlas-epoch-control">
                            <input
                              className="xp-search atlas-epoch-input"
                              placeholder="epoch"
                              aria-label={`Decision epoch for ${wkey}`}
                              value={epochInputs[wkey] ?? ""}
                              onChange={(e) =>
                                setEpochInputs({ ...epochInputs, [wkey]: e.target.value })
                              }
                            />
                            <button
                              className="atlas-btn"
                              onClick={() => void loadDecision(w, epochInputs[wkey] ?? "")}
                            >
                              Decision
                            </button>
                          </div>
                          <button
                            className="atlas-btn"
                            onClick={() =>
                              setSimForm({
                                tenant: w.spec.tenant,
                                partition: w.spec.partition,
                                service: w.spec.service,
                                failPools: w.spec.homePool,
                                replicas: "",
                                freeze: false,
                              })
                            }
                          >
                            Simulate
                          </button>
                        </div>
                      </td>
                    </tr>
                  );
                })}
                {workloads.length === 0 && (
                  <tr>
                    <td colSpan={5} className="atlas-muted">
                      No WorkloadCapacity intents stored.
                    </td>
                  </tr>
                )}
              </tbody>
            </table>
          </div>
          {selectedPlan && (
            <PlanDetail plan={selectedPlan} title="Current placement plan" />
          )}
          {selectedTrace && (
            <div className="atlas-plan-detail">
              <h4>
                Decision trace · {selectedTrace.workload} · epoch{" "}
                {selectedTrace.trace.epoch}
              </h4>
              <p className="atlas-muted">
                trigger {selectedTrace.trace.trigger || "—"} · estimated spend{" "}
                {formatAtlasUsd(selectedTrace.trace.estimatedSpendUsd)}/hr
              </p>
              {selectedTrace.trace.summary && (
                <p className="atlas-summary">{selectedTrace.trace.summary}</p>
              )}
              <CandidatesTable trace={selectedTrace.trace} />
            </div>
          )}
        </section>

        <section className="quota-section atlas-section">
          <div className="quota-section__header">
            <div>
              <h3>Simulate placement</h3>
              <p>
                Dry-run Locality-First + Cost Waterfall against a hypothetical failure
                or freeze.
              </p>
            </div>
          </div>
          <div className="atlas-form">
            <label>
              Tenant
              <input
                className="xp-search"
                value={simForm.tenant}
                onChange={(e) => setSimForm({ ...simForm, tenant: e.target.value })}
              />
            </label>
            <label>
              Partition
              <input
                className="xp-search"
                value={simForm.partition}
                onChange={(e) => setSimForm({ ...simForm, partition: e.target.value })}
              />
            </label>
            <label>
              Service
              <input
                className="xp-search"
                value={simForm.service}
                onChange={(e) => setSimForm({ ...simForm, service: e.target.value })}
              />
            </label>
            <label>
              Fail pools (comma)
              <input
                className="xp-search"
                value={simForm.failPools}
                onChange={(e) => setSimForm({ ...simForm, failPools: e.target.value })}
              />
            </label>
            <label>
              Replicas
              <input
                className="xp-search"
                value={simForm.replicas}
                onChange={(e) => setSimForm({ ...simForm, replicas: e.target.value })}
              />
            </label>
            <label className="atlas-checkbox">
              <input
                type="checkbox"
                checked={simForm.freeze}
                onChange={(e) => setSimForm({ ...simForm, freeze: e.target.checked })}
              />
              Simulate freeze
            </label>
            <button
              className="xp-live-btn atlas-run"
              onClick={() => void runSimulation()}
              disabled={simLoading}
            >
              <Play size={12} /> {simLoading ? "Simulating…" : "Run simulation"}
            </button>
          </div>
          {simError && (
            <div className="quota-error atlas-inline-error">
              <AlertTriangle size={12} className="inline mr-1" /> {simError}
            </div>
          )}
          {simPlan && <PlanDetail plan={simPlan} title="Simulation result" />}
        </section>

        <section className="quota-section atlas-section">
          <div className="quota-section__header">
            <div>
              <h3>
                <KeyRound size={14} className="inline mr-1" /> Virtual keys
              </h3>
              <p>
                Gateway keys enforce allowed pool sets, model allow-lists,
                RPM/TPM/concurrency and spend budgets. The raw key is shown once on
                creation.
              </p>
            </div>
          </div>
          <div className="atlas-form atlas-form--keys">
            <label>
              Tenant
              <input
                className="xp-search"
                value={keyForm.tenant}
                onChange={(e) => setKeyForm({ ...keyForm, tenant: e.target.value })}
              />
            </label>
            <label>
              Partition
              <input
                className="xp-search"
                value={keyForm.partition}
                onChange={(e) => setKeyForm({ ...keyForm, partition: e.target.value })}
              />
            </label>
            <label>
              Allowed pool sets (comma)
              <input
                className="xp-search"
                value={keyForm.poolSets}
                onChange={(e) => setKeyForm({ ...keyForm, poolSets: e.target.value })}
              />
            </label>
            <label>
              Allowed models (comma)
              <input
                className="xp-search"
                value={keyForm.models}
                onChange={(e) => setKeyForm({ ...keyForm, models: e.target.value })}
              />
            </label>
            <label>
              RPM limit
              <input
                className="xp-search"
                value={keyForm.rpm}
                onChange={(e) => setKeyForm({ ...keyForm, rpm: e.target.value })}
              />
            </label>
            <label>
              TPM limit
              <input
                className="xp-search"
                value={keyForm.tpm}
                onChange={(e) => setKeyForm({ ...keyForm, tpm: e.target.value })}
              />
            </label>
            <label>
              Max concurrency
              <input
                className="xp-search"
                value={keyForm.concurrency}
                onChange={(e) =>
                  setKeyForm({ ...keyForm, concurrency: e.target.value })
                }
              />
            </label>
            <label>
              Daily budget USD
              <input
                className="xp-search"
                value={keyForm.dailyBudget}
                onChange={(e) =>
                  setKeyForm({ ...keyForm, dailyBudget: e.target.value })
                }
              />
            </label>
            <label>
              Monthly budget USD
              <input
                className="xp-search"
                value={keyForm.monthlyBudget}
                onChange={(e) =>
                  setKeyForm({ ...keyForm, monthlyBudget: e.target.value })
                }
              />
            </label>
            <button
              className="xp-live-btn atlas-run"
              onClick={() => void createKey()}
              disabled={keyBusy}
            >
              <KeyRound size={12} /> {keyBusy ? "Creating…" : "Create virtual key"}
            </button>
          </div>
          {keyError && (
            <div className="quota-error atlas-inline-error">
              <AlertTriangle size={12} className="inline mr-1" /> {keyError}
            </div>
          )}
          {newRawKey && (
            <div className="atlas-key-raw">
              <strong>Raw key (copy now, shown once):</strong> <code>{newRawKey}</code>
            </div>
          )}
          <div className="atlas-table-wrap">
            <table className="atlas-table">
              <thead>
                <tr>
                  <th>Tenant / Key ID</th>
                  <th>Partition</th>
                  <th>Allowed Pool Sets</th>
                  <th>Allowed Models</th>
                  <th>Limits</th>
                  <th>Enabled</th>
                  <th>Actions</th>
                </tr>
              </thead>
              <tbody>
                {keys.map((k) => (
                  <tr key={`${k.tenant}/${k.keyId}`}>
                    <td>
                      <strong>
                        {k.tenant}/{k.keyId}
                      </strong>
                    </td>
                    <td>{k.partition}</td>
                    <td>{(k.allowedPoolSets ?? []).join(", ") || "—"}</td>
                    <td>{(k.allowedModels ?? []).join(", ") || "*"}</td>
                    <td>
                      rpm {k.rpmLimit} · tpm {k.tpmLimit}
                      {k.maxConcurrency ? ` · conc ${k.maxConcurrency}` : ""}
                      {k.dailyBudgetUsd ? ` · day $${k.dailyBudgetUsd}` : ""}
                      {k.monthlyBudgetUsd ? ` · mo $${k.monthlyBudgetUsd}` : ""}
                    </td>
                    <td>{k.enabled ? "yes" : "no"}</td>
                    <td>
                      <button
                        className="atlas-btn"
                        onClick={() => void revokeKey(k)}
                      >
                        Revoke
                      </button>
                    </td>
                  </tr>
                ))}
                {keys.length === 0 && (
                  <tr>
                    <td colSpan={7} className="atlas-muted">
                      No virtual keys stored.
                    </td>
                  </tr>
                )}
              </tbody>
            </table>
          </div>
        </section>

        <section className="quota-section atlas-section">
          <div className="quota-section__header">
            <div>
              <h3>Decision timeline</h3>
              <p>
                Placement changes emitted to Doctor. Repeated steady reconciles are
                suppressed; existing identical events are grouped as “×N unchanged”.
              </p>
            </div>
            <span className="atlas-pill">
              {groupedEvents.length} change{groupedEvents.length === 1 ? "" : "s"} ·{" "}
              {events.length} raw
            </span>
          </div>
          <div className="atlas-legend">
            <div>
              <strong>Epoch</strong>
              <span>Plan version; advances only when the decision changes.</span>
            </div>
            <div>
              <strong>Trigger</strong>
              <span>What caused evaluation: steady, utilization, stockout, preemption, freeze.</span>
            </div>
            <div>
              <strong>State</strong>
              <span>Placement outcome: local steady, spill warming/active, drain back, frozen, fail-static.</span>
            </div>
            <div>
              <strong>Summary</strong>
              <span>Chosen target replicas and estimated hourly spend.</span>
            </div>
          </div>
          <div className="atlas-table-wrap">
            <table className="atlas-table">
              <thead>
                <tr>
                  <th>Latest time</th>
                  <th>Workload</th>
                  <th>Trigger</th>
                  <th>State</th>
                  <th>Epoch</th>
                  <th>Summary</th>
                </tr>
              </thead>
              <tbody>
                {groupedEvents.map(({ event: ev, count, earliestTimestamp }) => (
                  <tr key={`${ev.id ?? "evt"}-${ev.epoch ?? ""}-${ev.timestamp ?? ""}`}>
                    <td>
                      <div>{formatTs(ev.timestamp)}</div>
                      {count > 1 && (
                        <div
                          className="atlas-repeat"
                          title={`Grouped ${count} identical decisions; earliest ${formatTs(earliestTimestamp)}`}
                        >
                          ×{count} unchanged
                        </div>
                      )}
                    </td>
                    <td>{ev.workloadKey || "—"}</td>
                    <td>
                      <span className="atlas-pill">
                        {TRIGGER_LABELS[ev.trigger || ""] || ev.trigger || "—"}
                      </span>
                    </td>
                    <td>
                      <span className={`atlas-state atlas-state--${stateTone(ev.state)}`}>
                        {ev.state || "—"}
                      </span>
                      {ev.state && STATE_LABELS[ev.state] && (
                        <div className="atlas-muted atlas-state-meaning">
                          {STATE_LABELS[ev.state]}
                        </div>
                      )}
                    </td>
                    <td>{ev.epoch ?? "—"}</td>
                    <td>{ev.summary || "—"}</td>
                  </tr>
                ))}
                {groupedEvents.length === 0 && (
                  <tr>
                    <td colSpan={6} className="atlas-muted">
                      No Atlas decision events yet.
                    </td>
                  </tr>
                )}
              </tbody>
            </table>
          </div>
        </section>
      </div>
    </div>
  );
}
