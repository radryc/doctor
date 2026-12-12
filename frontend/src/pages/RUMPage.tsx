import { useEffect, useState } from "react";
import { MonitorSmartphone, RefreshCw } from "lucide-react";
import { api } from "../api/client";

interface RUMSummary {
  pageViews: number;
  errorCount: number;
  errorRate: number;
  vitals: Record<string, { count: number; p50: number; p75: number; p95: number }>;
  topPages: { url: string; count: number }[];
}

export default function RUMPage() {
  const [summary, setSummary] = useState<RUMSummary | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState("");

  const load = () => {
    setLoading(true);
    setError("");
    api
      .getRUMSummary()
      .then((result) => setSummary(result.summary))
      .catch((err) => setError(err instanceof Error ? err.message : "Could not load RUM data"))
      .finally(() => setLoading(false));
  };

  useEffect(() => {
    load();
  }, []);

  return (
    <div className="page">
      <div className="page-header">
        <div>
          <h1 className="page-title">Real user monitoring</h1>
          <p className="page-subtitle">Web vitals, page views, and JavaScript error rate from the browser SDK.</p>
        </div>
        <button type="button" className="btn text-xs" onClick={load} disabled={loading}>
          <RefreshCw size={12} className={loading ? "animate-spin" : ""} /> Refresh
        </button>
      </div>

      {error && <div className="rounded-lg border border-rose-500/30 bg-rose-500/10 px-4 py-2 text-xs text-rose-200">{error}</div>}

      {summary && (
        <div className="grid gap-4 md:grid-cols-3">
          <div className="rounded-lg border border-slate-800 bg-slate-900/50 p-4">
            <div className="text-[11px] uppercase tracking-wide text-slate-500">Page views</div>
            <div className="mt-1 text-2xl font-semibold text-slate-100">{summary.pageViews}</div>
          </div>
          <div className="rounded-lg border border-slate-800 bg-slate-900/50 p-4">
            <div className="text-[11px] uppercase tracking-wide text-slate-500">JS errors</div>
            <div className="mt-1 text-2xl font-semibold text-slate-100">{summary.errorCount}</div>
            <div className="text-[11px] text-slate-500">{(summary.errorRate * 100).toFixed(2)}% of page views</div>
          </div>
          <div className="rounded-lg border border-slate-800 bg-slate-900/50 p-4">
            <div className="text-[11px] uppercase tracking-wide text-slate-500">Vitals tracked</div>
            <div className="mt-1 text-2xl font-semibold text-slate-100">{Object.keys(summary.vitals).length}</div>
          </div>
        </div>
      )}

      <div className="grid gap-4 xl:grid-cols-2">
        <section className="rounded-lg border border-slate-800 bg-slate-900/50">
          <div className="flex items-center gap-2 border-b border-slate-800 px-4 py-3">
            <MonitorSmartphone size={15} className="text-slate-400" />
            <h2 className="text-sm font-semibold text-slate-100">Web vitals</h2>
          </div>
          <table className="w-full text-[12px]">
            <thead>
              <tr className="text-left text-[10px] uppercase tracking-wide text-slate-500">
                <th className="px-4 py-2">Metric</th>
                <th className="px-4 py-2">p50</th>
                <th className="px-4 py-2">p75</th>
                <th className="px-4 py-2">p95</th>
                <th className="px-4 py-2">Samples</th>
              </tr>
            </thead>
            <tbody>
              {Object.entries(summary?.vitals ?? {}).map(([name, vital]) => (
                <tr key={name} className="border-t border-slate-800">
                  <td className="px-4 py-2 font-medium text-slate-200">{name}</td>
                  <td className="px-4 py-2 text-slate-300">{vital.p50.toFixed(0)}</td>
                  <td className="px-4 py-2 text-slate-300">{vital.p75.toFixed(0)}</td>
                  <td className="px-4 py-2 text-slate-300">{vital.p95.toFixed(0)}</td>
                  <td className="px-4 py-2 text-slate-400">{vital.count}</td>
                </tr>
              ))}
              {Object.keys(summary?.vitals ?? {}).length === 0 && (
                <tr><td colSpan={5} className="px-4 py-8 text-center text-slate-500">No vitals recorded yet.</td></tr>
              )}
            </tbody>
          </table>
        </section>

        <section className="rounded-lg border border-slate-800 bg-slate-900/50">
          <div className="border-b border-slate-800 px-4 py-3">
            <h2 className="text-sm font-semibold text-slate-100">Top pages</h2>
          </div>
          <table className="w-full text-[12px]">
            <thead>
              <tr className="text-left text-[10px] uppercase tracking-wide text-slate-500">
                <th className="px-4 py-2">URL</th>
                <th className="px-4 py-2">Views</th>
              </tr>
            </thead>
            <tbody>
              {(summary?.topPages ?? []).map((page) => (
                <tr key={page.url} className="border-t border-slate-800">
                  <td className="truncate px-4 py-2 font-mono text-slate-300">{page.url}</td>
                  <td className="px-4 py-2 text-slate-300">{page.count}</td>
                </tr>
              ))}
              {(summary?.topPages ?? []).length === 0 && (
                <tr><td colSpan={2} className="px-4 py-8 text-center text-slate-500">No page views recorded yet.</td></tr>
              )}
            </tbody>
          </table>
        </section>
      </div>
    </div>
  );
}
