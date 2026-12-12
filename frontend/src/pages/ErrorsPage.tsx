import { useCallback, useEffect, useMemo, useState } from "react";
import { AlertTriangle, Bug, CheckCircle2, EyeOff, RefreshCw } from "lucide-react";
import { api } from "../api/client";
import { useConfig } from "../context/ConfigContext";

interface ErrorIssue {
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

const statusClasses: Record<string, string> = {
  open: "bg-rose-500/15 text-rose-300",
  resolved: "bg-emerald-500/15 text-emerald-300",
  ignored: "bg-slate-600/30 text-slate-300",
};

export default function ErrorsPage() {
  const { config, loaded } = useConfig();
  const [partition, setPartition] = useState("");
  const [status, setStatus] = useState("");
  const [issues, setIssues] = useState<ErrorIssue[]>([]);
  const [selected, setSelected] = useState<ErrorIssue | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    if (!loaded || partition) return;
    const next = config.default_partition || config.accessible_partitions?.[0];
    if (next) setPartition(next);
  }, [loaded, partition, config.default_partition, config.accessible_partitions]);

  const load = useCallback(async () => {
    if (!partition) return;
    setLoading(true);
    setError("");
    try {
      const result = await api.getErrors(config.default_tenant || "default", partition, status || undefined);
      setIssues(result.issues ?? []);
      setSelected((current) => (current && result.issues.some((issue) => issue.id === current.id) ? current : null));
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not load errors");
    } finally {
      setLoading(false);
    }
  }, [partition, status, config.default_tenant]);

  useEffect(() => {
    void load();
  }, [load]);

  const counts = useMemo(() => {
    const out = { open: 0, resolved: 0, ignored: 0 };
    for (const issue of issues) out[issue.status]++;
    return out;
  }, [issues]);

  const updateStatus = async (issue: ErrorIssue, next: ErrorIssue["status"]) => {
    try {
      const updated = await api.updateErrorStatus(issue.id, config.default_tenant || "default", partition, { status: next });
      setIssues((current) => current.map((item) => (item.id === updated.id ? updated : item)));
      setSelected(updated);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not update issue");
    }
  };

  return (
    <div className="page">
      <div className="page-header">
        <div>
          <h1 className="page-title">Errors</h1>
          <p className="page-subtitle">Grouped exceptions, regressions, and release health.</p>
        </div>
        <div className="flex items-center gap-2">
          <select className="input text-xs" value={partition} onChange={(event) => setPartition(event.target.value)}>
            <option value="">Select partition</option>
            {(config.accessible_partitions ?? []).map((item) => (
              <option key={item} value={item}>{item}</option>
            ))}
          </select>
          <select className="input text-xs" value={status} onChange={(event) => setStatus(event.target.value)}>
            <option value="">All statuses</option>
            <option value="open">Open</option>
            <option value="resolved">Resolved</option>
            <option value="ignored">Ignored</option>
          </select>
          <button type="button" className="btn text-xs" onClick={() => void load()} disabled={loading}>
            <RefreshCw size={12} className={loading ? "animate-spin" : ""} /> Refresh
          </button>
        </div>
      </div>

      {error && (
        <div className="rounded-lg border border-rose-500/30 bg-rose-500/10 px-4 py-2 text-xs text-rose-200">{error}</div>
      )}

      <div className="grid gap-4 xl:grid-cols-[minmax(0,1.2fr)_minmax(0,0.8fr)]">
        <section className="rounded-lg border border-slate-800 bg-slate-900/50">
          <div className="flex items-center gap-3 border-b border-slate-800 px-4 py-2 text-[11px] text-slate-400">
            <span>{counts.open} open</span>
            <span>{counts.resolved} resolved</span>
            <span>{counts.ignored} ignored</span>
          </div>
          <div className="divide-y divide-slate-800">
            {issues.length === 0 && !loading && (
              <p className="px-4 py-10 text-center text-xs text-slate-500">
                No error issues for this partition. Exceptions appear here once ingested.
              </p>
            )}
            {issues.map((issue) => (
              <button
                key={issue.id}
                type="button"
                onClick={() => setSelected(issue)}
                className={`flex w-full items-start gap-3 px-4 py-3 text-left hover:bg-slate-800/40 ${selected?.id === issue.id ? "bg-slate-800/50" : ""}`}
              >
                <Bug size={15} className="mt-0.5 text-slate-500" />
                <span className="min-w-0 flex-1">
                  <span className="flex items-center gap-2">
                    <span className="truncate text-xs font-medium text-slate-200">{issue.type || issue.id}</span>
                    {issue.regression && <span className="rounded bg-amber-500/20 px-1.5 py-0.5 text-[10px] text-amber-300">regression</span>}
                  </span>
                  <span className="mt-0.5 block text-[10px] text-slate-500">
                    {issue.service || "unknown service"} · {issue.count} events · last {new Date(issue.lastSeen).toLocaleString()}
                  </span>
                </span>
                <span className={`rounded px-2 py-0.5 text-[10px] ${statusClasses[issue.status]}`}>{issue.status}</span>
              </button>
            ))}
          </div>
        </section>

        <section className="rounded-lg border border-slate-800 bg-slate-900/50 p-4">
          {!selected && <p className="py-10 text-center text-xs text-slate-500">Select an issue to inspect it.</p>}
          {selected && (
            <div className="space-y-4">
              <div>
                <h2 className="text-sm font-semibold text-slate-100">{selected.type}</h2>
                <p className="mt-1 font-mono text-[10px] text-slate-500">{selected.fingerprint}</p>
              </div>
              <dl className="grid grid-cols-2 gap-x-4 gap-y-2 text-[11.5px]">
                <dt className="text-slate-500">Status</dt>
                <dd className={statusClasses[selected.status] + " w-fit rounded px-1.5"}>{selected.status}</dd>
                <dt className="text-slate-500">Service</dt><dd className="text-slate-300">{selected.service || "—"}</dd>
                <dt className="text-slate-500">Events</dt><dd className="text-slate-300">{selected.count}</dd>
                <dt className="text-slate-500">First seen</dt><dd className="text-slate-300">{new Date(selected.firstSeen).toLocaleString()}</dd>
                <dt className="text-slate-500">Last seen</dt><dd className="text-slate-300">{new Date(selected.lastSeen).toLocaleString()}</dd>
                <dt className="text-slate-500">Assignee</dt><dd className="text-slate-300">{selected.assignee || "—"}</dd>
                <dt className="text-slate-500">Release</dt><dd className="text-slate-300">{selected.release || "—"}</dd>
              </dl>
              <div className="flex flex-wrap gap-2">
                <button type="button" className="btn text-xs" onClick={() => void updateStatus(selected, "resolved")}>
                  <CheckCircle2 size={12} /> Resolve
                </button>
                <button type="button" className="btn text-xs" onClick={() => void updateStatus(selected, "ignored")}>
                  <EyeOff size={12} /> Ignore
                </button>
                <button type="button" className="btn text-xs" onClick={() => void updateStatus(selected, "open")}>
                  <AlertTriangle size={12} /> Reopen
                </button>
              </div>
            </div>
          )}
        </section>
      </div>
    </div>
  );
}
