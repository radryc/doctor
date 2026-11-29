import type { Alert } from "../types/alerts";

export interface AlertExploreLink {
  key: "logs" | "traces" | "metrics";
  label: string;
  to: string;
}

/**
 * Build Doctor explore links for one alert. Every generated alert (Guardian
 * partition alerts, Sentinel/SLO burn rules, AWS/GCP intake, secret drift)
 * carries partition labels, and service/intent/asset where known, so the UI can
 * always offer logs, traces, and metrics instead of only the Agent triage link.
 */
export function alertExploreLinks(alert: Alert): AlertExploreLink[] {
  const labels = alert.labels ?? {};
  const partition = (
    alert.partition ||
    labels.partition ||
    labels.guardian_partition ||
    ""
  ).trim();
  if (!partition) return [];

  const service = (labels.service || labels.guardian_service || "").trim();
  const intent = (labels.guardian_intent || labels.intent || "").trim();
  const asset = (labels.guardian_asset || labels.asset || "").trim();
  const tenant = alert.tenant || "default";

  const base = new URLSearchParams({ tenant, partition });

  const logs = new URLSearchParams(base);
  logs.set("range", "60");
  logs.set("sev", "ERR");
  if (service) logs.set("service", service);

  const traces = new URLSearchParams(base);
  traces.set("range", "60");
  if (service) traces.set("service", service);

  const metrics = new URLSearchParams(base);
  if (intent) metrics.set("intent", intent);
  if (asset) metrics.set("asset", asset);

  return [
    { key: "logs", label: "Logs", to: `/logs?${logs.toString()}` },
    { key: "traces", label: "Traces", to: `/traces?${traces.toString()}` },
    { key: "metrics", label: "Metrics", to: `/metrics?${metrics.toString()}` },
  ];
}
