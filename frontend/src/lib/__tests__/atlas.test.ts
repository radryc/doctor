import { describe, expect, it } from "vitest";
import {
  formatAtlasUsd,
  generateAtlasRawKey,
  groupAtlasEvents,
  parseAtlasList,
} from "../atlas";

describe("atlas UI helpers", () => {
  it("generates sk-strata keys with 48 hex chars", () => {
    const key = generateAtlasRawKey();
    expect(key).toMatch(/^sk-strata-[0-9a-f]{48}$/);
    expect(generateAtlasRawKey()).not.toBe(key);
  });

  it("parses comma separated lists", () => {
    expect(parseAtlasList("prod-eu, prod-us ,,")).toEqual(["prod-eu", "prod-us"]);
    expect(parseAtlasList("")).toEqual([]);
  });

  it("formats USD spend", () => {
    expect(formatAtlasUsd(1.23456)).toBe("$1.2346");
    expect(formatAtlasUsd(undefined)).toBe("$0.0000");
  });

  it("collapses repeated unchanged timeline events while keeping state changes", () => {
    const groups = groupAtlasEvents([
      {
        id: 3,
        workloadKey: "default/strata-demo/web",
        epoch: 3,
        trigger: "steady",
        state: "STEADY_LOCAL",
        summary: "steady: 2 target replica(s)",
        timestamp: "2026-12-15T09:00:03Z",
      },
      {
        id: 2,
        workloadKey: "default/strata-demo/web",
        epoch: 2,
        trigger: "steady",
        state: "STEADY_LOCAL",
        summary: "steady: 2 target replica(s)",
        timestamp: "2026-12-15T09:00:00Z",
      },
      {
        id: 1,
        workloadKey: "default/strata-demo/web",
        epoch: 1,
        trigger: "stockout",
        state: "SPILLING_ACTIVE",
        summary: "spilled to gcp-eu",
        timestamp: "2026-12-15T08:59:55Z",
      },
    ]);
    expect(groups).toHaveLength(2);
    expect(groups[0].count).toBe(2);
    expect(groups[0].event.epoch).toBe(3);
    expect(groups[0].earliestTimestamp).toBe("2026-12-15T09:00:00Z");
    expect(groups[1].event.trigger).toBe("stockout");
  });
});
