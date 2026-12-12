import { useEffect, useState } from "react";
import { DatabaseBackup, RefreshCw } from "lucide-react";
import { api } from "../api/client";

interface BackupCatalogEntry {
  component: string;
  rpo: number;
  rto: number;
  method: string;
  cadence: string;
}

function humanDuration(ns: number): string {
  if (!Number.isFinite(ns) || ns <= 0) return "0";
  const seconds = ns / 1e9;
  if (seconds >= 86400) return `${(seconds / 86400).toFixed(1)}d`;
  if (seconds >= 3600) return `${(seconds / 3600).toFixed(1)}h`;
  if (seconds >= 60) return `${(seconds / 60).toFixed(0)}m`;
  return `${seconds.toFixed(0)}s`;
}

export default function BackupsPage() {
  const [catalog, setCatalog] = useState<BackupCatalogEntry[]>([]);
  const [restoreOrder, setRestoreOrder] = useState<string[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState("");

  const load = () => {
    setLoading(true);
    setError("");
    api
      .getBackupCatalog()
      .then((result) => {
        setCatalog(result.catalog ?? []);
        setRestoreOrder(result.restoreOrder ?? []);
      })
      .catch((err) => setError(err instanceof Error ? err.message : "Could not load the backup catalog"))
      .finally(() => setLoading(false));
  };

  useEffect(() => {
    load();
  }, []);

  return (
    <div className="page">
      <div className="page-header">
        <div>
          <h1 className="page-title">Backups</h1>
          <p className="page-subtitle">RTO/RPO targets, backup methods, and restore order.</p>
        </div>
        <button type="button" className="btn text-xs" onClick={load} disabled={loading}>
          <RefreshCw size={12} className={loading ? "animate-spin" : ""} /> Refresh
        </button>
      </div>

      {error && <div className="rounded-lg border border-rose-500/30 bg-rose-500/10 px-4 py-2 text-xs text-rose-200">{error}</div>}

      <section className="rounded-lg border border-slate-800 bg-slate-900/50">
        <div className="flex items-center gap-2 border-b border-slate-800 px-4 py-3">
          <DatabaseBackup size={15} className="text-slate-400" />
          <h2 className="text-sm font-semibold text-slate-100">Recovery objectives</h2>
        </div>
        <div className="overflow-x-auto">
          <table className="w-full text-[12px]">
            <thead>
              <tr className="text-left text-[10px] uppercase tracking-wide text-slate-500">
                <th className="px-4 py-2">Component</th>
                <th className="px-4 py-2">RPO</th>
                <th className="px-4 py-2">RTO</th>
                <th className="px-4 py-2">Method</th>
                <th className="px-4 py-2">Drill cadence</th>
              </tr>
            </thead>
            <tbody>
              {catalog.length === 0 && !loading && (
                <tr><td colSpan={5} className="px-4 py-8 text-center text-slate-500">No catalog entries.</td></tr>
              )}
              {catalog.map((entry) => (
                <tr key={entry.component} className="border-t border-slate-800">
                  <td className="px-4 py-2 font-medium text-slate-200">{entry.component}</td>
                  <td className="px-4 py-2 text-slate-300">{humanDuration(entry.rpo)}</td>
                  <td className="px-4 py-2 text-slate-300">{humanDuration(entry.rto)}</td>
                  <td className="px-4 py-2 text-slate-400">{entry.method}</td>
                  <td className="px-4 py-2 text-slate-400">{entry.cadence}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      </section>

      <section className="rounded-lg border border-slate-800 bg-slate-900/50 p-4">
        <h2 className="text-sm font-semibold text-slate-100">Restore order</h2>
        <ol className="mt-2 list-decimal space-y-1 pl-5 text-[12px] text-slate-300">
          {restoreOrder.map((step) => (
            <li key={step}>{step}</li>
          ))}
        </ol>
      </section>
    </div>
  );
}
