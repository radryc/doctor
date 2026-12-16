import type { AtlasEvent } from "../types/atlas";

export function generateAtlasRawKey(): string {
  const bytes = new Uint8Array(24);
  if (typeof globalThis.crypto?.getRandomValues === "function") {
    globalThis.crypto.getRandomValues(bytes);
  } else {
    for (let i = 0; i < bytes.length; i++) {
      bytes[i] = Math.floor(Math.random() * 256);
    }
  }
  const hex = Array.from(bytes, (b) => b.toString(16).padStart(2, "0")).join("");
  return `sk-strata-${hex}`;
}

export function parseAtlasList(value: string): string[] {
  return value
    .split(",")
    .map((v) => v.trim())
    .filter(Boolean);
}

export function formatAtlasUsd(value?: number): string {
  return `$${Number(value || 0).toFixed(4)}`;
}

export interface AtlasEventGroup {
  event: AtlasEvent;
  count: number;
  earliestTimestamp?: string;
}

function eventDecisionKey(ev: AtlasEvent): string {
  return JSON.stringify([
    ev.workloadKey ?? "",
    ev.state ?? "",
    ev.trigger ?? "",
    ev.summary ?? "",
    ev.expectedRelease ?? "",
    ev.allocations ?? [],
  ]);
}

/**
 * Collapse consecutive timeline entries that describe the same immutable
 * placement decision. Atlas normally suppresses unchanged reconciles, but
 * this also keeps older stored events readable in the UI.
 */
export function groupAtlasEvents(events: AtlasEvent[]): AtlasEventGroup[] {
  const groups: AtlasEventGroup[] = [];
  for (const event of events) {
    const key = eventDecisionKey(event);
    const last = groups[groups.length - 1];
    if (last && eventDecisionKey(last.event) === key) {
      last.count += 1;
      last.earliestTimestamp = event.timestamp ?? last.earliestTimestamp;
    } else {
      groups.push({
        event,
        count: 1,
        earliestTimestamp: event.timestamp,
      });
    }
  }
  return groups;
}
