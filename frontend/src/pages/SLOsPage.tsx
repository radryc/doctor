import { useCallback, useEffect, useMemo, useState } from "react";
import { useNavigate } from "react-router-dom";
import { ChevronRight, Pencil, Plus, RefreshCw, Target, Trash2, Wand2 } from "lucide-react";
import { api } from "../api/client";
import SLOObjectiveModal from "../components/slo/SLOObjectiveModal";
import Tabs from "../components/ui/Tabs";
import { useConfig } from "../context/ConfigContext";
import { pickDefaultPartition } from "../lib/partitionAccess";
import type { SLO, SLOStatus, SLOSuggestion, SLOView } from "../types/slo";
import "./slos.css";

const TABS = [
  { key: "slos", label: "SLOs" },
  { key: "suggestions", label: "Suggestions" },
] as const;

type TabKey = (typeof TABS)[number]["key"];

interface FormState {
  name: string;
  service: string;
  kind: string;
  probe: string;
  threshold: string;
  objective: string;
  window: string;
  notify: string;
}

const EMPTY_FORM: FormState = {
  name: "",
  service: "",
  kind: "probe_availability",
  probe: "",
  threshold: "500ms",
  objective: "99",
  window: "672h",
  notify: "",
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

function pct(value?: number): string {
  if (value === undefined || !Number.isFinite(value)) return "–";
  return `${(value * 100).toFixed(1)}%`;
}

function sli(value?: number): string {
  if (value === undefined || !Number.isFinite(value)) return "–";
  return `${(value * 100).toFixed(3)}%`;
}

export default function SLOsPage() {
  const { config, loaded } = useConfig();
  const navigate = useNavigate();
  const [tab, setTab] = useState<TabKey>("slos");
  const [tenant, setTenant] = useState(config.default_tenant || "default");
  const [partition, setPartition] = useState(config.default_partition || "");
  const [partitions, setPartitions] = useState<string[]>([]);
  const [slos, setSlos] = useState<SLOView[]>([]);
  const [suggestions, setSuggestions] = useState<SLOSuggestion[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const [form, setForm] = useState<FormState>(EMPTY_FORM);
  const [creating, setCreating] = useState(false);
  const [editing, setEditing] = useState<SLO | null>(null);

  // Populate the partition picker from the same sources as the other
  // explorer pages (Alerts, Metrics, Logs): Guardian owns the catalog and
  // telemetry may know about a few extra partitions. For unrestricted
  // identities /v1/ui/config omits accessible_partitions, so the local
  // config list alone would leave only the manual text fallback.
  useEffect(() => {
    if (!loaded) return;
    let cancelled = false;
    api
      .guardianOverview()
      .then((overview) => {
        if (cancelled) return;
        const names = overview.partitions?.map((p) => p.name).filter(Boolean) ?? [];
        setPartitions((prev) => [...new Set([...prev, ...names])].sort());
      })
      .catch(() => {});
    api
      .getLogServices(config.default_tenant || "default")
      .then((data) => {
        if (cancelled) return;
        setPartitions((prev) => [...new Set([...prev, ...(data.partitions ?? [])])].sort());
      })
      .catch(() => {});
    return () => {
      cancelled = true;
    };
  }, [loaded, config.default_tenant]);

  const partitionOptions = useMemo(() => {
    if (config.accessible_partitions) {
      return [...config.accessible_partitions].sort();
    }
    return [...new Set([...partitions, partition, config.default_partition].filter(Boolean))].sort();
  }, [partitions, partition, config.default_partition, config.accessible_partitions]);

  useEffect(() => {
    if (!loaded) return;
    setTenant(config.default_tenant || "default");
    setPartition((current) => {
      if (current) return current;
      const initial = pickDefaultPartition(
        config.default_partition,
        config.accessible_partitions
      );
      if (initial) return initial;
      if (partitionOptions.includes("doctor")) return "doctor";
      return partitionOptions[0] || "";
    });
  }, [
    loaded,
    config.default_tenant,
    config.default_partition,
    config.accessible_partitions,
    partitionOptions,
  ]);

  const params = useMemo(() => {
    const p = new URLSearchParams();
    if (tenant) p.set("tenant", tenant);
    if (partition) p.set("partition", partition);
    return p;
  }, [tenant, partition]);

  const load = useCallback(() => {
    if (!partition) {
      setSlos([]);
      setSuggestions([]);
      return;
    }
    setLoading(true);
    setError("");
    Promise.all([api.listSLOs(params), api.listSLOSuggestions(params)])
      .then(([sloResponse, suggestionResponse]) => {
        setSlos(sloResponse.slos ?? []);
        setSuggestions(suggestionResponse.suggestions ?? []);
      })
      .catch((err) => setError(err instanceof Error ? err.message : "Failed to load SLOs"))
      .finally(() => setLoading(false));
  }, [partition, params]);

  useEffect(() => {
    load();
  }, [load]);

  const submit = useCallback(async () => {
    if (!partition) {
      setError("Choose a partition first");
      return;
    }
    setCreating(true);
    setError("");
    setNotice("");
    const objective = Number(form.objective);
    const slo: SLO = {
      id: "",
      tenant,
      partition,
      name: form.name || `${form.service || partition} ${form.kind.replaceAll("_", " ")}`,
      service: form.service,
      objective: Number.isFinite(objective) ? objective : 99,
      window: form.window || "672h",
      enabled: true,
      sli: {
        kind: form.kind,
        service: form.service,
        probe: form.probe,
        threshold: form.threshold,
      },
      notify: form.notify
        .split(",")
        .map((value) => value.trim())
        .filter(Boolean),
    };
    try {
      const created = await api.createSLO(slo, params);
      setNotice(`Created ${created.id}. The evaluator will report status within one interval.`);
      setForm((current) => ({ ...EMPTY_FORM, kind: current.kind, service: current.service }));
      setTab("slos");
      load();
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to create SLO");
    } finally {
      setCreating(false);
    }
  }, [form, load, partition, params, tenant]);

  const createFromSuggestion = useCallback((suggestion: SLOSuggestion) => {
    setTab("slos");
    setForm({
      name: suggestion.slo.name,
      service: suggestion.slo.service || suggestion.service,
      kind: suggestion.slo.sli.kind,
      probe: suggestion.slo.sli.probe || "",
      threshold: suggestion.slo.sli.threshold || "500ms",
      objective: String(suggestion.slo.objective || 99),
      window: suggestion.slo.window || "672h",
      notify: (suggestion.slo.notify ?? []).join(", "),
    });
    setNotice(`Prefilled ${suggestion.reason}`);
  }, []);

  const dismissSuggestion = useCallback(
    async (suggestion: SLOSuggestion) => {
      try {
        await api.dismissSLOSuggestion(suggestion.key, params);
        setSuggestions((current) => current.filter((item) => item.key !== suggestion.key));
      } catch (err) {
        setError(err instanceof Error ? err.message : "Failed to dismiss suggestion");
      }
    },
    [params]
  );

  const objectiveSaved = useCallback(
    (updated: SLO) => {
      setSlos((current) =>
        current.map((view) => (view.slo.id === updated.id ? { ...view, slo: updated } : view))
      );
      setNotice(`Updated ${updated.id} to a ${updated.objective.toFixed(2)}% objective.`);
      load();
    },
    [load]
  );

  const remove = useCallback(
    async (view: SLOView) => {
      try {
        await api.deleteSLO(view.slo.id, params);
        setSlos((current) => current.filter((item) => item.slo.id !== view.slo.id));
        setNotice(`Deleted ${view.slo.id}`);
      } catch (err) {
        setError(err instanceof Error ? err.message : "Failed to delete SLO");
      }
    },
    [params]
  );

  return (
    <div className="tab-panel slo-page">
      <div className="panel-header">
        <div className="panel-header__left">
          <h2>SLOs</h2>
          <p>
            Error budgets and burn-rate alerts from Guardian probes and application RED metrics.
          </p>
        </div>
        <div className="xp-toolbar">
          {/* Always render the same partition picker as the other explorer
              pages; the manual input is only a last-resort fallback while the
              catalog is still loading / unavailable. */}
          {partitionOptions.length > 0 ? (
            <label className="filter-label">
              Partition
              <select className="xp-select" value={partition} onChange={(event) => setPartition(event.target.value)}>
                {partitionOptions.map((item) => (
                  <option key={item} value={item}>{item}</option>
                ))}
              </select>
            </label>
          ) : (
            <label className="filter-label">
              Partition
              <input
                className="xp-search"
                value={partition}
                placeholder="Partition"
                onChange={(event) => setPartition(event.target.value)}
              />
            </label>
          )}
          <button className="xp-live-btn" onClick={load} disabled={loading}>
            <RefreshCw size={12} className={loading ? "animate-spin" : ""} /> Refresh
          </button>
        </div>
      </div>

      <Tabs items={TABS} value={tab} onChange={setTab} ariaLabel="SLO views" />

      {error && <div className="dash-error">{error}</div>}
      {notice && <div className="slo-notice">{notice}</div>}

      {tab === "slos" ? (
        <div className="slo-layout">
          <section className="slo-list">
            <div className="slo-section-head">
              <h3><Target size={16} /> Objectives</h3>
              <span>{slos.length} defined</span>
            </div>
            {loading && slos.length === 0 ? (
              <div className="xp-empty">Loading SLOs…</div>
            ) : slos.length === 0 ? (
              <div className="xp-empty">No SLOs in this partition yet.</div>
            ) : (
              <div className="slo-table">
                <div className="slo-table__head">
                  <span>Name</span><span>Target</span><span>SLI</span><span>Budget</span><span>Burn</span><span>State</span><span />
                </div>
                {slos.map((view) => (
                  <SloRow
                    key={view.slo.id}
                    view={view}
                    onEdit={() => setEditing(view.slo)}
                    onDelete={() => remove(view)}
                    onOpen={() =>
                      navigate(
                        `/slos/${encodeURIComponent(view.slo.id)}?tenant=${encodeURIComponent(
                          view.slo.tenant
                        )}&partition=${encodeURIComponent(view.slo.partition)}`
                      )
                    }
                  />
                ))}
              </div>
            )}
          </section>

          <section className="slo-create">
            <div className="slo-section-head">
              <h3><Plus size={16} /> Quick define</h3>
            </div>
            <div className="slo-form">
              <label>
                Component / service
                <input value={form.service} placeholder="payments.app" onChange={(event) => setForm({ ...form, service: event.target.value })} />
              </label>
              <label>
                SLI source
                <select value={form.kind} onChange={(event) => setForm({ ...form, kind: event.target.value })}>
                  <option value="probe_availability">Probe availability</option>
                  <option value="http_errors">HTTP errors</option>
                  <option value="http_latency">HTTP latency</option>
                </select>
              </label>
              {form.kind === "probe_availability" && (
                <label>
                  Probe (optional)
                  <input value={form.probe} placeholder="auto or probe name" onChange={(event) => setForm({ ...form, probe: event.target.value })} />
                </label>
              )}
              {form.kind === "http_latency" && (
                <label>
                  Latency threshold
                  <input value={form.threshold} placeholder="500ms" onChange={(event) => setForm({ ...form, threshold: event.target.value })} />
                </label>
              )}
              <div className="slo-form__row">
                <label>
                  Objective %
                  <input type="number" min="50" max="99.999" step="0.001" value={form.objective} onChange={(event) => setForm({ ...form, objective: event.target.value })} />
                </label>
                <label>
                  Window
                  <select value={form.window} onChange={(event) => setForm({ ...form, window: event.target.value })}>
                    <option value="168h">7 days</option>
                    <option value="672h">28 days</option>
                    <option value="720h">30 days</option>
                  </select>
                </label>
              </div>
              <label>
                Name (optional)
                <input value={form.name} placeholder="Derived from the service" onChange={(event) => setForm({ ...form, name: event.target.value })} />
              </label>
              <label>
                Notify receivers (optional)
                <input value={form.notify} placeholder="oncall-slack, payments-pagerduty" onChange={(event) => setForm({ ...form, notify: event.target.value })} />
              </label>
              <button className="slo-primary" onClick={submit} disabled={creating || !partition}>
                <Plus size={14} /> {creating ? "Creating…" : "Create SLO"}
              </button>
              <p className="slo-hint">
                Fast burn 1h / 14.4x · slow burn 6h / 6x. Empty receivers use the partition default.
              </p>
            </div>
          </section>
        </div>
      ) : (
        <section className="slo-suggestions">
          <div className="slo-section-head">
            <h3><Wand2 size={16} /> Suggested SLOs</h3>
            <span>{suggestions.length} candidates</span>
          </div>
          {suggestions.length === 0 ? (
            <div className="xp-empty">No suggestions yet. Discovered probes and RED metrics appear here.</div>
          ) : (
            <div className="slo-suggestion-grid">
              {suggestions.map((suggestion) => (
                <article className="slo-suggestion" key={suggestion.key}>
                  <div className={`slo-state ${suggestion.autoCreate ? "slo-state--ok" : "slo-state--warn"}`}>
                    {suggestion.autoCreate ? "auto-create" : "suggested"}
                  </div>
                  <h4>{suggestion.service}</h4>
                  <p>{suggestion.reason}</p>
                  <div className="slo-suggestion__actions">
                    <button className="slo-primary" onClick={() => createFromSuggestion(suggestion)}>
                      <Plus size={12} /> Use
                    </button>
                    <button className="slo-ghost" onClick={() => dismissSuggestion(suggestion)}>
                      Dismiss
                    </button>
                  </div>
                </article>
              ))}
            </div>
          )}
        </section>
      )}

      <SLOObjectiveModal
        slo={editing}
        tenant={tenant}
        partition={partition}
        onClose={() => setEditing(null)}
        onSaved={objectiveSaved}
      />
    </div>
  );
}

function SloRow({
  view,
  onEdit,
  onDelete,
  onOpen,
}: {
  view: SLOView;
  onEdit: () => void;
  onDelete: () => void;
  onOpen: () => void;
}) {
  const status: SLOStatus | undefined = view.status;
  return (
    <div
      className="slo-table__row slo-table__row--clickable"
      title="Open SLO detail"
      onClick={onOpen}
    >
      <span>
        <button
          type="button"
          className="slo-open-link"
          onClick={(event) => {
            event.stopPropagation();
            onOpen();
          }}
        >
          <strong>{view.slo.name}</strong>
          <small>{view.slo.service || view.slo.sli.service || view.slo.id}</small>
        </button>
      </span>
      <span>{view.slo.objective.toFixed(2)}% / {view.slo.window || "672h"}</span>
      <span>{sli(status?.sli)}</span>
      <span>{pct(status?.budgetRemaining)}</span>
      <span>
        {status ? `${status.burnFast.toFixed(2)}x / ${status.burnSlow.toFixed(2)}x` : "–"}
      </span>
      <span className={stateClass(status?.state)}>{status?.state || "pending"}</span>
      <span className="slo-table__actions">
        <button
          className="slo-icon-btn slo-icon-btn--edit"
          title="Edit objective"
          aria-label={`Edit objective for ${view.slo.name}`}
          onClick={(event) => {
            event.stopPropagation();
            onEdit();
          }}
        >
          <Pencil size={13} />
        </button>
        <button
          className="slo-icon-btn"
          title="Delete SLO"
          aria-label={`Delete ${view.slo.name}`}
          onClick={(event) => {
            event.stopPropagation();
            onDelete();
          }}
        >
          <Trash2 size={14} />
        </button>
        <ChevronRight size={14} className="slo-row-chevron" />
      </span>
    </div>
  );
}
