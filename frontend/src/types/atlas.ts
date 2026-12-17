export interface AtlasMetadata {
  name: string;
  labels?: Record<string, string>;
  annotations?: Record<string, string>;
}

export interface AtlasPool {
  apiVersion?: string;
  kind?: string;
  metadata: AtlasMetadata;
  spec: {
    kind: "kubernetes" | "api";
    cloud: string;
    region: string;
    marketTier: string;
    enabled: boolean;
    kubernetes?: {
      pusherRef: string;
      clusterName: string;
      nodePool?: string;
      ingressEndpoint: string;
      tlsSAN: string;
    };
    api?: {
      provider: string;
      baseUrl: string;
      models: string[];
      rpmLimit?: number;
      tpmLimit?: number;
      maxConcurrency?: number;
    };
  };
}

export interface AtlasPoolSet {
  apiVersion?: string;
  kind?: string;
  metadata: AtlasMetadata;
  spec: {
    tenant: string;
    pools?: string[];
    selector?: Record<string, string>;
    poolPriority?: string[];
  };
}

export interface AtlasWorkload {
  apiVersion?: string;
  kind?: string;
  metadata: AtlasMetadata;
  spec: {
    tenant: string;
    partition: string;
    service: string;
    intent?: string;
    namespace: string;
    deploymentName: string;
    poolSet: string;
    homePool: string;
    strategy?: string;
    versionSkewPolicy?: string;
    shape?: {
      cpuMillicores?: number;
      memoryBytes?: number;
      estEgressGbPerHr?: number;
    };
    bounds?: {
      minReplicas?: number;
      maxReplicas?: number;
      maxHourlySpendUsd?: number;
      maxScaleStepPerMin?: number;
    };
  };
}

export interface AtlasVirtualKey {
  keyId: string;
  tenant: string;
  partition: string;
  keyHashSha256: string;
  allowedPoolSets?: string[];
  allowedModels?: string[];
  rpmLimit: number;
  tpmLimit: number;
  maxConcurrency?: number;
  dailyBudgetUsd?: number;
  monthlyBudgetUsd?: number;
  enabled: boolean;
}

export interface AtlasCreateKeyRequest {
  tenant: string;
  partition: string;
  rawKey: string;
  keyId?: string;
  allowedPoolSets?: string[];
  allowedModels?: string[];
  rpmLimit: number;
  tpmLimit: number;
  maxConcurrency?: number;
  dailyBudgetUsd?: number;
  monthlyBudgetUsd?: number;
  enabled: boolean;
}

export interface AtlasPoolAllocation {
  pool: string;
  targetReplicas: number;
  trafficWeight: number;
  state: string;
  estHourlyUsd?: number;
}

export interface AtlasCandidateScore {
  pool: string;
  accepted: boolean;
  rejectionReason?: string;
  rejectionDetail?: string;
  computeCostUsd?: number;
  egressCostUsd?: number;
  rttPenalty?: number;
  coldStartPenalty?: number;
  commitmentBonus?: number;
  totalScore?: number;
}

export interface AtlasDecisionTrace {
  epoch: number;
  timestamp?: string;
  trigger: string;
  expectedRelease?: string;
  estimatedSpendUsd?: number;
  summary?: string;
  candidates?: AtlasCandidateScore[];
}

export interface AtlasPlan {
  epoch: number;
  workloadKey: string;
  generatedAt?: string;
  dwellUntil?: string;
  state: string;
  allocations?: AtlasPoolAllocation[];
  trace: AtlasDecisionTrace;
}

export interface AtlasEvent {
  id?: number;
  kind?: string;
  workloadKey?: string;
  tenant?: string;
  partition?: string;
  service?: string;
  epoch?: number;
  trigger?: string;
  state?: string;
  summary?: string;
  timestamp?: string;
  receivedAt?: string;
  expectedRelease?: string;
  estimatedSpendUsd?: number;
  allocations?: AtlasPoolAllocation[];
  trace?: AtlasDecisionTrace;
}
