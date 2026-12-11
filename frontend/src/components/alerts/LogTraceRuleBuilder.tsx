import { useState } from "react";
import { Play } from "lucide-react";
import { api } from "../../api/client";
import type {
  AlertPreviewResponse,
  AlertRule,
  LogRuleSpec,
  RecordCondition,
  TraceRuleSpec,
} from "../../types/alerts";

interface LogTraceRuleBuilderProps {
  tenant: string;
  partition: string;
  rule: AlertRule;
  onChange: (rule: AlertRule) => void;
  onError: (message: string) => void;
}

function defaultLog(partition: string): LogRuleSpec {
  return {
    selector: `{partition="${partition}"}`,
    window: "5m",
    condition: { type: "count", operator: "gt", threshold: 0 },
    labelAllowlist: ["service", "severity"],
  };
}

function defaultTrace(partition: string): TraceRuleSpec {
  return {
    query: `{ resource.partition = "${partition}" }`,
    window: "5m",
    condition: { type: "count", operator: "gt", threshold: 0 },
    labelAllowlist: ["service", "severity"],
  };
}

const OPERATORS = [
  { value: "gt", label: ">" },
  { value: "gte", label: "≥" },
  { value: "lt", label: "<" },
  { value: "lte", label: "≤" },
  { value: "eq", label: "=" },
  { value: "neq", label: "≠" },
];

export default function LogTraceRuleBuilder({
  tenant,
  partition,
  rule,
  onChange,
  onError,
}: LogTraceRuleBuilderProps) {
  const kind = rule.kind === "trace" ? "trace" : "log";
  const [preview, setPreview] = useState<AlertPreviewResponse | null>(null);
  const [previewError, setPreviewError] = useState("");
  const [previewing, setPreviewing] = useState(false);

  const log = rule.log ?? defaultLog(partition);
  const trace = rule.trace ?? defaultTrace(partition);
  const spec = kind === "trace" ? trace : log;
  const condition = spec.condition ?? { type: "count", operator: "gt", threshold: 0 };

  const update = (patch: Partial<LogRuleSpec & TraceRuleSpec>) => {
    if (kind === "trace") {
      onChange({ ...rule, kind: "trace", mode: "trace", trace: { ...trace, ...patch } });
    } else {
      onChange({ ...rule, kind: "log", mode: "log", log: { ...log, ...patch } });
    }
  };

  const updateCondition = (patch: Partial<RecordCondition>) => {
    update({ condition: { ...condition, ...patch } });
  };

  const runPreview = async () => {
    setPreviewing(true);
    setPreviewError("");
    setPreview(null);
    try {
      const result = await api.previewAlertRule(
        tenant,
        partition,
        kind === "trace" ? { kind: "trace", trace } : { kind: "log", log }
      );
      setPreview(result);
    } catch (error) {
      const message = error instanceof Error ? error.message : "preview failed";
      setPreviewError(message);
      onError(message);
    } finally {
      setPreviewing(false);
    }
  };

  return (
    <div className="space-y-3">
      <label className="block text-[11px] text-slate-400">
        {kind === "trace" ? "TraceQL query" : "Log selector"}
        <textarea
          value={kind === "trace" ? trace.query : log.selector}
          onChange={(event) => update(kind === "trace" ? { query: event.target.value } : { selector: event.target.value })}
          className="mt-1 h-20 w-full resize-y rounded border border-slate-800 bg-slate-950 p-2 font-mono text-[11px] text-slate-300"
          spellCheck={false}
          placeholder={kind === "trace" ? '{ status = error }' : '{service="api"} |= "error"'}
        />
      </label>

      <div className="grid grid-cols-1 gap-2 md:grid-cols-4">
        <label className="block text-[11px] text-slate-400">
          Condition
          <select
            value={condition.type}
            onChange={(event) => updateCondition({ type: event.target.value })}
            className="mt-1 w-full rounded border border-slate-700 bg-slate-950 px-2 py-1.5 text-xs"
          >
            <option value="count">count</option>
            <option value="rate">rate</option>
            <option value="absent">absent</option>
          </select>
        </label>
        <label className="block text-[11px] text-slate-400">
          Operator
          <select
            value={condition.operator || "gt"}
            onChange={(event) => updateCondition({ operator: event.target.value })}
            disabled={condition.type === "absent"}
            className="mt-1 w-full rounded border border-slate-700 bg-slate-950 px-2 py-1.5 text-xs disabled:opacity-50"
          >
            {OPERATORS.map((op) => (
              <option key={op.value} value={op.value}>{op.label}</option>
            ))}
          </select>
        </label>
        <label className="block text-[11px] text-slate-400">
          Threshold
          <input
            type="number"
            min={0}
            value={condition.threshold ?? 0}
            onChange={(event) => updateCondition({ threshold: Number(event.target.value) })}
            disabled={condition.type === "absent"}
            className="mt-1 w-full rounded border border-slate-700 bg-slate-950 px-2 py-1.5 text-xs disabled:opacity-50"
          />
        </label>
        <label className="block text-[11px] text-slate-400">
          Window
          <input
            value={spec.window ?? "5m"}
            onChange={(event) => update({ window: event.target.value })}
            className="mt-1 w-full rounded border border-slate-700 bg-slate-950 px-2 py-1.5 text-xs"
            placeholder="5m"
          />
        </label>
      </div>

      <label className="block text-[11px] text-slate-400">
        Label allowlist (comma separated)
        <input
          value={(spec.labelAllowlist ?? []).join(", ")}
          onChange={(event) => update({
            labelAllowlist: event.target.value.split(",").map((value) => value.trim()).filter(Boolean),
          })}
          className="mt-1 w-full rounded border border-slate-700 bg-slate-950 px-2 py-1.5 font-mono text-xs"
          placeholder="service, severity"
        />
      </label>

      <div className="flex flex-wrap items-center gap-2">
        <button type="button" onClick={() => void runPreview()} disabled={previewing} className="btn text-xs">
          <Play size={12} /> {previewing ? "Running…" : "Run preview"}
        </button>
        {preview && (
          <span className={`rounded border px-2 py-0.5 text-[10px] ${
            preview.wouldFire
              ? "border-rose-500/40 bg-rose-500/10 text-rose-300"
              : "border-emerald-500/40 bg-emerald-500/10 text-emerald-300"
          }`}>
            {preview.wouldFire ? "would fire" : "would not fire"} · value {preview.value ?? "0"}
          </span>
        )}
        {previewError && <span className="text-[10px] text-rose-300">{previewError}</span>}
      </div>

      <p className="text-[10px] text-slate-500">
        v1 supports count, rate, and absent. `trace_id`, `span_id`, `user_id`, and free-text
        labels are rejected; promote at most 12 low-cardinality labels.
      </p>
    </div>
  );
}
