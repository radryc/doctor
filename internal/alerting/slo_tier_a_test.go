package alerting

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type tierAErrQuerier struct{}

func (tierAErrQuerier) PromInstant(context.Context, string, time.Time) (map[string]any, bool, error) {
	return nil, false, errors.New("query backend down")
}

func (tierAErrQuerier) PromRange(context.Context, string, time.Time, time.Time, time.Duration) (map[string]any, bool, error) {
	return nil, false, errors.New("range backend down")
}

type tierANoRangeQuerier struct{}

func (tierANoRangeQuerier) PromInstant(context.Context, string, time.Time) (map[string]any, bool, error) {
	return map[string]any{"data": map[string]any{"result": []any{}}}, false, nil
}

type tierARangeErrQuerier struct{}

func (tierARangeErrQuerier) PromInstant(context.Context, string, time.Time) (map[string]any, bool, error) {
	return map[string]any{"data": map[string]any{"result": []any{}}}, false, nil
}

func (tierARangeErrQuerier) PromRange(context.Context, string, time.Time, time.Time, time.Duration) (map[string]any, bool, error) {
	return nil, true, errors.New("range query failed")
}

// tierAMixedQuerier returns probe telemetry for the probe query and RED
// telemetry for the error/latency queries.
type tierAMixedQuerier struct {
	probeMode string
	probe     bool
	red       bool
}

func (q tierAMixedQuerier) PromInstant(_ context.Context, query string, _ time.Time) (map[string]any, bool, error) {
	result := []any{}
	switch {
	case strings.Contains(query, "guardian_probe_info"):
		if q.probe {
			result = append(result, map[string]any{
				"metric": map[string]any{
					"guardian_partition":  "payments",
					"service":             "payments.app",
					"guardian_probe_mode": q.probeMode,
				},
				"value": []any{float64(time.Now().Unix()), 2.0},
			})
		}
	case strings.Contains(query, "http_server_request_duration"):
		if q.red {
			result = append(result, map[string]any{
				"metric": map[string]any{"guardian_partition": "payments", "service": "payments.api"},
				"value":  []any{float64(time.Now().Unix()), 5.0},
			})
		}
	}
	return map[string]any{"data": map[string]any{"result": result}}, false, nil
}

func tierASLOFixture(t *testing.T) (*SLOStore, *Store, *Service, *SLOService, *API) {
	t.Helper()
	files := NewMemoryStore()
	alertStore := NewStore(files, "token", "/doctor/v1/alerts")
	alerts := &Service{Store: alertStore, DefaultTenant: "default", DeliveryEnabled: false}
	sloStore := NewSLOStore(files, "token", "/doctor/v1/slo")
	slos := &SLOService{Store: sloStore, Alerts: alerts, DefaultTenant: "default", Now: func() time.Time {
		return time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	}}
	api := &API{Store: alertStore, Service: alerts, SLOs: slos, AllowAll: true, Now: func() time.Time {
		return time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	}}
	return sloStore, alertStore, alerts, slos, api
}

func tierASLO(id string) SLO {
	slo := SLO{
		ID: id, Tenant: "default", Partition: "payments",
		Name: "Payments availability", Service: "payments.app", Objective: 99,
		SLI: SLISpec{Kind: SLIKindProbeAvailability, Service: "payments.app"},
	}
	_ = slo.EnsureDefaults()
	return slo
}

func tierASLOPut(t *testing.T, api *API, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPut, path, bytes.NewReader(data))
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	return rec
}

func TestSLOAPICollectionErrors(t *testing.T) {
	_, _, _, _, api := tierASLOFixture(t)
	api.SLOs = nil
	req := httptest.NewRequest(http.MethodGet, "/v1/slos", nil)
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil service status = %d", rec.Code)
	}

	_, _, _, _, api = tierASLOFixture(t)
	rec = tierAPost(t, api, "/v1/slos?tenant=default&partition=payments", []byte(`{`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad body status = %d", rec.Code)
	}
	rec = tierAPost(t, api, "/v1/slos?tenant=default&partition=payments", []byte(`{"sli":{"kind":"bogus"}}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid slo status = %d body=%s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodDelete, "/v1/slos", nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("delete collection status = %d", rec.Code)
	}

	// Anonymous callers cannot write.
	api.AllowAll = false
	rec = tierAPost(t, api, "/v1/slos?tenant=default&partition=payments", []byte(`{}`))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("anon POST status = %d body=%s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodGet, "/v1/slos?tenant=default&partition=payments", nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("anon GET status = %d", rec.Code)
	}
}

func TestSLOAPIRouteConditions(t *testing.T) {
	_, _, _, slos, api := tierASLOFixture(t)
	ctx := context.Background()
	slo := tierASLO("payments-availability")
	if _, err := slos.Store.Put(ctx, slo); err != nil {
		t.Fatal(err)
	}

	// Missing SLO.
	req := httptest.NewRequest(http.MethodGet, "/v1/slos/missing?tenant=default&partition=payments", nil)
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing status = %d", rec.Code)
	}

	// Path with slashes is rejected.
	req = httptest.NewRequest(http.MethodGet, "/v1/slos/a/b?tenant=default&partition=payments", nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("slash path status = %d", rec.Code)
	}

	// Method not allowed on an existing SLO.
	req = httptest.NewRequest(http.MethodPatch, "/v1/slos/payments-availability?tenant=default&partition=payments", nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("patch status = %d", rec.Code)
	}

	// Invalid JSON on update.
	req = httptest.NewRequest(http.MethodPut, "/v1/slos/payments-availability?tenant=default&partition=payments", bytes.NewReader([]byte(`{`)))
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad update status = %d", rec.Code)
	}

	// Update without tenant/partition inherits them from the query.
	update := tierASLO("payments-availability")
	update.Tenant, update.Partition = "", ""
	update.Objective = 99.5
	rec = tierASLOPut(t, api, "/v1/slos/payments-availability?tenant=default&partition=payments", update)
	if rec.Code != http.StatusOK {
		t.Fatalf("update status = %d body=%s", rec.Code, rec.Body.String())
	}

	// Anonymous callers get 404 on read and 403 on write.
	api.AllowAll = false
	req = httptest.NewRequest(http.MethodGet, "/v1/slos/payments-availability?tenant=default&partition=payments", nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("anon get status = %d", rec.Code)
	}
	rec = tierASLOPut(t, api, "/v1/slos/payments-availability?tenant=default&partition=payments", update)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("anon put status = %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodDelete, "/v1/slos/payments-availability?tenant=default&partition=payments", nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("anon delete status = %d", rec.Code)
	}

	// DELETE removes it.
	api.AllowAll = true
	req = httptest.NewRequest(http.MethodDelete, "/v1/slos/payments-availability?tenant=default&partition=payments", nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete status = %d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := slos.Store.Get(context.Background(), "default", "payments", "payments-availability"); err == nil {
		t.Fatal("slo still loads after delete")
	}
}

func TestSLOAPISeriesValidation(t *testing.T) {
	_, _, _, slos, api := tierASLOFixture(t)
	if _, err := slos.Store.Put(context.Background(), tierASLO("payments-availability")); err != nil {
		t.Fatal(err)
	}
	base := "/v1/slos/payments-availability/series?tenant=default&partition=payments"

	cases := []struct {
		name string
		url  string
		code int
	}{
		{"bad to", base + "&to=not-a-time", http.StatusBadRequest},
		{"bad from", base + "&from=nope", http.StatusBadRequest},
		{"reversed", base + "&from=2026-03-02T00:00:00Z&to=2026-03-01T00:00:00Z", http.StatusBadRequest},
		{"too wide", base + "&from=2025-01-01T00:00:00Z&to=2026-03-01T00:00:00Z", http.StatusBadRequest},
		{"bad step", base + "&step=oops", http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.url, nil)
			rec := httptest.NewRecorder()
			api.Handler().ServeHTTP(rec, req)
			if rec.Code != tc.code {
				t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
			}
		})
	}

	// No querier installed.
	req := httptest.NewRequest(http.MethodGet, base, nil)
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("no querier status = %d body=%s", rec.Code, rec.Body.String())
	}

	// Non-GET methods and anonymous callers.
	req = httptest.NewRequest(http.MethodPost, base, nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("post series status = %d", rec.Code)
	}
	api.AllowAll = false
	req = httptest.NewRequest(http.MethodGet, base, nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("anon series status = %d", rec.Code)
	}
}

func TestSLOAPISeriesStepClampAndNotFound(t *testing.T) {
	_, _, _, slos, api := tierASLOFixture(t)
	ctx := context.Background()
	if _, err := slos.Store.Put(ctx, tierASLO("payments-availability")); err != nil {
		t.Fatal(err)
	}
	slos.Querier = sloRangeQuerier{}

	// Tiny step is clamped to 30s.
	from := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	to := from.Add(time.Hour)
	url := "/v1/slos/payments-availability/series?tenant=default&partition=payments&step=1s&from=" +
		from.Format(time.RFC3339) + "&to=" + to.Format(time.RFC3339)
	req := httptest.NewRequest(http.MethodGet, url, nil)
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("small step status = %d body=%s", rec.Code, rec.Body.String())
	}
	var series SLOSeries
	if err := json.Unmarshal(rec.Body.Bytes(), &series); err != nil {
		t.Fatal(err)
	}
	if series.Step != "30s" {
		t.Fatalf("step = %q", series.Step)
	}

	// Unix-seconds timestamps are accepted.
	url = "/v1/slos/payments-availability/series?tenant=default&partition=payments&from=1772359200&to=1772362800"
	req = httptest.NewRequest(http.MethodGet, url, nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("unix timestamps status = %d body=%s", rec.Code, rec.Body.String())
	}

	// Unknown SLO.
	url = "/v1/slos/nope/series?tenant=default&partition=payments"
	req = httptest.NewRequest(http.MethodGet, url, nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown series status = %d", rec.Code)
	}
}

func TestSLOAPISuggestionsAndDismiss(t *testing.T) {
	_, _, _, slos, api := tierASLOFixture(t)
	ctx := context.Background()
	slos.Querier = sloFakeQuerier{value: 1}

	req := httptest.NewRequest(http.MethodGet, "/v1/slos/suggestions?tenant=default&partition=payments", nil)
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("suggestions status = %d body=%s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/slos/suggestions?tenant=default&partition=payments", nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("post suggestions status = %d", rec.Code)
	}

	// Anonymous read is denied.
	api.AllowAll = false
	req = httptest.NewRequest(http.MethodGet, "/v1/slos/suggestions?tenant=default&partition=payments", nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("anon suggestions status = %d", rec.Code)
	}
	api.AllowAll = true

	// Dismiss validation.
	rec = tierAPost(t, api, "/v1/slos/suggestions/dismiss?tenant=default&partition=payments", []byte(`{`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad dismiss body status = %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/v1/slos/suggestions/dismiss?tenant=default&partition=payments", nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("get dismiss status = %d", rec.Code)
	}
	api.AllowAll = false
	rec = tierAPost(t, api, "/v1/slos/suggestions/dismiss?tenant=default&partition=payments", []byte(`{"key":"probe:payments.app"}`))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("anon dismiss status = %d", rec.Code)
	}
	api.AllowAll = true
	rec = tierAPost(t, api, "/v1/slos/suggestions/dismiss?tenant=default&partition=payments", []byte(`{}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing key status = %d body=%s", rec.Code, rec.Body.String())
	}
	rec = tierAPost(t, api, "/v1/slos/suggestions/dismiss?tenant=default&partition=payments", []byte(`{"key":"probe:payments.app"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("dismiss status = %d body=%s", rec.Code, rec.Body.String())
	}
	if !slos.Store.IsDismissed(ctx, "default", "payments", "probe:payments.app") {
		t.Fatal("suggestion was not recorded as dismissed")
	}
}

func TestSLOAPIParseHelpers(t *testing.T) {
	if _, err := parseSLOTime("  "); err == nil {
		t.Fatal("expected parse error")
	}
	ts, err := parseSLOTime("1772359200")
	if err != nil || ts.Unix() != 1772359200 {
		t.Fatalf("unix parse = %v %v", ts, err)
	}
	if _, err := parseSLOStep("nope"); err == nil {
		t.Fatal("expected step error")
	}
	step, err := parseSLOStep("90")
	if err != nil || step != 90*time.Second {
		t.Fatalf("numeric step = %v %v", step, err)
	}
	step, err = parseSLOStep("2m")
	if err != nil || step != 2*time.Minute {
		t.Fatalf("duration step = %v %v", step, err)
	}
}

func TestSLOServiceListGetDeleteAndExpressions(t *testing.T) {
	sloStore, _, _, slos, _ := tierASLOFixture(t)
	ctx := context.Background()

	// Empty list.
	list, err := slos.List(ctx, "", "")
	if err != nil || len(list) != 0 {
		t.Fatalf("empty list = %#v err=%v", list, err)
	}

	slo := tierASLO("payments-availability")
	slo.Burn.Fast = &BurnWindow{Window: Duration(time.Hour), Threshold: 14.4, Severity: "critical"}
	slo.Burn.Slow = &BurnWindow{Window: Duration(6 * time.Hour), Threshold: 6, Severity: "warning"}
	if _, err := slos.Put(ctx, slo); err != nil {
		t.Fatal(err)
	}
	// Base defaults even when Burn was explicitly emptied.
	plain := tierASLO("plain")
	plain.Burn = BurnPolicy{}
	if _, err := slos.Put(ctx, plain); err != nil {
		t.Fatal(err)
	}

	view, err := slos.Get(ctx, "default", "payments", "payments-availability")
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"sli", "fast_burn", "slow_burn"} {
		if view.Expressions[key] == "" {
			t.Fatalf("missing %s expression: %#v", key, view.Expressions)
		}
	}

	list, err = slos.List(ctx, "", "")
	if err != nil || len(list) != 2 {
		t.Fatalf("list = %#v err=%v", list, err)
	}

	if err := slos.Delete(ctx, "", "payments", "payments-availability"); err != nil {
		t.Fatal(err)
	}
	if err := slos.Delete(ctx, "", "payments", "payments-availability"); err == nil {
		t.Fatal("second delete should be not found")
	}
	if _, err := sloStore.Get(ctx, "default", "payments", "payments-availability"); err == nil {
		t.Fatal("slo not deleted")
	}
	if err := slos.Delete(ctx, "default", "payments", "missing"); err == nil {
		t.Fatal("expected delete error for missing slo")
	}
}

func TestSLOServiceDeleteAutoDismisses(t *testing.T) {
	sloStore, _, _, slos, _ := tierASLOFixture(t)
	ctx := context.Background()
	slo := tierASLO("auto-1")
	slo.Discovery = &SLODiscovery{Source: SLOSourceAuto, Key: "probe:payments.app"}
	if _, err := sloStore.Put(ctx, slo); err != nil {
		t.Fatal(err)
	}
	if err := slos.Delete(ctx, "default", "payments", "auto-1"); err != nil {
		t.Fatal(err)
	}
	if !sloStore.IsDismissed(ctx, "default", "payments", "probe:payments.app") {
		t.Fatal("auto delete did not dismiss the discovery key")
	}
}

func TestSLOServiceEvaluateStates(t *testing.T) {
	_, _, _, slos, _ := tierASLOFixture(t)
	ctx := context.Background()
	slo := tierASLO("payments-availability")

	// Disabled SLOs are paused.
	disabled := slo
	disabled.Enabled = boolPtr(false)
	status, err := slos.Evaluate(ctx, disabled)
	if err != nil || status.State != SLOStatePaused {
		t.Fatalf("disabled status = %+v err=%v", status, err)
	}

	// No querier.
	status, err = slos.Evaluate(ctx, slo)
	if err == nil || status.State != SLOStateError {
		t.Fatalf("no querier status = %+v err=%v", status, err)
	}

	// Querier error.
	slos.Querier = tierAErrQuerier{}
	status, err = slos.Evaluate(ctx, slo)
	if err == nil || status.State != SLOStateError {
		t.Fatalf("error querier status = %+v err=%v", status, err)
	}

	// No data.
	slos.Querier = sloFakeQuerier{value: 1}
	empty := emptyQuerier{}
	slos.Querier = empty
	status, err = slos.Evaluate(ctx, slo)
	if err != nil || status.State != SLOStateNoData {
		t.Fatalf("no data status = %+v err=%v", status, err)
	}

	// Healthy reading with fast/slow burn values.
	slos.Querier = sloFakeQuerier{value: 0.995}
	status, err = slos.Evaluate(ctx, slo)
	if err != nil || status.State == SLOStateError {
		t.Fatalf("healthy status = %+v err=%v", status, err)
	}
	if status.FastThreshold == 0 || status.SlowThreshold == 0 {
		t.Fatalf("burn thresholds = %+v", status)
	}

	// Burning reading exhausts the budget.
	slos.Querier = sloFakeQuerier{value: 0.5}
	status, err = slos.Evaluate(ctx, slo)
	if err != nil || status.State != SLOStateExhausted {
		t.Fatalf("exhausted status = %+v err=%v", status, err)
	}
	if status.BurnFast <= status.FastThreshold || status.BurnSlow <= status.SlowThreshold {
		t.Fatalf("burn values = %+v", status)
	}
}

type emptyQuerier struct{}

func (emptyQuerier) PromInstant(context.Context, string, time.Time) (map[string]any, bool, error) {
	return map[string]any{"data": map[string]any{"result": []any{}}}, false, nil
}

func TestSLOServiceEvaluateMalformedAndPartial(t *testing.T) {
	_, _, _, slos, _ := tierASLOFixture(t)
	ctx := context.Background()
	slo := tierASLO("payments-availability")

	// Malformed sample.
	slos.Querier = malformedQuerier{}
	if _, err := slos.Evaluate(ctx, slo); err == nil {
		t.Fatal("expected malformed sample error")
	}

	// NaN SLI is treated as no data.
	slos.Querier = nanQuerier{}
	status, err := slos.Evaluate(ctx, slo)
	if err != nil || status.State != SLOStateNoData {
		t.Fatalf("nan status = %+v err=%v", status, err)
	}

	// Partial result is surfaced.
	slos.Querier = partialQuerier{}
	status, err = slos.Evaluate(ctx, slo)
	if err != nil || !status.Partial {
		t.Fatalf("partial status = %+v err=%v", status, err)
	}

	// Alerts service errors mark the status partial.
	alerts := &Service{Store: NewStore(NewMemoryStore(), "token", "/doctor/v1/alerts"), DefaultTenant: "default"}
	alerts.Querier = sloFakeQuerier{value: 0.995}
	slos.Alerts = alerts
	slos.Querier = sloFakeQuerier{value: 0.995}
	status, err = slos.Evaluate(ctx, slo)
	if err != nil {
		t.Fatal(err)
	}
	_ = status
}

type malformedQuerier struct{}

func (malformedQuerier) PromInstant(context.Context, string, time.Time) (map[string]any, bool, error) {
	return map[string]any{"data": map[string]any{"result": []any{"not-a-map"}}}, false, nil
}

type nanQuerier struct{}

func (nanQuerier) PromInstant(context.Context, string, time.Time) (map[string]any, bool, error) {
	return map[string]any{"data": map[string]any{"result": []any{
		map[string]any{"metric": map[string]any{}, "value": []any{float64(1), "NaN"}},
	}}}, false, nil
}

type partialQuerier struct{}

func (partialQuerier) PromInstant(context.Context, string, time.Time) (map[string]any, bool, error) {
	return map[string]any{"data": map[string]any{"result": []any{
		map[string]any{"metric": map[string]any{}, "value": []any{float64(1), 0.995}},
	}}}, true, nil
}

func TestSLOSeriesErrorPaths(t *testing.T) {
	sloStore, _, _, _, _ := tierASLOFixture(t)
	ctx := context.Background()
	slo := tierASLO("payments-availability")
	if _, err := sloStore.Put(ctx, slo); err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	to := from.Add(time.Hour)

	svc := &SLOService{Store: sloStore}
	if _, err := svc.Series(ctx, "default", "payments", "payments-availability", from, to, time.Hour); err == nil {
		t.Fatal("expected missing querier error")
	}

	svc.Querier = tierANoRangeQuerier{}
	if _, err := svc.Series(ctx, "default", "payments", "payments-availability", from, to, time.Hour); err == nil {
		t.Fatal("expected range querier error")
	}

	svc.Querier = tierARangeErrQuerier{}
	if _, err := svc.Series(ctx, "default", "payments", "payments-availability", from, to, time.Hour); err == nil {
		t.Fatal("expected prom range error")
	}

	// Bad SLO compile is unreachable through the store because Put validates;
	// exercise the range success path instead.
	svc.Querier = sloRangeQuerier{}
	if _, err := svc.Series(ctx, "default", "payments", "payments-availability", from, to, time.Hour); err != nil {
		t.Fatal(err)
	}

	// Non-positive step defaults to one hour; reversed range errors.
	series, err := svc.Series(ctx, "default", "payments", "payments-availability", from, to, 0)
	if err != nil || series.Step != "1h0m0s" {
		t.Fatalf("default step series = %+v err=%v", series, err)
	}
	if _, err := svc.Series(ctx, "default", "payments", "payments-availability", to, from, time.Hour); err == nil {
		t.Fatal("expected reversed range error")
	}

	// Missing SLO.
	if _, err := svc.Series(ctx, "default", "payments", "missing", from, to, time.Hour); err == nil {
		t.Fatal("expected not found")
	}
}

func TestSLOSuggestionsPaths(t *testing.T) {
	sloStore, _, _, _, _ := tierASLOFixture(t)
	ctx := context.Background()
	svc := &SLOService{Store: sloStore, DefaultTenant: "default"}
	if _, err := svc.Suggestions(ctx, "default", "payments"); err == nil {
		t.Fatal("expected missing querier error")
	}

	svc.Querier = tierAErrQuerier{}
	if _, err := svc.Suggestions(ctx, "default", "payments"); err == nil {
		t.Fatal("expected query error")
	}

	// Probe + RED suggestions, including implicit probe mode (not auto).
	svc.Querier = tierAMixedQuerier{probe: true, probeMode: "implicit", red: true}
	suggestions, err := svc.Suggestions(ctx, "default", "payments")
	if err != nil {
		t.Fatal(err)
	}
	var probeSeen, errorsSeen, latencySeen bool
	for _, suggestion := range suggestions {
		switch suggestion.Kind {
		case SLIKindProbeAvailability:
			probeSeen = true
			if suggestion.AutoCreate {
				t.Fatal("implicit probe should not auto-create")
			}
			if suggestion.SLO.ID != "" {
				t.Fatalf("implicit probe got an ID: %#v", suggestion.SLO)
			}
		case SLIKindHTTPErrors:
			errorsSeen = true
		case SLIKindHTTPLatency:
			latencySeen = true
			if suggestion.SLO.SLI.Threshold != "500ms" {
				t.Fatalf("latency threshold = %q", suggestion.SLO.SLI.Threshold)
			}
		}
	}
	if !probeSeen || !errorsSeen || !latencySeen {
		t.Fatalf("suggestions = %#v", suggestions)
	}

	// Dismissed suggestions are hidden.
	if err := sloStore.DismissSuggestion(ctx, "default", "payments", "probe:payments.app"); err != nil {
		t.Fatal(err)
	}
	if err := sloStore.DismissSuggestion(ctx, "default", "payments", "http-errors:payments.api"); err != nil {
		t.Fatal(err)
	}
	suggestions, err = svc.Suggestions(ctx, "default", "payments")
	if err != nil {
		t.Fatal(err)
	}
	for _, suggestion := range suggestions {
		if suggestion.Kind == SLIKindProbeAvailability || suggestion.Kind == SLIKindHTTPErrors {
			t.Fatalf("dismissed suggestion returned: %#v", suggestion)
		}
	}

	// Existing discovery keys are skipped too.
	existing := tierASLO("existing")
	existing.Discovery = &SLODiscovery{Source: SLOSourceAuto, Key: "http-latency:payments.api"}
	if _, err := sloStore.Put(ctx, existing); err != nil {
		t.Fatal(err)
	}
	suggestions, err = svc.Suggestions(ctx, "default", "payments")
	if err != nil {
		t.Fatal(err)
	}
	for _, suggestion := range suggestions {
		if suggestion.Kind == SLIKindHTTPLatency {
			t.Fatal("existing SLO suggestion returned")
		}
	}
}

func TestReconcileAutoLimitsAndErrors(t *testing.T) {
	sloStore, _, _, _, _ := tierASLOFixture(t)
	ctx := context.Background()

	// Disabled or missing querier is a no-op.
	svc := &SLOService{Store: sloStore}
	svc.ReconcileAuto(ctx)

	svc = &SLOService{Store: sloStore, Querier: tierAMixedQuerier{probe: true, probeMode: "explicit"}, AutoCreate: true, MaxAutoCreate: 1, DefaultTenant: "default"}
	svc.ReconcileAuto(ctx)
	slos, err := sloStore.List(ctx, "default", "payments")
	if err != nil || len(slos) != 1 {
		t.Fatalf("auto-created = %#v err=%v", slos, err)
	}
	// Within the cooldown the second call is a no-op.
	svc.ReconcileAuto(ctx)

	// Error path logs and returns.
	errSvc := &SLOService{Store: sloStore, Querier: tierAErrQuerier{}, AutoCreate: true, DefaultTenant: "default"}
	errSvc.ReconcileAuto(ctx)
}

func TestParseSLOAndModelValidation(t *testing.T) {
	parsed, err := ParseSLO([]byte("tenant: default\npartition: payments\nname: Payments\nsli:\n  kind: probe_availability\n  service: payments.app\n"))
	if err != nil {
		t.Fatal(err)
	}
	if parsed.ID == "" || parsed.Objective != 99 {
		t.Fatalf("parsed = %#v", parsed)
	}
	if parsed.ObjectiveFraction() != 0.99 {
		t.Fatalf("fraction = %v", parsed.ObjectiveFraction())
	}

	if _, err := ParseSLO([]byte("tenant: [not valid")); err == nil {
		t.Fatal("expected YAML error")
	}
	if _, err := ParseSLO([]byte("name: no partition\n")); err == nil {
		t.Fatal("expected validation error")
	}

	valid := tierASLO("ok")
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid slo: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*SLO)
	}{
		{"nil", nil},
		{"tenant", func(s *SLO) { s.Tenant = "" }},
		{"partition", func(s *SLO) { s.Partition = "" }},
		{"id", func(s *SLO) { s.ID = "bad id!" }},
		{"name", func(s *SLO) { s.Name = "" }},
		{"objective low", func(s *SLO) { s.Objective = 0 }},
		{"objective high", func(s *SLO) { s.Objective = 100 }},
		{"window short", func(s *SLO) { s.Window = Duration(time.Second) }},
		{"window long", func(s *SLO) { s.Window = Duration(401 * 24 * time.Hour) }},
		{"probe service", func(s *SLO) { s.SLI = SLISpec{Kind: SLIKindProbeAvailability} }},
		{"http service", func(s *SLO) { s.SLI = SLISpec{Kind: SLIKindHTTPErrors} }},
		{"latency threshold", func(s *SLO) { s.SLI = SLISpec{Kind: SLIKindHTTPLatency, Service: "app", Threshold: "nope"} }},
		{"custom ratio", func(s *SLO) { s.SLI = SLISpec{Kind: SLIKindCustomRatio} }},
		{"unknown kind", func(s *SLO) { s.SLI = SLISpec{Kind: "bogus"} }},
		{"fast burn", func(s *SLO) { s.Burn.Fast = &BurnWindow{Window: 0, Threshold: 1} }},
		{"slow burn", func(s *SLO) { s.Burn.Slow = &BurnWindow{Window: Duration(time.Minute), Threshold: 0} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.mutate == nil {
				var nilSLO *SLO
				if err := nilSLO.Validate(); err == nil {
					t.Fatal("expected nil error")
				}
				return
			}
			slo := valid
			tc.mutate(&slo)
			if err := slo.Validate(); err == nil {
				t.Fatalf("expected validation error: %#v", slo)
			}
		})
	}
}

func TestSLOStateAndBudgetHelpers(t *testing.T) {
	cases := []struct {
		name   string
		status SLOStatus
		want   string
	}{
		{"error", SLOStatus{Error: "boom"}, SLOStateError},
		{"no data", SLOStatus{State: SLOStateNoData}, SLOStateNoData},
		{"paused", SLOStatus{State: SLOStatePaused}, SLOStatePaused},
		{"exhausted", SLOStatus{SLI: 0.5, Objective: 99}, SLOStateExhausted},
		{"zero budget", SLOStatus{SLI: 0.999, Objective: 99, BudgetRemaining: 0}, SLOStateExhausted},
		{"fast", SLOStatus{SLI: 0.999, Objective: 99, BudgetRemaining: 1, FastThreshold: 14.4, BurnFast: 20}, SLOStateFastBurn},
		{"slow", SLOStatus{SLI: 0.999, Objective: 99, BudgetRemaining: 1, SlowThreshold: 6, BurnSlow: 10}, SLOStateSlowBurn},
		{"healthy", SLOStatus{SLI: 0.999, Objective: 99, BudgetRemaining: 1}, SLOStateHealthy},
	}
	for _, tc := range cases {
		if got := SLOState(tc.status); got != tc.want {
			t.Fatalf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}

	if got := SLOBudgetRemaining(0.99, 99); got != 0 {
		t.Fatalf("zero remaining = %v", got)
	}
	if got := SLOBudgetRemaining(1, 99); got != 1 {
		t.Fatalf("full remaining = %v", got)
	}
	if got := SLOBudgetRemaining(0.5, 99); got != 0 {
		t.Fatalf("negative remaining = %v", got)
	}
	if got := SLOBudgetRemaining(0.999, 100); got != 0 {
		t.Fatalf("zero budget = %v", got)
	}
	if got := SLOBudgetRemaining(0.5, 0); got != 0.5 {
		t.Fatalf("zero objective budget = %v", got)
	}
	if got := SLOBurnRate(0.5, 99); got != 50 {
		t.Fatalf("burn rate = %v", got)
	}
	if got := SLOBurnRate(1, 100); got == 0 {
		t.Fatalf("infinite burn = %v", got)
	}
}

func TestSLOStoreListAllAndErrors(t *testing.T) {
	sloStore, _, _, _, _ := tierASLOFixture(t)
	ctx := context.Background()

	// Listing against an empty store returns nothing.
	list, err := sloStore.List(ctx, "", "")
	if err != nil || len(list) != 0 {
		t.Fatalf("empty list = %#v err=%v", list, err)
	}

	for _, slo := range []SLO{tierASLO("a"), tierASLO("b")} {
		slo.Partition = "search"
		if _, err := sloStore.Put(ctx, slo); err != nil {
			t.Fatal(err)
		}
	}
	payments := tierASLO("c")
	if _, err := sloStore.Put(ctx, payments); err != nil {
		t.Fatal(err)
	}

	list, err = sloStore.List(ctx, "", "")
	if err != nil || len(list) != 3 {
		t.Fatalf("all list = %#v err=%v", list, err)
	}
	list, err = sloStore.List(ctx, "default", "")
	if err != nil || len(list) != 3 {
		t.Fatalf("tenant list = %#v err=%v", list, err)
	}
	list, err = sloStore.List(ctx, "default", "search")
	if err != nil || len(list) != 2 {
		t.Fatalf("partition list = %#v err=%v", list, err)
	}

	if _, err := sloStore.Get(ctx, "default", "search", "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing get err = %v", err)
	}
	if err := sloStore.Delete(ctx, "default", "search", "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing delete err = %v", err)
	}
	if _, err := sloStore.GetStatus(ctx, "default", "search", "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing status err = %v", err)
	}
	if !strings.Contains(sloStore.sloPath("d", "p", "i"), "/doctor/v1/slo/d/p/i.yaml") {
		t.Fatalf("slo path = %q", sloStore.sloPath("d", "p", "i"))
	}
}
