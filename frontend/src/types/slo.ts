export interface SLOBurnWindow {
  window?: string;
  threshold?: number;
  for?: string;
  keepFiringFor?: string;
  severity?: string;
}

export interface SLISpec {
  kind: "probe_availability" | "http_errors" | "http_latency" | "custom_ratio" | string;
  service?: string;
  probe?: string;
  threshold?: string;
  good?: string;
  valid?: string;
  filters?: Record<string, string>;
}

export interface SLODiscovery {
  source?: "user" | "auto" | string;
  key?: string;
}

export interface SLO {
  version?: number;
  id: string;
  tenant: string;
  partition: string;
  name: string;
  description?: string;
  service?: string;
  labels?: Record<string, string>;
  objective: number;
  window?: string;
  enabled?: boolean;
  sli: SLISpec;
  burn?: {
    fast?: SLOBurnWindow;
    slow?: SLOBurnWindow;
  };
  notify?: string[];
  runbookUrl?: string;
  discovery?: SLODiscovery;
}

export interface SLOStatus {
  id: string;
  tenant: string;
  partition: string;
  evaluatedAt: string;
  sli: number;
  objective: number;
  budgetRemaining: number;
  burnFast: number;
  burnSlow: number;
  state: string;
  partial?: boolean;
  error?: string;
  fastThreshold?: number;
  slowThreshold?: number;
}

export interface SLOView {
  slo: SLO;
  status?: SLOStatus;
  expressions?: Record<string, string>;
}

export interface SLOSeriesPoint {
  t: string;
  sli?: number;
  good: number;
  valid: number;
  bad: number;
  burn: number;
}

export interface SLOSeries {
  tenant: string;
  partition: string;
  id: string;
  objective: number;
  window?: string;
  from: string;
  to: string;
  step: string;
  points: SLOSeriesPoint[];
}

export interface SLOListResponse {
  slos: SLOView[];
  returned: number;
}

export interface SLOSuggestion {
  key: string;
  kind: string;
  partition: string;
  service: string;
  probeMode?: string;
  probeCount?: number;
  reason: string;
  autoCreate: boolean;
  slo: SLO;
}

export interface SLOSuggestionListResponse {
  suggestions: SLOSuggestion[];
  returned: number;
}
