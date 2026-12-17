export interface AgentLocation {
  hostname?: string;
  protocol?: string;
}

function defaultAgentBase(location: AgentLocation): string {
  const host = location.hostname || "localhost";
  const proto = location.protocol === "https:" ? "https:" : "http:";
  const isLoopback =
    host === "localhost" ||
    host === "127.0.0.1" ||
    host === "::1" ||
    host === "[::1]";
  const isIP = /^\d{1,3}(?:\.\d{1,3}){3}$/.test(host) || host.includes(":");
  if (!isLoopback && !isIP) {
    const dot = host.indexOf(".");
    if (dot > 0) return `${proto}//agent.${host.slice(dot + 1)}`;
  }
  const urlHost = host.includes(":") && !host.startsWith("[") ? `[${host}]` : host;
  return `${proto}//${urlHost}:9191`;
}

export function resolveAgentBase(
  location: AgentLocation,
  configured?: string
): string {
  return (configured || defaultAgentBase(location)).replace(/\/$/, "");
}

export function agentBase(): string {
  const runtime = (window as unknown as { STRATA_AGENT_URL?: string })
    .STRATA_AGENT_URL;
  const configured =
    runtime || (import.meta.env.VITE_AGENT_URL as string | undefined);
  return resolveAgentBase(window.location, configured);
}

export function openAgentChat(path: string): void {
  window.open(`${agentBase()}${path}`, "_blank", "noopener,noreferrer");
}
