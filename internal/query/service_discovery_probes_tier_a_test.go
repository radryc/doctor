package query

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/segment"
	"github.com/radryc/monofs/pkg/authz"
)

func discoveryFixtureBackend() *fakeLogEngineBackend {
	base := time.Now().UTC().Add(-time.Minute)
	return &fakeLogEngineBackend{
		traces: []segment.TraceRecord{
			{
				Tenant: "default", TraceID: "t1", SpanID: "s1", Service: "checkout", Partition: "agent",
				StartTime: base, EndTime: base.Add(50 * time.Millisecond), StatusCode: "ERROR",
				ResourceAttributes: map[string]string{"guardian.asset.type": "Compute", "guardian.pusher": "p1"},
			},
			{Tenant: "default", TraceID: "", SpanID: "s2", Service: "checkout", Partition: "agent", StartTime: base, EndTime: base.Add(time.Millisecond), StatusCode: "ERROR"},
			{Tenant: "default", TraceID: "t3", SpanID: "s3", Service: "", Partition: "agent", StartTime: base, EndTime: base},
		},
		logs: []segment.LogRecord{
			{Tenant: "default", Service: "checkout", Partition: "agent", Body: "ok", Timestamp: base, SeverityText: "ERROR"},
			{Tenant: "default", Service: "checkout", Partition: "agent", Body: "ok", Timestamp: base, SeverityText: "INFO"},
			{Tenant: "default", Service: "", Partition: "agent", Body: "skip", Timestamp: base},
		},
		metrics: []segment.MetricPointRecord{
			{
				Tenant: "default", Service: "checkout", Partition: "agent", MetricName: "http_requests_total",
				Type: "sum", Timestamp: base, Value: 1, HasValue: true,
				Attributes: map[string]string{"guardian_intent": "web", "guardian_asset": "api", "guardian.partition": "agent"},
			},
			{
				Tenant: "default", Service: "redis", Partition: "agent", MetricName: assetObservationMetric,
				Type: "gauge", Timestamp: base, Value: 1, HasValue: true,
				Attributes: map[string]string{
					"guardian.partition": "agent", "guardian.intent": "cache", "guardian.asset": "redis",
					"service.alias": "redis-cache", "guardian.asset.type": "Database",
				},
			},
			{
				Tenant: "default", Service: "hidden", Partition: "monofs", MetricName: "monofs_ops",
				Type: "sum", Timestamp: base, Value: 1, HasValue: true,
				Attributes: map[string]string{"guardian.partition": "monofs"},
			},
		},
	}
}

func TestServeServiceDiscovery(t *testing.T) {
	svc := &Service{defaultTenant: "default", logEngine: discoveryFixtureBackend()}

	rec := httptest.NewRecorder()
	svc.serveServiceDiscovery(rec, httptest.NewRequest(http.MethodGet, "/v1/services/discover?window=1h", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Services      []map[string]any `json:"services"`
		TotalServices int              `json:"total_services"`
		IncludeAssets bool             `json:"include_assets"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	byName := map[string]map[string]any{}
	for _, service := range payload.Services {
		byName[service["name"].(string)] = service
	}
	if _, ok := byName["redis"]; ok {
		t.Fatalf("asset-only service included without include_assets: %+v", payload.Services)
	}
	checkout, ok := byName["checkout"]
	if !ok {
		t.Fatalf("checkout missing: %+v", payload.Services)
	}
	if checkout["has_traces"] != true || checkout["has_logs"] != true || checkout["has_metrics"] != true {
		t.Fatalf("checkout signals = %+v", checkout)
	}
	if checkout["error_rate"].(float64) <= 0 {
		t.Fatalf("error rate = %v", checkout["error_rate"])
	}

	// include_assets surfaces the managed asset and its observation metadata.
	rec = httptest.NewRecorder()
	svc.serveServiceDiscovery(rec, httptest.NewRequest(http.MethodGet, "/v1/services/discover?window=1h&include_assets=true", nil))
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	byName = map[string]map[string]any{}
	for _, service := range payload.Services {
		byName[service["name"].(string)] = service
	}
	redis, ok := byName["redis"]
	if !ok {
		t.Fatalf("redis missing with include_assets: %+v", payload.Services)
	}
	if redis["kind"] != serviceKindAsset || redis["alias"] != "redis-cache" || redis["identity_kind"] != "managed" {
		t.Fatalf("redis = %+v", redis)
	}
}

func TestServeServiceDiscoveryPolicyScoped(t *testing.T) {
	svc := newDashboardRBACService(t)
	svc.logEngine = discoveryFixtureBackend()
	viewer := authz.ContextWithIdentity(context.Background(), authz.Identity{
		Subject: "viewer@example.com", Email: "viewer@example.com",
	})
	rec := httptest.NewRecorder()
	svc.serveServiceDiscovery(rec, httptest.NewRequest(http.MethodGet, "/v1/services/discover", nil).WithContext(viewer))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var payload struct {
		Services []map[string]any `json:"services"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	for _, service := range payload.Services {
		if service["name"] == "hidden" {
			t.Fatalf("viewer saw hidden partition: %+v", service)
		}
		if service["partition"] == "monofs" {
			t.Fatalf("viewer saw monofs service: %+v", service)
		}
	}
}

func TestHandleGuardianProbes(t *testing.T) {
	rec := httptest.NewRecorder()
	(&Service{}).handleGuardianProbes(rec, httptest.NewRequest(http.MethodPost, "/v1/guardian/probes", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	(&Service{}).handleGuardianProbes(rec, httptest.NewRequest(http.MethodGet, "/v1/guardian/probes", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", rec.Code)
	}

	now := time.Now().UTC()
	svc := guardianTestService(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/probes" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		writeJSON(w, http.StatusOK, map[string]any{"probes": []map[string]any{
			{"pusher": "p1", "partition": "agent", "checkedAt": now},
			{"pusher": "p2", "partition": "monofs", "checkedAt": now.Add(-time.Hour)},
			{"pusher": ""},
		}})
	})
	rec = httptest.NewRecorder()
	svc.handleGuardianProbes(rec, httptest.NewRequest(http.MethodGet, "/v1/guardian/probes?x=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var payload struct {
		Probes        []any `json:"probes"`
		PusherSummary struct {
			Total     int `json:"total"`
			Available int `json:"available"`
			Down      int `json:"down"`
		} `json:"pusherSummary"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.PusherSummary.Total < 2 || payload.PusherSummary.Available < 1 {
		t.Fatalf("summary = %+v", payload.PusherSummary)
	}
}

func TestHandleGuardianProbesFiltered(t *testing.T) {
	now := time.Now().UTC()
	svc := newDashboardRBACService(t)
	upstream := guardianTestService(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"probes": []map[string]any{
			{"pusher": "p1", "partition": "agent", "checkedAt": now},
			{"pusher": "p2", "partition": "monofs", "checkedAt": now},
		}})
	})
	svc.guardianURL = upstream.guardianURL
	svc.guardianClient = upstream.guardianClient

	viewer := authz.ContextWithIdentity(context.Background(), authz.Identity{
		Subject: "viewer@example.com", Email: "viewer@example.com",
	})
	rec := httptest.NewRecorder()
	svc.handleGuardianProbes(rec, httptest.NewRequest(http.MethodGet, "/v1/guardian/probes", nil).WithContext(viewer))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "monofs") {
		t.Fatalf("viewer saw hidden probe: %s", rec.Body.String())
	}
}

func TestHandleGuardianProbesUpstreamErrors(t *testing.T) {
	svc := guardianTestService(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad", http.StatusBadRequest)
	})
	rec := httptest.NewRecorder()
	svc.handleGuardianProbes(rec, httptest.NewRequest(http.MethodGet, "/v1/guardian/probes", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	invalid := guardianTestService(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("{not json"))
	})
	rec = httptest.NewRecorder()
	invalid.handleGuardianProbes(rec, httptest.NewRequest(http.MethodGet, "/v1/guardian/probes", nil))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d", rec.Code)
	}
}
