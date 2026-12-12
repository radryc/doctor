# Real user monitoring

Doctor serves a dependency-free browser SDK at `/rum.js` and accepts batches at
`/v1/rum/ingest`.

```html
<script>
  window.STRATA_RUM = { tenant: "default" };
</script>
<script src="https://doctor.example.com/rum.js" async></script>
```

The SDK:

- respects `Do Not Track`;
- keeps a session id in `sessionStorage` (never a user id);
- records page views, LCP/CLS, and `error`/`unhandledrejection` events;
- strips URL query strings and fragments before sending;
- posts with `sendBeacon` (falling back to `fetch`) and flushes on pagehide.

## Configuration

```
DOCTOR_RUM_ENABLED=true
DOCTOR_RUM_ALLOWED_ORIGINS=https://app.example.com
DOCTOR_RUM_RATE_PER_MINUTE=600
DOCTOR_RUM_STORE_ROOT=doctor/v1/rum
```

`/v1/rum/ingest` and `/rum.js` are auth-exempt so browsers can submit without a
Doctor session. The origin allowlist is enforced when configured. Events are
stored as daily JSON batches under `/doctor/v1/rum/<tenant>/<date>/`.

## Query

`GET /v1/rum/summary?from=&to=` returns page views, error count/rate, web-vital
percentiles (p50/p75/p95), and the top pages. The RUM page in the UI renders the
same summary.
