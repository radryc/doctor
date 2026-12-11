export interface OnCallResolution {
  tenant: string;
  partition: string;
  schedule?: string;
  user?: string;
  rotation?: string;
  override?: string;
  source: string;
  at: string;
  degraded?: boolean;
  detail?: string;
}

export interface OnCallRotation {
  id: string;
  users: string[];
  start: string;
  duration: string;
  handoff?: string;
}

export interface OnCallLayer {
  id?: string;
  users?: string[];
  start?: string;
  duration?: string;
}

export interface OnCallSchedule {
  version: number;
  id: string;
  name: string;
  tenant?: string;
  partition?: string;
  timezone?: string;
  teams?: string[];
  rotations?: OnCallRotation[];
  layers?: OnCallLayer[];
  createdAt?: string;
  updatedAt?: string;
}

export interface OnCallOverride {
  version: number;
  id: string;
  tenant?: string;
  partition?: string;
  schedule: string;
  user: string;
  from: string;
  to: string;
  reason: string;
  createdBy?: string;
  createdAt?: string;
}

export interface OnCallScheduleList {
  schedules: OnCallSchedule[];
}

export interface OnCallOverrideList {
  overrides: OnCallOverride[];
}
