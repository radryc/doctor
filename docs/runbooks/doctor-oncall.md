# Runbook — doctor-oncall

**Service:** `doctor-oncall` (P0-01)
**Owner:** on-call platform
**Runbook URL:** set `DOCTOR_ONCALL_RUNBOOK_URL` to this file's published URL.

## What it does

Resolves "who is on call" for a schedule and runs escalation policies with
durable step timers. Phases 0–3 are implemented: provider resolution, the
escalation engine, and native schedule/override/escalation CRUD. Import from
external pagers and the web UI editor are follow-ups.

## Health and discovery

- `GET /healthz` → `ok`
- `GET /v1/meta` → `{component, provider, runbookUrl}`
- `GET /metrics` → Prometheus metrics

## Resolve

```text
GET /v1/oncall/resolve?tenant=&partition=&schedule=&at=RFC3339
```

Returns `{user, source, at, degraded?, detail?}`. `source` is one of `override`,
`rotation`, `layer`, `fallback`, `static`, `goalert`, `fcb`, `pagerduty`.
`degraded=true` means the provider failed and the static fallback answered.

## Native objects (CRUD)

```text
GET|POST    /v1/oncall/schedules?tenant=&partition=
GET|PUT|DELETE /v1/oncall/schedules/{id}?tenant=&partition=
GET|POST    /v1/oncall/overrides?tenant=&partition=
GET|PUT|DELETE /v1/oncall/overrides/{id}?tenant=&partition=
GET|POST    /v1/oncall/escalations?tenant=&partition=
GET|PUT|DELETE /v1/oncall/escalations/{id}?tenant=&partition=
```

Bodies are JSON matching the plan's schema (`Schedule`, `Override`,
`EscalationPolicy`). Updates use CAS; a conflict returns `409`.

## Escalation engine

- `POST /v1/oncall/trigger` — start an escalation:
  `{tenant, partition, policy, fingerprint, severity, labels}`.
- `POST /v1/oncall/ack/{fingerprint}` — provider ack/resolve/silence callback.
  Body: `{fingerprint, action: ack|resolve|silence, actor}`.
  When `DOCTOR_ONCALL_ACK_SECRET` is set, the body must carry an HMAC in
  `X-Doctor-Signature` (`sha256=<hex>`) or `X-Signature`.
- A 5s scanner fires due steps, applies absolute step delays (0m, 10m, 20m ...),
  repeats until ack (capped), and marks `exhausted` when done.
- Timer state is durable under `/doctor/v1/oncall/state/...`; delivery is
  at-least-once, and `PageRequest.stepAttempt` is the channel de-dupe key.

## Configuration

| Env | Meaning |
|---|---|
| `DOCTOR_ONCALL_ENABLED` | Enable the binary (default false). |
| `DOCTOR_ONCALL_PROVIDER` | `static`, `schedule`, `goalert`, `fcb`, `pagerduty`. |
| `DOCTOR_ONCALL_STATIC_USER` | Fallback user when no schedule/provider resolves. |
| `DOCTOR_ONCALL_GOALERT_URL` / `_TOKEN` | GoAlert base URL + API token. |
| `DOCTOR_ONCALL_FCB_URL` / `_TOKEN` | FCB rotation API base URL + token. |
| `DOCTOR_ONCALL_PAGERDUTY_URL` / `_TOKEN` | PagerDuty API base (default `https://api.pagerduty.com`) + token. |
| `DOCTOR_ONCALL_PROVIDER_TIMEOUT` | Provider HTTP timeout (default 10s). |
| `DOCTOR_ONCALL_ACK_SECRET` | HMAC secret for ack callbacks. |
| `DOCTOR_ONCALL_SERVICE_TOKEN` | Service token required on API calls when set. |
| `DOCTOR_MONOFS_LOGENGINE_ADDR` / `DOCTOR_MONOFS_TOKEN` | MonoFS store (fallback names; `DOCTOR_ONCALL_MONOFS_*` override). |

## Common failures

| Symptom | Cause | Action |
|---|---|---|
| `DOCTOR_ONCALL_ENABLED=false` | Flag off (default) | Enable it. |
| `provider=goalert` resolves `degraded` | GoAlert unreachable/empty | Check GoAlert URL/token; the static fallback is paging meanwhile. |
| `POST /v1/oncall/ack/...` 401 | Missing/bad HMAC | Sign the raw body with `DOCTOR_ONCALL_ACK_SECRET`. |
| `PUT` returns 409 | Concurrent update | Re-read and retry. |
| No page on trigger | Policy has no steps / scanner down | Check the escalation policy and `/metrics` for scan errors. |
