export type CacheBadgeTone = "prefetch" | "cached" | "live";

export interface CacheBadge {
  label: string;
  tone: CacheBadgeTone;
}

export function formatCacheHeaderBadge(status: string, tier: string): CacheBadge | null {
  const s = status.trim().toLowerCase();
  if (!s) return null;
  const t = tier.trim().toUpperCase();
  if (s === "hit_prefetch") {
    return { label: t && t !== "NONE" ? `Prefetched · ${t}` : "Prefetched", tone: "prefetch" };
  }
  if (s === "hit_normal") {
    return { label: t && t !== "NONE" ? `Cached · ${t}` : "Cached", tone: "cached" };
  }
  if (s === "miss") {
    return { label: "Live", tone: "live" };
  }
  return null;
}

export function formatPercent(ratio: number | undefined): string {
  if (typeof ratio !== "number" || !Number.isFinite(ratio) || ratio <= 0) {
    return "0.0%";
  }
  const pct = Math.min(100, Math.max(0, ratio * 100));
  return `${pct.toFixed(1)}%`;
}

export function formatCacheBytes(bytes: number | undefined): string {
  if (typeof bytes !== "number" || !Number.isFinite(bytes) || bytes <= 0) {
    return "0 B";
  }
  const units = ["B", "KiB", "MiB", "GiB"];
  let idx = 0;
  let val = bytes;
  while (val >= 1024 && idx < units.length - 1) {
    val /= 1024;
    idx += 1;
  }
  return `${val.toFixed(val < 10 && idx > 0 ? 1 : 0)} ${units[idx]}`;
}

export function formatSavedDuration(ms: number | undefined): string {
  if (typeof ms !== "number" || !Number.isFinite(ms) || ms <= 0) {
    return "0 ms";
  }
  if (ms >= 60_000) {
    return `${(ms / 60_000).toFixed(1)} m`;
  }
  if (ms >= 1_000) {
    return `${(ms / 1_000).toFixed(1)} s`;
  }
  return `${Math.round(ms)} ms`;
}

export function driftStateTone(state: string): "ok" | "warn" | "danger" {
  switch (state.trim().toUpperCase()) {
    case "DRIFT_THROTTLED":
    case "PAUSED_BACKPRESSURE":
      return "danger";
    case "SHADOW_RECOVERY":
      return "warn";
    default:
      return "ok";
  }
}
