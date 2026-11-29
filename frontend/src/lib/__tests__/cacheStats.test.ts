import { describe, expect, it, vi } from "vitest";
import {
  driftStateTone,
  formatCacheBytes,
  formatCacheHeaderBadge,
  formatPercent,
  formatSavedDuration,
} from "../cacheStats";
import { api } from "../../api/client";

describe("cacheStats helpers", () => {
  it("formats X-Strata-Cache header badges", () => {
    expect(formatCacheHeaderBadge("hit_prefetch", "l1")).toEqual({
      label: "Prefetched · L1",
      tone: "prefetch",
    });
    expect(formatCacheHeaderBadge("hit_normal", "l2")).toEqual({
      label: "Cached · L2",
      tone: "cached",
    });
    expect(formatCacheHeaderBadge("miss", "none")).toEqual({
      label: "Live",
      tone: "live",
    });
    expect(formatCacheHeaderBadge("", "")).toBeNull();
  });

  it("formats percentages, bytes, and saved latency", () => {
    expect(formatPercent(0.742)).toBe("74.2%");
    expect(formatPercent(0)).toBe("0.0%");
    expect(formatCacheBytes(39_845_888)).toBe("38 MiB");
    expect(formatSavedDuration(48_210)).toBe("48.2 s");
    expect(formatSavedDuration(450)).toBe("450 ms");
  });

  it("maps drift states to semantic tones", () => {
    expect(driftStateTone("HEALTHY")).toBe("ok");
    expect(driftStateTone("SHADOW_RECOVERY")).toBe("warn");
    expect(driftStateTone("DRIFT_THROTTLED")).toBe("danger");
    expect(driftStateTone("PAUSED_BACKPRESSURE")).toBe("danger");
  });

  it("extracts cache status headers in queryPrometheusRangeWithMeta", async () => {
    const fetchMock = vi.fn().mockResolvedValue(
      new Response(
        JSON.stringify({ status: "success", data: { resultType: "matrix", result: [] } }),
        {
          status: 200,
          headers: {
            "Content-Type": "application/json",
            "X-Strata-Cache": "hit_prefetch",
            "X-Strata-Cache-Tier": "l1",
          },
        }
      )
    );
    vi.stubGlobal("fetch", fetchMock);
    try {
      const res = await api.queryPrometheusRangeWithMeta(
        new URLSearchParams({ query: "up" })
      );
      expect(res.cacheStatus).toBe("hit_prefetch");
      expect(res.cacheTier).toBe("l1");
      expect(res.data.status).toBe("success");
    } finally {
      vi.unstubAllGlobals();
    }
  });
});
