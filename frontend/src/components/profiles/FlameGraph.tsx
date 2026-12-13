import { useMemo } from "react";

export interface FlameRow {
  stack: string;
  value?: number;
  current?: number;
  baseline?: number;
  delta?: number;
}

interface Frame {
  key: string;
  name: string;
  stack: string;
  depth: number;
  value: number;
  current: number;
  baseline: number;
  delta: number;
  children: Map<string, Frame>;
}

const DEPTH_COLORS = [
  "bg-sky-500/50",
  "bg-cyan-500/45",
  "bg-teal-500/40",
  "bg-emerald-500/40",
  "bg-indigo-500/40",
  "bg-violet-500/40",
  "bg-fuchsia-500/35",
  "bg-rose-500/35",
];

function newFrame(name: string, stack: string, depth: number): Frame {
  return { key: stack, name, stack, depth, value: 0, current: 0, baseline: 0, delta: 0, children: new Map() };
}

/**
 * Renders a classic icicle/flame graph: nested frames whose width is the
 * sample count (or the absolute delta in diff mode). A single stack like
 * `main;api;handler` therefore shows three nested bars, not one leaf.
 */
export default function FlameGraph({ rows, diff = false }: { rows: FlameRow[]; diff?: boolean }) {
  const { frames, depth } = useMemo(() => {
    const root = newFrame("", "", 0);
    for (const row of rows) {
      const parts = row.stack.split(";").filter(Boolean);
      if (parts.length === 0) continue;
      const current = row.current ?? row.value ?? 0;
      const baseline = row.baseline ?? 0;
      const delta = row.delta ?? (diff ? current - baseline : 0);
      const weight = diff ? Math.max(current, baseline) : Math.max(0, current);
      let node = root;
      for (let i = 0; i < parts.length; i++) {
        const stack = parts.slice(0, i + 1).join(";");
        let child = node.children.get(parts[i]);
        if (!child) {
          child = newFrame(parts[i], stack, i + 1);
          node.children.set(parts[i], child);
        }
        child.current += current;
        child.baseline += baseline;
        child.delta += delta;
        child.value += weight;
        node = child;
      }
    }

    const roots = Array.from(root.children.values()).sort((a, b) => b.value - a.value);
    const total = roots.reduce((sum, node) => sum + node.value, 0) || 1;
    const out: Array<{ frame: Frame; x: number; width: number }> = [];
    let maxDepth = 0;

    const layout = (node: Frame, x: number, width: number) => {
      maxDepth = Math.max(maxDepth, node.depth);
      out.push({ frame: node, x, width });
      const children = Array.from(node.children.values()).sort((a, b) => b.value - a.value);
      const weights = children.reduce((sum, child) => sum + child.value, 0) || 1;
      let cursor = x;
      for (const child of children) {
        const childWidth = width * (child.value / weights);
        layout(child, cursor, childWidth);
        cursor += childWidth;
      }
    };

    let cursor = 0;
    for (const node of roots) {
      const width = (node.value / total) * 100;
      layout(node, cursor, width);
      cursor += width;
    }
    return { frames: out, depth: maxDepth };
  }, [rows, diff]);

  if (frames.length === 0) {
    return <div className="text-xs text-slate-500">No samples in this profile.</div>;
  }

  const rowHeight = 22;
  const height = Math.max(1, depth) * rowHeight + 4;

  return (
    <div className="space-y-2">
      <div className="flex items-center justify-between text-[10px] uppercase tracking-wide text-slate-500">
        <span>{diff ? "Red = more samples, green = fewer" : "Width = samples"}</span>
        <span>{diff ? "flame graph diff" : `${frames.length} frames`}</span>
      </div>
      <div className="relative w-full overflow-hidden rounded bg-slate-950/60" style={{ height }}>
        {frames.map(({ frame, x, width }) => {
          const color = diff
            ? frame.delta > 0
              ? "bg-rose-500/60"
              : frame.delta < 0
                ? "bg-emerald-500/60"
                : "bg-slate-500/40"
            : DEPTH_COLORS[(frame.depth - 1) % DEPTH_COLORS.length];
          const label = diff ? `${frame.name} · Δ${frame.delta}` : `${frame.name} · ${frame.current}`;
          return (
            <div
              key={frame.key}
              className={`absolute overflow-hidden rounded-sm border border-slate-950/70 px-1 text-[10px] leading-5 text-slate-100/90 ${color}`}
              style={{
                left: `${x}%`,
                width: `${Math.max(width, 0.15)}%`,
                top: (frame.depth - 1) * rowHeight + 2,
                height: rowHeight - 2,
              }}
              title={
                diff
                  ? `${frame.stack}\ncurrent=${frame.current} baseline=${frame.baseline} delta=${frame.delta}`
                  : `${frame.stack}\nvalue=${frame.current}`
              }
            >
              <span className="block truncate">{label}</span>
            </div>
          );
        })}
      </div>
    </div>
  );
}
