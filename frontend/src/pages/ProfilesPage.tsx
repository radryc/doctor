import { useEffect, useMemo, useState } from "react";
import { Download, Flame, RefreshCw } from "lucide-react";
import { api } from "../api/client";

interface ProfileRecord {
  id: string;
  partition?: string;
  bytes: number;
  createdAt: string;
  meta: { service: string; type: string; at: string; pod?: string; version?: string };
}

interface SummaryRow {
  service: string;
  type: string;
  partition?: string;
  date: string;
  count: number;
  bytes: number;
}

interface Stack {
  stack: string;
  value: number;
}

interface StackDiff {
  stack: string;
  current: number;
  baseline: number;
  delta: number;
}

function formatBytes(bytes: number) {
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KiB`;
  return `${(bytes / (1024 * 1024)).toFixed(1)} MiB`;
}

export default function ProfilesPage() {
  const [profiles, setProfiles] = useState<ProfileRecord[]>([]);
  const [summary, setSummary] = useState<SummaryRow[]>([]);
  const [services, setServices] = useState<string[]>([]);
  const [service, setService] = useState("");
  const [type, setType] = useState("");
  const [selected, setSelected] = useState("");
  const [baseline, setBaseline] = useState("");
  const [stacks, setStacks] = useState<Stack[]>([]);
  const [diff, setDiff] = useState<StackDiff[] | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState("");

  const load = () => {
    setLoading(true);
    setError("");
    Promise.all([
      api.getProfileServices(),
      api.getProfileSummary(),
      api.getProfileQuery({ service, type }),
    ])
      .then(([serviceList, summaryResult, query]) => {
        setServices(serviceList.services);
        setSummary(summaryResult.summary);
        setProfiles(query.profiles);
        if (!selected && query.profiles.length > 0) setSelected(query.profiles[0].id);
      })
      .catch((err) => setError(err instanceof Error ? err.message : "Could not load profiles"))
      .finally(() => setLoading(false));
  };

  useEffect(() => {
    load();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [service, type]);

  useEffect(() => {
    if (!selected) {
      setStacks([]);
      setDiff(null);
      return;
    }
    if (baseline && baseline !== selected) {
      api
        .getProfileDiff(selected, baseline)
        .then((result) => {
          setDiff(result.stacks);
          setStacks([]);
        })
        .catch((err) => setError(err instanceof Error ? err.message : "Could not load profile diff"));
      return;
    }
    api
      .getProfileFlamegraph(selected)
      .then((result) => {
        setStacks(result.stacks);
        setDiff(null);
      })
      .catch((err) => setError(err instanceof Error ? err.message : "Could not load flame graph"));
  }, [selected, baseline]);

  const rows = useMemo(
    () =>
      diff
        ? diff.map((row) => ({ stack: row.stack, value: row.delta }))
        : stacks.map((row) => ({ stack: row.stack, value: row.value })),
    [diff, stacks]
  );

  const max = useMemo(() => Math.max(1, ...rows.map((row) => Math.abs(row.value))), [rows]);

  return (
    <div className="page">
      <div className="page-header">
        <div>
          <h1 className="page-title">Profiles</h1>
          <p className="page-subtitle">
            pprof chunks, columnar trends, and current-vs-baseline flame-graph diffs.
          </p>
        </div>
        <button type="button" className="btn text-xs" onClick={load} disabled={loading}>
          <RefreshCw size={12} className={loading ? "animate-spin" : ""} /> Refresh
        </button>
      </div>

      {error && (
        <div className="rounded-lg border border-rose-500/30 bg-rose-500/10 px-4 py-2 text-xs text-rose-200">
          {error}
        </div>
      )}

      <div className="grid gap-4 md:grid-cols-3">
        <label className="rounded-lg border border-slate-800 bg-slate-900/50 p-3 text-xs text-slate-300">
          Service
          <select
            className="mt-1 w-full rounded border border-slate-700 bg-slate-950 px-2 py-1 text-xs"
            value={service}
            onChange={(event) => setService(event.target.value)}
          >
            <option value="">All services</option>
            {services.map((name) => (
              <option key={name} value={name}>
                {name}
              </option>
            ))}
          </select>
        </label>
        <label className="rounded-lg border border-slate-800 bg-slate-900/50 p-3 text-xs text-slate-300">
          Type
          <select
            className="mt-1 w-full rounded border border-slate-700 bg-slate-950 px-2 py-1 text-xs"
            value={type}
            onChange={(event) => setType(event.target.value)}
          >
            <option value="">All types</option>
            <option value="cpu">cpu</option>
            <option value="heap">heap</option>
            <option value="goroutine">goroutine</option>
          </select>
        </label>
        <label className="rounded-lg border border-slate-800 bg-slate-900/50 p-3 text-xs text-slate-300">
          Baseline (diff)
          <select
            className="mt-1 w-full rounded border border-slate-700 bg-slate-950 px-2 py-1 text-xs"
            value={baseline}
            onChange={(event) => setBaseline(event.target.value)}
          >
            <option value="">None (single profile)</option>
            {profiles.map((profile) => (
              <option key={profile.id} value={profile.id}>
                {profile.id} · {profile.meta.service}/{profile.meta.type}
              </option>
            ))}
          </select>
        </label>
      </div>

      <div className="grid gap-4 xl:grid-cols-3">
        <section className="rounded-lg border border-slate-800 bg-slate-900/50 xl:col-span-1">
          <div className="flex items-center gap-2 border-b border-slate-800 px-4 py-3">
            <Flame size={15} className="text-slate-400" />
            <h2 className="text-sm font-semibold text-slate-100">Profiles</h2>
          </div>
          <div className="max-h-[420px] overflow-auto">
            {profiles.map((profile) => (
              <button
                key={profile.id}
                type="button"
                onClick={() => setSelected(profile.id)}
                className={`flex w-full items-center justify-between gap-2 border-b border-slate-800/60 px-4 py-2 text-left text-[12px] ${
                  selected === profile.id ? "bg-slate-800/60 text-slate-100" : "text-slate-300 hover:bg-slate-800/30"
                }`}
              >
                <span>
                  <span className="block font-medium">
                    {profile.meta.service} · {profile.meta.type}
                  </span>
                  <span className="text-[10px] text-slate-500">
                    {new Date(profile.meta.at).toLocaleString()} · {formatBytes(profile.bytes)}
                  </span>
                </span>
                <span className="text-[10px] text-slate-500">{profile.id}</span>
              </button>
            ))}
            {profiles.length === 0 && (
              <div className="px-4 py-6 text-xs text-slate-500">No profiles ingested yet.</div>
            )}
          </div>
        </section>

        <section className="rounded-lg border border-slate-800 bg-slate-900/50 xl:col-span-2">
          <div className="flex items-center justify-between border-b border-slate-800 px-4 py-3">
            <h2 className="text-sm font-semibold text-slate-100">
              {diff ? "Flame graph diff" : "Flame graph"}
            </h2>
            {selected && (
              <a className="btn text-xs" href={api.profileRawUrl(selected)}>
                <Download size={12} /> Raw pprof
              </a>
            )}
          </div>
          <div className="space-y-1 p-4">
            {rows.slice(0, 40).map((row) => {
              const stack = row.stack;
              const depth = Math.max(0, stack.split(";").length - 1);
              const value = row.value;
              const width = `${Math.max(1, (Math.abs(value) / max) * 100)}%`;
              const color = diff
                ? value > 0
                  ? "bg-rose-500/40"
                  : "bg-emerald-500/40"
                : "bg-sky-500/30";
              const label = stack.split(";").pop() ?? stack;
              return (
                <div
                  key={stack + value}
                  className="group relative h-5 w-full rounded bg-slate-950/50"
                  title={`${stack} · ${value}`}
                >
                  <div className={`h-5 rounded ${color}`} style={{ width }}>
                    <span className="truncate px-2 text-[10px] leading-5 text-slate-100" style={{ paddingLeft: 8 + depth * 10 }}>
                      {label} · {value}
                    </span>
                  </div>
                </div>
              );
            })}
            {rows.length === 0 && (
              <div className="text-xs text-slate-500">
                {selected ? "No samples in this profile." : "Select a profile to render the flame graph."}
              </div>
            )}
          </div>
        </section>
      </div>

      <section className="rounded-lg border border-slate-800 bg-slate-900/50">
        <div className="border-b border-slate-800 px-4 py-3">
          <h2 className="text-sm font-semibold text-slate-100">Profile volume by day</h2>
        </div>
        <table className="w-full text-[12px]">
          <thead>
            <tr className="text-left text-[10px] uppercase tracking-wide text-slate-500">
              <th className="px-4 py-2">Date</th>
              <th className="px-4 py-2">Service</th>
              <th className="px-4 py-2">Type</th>
              <th className="px-4 py-2">Count</th>
              <th className="px-4 py-2">Bytes</th>
            </tr>
          </thead>
          <tbody>
            {summary.slice(0, 20).map((row) => (
              <tr key={`${row.date}-${row.service}-${row.type}`} className="border-t border-slate-800/60 text-slate-300">
                <td className="px-4 py-2">{row.date}</td>
                <td className="px-4 py-2">{row.service}</td>
                <td className="px-4 py-2">{row.type}</td>
                <td className="px-4 py-2">{row.count}</td>
                <td className="px-4 py-2">{formatBytes(row.bytes)}</td>
              </tr>
            ))}
            {summary.length === 0 && (
              <tr>
                <td className="px-4 py-4 text-xs text-slate-500" colSpan={5}>
                  No profile summary yet.
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </section>
    </div>
  );
}
