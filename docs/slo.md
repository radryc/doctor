# SLOs and burn-rate alerts

Doctor Sentinel owns SLO definitions and evaluation. SLOs are first-class runtime
objects stored in MonoFS, editable from the Doctor UI or the `doctor-slo` CLI,
and evaluated in the background against `doctor-query` PromQL.

Status: implemented in this tree. Last verified: **2026-11-24**.

## Defaults

New SLOs default to:

- objective **99%**
- window **28 days**
- fast burn: **1h / 14.4x / for 2m / 10m keep-firing / critical**
- slow burn: **6h / 6x / for 15m / 30m keep-firing / warning**

The objective, window, and burn-rate policy are stored per SLO. The objective
and window can be changed at any time from the UI, API, or CLI, including on
auto-created SLOs.

## What an SLO contains

```yaml
version: 1
id: payments-availability
tenant: default
partition: payments
name: Payments availability
service: payments.app
objective: 99
window: 672h                 # 28 days
enabled: true
sli:
  kind: probe_availability   # probe_availability | http_errors | http_latency | custom_ratio
  service: payments.app
  probe: ""                  # optional single probe
  threshold: 500ms           # http_latency only
  good: ""                   # custom_ratio only
  valid: ""                  # custom_ratio only
burn:
  fast: {window: 1h, threshold: 14.4, for: 2m, keepFiringFor: 10m, severity: critical}
  slow: {window: 6h, threshold: 6, for: 15m, keepFiringFor: 30m, severity: warning}
notify: []                   # empty uses partition routing/default receiver
runbookUrl: ""
```

An SLI is a ratio of good events to valid events. Sentinel compiles the
supported kinds into PromQL:

| Kind | Good events | Valid events |
|---|---|---|
| `probe_availability` | probe runs minus failures | probe runs |
| `http_errors` | requests without 5xx | all requests |
| `http_latency` | requests below `threshold` | all requests |
| `custom_ratio` | user-provided `good` expression | user-provided `valid` expression |

The compiler prefers `http_server_request_duration_count` and
`http_server_request_duration_bucket`, and falls back to
`http_requests_total` / `http_request_duration_seconds_bucket`.

Missing data does not count as a failure. The SLO reports `no_data` until valid
events appear.

## Storage

```text
/doctor/v1/slo/<tenant>/<partition>/<id>.yaml          # definition (CAS)
/doctor/v1/slo/status/<tenant>/<partition>/<id>.json   # latest evaluation
/doctor/v1/slo/dismissed/<tenant>/<partition>/*.json   # dismissed suggestions
```

`doctor-sentinel` writes definitions and status. `doctor-query` proxies the
`/v1/slos` API to Sentinel with the caller's signed identity and partition
scope.

## Evaluation and alerting

`doctor-sentinel` evaluates enabled SLOs every
`DOCTOR_SENTINEL_SLO_INTERVAL` (default `30s`) and shards them with the existing
`DOCTOR_SENTINEL_EVAL_SHARDS` / `DOCTOR_SENTINEL_SHARD_INDEX` settings.

For each SLO, Sentinel computes the current SLI, remaining error budget, fast
burn, and slow burn. Burn-rate alerts are generated in memory as an
`alerting.RuleGroup` named `slo-<id>` and evaluated through the existing
Sentinel rule engine. This means they use the same pending/firing/resolved
state, `for` handling, receivers, routing, incidents, and outbox as normal
alert rules.

Generated alert names are `SLOFastBurn` and `SLOSlowBurn`. Labels include
`slo_id`, `slo_name`, `slo_window`, `burn_window`, `service`, and `severity`.
An empty `notify` list falls back to the partition routing / default receiver.

Status states: `healthy`, `fast_burn`, `slow_burn`, `exhausted`, `no_data`,
`paused`, `error`.

## Auto-discovery

Sentinel discovers candidates from telemetry it already receives:

- `guardian_probe_info` for probe-backed availability
- `http_server_request_duration_count` / `_bucket` for HTTP error and latency

Behavior:

- **Explicit Probe assets** are auto-created as availability SLOs. Delete the
  SLO to dismiss it; Sentinel records a tombstone so it is not recreated.
- **Autoprobes and RED metrics** are suggestions only. Accept or dismiss them
  in the SLOs tab or with `doctor-slo suggest`.
- Existing user-edited SLOs are never overwritten.

Auto-create is controlled by:

```text
DOCTOR_SENTINEL_SLO_AUTO_CREATE=true
DOCTOR_SENTINEL_SLO_MAX_AUTO=100
```

## UI

Doctor’s sidebar has a **SLOs** tab (`/slos`).

- List: name, target, current SLI, budget remaining, burn rates, state.
- Quick define: component, SLI kind, optional probe/threshold, objective,
  window, notify receivers.
- Edit objective: every SLO row has an edit action, and the detail page has an
  **Edit objective** button. The editor changes the objective and evaluation
  window for both user-defined and auto-created SLOs while preserving the SLI,
  burn policy, labels, and discovery metadata.
- Suggestions: candidates discovered from probes and RED metrics; “Use”
  pre-fills the quick-define form, “Dismiss” hides the suggestion.
- Delete an SLO from the row action.

The page requires a partition for restricted identities. Admins and local
`AUTH_ALLOW_ALL` can use any partition.

## CLI

`doctor-slo` talks to the Sentinel API.

```bash
# List and inspect
doctor-slo list --partition payments --tenant default
doctor-slo get payments-availability --partition payments

# One-liners
doctor-slo create --partition payments --service payments.app --kind probe_availability
doctor-slo create --partition payments --service payments.app --kind http_latency --threshold 300ms
doctor-slo create --partition payments --service payments.app \
  --kind custom_ratio \
  --good 'sum(rate(http_server_request_duration_count{http_response_status_code!~"5.."}[5m]))' \
  --valid 'sum(rate(http_server_request_duration_count[5m]))'

# Template and declarative
doctor-slo template > slo.yaml
doctor-slo apply -f slo.yaml
doctor-slo delete payments-availability --partition payments

# Discovery
doctor-slo suggest --partition payments
doctor-slo dismiss probe:payments.app --partition payments
```

Connection and auth:

```text
DOCTOR_SENTINEL_URL=http://127.0.0.1:18082
DOCTOR_SENTINEL_SERVICE_TOKEN=...
DOCTOR_SENTINEL_IDENTITY_SECRET=...
```

The CLI also accepts `--sentinel-url`, `--token`, `--identity-secret`,
`--user`, `--groups`, `--admin`, and `--json`. Without a service token or
signed identity, it works only against `DOCTOR_SENTINEL_AUTH_ALLOW_ALL=true`.

## API

```text
GET    /v1/slos?tenant=&partition=
POST   /v1/slos?tenant=&partition=
GET    /v1/slos/{id}?tenant=&partition=
PUT    /v1/slos/{id}?tenant=&partition=
DELETE /v1/slos/{id}?tenant=&partition=
GET    /v1/slos/suggestions?tenant=&partition=
POST   /v1/slos/suggestions/dismiss
```

Capabilities: `slos.read` for responders and readers, `slos.write` for admins
and `sentinel-rule-editor`-style groups.

## Configuration

| Variable | Default | Meaning |
|---|---|---|
| `DOCTOR_SENTINEL_SLO_ROOT` | `/doctor/v1/slo` | MonoFS root for definitions, status, and dismissals |
| `DOCTOR_SENTINEL_SLO_INTERVAL` | `30s` | Evaluation cadence |
| `DOCTOR_SENTINEL_SLO_AUTO_CREATE` | `true` | Auto-create explicit-probe availability SLOs |
| `DOCTOR_SENTINEL_SLO_MAX_AUTO` | `100` | Maximum auto-created SLOs per reconciliation pass |

## Limitations

- The 28-day window requires at least 28 days of metric retention. The default
  quota profile keeps metrics for 30 days; smaller profiles may show `no_data`
  for part of the window.
- One SLI per SLO. Multi-SLI SLOs and weighted composite SLIs are not modeled
  yet.
- Burn alerts are evaluated from raw metrics, not materialized `slo:*` series.
  Recording-rule materialization can be added later for Grafana/external reuse.
- The evaluator uses sharding. A dedicated SLO lease is not yet separate from
  the rule-evaluation lease.
