package alerting

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

type sloFakeQuerier struct {
	value float64
}

func (f sloFakeQuerier) PromInstant(_ context.Context, query string, _ time.Time) (map[string]any, bool, error) {
	value := f.value
	// Burn expressions contain the "1 -" ratio. Return a sample only when the
	// fake is configured to burn so the alert path can be exercised.
	if strings.Contains(query, "1 -") {
		if f.value < 1 {
			return map[string]any{"data": map[string]any{"result": []any{}}}, false, nil
		}
	}
	return map[string]any{"data": map[string]any{"result": []any{
		map[string]any{"metric": map[string]any{}, "value": []any{float64(time.Now().Unix()), value}},
	}}}, false, nil
}

func TestSLOEnsureDefaults(t *testing.T) {
	slo := SLO{
		Tenant:    "default",
		Partition: "payments",
		Service:   "payments.app",
		SLI:       SLISpec{Kind: SLIKindProbeAvailability, Service: "payments.app"},
	}
	if err := slo.EnsureDefaults(); err != nil {
		t.Fatal(err)
	}
	if slo.Objective != 99 || slo.Window != Duration(28*24*time.Hour) {
		t.Fatalf("defaults = %#v", slo)
	}
	if slo.ID == "" || slo.Name == "" {
		t.Fatalf("missing identity: %#v", slo)
	}
	if slo.Burn.Fast == nil || slo.Burn.Fast.Threshold != 14.4 || slo.Burn.Slow == nil || slo.Burn.Slow.Threshold != 6 {
		t.Fatalf("burn defaults = %#v", slo.Burn)
	}
	if !slo.IsEnabled() {
		t.Fatal("SLO should be enabled by default")
	}
}

func TestCompileSLIProbeAndLatency(t *testing.T) {
	probe := SLO{
		Tenant: "default", Partition: "payments", Objective: 99, Window: Duration(28 * 24 * time.Hour),
		SLI: SLISpec{Kind: SLIKindProbeAvailability, Service: "payments.app"},
	}
	good, valid, err := CompileSLI(probe, 28*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(good, "guardian_probe_runs") || !strings.Contains(valid, "guardian_probe_runs") {
		t.Fatalf("probe expressions = %s / %s", good, valid)
	}
	if !strings.Contains(good, `guardian_partition="payments"`) {
		t.Fatalf("partition filter missing: %s", good)
	}

	latency := probe
	latency.SLI = SLISpec{Kind: SLIKindHTTPLatency, Service: "payments.app", Threshold: "300ms"}
	good, valid, err = CompileSLI(latency, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(good, `le="0.3"`) || !strings.Contains(valid, "http_server_request_duration_count") {
		t.Fatalf("latency expressions = %s / %s", good, valid)
	}
	if expr := BurnExpression(good, valid, 99, 6); !strings.Contains(expr, "> 6") {
		t.Fatalf("burn expression = %s", expr)
	}
}

func TestSLOStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	store := NewSLOStore(NewMemoryStore(), "token", "/doctor/v1/slo")
	slo := SLO{
		ID: "payments-availability", Tenant: "default", Partition: "payments",
		Name: "Payments availability", Service: "payments.app", Objective: 99,
		SLI: SLISpec{Kind: SLIKindProbeAvailability, Service: "payments.app"},
	}
	created, err := store.Put(ctx, slo)
	if err != nil {
		t.Fatal(err)
	}
	if created.Window != Duration(28*24*time.Hour) {
		t.Fatalf("window = %s", time.Duration(created.Window))
	}
	got, err := store.Get(ctx, "default", "payments", "payments-availability")
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != slo.ID || got.SLI.Kind != SLIKindProbeAvailability {
		t.Fatalf("got = %#v", got)
	}
	list, err := store.List(ctx, "default", "payments")
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %#v err=%v", list, err)
	}
	status := SLOStatus{
		ID: got.ID, Tenant: got.Tenant, Partition: got.Partition,
		EvaluatedAt: time.Now().UTC(), SLI: 0.999, Objective: 99,
		BudgetRemaining: 0.9, State: SLOStateHealthy,
	}
	if err := store.PutStatus(ctx, status); err != nil {
		t.Fatal(err)
	}
	stored, err := store.GetStatus(ctx, "default", "payments", got.ID)
	if err != nil || stored.SLI != 0.999 {
		t.Fatalf("status = %#v err=%v", stored, err)
	}
	if err := store.Delete(ctx, "default", "payments", got.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(ctx, "default", "payments", got.ID); err == nil {
		t.Fatal("deleted SLO still loads")
	}
}

func TestSLOServiceEvaluateAppliesBurnAlert(t *testing.T) {
	ctx := context.Background()
	files := NewMemoryStore()
	alertStore := NewStore(files, "token", "/doctor/v1/alerts")
	alerts := &Service{Store: alertStore, DefaultTenant: "default", DeliveryEnabled: false}
	alerts.Querier = sloFakeQuerier{value: 1}

	sloStore := NewSLOStore(files, "token", "/doctor/v1/slo")
	service := &SLOService{
		Store: sloStore, Alerts: alerts, Querier: sloFakeQuerier{value: 1},
		DefaultTenant: "default",
	}
	slo := SLO{
		ID: "payments-availability", Tenant: "default", Partition: "payments",
		Name: "Payments availability", Service: "payments.app", Objective: 99,
		SLI: SLISpec{Kind: SLIKindProbeAvailability, Service: "payments.app"},
	}
	if err := slo.EnsureDefaults(); err != nil {
		t.Fatal(err)
	}
	if _, err := sloStore.Put(ctx, slo); err != nil {
		t.Fatal(err)
	}
	status, err := service.Evaluate(ctx, slo)
	if err != nil {
		t.Fatal(err)
	}
	if status.SLI != 1 {
		t.Fatalf("sli = %v", status.SLI)
	}
	alertList, err := alertStore.ListAlerts(ctx, "default", "payments")
	if err != nil {
		t.Fatal(err)
	}
	if len(alertList) == 0 {
		t.Fatal("expected a burn-rate alert")
	}
	found := false
	for _, alert := range alertList {
		if alert.Labels["slo_id"] == slo.ID {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("alerts = %#v", alertList)
	}
}

func TestSLOAPI(t *testing.T) {
	files := NewMemoryStore()
	alertStore := NewStore(files, "token", "/doctor/v1/alerts")
	sloStore := NewSLOStore(files, "token", "/doctor/v1/slo")
	service := &Service{Store: alertStore, DefaultTenant: "default", DeliveryEnabled: false}
	sloService := &SLOService{Store: sloStore, Alerts: service, DefaultTenant: "default"}
	api := &API{Store: alertStore, Service: service, SLOs: sloService, AllowAll: true}

	slo := SLO{
		Partition: "payments", Name: "Payments availability", Service: "payments.app",
		Objective: 99, SLI: SLISpec{Kind: SLIKindProbeAvailability, Service: "payments.app"},
	}
	body, _ := json.Marshal(slo)
	req := httptest.NewRequest(http.MethodPost, "/v1/slos?tenant=default&partition=payments", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST status = %d body=%s", rec.Code, rec.Body.String())
	}
	var created SLO
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.ID == "" || created.Tenant != "default" {
		t.Fatalf("created = %#v", created)
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/slos?tenant=default&partition=payments", nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d body=%s", rec.Code, rec.Body.String())
	}
	var list struct {
		SLOs []SLOView `json:"slos"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.SLOs) != 1 || list.SLOs[0].SLO.ID != created.ID {
		t.Fatalf("list = %#v", list.SLOs)
	}
}

func TestSLOAPIUpdateObjective(t *testing.T) {
	ctx := context.Background()
	files := NewMemoryStore()
	alertStore := NewStore(files, "token", "/doctor/v1/alerts")
	sloStore := NewSLOStore(files, "token", "/doctor/v1/slo")
	service := &Service{Store: alertStore, DefaultTenant: "default", DeliveryEnabled: false}
	sloService := &SLOService{Store: sloStore, Alerts: service, DefaultTenant: "default"}
	api := &API{Store: alertStore, Service: service, SLOs: sloService, AllowAll: true}

	// Auto-created SLOs must accept a custom objective without losing their
	// discovery link, which is what keeps the reconciler from recreating them.
	slo := SLO{
		ID: "auto-1", Tenant: "default", Partition: "payments",
		Name: "Payments availability", Service: "payments.app", Objective: 99,
		SLI:       SLISpec{Kind: SLIKindProbeAvailability, Service: "payments.app"},
		Discovery: &SLODiscovery{Source: SLOSourceAuto, Key: "probe:payments.app"},
	}
	if err := slo.EnsureDefaults(); err != nil {
		t.Fatal(err)
	}
	if _, err := sloStore.Put(ctx, slo); err != nil {
		t.Fatal(err)
	}

	update := slo
	update.Objective = 99.9
	update.Window = Duration(7 * 24 * time.Hour)
	body, _ := json.Marshal(update)
	req := httptest.NewRequest(http.MethodPut, "/v1/slos/auto-1?tenant=default&partition=payments", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT status = %d body=%s", rec.Code, rec.Body.String())
	}

	got, err := sloStore.Get(ctx, "default", "payments", "auto-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Objective != 99.9 {
		t.Fatalf("objective = %v, want 99.9", got.Objective)
	}
	if got.Window != Duration(7*24*time.Hour) {
		t.Fatalf("window = %s", time.Duration(got.Window))
	}
	if got.Discovery == nil || got.Discovery.Source != SLOSourceAuto || got.Discovery.Key != "probe:payments.app" {
		t.Fatalf("discovery = %#v", got.Discovery)
	}
}

type sloSuggestionQuerier struct{}

func (sloSuggestionQuerier) PromInstant(_ context.Context, query string, _ time.Time) (map[string]any, bool, error) {
	if !strings.Contains(query, "guardian_probe_info") {
		return map[string]any{"data": map[string]any{"result": []any{}}}, false, nil
	}
	return map[string]any{"data": map[string]any{"result": []any{
		map[string]any{
			"metric": map[string]any{
				"guardian_partition":  "payments",
				"service":             "payments.app",
				"guardian_probe_mode": "explicit",
			},
			"value": []any{float64(time.Now().Unix()), 1.0},
		},
	}}}, false, nil
}

func TestSLOSuggestionsAutoCreateExplicitProbes(t *testing.T) {
	ctx := context.Background()
	files := NewMemoryStore()
	sloStore := NewSLOStore(files, "token", "/doctor/v1/slo")
	service := &SLOService{
		Store: sloStore, Querier: sloSuggestionQuerier{}, DefaultTenant: "default",
		AutoCreate: true, MaxAutoCreate: 10,
	}
	suggestions, err := service.Suggestions(ctx, "default", "payments")
	if err != nil {
		t.Fatal(err)
	}
	if len(suggestions) == 0 || !suggestions[0].AutoCreate {
		t.Fatalf("suggestions = %#v", suggestions)
	}
	service.ReconcileAuto(ctx)
	slos, err := sloStore.List(ctx, "default", "payments")
	if err != nil {
		t.Fatal(err)
	}
	if len(slos) != 1 || slos[0].Discovery == nil || slos[0].Discovery.Source != SLOSourceAuto {
		t.Fatalf("auto-created SLOs = %#v", slos)
	}
}

type sloRangeQuerier struct{}

func (sloRangeQuerier) PromInstant(context.Context, string, time.Time) (map[string]any, bool, error) {
	return map[string]any{"data": map[string]any{"result": []any{}}}, false, nil
}

// PromRange returns 10 valid / 9 good in the first bucket and 10 valid / 7
// good in the second, so the test can assert per-bucket SLI and burn.
func (sloRangeQuerier) PromRange(_ context.Context, query string, start, _ time.Time, step time.Duration) (map[string]any, bool, error) {
	values := []string{"10", "10"}
	if strings.Contains(query, "guardian_probe_failures") {
		values = []string{"9", "7"}
	}
	pairs := make([]any, 0, len(values))
	for i, value := range values {
		pairs = append(pairs, []any{float64(start.Add(time.Duration(i) * step).Unix()), value})
	}
	return map[string]any{
		"resultType": "matrix",
		"result": []any{map[string]any{
			"metric": map[string]any{},
			"values": pairs,
		}},
	}, false, nil
}

func TestSLOSeriesBuckets(t *testing.T) {
	ctx := context.Background()
	files := NewMemoryStore()
	sloStore := NewSLOStore(files, "token", "/doctor/v1/slo")
	slo := SLO{
		Tenant: "default", Partition: "payments", ID: "slo-1",
		Name: "Payments availability", Service: "payments.app",
		Objective: 99, SLI: SLISpec{Kind: SLIKindProbeAvailability, Service: "payments.app"},
	}
	if _, err := sloStore.Put(ctx, slo); err != nil {
		t.Fatal(err)
	}
	from := time.Unix(1710000000, 0).UTC()
	step := time.Hour
	svc := &SLOService{Store: sloStore, Querier: sloRangeQuerier{}, DefaultTenant: "default"}

	series, err := svc.Series(ctx, "default", "payments", "slo-1", from, from.Add(2*step), step)
	if err != nil {
		t.Fatal(err)
	}
	if len(series.Points) != 2 {
		t.Fatalf("points = %d, want 2: %#v", len(series.Points), series.Points)
	}
	if series.Step != "1h0m0s" {
		t.Fatalf("step = %q", series.Step)
	}
	first, second := series.Points[0], series.Points[1]
	if first.SLI == nil || math.Abs(*first.SLI-0.9) > 1e-9 {
		t.Fatalf("first sli = %v", first.SLI)
	}
	if second.SLI == nil || math.Abs(*second.SLI-0.7) > 1e-9 {
		t.Fatalf("second sli = %v", second.SLI)
	}
	if first.Bad != 1 || second.Bad != 3 {
		t.Fatalf("bad = %v / %v, want 1 / 3", first.Bad, second.Bad)
	}
	if math.Abs(first.Burn-10) > 1e-9 || math.Abs(second.Burn-30) > 1e-9 {
		t.Fatalf("burn = %v / %v, want 10 / 30", first.Burn, second.Burn)
	}
}

func TestSLOAPISeries(t *testing.T) {
	files := NewMemoryStore()
	alertStore := NewStore(files, "token", "/doctor/v1/alerts")
	sloStore := NewSLOStore(files, "token", "/doctor/v1/slo")
	service := &Service{Store: alertStore, DefaultTenant: "default", DeliveryEnabled: false}
	sloService := &SLOService{Store: sloStore, Alerts: service, Querier: sloRangeQuerier{}, DefaultTenant: "default"}
	api := &API{Store: alertStore, Service: service, SLOs: sloService, AllowAll: true}

	slo := SLO{
		Tenant: "default", Partition: "payments", ID: "slo-1",
		Name: "Payments availability", Service: "payments.app",
		Objective: 99, SLI: SLISpec{Kind: SLIKindProbeAvailability, Service: "payments.app"},
	}
	if _, err := sloStore.Put(context.Background(), slo); err != nil {
		t.Fatal(err)
	}

	from := time.Unix(1710000000, 0).UTC()
	to := from.Add(2 * time.Hour)
	url := "/v1/slos/slo-1/series?tenant=default&partition=payments&step=1h&from=" +
		url.QueryEscape(from.Format(time.RFC3339)) + "&to=" + url.QueryEscape(to.Format(time.RFC3339))
	req := httptest.NewRequest(http.MethodGet, url, nil)
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("series status = %d body=%s", rec.Code, rec.Body.String())
	}
	var series SLOSeries
	if err := json.Unmarshal(rec.Body.Bytes(), &series); err != nil {
		t.Fatal(err)
	}
	if len(series.Points) != 2 {
		t.Fatalf("points = %d body=%s", len(series.Points), rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/slos/slo-1/unknown", nil)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown subresource status = %d", rec.Code)
	}
}
