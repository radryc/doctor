import { useCallback, useEffect, useMemo, useState } from "react";
import { useLocation, useNavigate } from "react-router-dom";
import { CalendarClock, PauseCircle, Plus, RefreshCw, Trash2, UserCheck } from "lucide-react";
import { api } from "../api/client";
import { useConfig } from "../context/ConfigContext";
import { pickDefaultPartition } from "../lib/partitionAccess";
import type { OnCallEscalation, OnCallOverride, OnCallResolution, OnCallSchedule } from "../types/oncall";

function iso(value: string): string {
  if (!value) return "";
  const date = new Date(value);
  return Number.isNaN(date.getTime()) ? "" : date.toISOString();
}

function local(value: string | undefined): string {
  if (!value) return "";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return "";
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}T${pad(date.getHours())}:${pad(date.getMinutes())}`;
}

function blankSchedule(partition: string): OnCallSchedule {
  const start = new Date();
  start.setMinutes(0, 0, 0);
  return {
    version: 1,
    id: "",
    name: "",
    tenant: "default",
    partition,
    timezone: "UTC",
    rotations: [{ id: "primary", users: [], start: start.toISOString(), duration: "168h" }],
  };
}

const blankEscalation = (partition: string): OnCallEscalation => ({
  version: 1,
  id: "",
  partition,
  match: { severity: "critical" },
  steps: [{ delay: "0m", target: { schedule: "", runbook: "" } }],
  repeat: "15m",
  until: "acknowledged",
});

const blankOverride = (partition: string): OnCallOverride => {
  const from = new Date();
  const to = new Date(Date.now() + 60 * 60 * 1000);
  return {
    version: 1,
    id: `ov-${Date.now()}`,
    partition,
    schedule: "",
    user: "",
    from: from.toISOString(),
    to: to.toISOString(),
    reason: "",
  };
};

export default function OnCallPage() {
  const { config, loaded } = useConfig();
  const location = useLocation();
  const navigate = useNavigate();
  const search = useMemo(() => new URLSearchParams(location.search), [location.search]);
  const [partition, setPartition] = useState(search.get("partition") || "");
  const [resolution, setResolution] = useState<OnCallResolution | null>(null);
  const [schedules, setSchedules] = useState<OnCallSchedule[]>([]);
  const [overrides, setOverrides] = useState<OnCallOverride[]>([]);
  const [escalations, setEscalations] = useState<OnCallEscalation[]>([]);
  const [escalationDraft, setEscalationDraft] = useState<OnCallEscalation | null>(null);
  const [escalationText, setEscalationText] = useState("");
  const [scheduleDraft, setScheduleDraft] = useState<OnCallSchedule | null>(null);
  const [rotationText, setRotationText] = useState("");
  const [overrideDraft, setOverrideDraft] = useState<OnCallOverride | null>(null);
  const [loading, setLoading] = useState(false);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const [importOpen, setImportOpen] = useState(false);
  const [importProvider, setImportProvider] = useState<"pagerduty" | "goalert" | "fcb">("pagerduty");
  const [importBaseUrl, setImportBaseUrl] = useState("");
  const [importToken, setImportToken] = useState("");
  const [importDryRun, setImportDryRun] = useState(true);

  useEffect(() => {
    if (!loaded || partition) return;
    const next = pickDefaultPartition(config.default_partition, config.accessible_partitions);
    if (next) setPartition(next);
  }, [loaded, partition, config.default_partition, config.accessible_partitions]);

  useEffect(() => {
    const next = new URLSearchParams(location.search);
    if (partition) next.set("partition", partition);
    else next.delete("partition");
    const query = next.toString();
    if (query !== location.search.replace(/^\?/, "")) {
      navigate({ pathname: location.pathname, search: query ? `?${query}` : "" }, { replace: true });
    }
  }, [partition, location.pathname, location.search, navigate]);

  const load = useCallback(async () => {
    if (!partition) return;
    setLoading(true);
    setError("");
    try {
      const [resolved, scheduleList, overrideList, escalationList] = await Promise.all([
        api.resolveOnCall(config.default_tenant || "default", partition),
        api.getOnCallSchedules(config.default_tenant || "default", partition),
        api.getOnCallOverrides(config.default_tenant || "default", partition),
        api.getOnCallEscalations(config.default_tenant || "default", partition),
      ]);
      setResolution(resolved);
      setSchedules(scheduleList.schedules ?? []);
      setOverrides(overrideList.overrides ?? []);
      setEscalations(escalationList.escalations ?? []);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not load on-call state");
    } finally {
      setLoading(false);
    }
  }, [partition, config.default_tenant]);

  useEffect(() => {
    void load();
  }, [load]);

  const partitionOptions = useMemo(() => {
    const values = new Set<string>([
      ...(config.accessible_partitions ?? []),
      ...(config.default_partition ? [config.default_partition] : []),
      partition,
    ].filter(Boolean));
    return [...values].sort();
  }, [config.accessible_partitions, config.default_partition, partition]);

  const beginSchedule = (schedule: OnCallSchedule) => {
    setScheduleDraft(schedule);
    setRotationText(JSON.stringify(schedule.rotations ?? [], null, 2));
  };

  const saveSchedule = async () => {
    if (!scheduleDraft || !partition) return;
    if (!scheduleDraft.id.trim() || !scheduleDraft.name.trim()) {
      setError("Schedule needs an id and a name");
      return;
    }
    let rotations;
    try {
      rotations = JSON.parse(rotationText || "[]");
    } catch (err) {
      setError(`Rotations JSON is invalid: ${err instanceof Error ? err.message : "parse error"}`);
      return;
    }
    if (!Array.isArray(rotations)) {
      setError("Rotations must be a JSON array");
      return;
    }
    setSaving(true);
    setError("");
    try {
      await api.putOnCallSchedule(config.default_tenant || "default", partition, { ...scheduleDraft, rotations });
      setNotice("Schedule saved");
      setScheduleDraft(null);
      await load();
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not save schedule");
    } finally {
      setSaving(false);
    }
  };

  const removeSchedule = async (schedule: OnCallSchedule) => {
    setSaving(true);
    setError("");
    try {
      await api.deleteOnCallSchedule(config.default_tenant || "default", partition, schedule.id);
      setNotice(`Schedule ${schedule.id} deleted`);
      if (scheduleDraft?.id === schedule.id) setScheduleDraft(null);
      await load();
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not delete schedule");
    } finally {
      setSaving(false);
    }
  };

  const importSchedules = async () => {
    if (!partition) return;
    setSaving(true);
    setError("");
    try {
      const result = await api.importOnCallSchedules(config.default_tenant || "default", partition, {
        provider: importProvider,
        baseUrl: importBaseUrl.trim() || undefined,
        token: importToken.trim() || undefined,
        dryRun: importDryRun,
      });
      const skipped = result.skipped?.length ?? 0;
      setNotice(
        `${result.dryRun ? "Previewed" : "Imported"} ${result.imported.length} schedule(s) from ${result.provider}` +
          (skipped ? ` · ${skipped} skipped` : "")
      );
      if (!result.dryRun) {
        setImportOpen(false);
        await load();
      }
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not import schedules");
    } finally {
      setSaving(false);
    }
  };

  const beginEscalation = (escalation: OnCallEscalation) => {
    setEscalationDraft(escalation);
    setEscalationText(JSON.stringify(escalation, null, 2));
  };

  const saveEscalation = async () => {
    if (!escalationDraft || !partition) return;
    let parsed: OnCallEscalation;
    try {
      parsed = JSON.parse(escalationText);
    } catch (err) {
      setError(`Escalation JSON is invalid: ${err instanceof Error ? err.message : "parse error"}`);
      return;
    }
    if (!parsed.id?.trim()) {
      setError("Escalation needs an id");
      return;
    }
    parsed.partition = partition;
    setSaving(true);
    setError("");
    try {
      await api.putOnCallEscalation(config.default_tenant || "default", partition, parsed);
      setNotice("Escalation policy saved");
      setEscalationDraft(null);
      await load();
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not save escalation policy");
    } finally {
      setSaving(false);
    }
  };

  const removeEscalation = async (escalation: OnCallEscalation) => {
    setSaving(true);
    setError("");
    try {
      await api.deleteOnCallEscalation(config.default_tenant || "default", partition, escalation.id);
      setNotice(`Escalation ${escalation.id} deleted`);
      if (escalationDraft?.id === escalation.id) setEscalationDraft(null);
      await load();
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not delete escalation policy");
    } finally {
      setSaving(false);
    }
  };

  const saveOverride = async () => {
    if (!overrideDraft || !partition) return;
    if (!overrideDraft.schedule.trim() || !overrideDraft.user.trim() || !overrideDraft.reason.trim()) {
      setError("Override needs a schedule, user, and reason");
      return;
    }
    setSaving(true);
    setError("");
    try {
      await api.createOnCallOverride(config.default_tenant || "default", partition, overrideDraft);
      setNotice("Override created");
      setOverrideDraft(null);
      await load();
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not create override");
    } finally {
      setSaving(false);
    }
  };

  const removeOverride = async (override: OnCallOverride) => {
    setSaving(true);
    setError("");
    try {
      await api.deleteOnCallOverride(config.default_tenant || "default", partition, override.id);
      setNotice(`Override ${override.id} deleted`);
      await load();
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not delete override");
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="p-6 space-y-5">
      <header className="flex flex-wrap items-end justify-between gap-3">
        <div>
          <p className="text-[10px] font-bold uppercase tracking-[0.1em] text-primary">Operations</p>
          <h1 className="text-[22px] font-bold tracking-tight text-slate-100">On-call</h1>
          <p className="text-[13px] text-slate-400">
            Who is on call now, rotation schedules, and overrides for a partition.
          </p>
        </div>
        <div className="flex items-center gap-2">
          <label className="text-[11px] text-slate-500" htmlFor="oncallPartition">Partition</label>
          <select
            id="oncallPartition"
            value={partition}
            onChange={(event) => setPartition(event.target.value)}
            className="rounded border border-slate-700 bg-slate-950 px-2 py-1.5 text-xs text-slate-200"
          >
            {partitionOptions.map((name) => <option key={name} value={name}>{name}</option>)}
          </select>
          <button type="button" className="btn text-xs" onClick={() => void load()} disabled={loading}>
            <RefreshCw size={12} className={loading ? "animate-spin" : ""} /> Refresh
          </button>
        </div>
      </header>

      {error && <div className="rounded-lg border border-rose-500/40 bg-rose-500/10 px-4 py-2 text-xs text-rose-200">{error}</div>}
      {notice && <div className="rounded-lg border border-emerald-500/40 bg-emerald-500/10 px-4 py-2 text-xs text-emerald-200">{notice}</div>}

      <section className="rounded-lg border border-slate-800 bg-slate-900/50 p-4">
        <div className="flex items-center gap-3">
          <span className="inline-flex h-9 w-9 items-center justify-center rounded-full border border-emerald-500/40 bg-emerald-500/10 text-emerald-300">
            <UserCheck size={18} />
          </span>
          <div className="min-w-0">
            <div className="text-[11px] uppercase tracking-wide text-slate-500">On call now</div>
            <div className="text-lg font-semibold text-slate-100">
              {resolution?.user || "No rotation covers this time"}
            </div>
            <div className="text-[11px] text-slate-400">
              {resolution
                ? `${resolution.source}${resolution.schedule ? ` · ${resolution.schedule}` : ""}${resolution.rotation ? ` · ${resolution.rotation}` : ""}${resolution.override ? ` · override ${resolution.override}` : ""}`
                : "Resolve to see the current target"}
            </div>
          </div>
          {resolution?.degraded && (
            <span className="ml-auto rounded border border-amber-500/40 bg-amber-500/10 px-2 py-1 text-[10px] text-amber-300">
              provider degraded
            </span>
          )}
        </div>
        {resolution?.detail && <p className="mt-2 text-[11px] text-slate-500">{resolution.detail}</p>}
      </section>

      <div className="grid gap-5 xl:grid-cols-2">
        <section className="rounded-lg border border-slate-800 bg-slate-900/50">
          <div className="flex items-center justify-between border-b border-slate-800 px-4 py-3">
            <div>
              <h2 className="text-sm font-semibold text-slate-100">Schedules</h2>
              <p className="text-[11px] text-slate-500">Rotations and follow-the-sun layers.</p>
            </div>
            <div className="flex items-center gap-2">
              <button type="button" className="btn text-xs" onClick={() => setImportOpen((open) => !open)}>
                Import
              </button>
              <button type="button" className="btn text-xs" onClick={() => beginSchedule(blankSchedule(partition))}>
                <Plus size={12} /> New schedule
              </button>
            </div>
          </div>
          {importOpen && (
            <div className="space-y-2 border-b border-slate-800 bg-slate-950/40 px-4 py-3">
              <div className="flex flex-wrap items-center gap-2">
                <select
                  className="input text-xs"
                  value={importProvider}
                  onChange={(event) => setImportProvider(event.target.value as typeof importProvider)}
                >
                  <option value="pagerduty">PagerDuty</option>
                  <option value="goalert">GoAlert</option>
                  <option value="fcb">FCB</option>
                </select>
                <input
                  className="input min-w-[180px] flex-1 text-xs"
                  placeholder="provider base URL"
                  value={importBaseUrl}
                  onChange={(event) => setImportBaseUrl(event.target.value)}
                />
                <input
                  className="input min-w-[120px] flex-1 text-xs"
                  placeholder="token (optional)"
                  type="password"
                  value={importToken}
                  onChange={(event) => setImportToken(event.target.value)}
                />
              </div>
              <div className="flex items-center justify-between">
                <label className="flex items-center gap-2 text-[11px] text-slate-400">
                  <input type="checkbox" checked={importDryRun} onChange={(event) => setImportDryRun(event.target.checked)} />
                  Preview only (do not write)
                </label>
                <button type="button" className="btn text-xs" disabled={saving || !importBaseUrl.trim()} onClick={() => void importSchedules()}>
                  {importDryRun ? "Preview" : "Import"}
                </button>
              </div>
            </div>
          )}
          <div className="divide-y divide-slate-800">
            {schedules.length === 0 && <p className="px-4 py-6 text-xs text-slate-500">No native schedules for this partition.</p>}
            {schedules.map((schedule) => (
              <button
                key={schedule.id}
                type="button"
                onClick={() => beginSchedule({ ...schedule })}
                className="flex w-full items-center gap-3 px-4 py-3 text-left hover:bg-slate-800/40"
              >
                <CalendarClock size={15} className="text-slate-500" />
                <span className="min-w-0 flex-1">
                  <span className="block text-xs font-medium text-slate-200">{schedule.name || schedule.id}</span>
                  <span className="block text-[10px] text-slate-500">
                    {schedule.id} · {schedule.timezone || "UTC"} · {(schedule.rotations ?? []).length} rotations
                  </span>
                </span>
                <Trash2
                  size={14}
                  className="text-slate-500 hover:text-rose-300"
                  onClick={(event) => {
                    event.stopPropagation();
                    void removeSchedule(schedule);
                  }}
                />
              </button>
            ))}
          </div>
          {scheduleDraft && (
            <div className="border-t border-slate-800 p-4 space-y-3">
              <div className="grid grid-cols-2 gap-2">
                <input
                  value={scheduleDraft.id}
                  onChange={(event) => setScheduleDraft({ ...scheduleDraft, id: event.target.value })}
                  placeholder="schedule id"
                  className="rounded border border-slate-700 bg-slate-950 px-2 py-1.5 text-xs"
                />
                <input
                  value={scheduleDraft.name}
                  onChange={(event) => setScheduleDraft({ ...scheduleDraft, name: event.target.value })}
                  placeholder="display name"
                  className="rounded border border-slate-700 bg-slate-950 px-2 py-1.5 text-xs"
                />
                <input
                  value={scheduleDraft.timezone || "UTC"}
                  onChange={(event) => setScheduleDraft({ ...scheduleDraft, timezone: event.target.value })}
                  placeholder="timezone"
                  className="rounded border border-slate-700 bg-slate-950 px-2 py-1.5 text-xs"
                />
              </div>
              <label className="block text-[11px] text-slate-400">
                Rotations (JSON)
                <textarea
                  value={rotationText}
                  onChange={(event) => setRotationText(event.target.value)}
                  className="mt-1 h-40 w-full resize-y rounded border border-slate-800 bg-slate-950 p-2 font-mono text-[11px] text-slate-300"
                  spellCheck={false}
                />
              </label>
              <div className="flex justify-end gap-2">
                <button type="button" className="btn text-xs" onClick={() => setScheduleDraft(null)}>Cancel</button>
                <button type="button" className="btn btn--primary text-xs" disabled={saving} onClick={() => void saveSchedule()}>
                  {saving ? "Saving…" : "Save schedule"}
                </button>
              </div>
            </div>
          )}
        </section>

        <section className="rounded-lg border border-slate-800 bg-slate-900/50">
          <div className="flex items-center justify-between border-b border-slate-800 px-4 py-3">
            <div>
              <h2 className="text-sm font-semibold text-slate-100">Overrides</h2>
              <p className="text-[11px] text-slate-500">Temporary replacements for a schedule.</p>
            </div>
            <button type="button" className="btn text-xs" onClick={() => setOverrideDraft(blankOverride(partition))}>
              <Plus size={12} /> New override
            </button>
          </div>
          <div className="divide-y divide-slate-800">
            {overrides.length === 0 && <p className="px-4 py-6 text-xs text-slate-500">No overrides for this partition.</p>}
            {overrides.map((override) => (
              <div key={override.id} className="flex items-start gap-3 px-4 py-3">
                <PauseCircle size={15} className="mt-0.5 text-slate-500" />
                <div className="min-w-0 flex-1">
                  <div className="text-xs font-medium text-slate-200">{override.user} · {override.schedule}</div>
                  <div className="text-[10px] text-slate-500">
                    {new Date(override.from).toLocaleString()} → {new Date(override.to).toLocaleString()}
                  </div>
                  <div className="text-[11px] text-slate-400">{override.reason}</div>
                </div>
                <Trash2
                  size={14}
                  className="text-slate-500 hover:text-rose-300"
                  onClick={() => void removeOverride(override)}
                />
              </div>
            ))}
          </div>
          {overrideDraft && (
            <div className="border-t border-slate-800 p-4 space-y-3">
              <div className="grid grid-cols-2 gap-2">
                <input
                  value={overrideDraft.schedule}
                  onChange={(event) => setOverrideDraft({ ...overrideDraft, schedule: event.target.value })}
                  placeholder="schedule id"
                  className="rounded border border-slate-700 bg-slate-950 px-2 py-1.5 text-xs"
                />
                <input
                  value={overrideDraft.user}
                  onChange={(event) => setOverrideDraft({ ...overrideDraft, user: event.target.value })}
                  placeholder="user (email or handle)"
                  className="rounded border border-slate-700 bg-slate-950 px-2 py-1.5 text-xs"
                />
                <label className="text-[11px] text-slate-400">
                  From
                  <input
                    type="datetime-local"
                    value={local(overrideDraft.from)}
                    onChange={(event) => setOverrideDraft({ ...overrideDraft, from: iso(event.target.value) })}
                    className="mt-1 w-full rounded border border-slate-700 bg-slate-950 px-2 py-1.5 text-xs"
                  />
                </label>
                <label className="text-[11px] text-slate-400">
                  To
                  <input
                    type="datetime-local"
                    value={local(overrideDraft.to)}
                    onChange={(event) => setOverrideDraft({ ...overrideDraft, to: iso(event.target.value) })}
                    className="mt-1 w-full rounded border border-slate-700 bg-slate-950 px-2 py-1.5 text-xs"
                  />
                </label>
              </div>
              <input
                value={overrideDraft.reason}
                onChange={(event) => setOverrideDraft({ ...overrideDraft, reason: event.target.value })}
                placeholder="reason"
                className="w-full rounded border border-slate-700 bg-slate-950 px-2 py-1.5 text-xs"
              />
              <div className="flex justify-end gap-2">
                <button type="button" className="btn text-xs" onClick={() => setOverrideDraft(null)}>Cancel</button>
                <button type="button" className="btn btn--primary text-xs" disabled={saving} onClick={() => void saveOverride()}>
                  {saving ? "Saving…" : "Create override"}
                </button>
              </div>
            </div>
          )}
        </section>
      </div>

      <section className="rounded-lg border border-slate-800 bg-slate-900/50">
        <div className="flex items-center justify-between border-b border-slate-800 px-4 py-3">
          <div>
            <h2 className="text-sm font-semibold text-slate-100">Escalation policies</h2>
            <p className="text-[11px] text-slate-500">
              Steps page the target and may dispatch a Guardian runbook via <code>target.runbook</code>.
            </p>
          </div>
          <button type="button" className="btn text-xs" onClick={() => beginEscalation(blankEscalation(partition))}>
            <Plus size={12} /> New policy
          </button>
        </div>
        <div className="divide-y divide-slate-800">
          {escalations.length === 0 && <p className="px-4 py-6 text-xs text-slate-500">No escalation policies for this partition.</p>}
          {escalations.map((escalation) => (
            <button
              key={escalation.id}
              type="button"
              onClick={() => beginEscalation({ ...escalation })}
              className="flex w-full items-center gap-3 px-4 py-3 text-left hover:bg-slate-800/40"
            >
              <CalendarClock size={15} className="text-slate-500" />
              <span className="min-w-0 flex-1">
                <span className="block text-xs font-medium text-slate-200">{escalation.id}</span>
                <span className="block text-[10px] text-slate-500">
                  {escalation.steps?.length ?? 0} steps
                  {escalation.repeat ? ` · repeat ${escalation.repeat}` : ""}
                  {escalation.until ? ` · until ${escalation.until}` : ""}
                </span>
              </span>
              <Trash2
                size={14}
                className="text-slate-500 hover:text-rose-300"
                onClick={(event) => {
                  event.stopPropagation();
                  void removeEscalation(escalation);
                }}
              />
            </button>
          ))}
        </div>
        {escalationDraft && (
          <div className="border-t border-slate-800 p-4 space-y-3">
            <textarea
              value={escalationText}
              onChange={(event) => setEscalationText(event.target.value)}
              className="h-64 w-full resize-y rounded border border-slate-800 bg-slate-950 p-2 font-mono text-[11px] text-slate-300"
              spellCheck={false}
            />
            <div className="flex justify-end gap-2">
              <button type="button" className="btn text-xs" onClick={() => setEscalationDraft(null)}>Cancel</button>
              <button type="button" className="btn btn--primary text-xs" disabled={saving} onClick={() => void saveEscalation()}>
                {saving ? "Saving…" : "Save policy"}
              </button>
            </div>
          </div>
        )}
      </section>
    </div>
  );
}
