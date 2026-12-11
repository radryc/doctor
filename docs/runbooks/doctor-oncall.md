# Runbook — doctor-oncall

**Service:** `doctor-oncall` (P0-01, phase 0 read-only)
**Owner:** on-call platform
**Runbook URL:** set `DOCTOR_ONCALL_RUNBOOK_URL` to this file's published URL.

## What it does

Resolves "who is on call" for a schedule at a point in time. Phase 0 is
read-only: it serves schedules, overrides, escalation policies, and the current
responder. It does not page anyone yet (delivery stays in `doctor-sentinel`).

## Health

- `GET /healthz` → `ok`
- `GET /v1/meta` → `{component, provider, runbookUrl}`
- `GET /metrics` → Prometheus metrics
- `GET /v1/oncall/resolve?tenant=&partition=&schedule=&at=` → responder

## Common failures

| Symptom | Cause | Action |
|---|---|---|
| Startup: `DOCTOR_ONCALL_ENABLED=false` | Flag off (default) | Set `DOCTOR_ONCALL_ENABLED=true`. |
| Startup: MonoFS addr/token required | Missing `DOCTOR_ONCALL_MONOFS_ADDR` / `DOCTOR_ONCALL_MONOFS_TOKEN` | Set both (or the shared `DOCTOR_MONOFS_*`). |
| `/v1/oncall/resolve` 404 `not found` | No schedule with that id | Create the schedule; check tenant/partition. |
| `source: fallback`, empty user | Schedule exists but no rotation/layer covers `at` | Check `start`/`duration`; page the partition fallback. |
| 401 on `/v1/oncall/*` | Service token required | Send `Authorization: Bearer $DOCTOR_ONCALL_SERVICE_TOKEN`. |

## Provider selection

`DOCTOR_ONCALL_PROVIDER` is `static` (default, preserves today's receiver
behaviour) or `schedule` (native store). GoAlert/FCB/PagerDuty adapters land in
phase 1.

## Escalation

Phase 2 adds the escalation timer engine. Until then, the resolved responder is
informational; `doctor-sentinel` delivery is unchanged.
