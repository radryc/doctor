package query

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/segment"
)

func guardianTestService(t *testing.T, handler http.HandlerFunc) *Service {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &Service{
		defaultTenant:  "default",
		guardianURL:    srv.URL,
		guardianClient: srv.Client(),
	}
}

func TestHandleGuardianEvents(t *testing.T) {
	now := time.Now().UTC()
	svc := guardianTestService(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/partitions":
			writeJSON(w, http.StatusOK, []map[string]any{{"name": "a"}, {"name": "b"}})
		case "/api/partitions/a/history":
			writeJSON(w, http.StatusOK, map[string]any{"generatedAt": now, "events": []map[string]any{
				{"kind": "deploy", "timestamp": now.Add(-2 * time.Minute), "status": "healthy", "intent": "web", "asset": "api", "message": "ok", "taskID": "t1", "deploymentRevision": "r1"},
				{"kind": "deploy", "timestamp": now.Add(-90 * time.Minute), "status": "healthy"},
			}})
		case "/api/partitions/b/history":
			writeJSON(w, http.StatusOK, map[string]any{"generatedAt": now, "events": []map[string]any{
				{"kind": "drift", "timestamp": now.Add(-1 * time.Minute), "status": "failed", "intent": "db"},
			}})
		default:
			http.NotFound(w, r)
		}
	})

	req := httptest.NewRequest(http.MethodGet, "/v1/guardian/events?window=1h", nil)
	rec := httptest.NewRecorder()
	svc.handleGuardianEvents(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Returned int              `json:"returned"`
		Events   []map[string]any `json:"events"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Returned != 2 || len(payload.Events) != 2 {
		t.Fatalf("payload = %+v", payload)
	}
	if payload.Events[0]["partition"] != "b" {
		t.Fatalf("events not sorted newest-first: %+v", payload.Events)
	}

	// Intent filter and explicit partition avoid the partition listing.
	req = httptest.NewRequest(http.MethodGet, "/v1/guardian/events?partition=a&intent=web&limit=1", nil)
	rec = httptest.NewRecorder()
	svc.handleGuardianEvents(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Returned != 1 || payload.Events[0]["partition"] != "a" || payload.Events[0]["intent"] != "web" {
		t.Fatalf("payload = %+v", payload)
	}
}

func TestHandleGuardianEventsEmpty(t *testing.T) {
	// No Guardian URL configured.
	svc := &Service{defaultTenant: "default"}
	req := httptest.NewRequest(http.MethodGet, "/v1/guardian/events", nil)
	rec := httptest.NewRecorder()
	svc.handleGuardianEvents(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"returned":0`) {
		t.Fatalf("body = %s", rec.Body.String())
	}

	// Partition listing fails.
	svc = guardianTestService(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	rec = httptest.NewRecorder()
	svc.handleGuardianEvents(rec, httptest.NewRequest(http.MethodGet, "/v1/guardian/events", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"returned":0`) {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}

	// History read error is skipped per partition.
	svc = guardianTestService(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/partitions" {
			writeJSON(w, http.StatusOK, []map[string]any{{"name": "a"}})
			return
		}
		http.Error(w, "history unavailable", http.StatusBadGateway)
	})
	rec = httptest.NewRecorder()
	svc.handleGuardianEvents(rec, httptest.NewRequest(http.MethodGet, "/v1/guardian/events", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestHandleGuardianTopologySinglePartition(t *testing.T) {
	svc := guardianTestService(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/partitions/p1/topology" {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"partition": "p1",
			"nodes": []map[string]any{
				{"id": "n1", "label": "api", "kind": "compute", "parentID": "root", "intent": "web", "asset": "api", "status": "healthy", "flowState": "healthy", "flowSource": "probe", "flowUpdatedAt": time.Now().UTC(), "meta": map[string]string{"k": "v"}},
				{"id": "n2", "label": "db", "kind": "database", "status": "attention", "flowState": "busy"},
				{"id": "n3", "label": "cache", "kind": "compute", "status": "failing", "flowState": "failing"},
				{"id": "n4", "label": "queue", "kind": "compute", "status": "unknown", "flowState": "unknown"},
				{"id": "n5", "label": "worker", "kind": "compute", "status": "attention", "health": "attention"},
			},
			"edges": []map[string]any{{"from": "n1", "to": "n2", "kind": "uses"}},
		})
	})

	req := httptest.NewRequest(http.MethodGet, "/v1/guardian/topology?partition=p1", nil)
	rec := httptest.NewRecorder()
	svc.handleGuardianTopology(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Partition string           `json:"partition"`
		Nodes     []map[string]any `json:"nodes"`
		Edges     []map[string]any `json:"edges"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Partition != "p1" || len(payload.Nodes) != 5 || len(payload.Edges) != 1 {
		t.Fatalf("payload = %+v", payload)
	}
	wantLevels := []string{"healthy", "degraded", "unhealthy", "unknown", "attention"}
	for i, want := range wantLevels {
		health := payload.Nodes[i]["health"].(map[string]any)
		if health["level"] != want {
			t.Fatalf("node %d level = %v, want %s", i, health["level"], want)
		}
	}
	if payload.Nodes[0]["meta"].(map[string]any)["flow_source"] != "probe" {
		t.Fatalf("meta = %v", payload.Nodes[0]["meta"])
	}
	if payload.Edges[0]["relation"] != "uses" {
		t.Fatalf("edges = %v", payload.Edges)
	}
}

func TestHandleGuardianTopologyFleet(t *testing.T) {
	svc := guardianTestService(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/partitions":
			writeJSON(w, http.StatusOK, []map[string]any{{"name": "a"}, {"name": "b"}})
		case "/api/partitions/a/topology":
			writeJSON(w, http.StatusOK, map[string]any{
				"nodes": []map[string]any{{"id": "a1", "label": "api", "kind": "compute", "flowState": "healthy", "flowSource": "probe", "flowUpdatedAt": time.Now()}},
				"edges": []map[string]any{{"from": "a1", "to": "a1", "kind": "self"}},
			})
		default:
			http.NotFound(w, r)
		}
	})

	req := httptest.NewRequest(http.MethodGet, "/v1/guardian/topology", nil)
	rec := httptest.NewRecorder()
	svc.handleGuardianTopology(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var payload struct {
		Nodes []map[string]any `json:"nodes"`
		Edges []map[string]any `json:"edges"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Nodes) != 1 || payload.Nodes[0]["partition"] != "a" {
		t.Fatalf("nodes = %v", payload.Nodes)
	}
	if len(payload.Edges) != 1 {
		t.Fatalf("edges = %v", payload.Edges)
	}

	// No Guardian URL configured.
	empty := &Service{defaultTenant: "default"}
	rec = httptest.NewRecorder()
	empty.handleGuardianTopology(rec, httptest.NewRequest(http.MethodGet, "/v1/guardian/topology?partition=p1", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"nodes":[]`) {
		t.Fatalf("body = %s", rec.Body.String())
	}

	// Topology fetch error renders an empty topology.
	failing := guardianTestService(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusBadGateway)
	})
	rec = httptest.NewRecorder()
	failing.handleGuardianTopology(rec, httptest.NewRequest(http.MethodGet, "/v1/guardian/topology?partition=p1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestBuildMetaFromGuardianNode(t *testing.T) {
	updated := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	augmented := buildMetaFromGuardianNode(augmentedTopologyNode{
		guardianTopologyNode: guardianTopologyNode{
			Meta:          map[string]string{"a": "b"},
			FlowState:     "busy",
			FlowSource:    "probe",
			FlowUpdatedAt: updated,
		},
		Partition: "p1",
	})
	if augmented["a"] != "b" || augmented["flow_state"] != "busy" || augmented["flow_source"] != "probe" {
		t.Fatalf("augmented meta = %v", augmented)
	}
	if augmented["flow_updated_at"] != "2026-01-02T03:04:05Z" {
		t.Fatalf("flow_updated_at = %q", augmented["flow_updated_at"])
	}

	plain := buildMetaFromGuardianNode(guardianTopologyNode{
		Meta:          map[string]string{"x": "y"},
		FlowState:     "healthy",
		FlowSource:    "watch",
		FlowUpdatedAt: updated,
	})
	if plain["x"] != "y" || plain["flow_state"] != "healthy" || plain["flow_source"] != "watch" {
		t.Fatalf("plain meta = %v", plain)
	}

	if got := buildMetaFromGuardianNode("other"); len(got) != 0 {
		t.Fatalf("unexpected meta = %v", got)
	}
}

func TestDoctorNodeHealthFromGuardianTierA(t *testing.T) {
	cases := []struct {
		node  guardianTopologyNode
		score float64
		level string
	}{
		{guardianTopologyNode{FlowState: "healthy"}, 1.0, "healthy"},
		{guardianTopologyNode{FlowState: " Busy "}, 0.6, "degraded"},
		{guardianTopologyNode{FlowState: "failing"}, 0.2, "unhealthy"},
		{guardianTopologyNode{FlowState: "unknown"}, 0.5, "unknown"},
		{guardianTopologyNode{Health: "attention"}, 0.5, "attention"},
		{guardianTopologyNode{}, 0.5, "unknown"},
	}
	for _, tc := range cases {
		score, level := doctorNodeHealthFromGuardian(tc.node)
		if score != tc.score || level != tc.level {
			t.Fatalf("node %+v = (%v, %q), want (%v, %q)", tc.node, score, level, tc.score, tc.level)
		}
	}
	if got := formatRFC3339OrEmpty(time.Time{}); got != "" {
		t.Fatalf("zero time = %q", got)
	}
	if got := formatRFC3339OrEmpty(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)); got != "2026-01-01T00:00:00Z" {
		t.Fatalf("formatted = %q", got)
	}
}

func TestGuardianHealthFromPartitionSummaries(t *testing.T) {
	if got := guardianHealthFromPartitionSummaries("p1", nil); got != nil {
		t.Fatalf("empty summaries = %v", got)
	}
	if got := guardianHealthFromPartitionSummaries("missing", []guardianPartitionSummary{{Name: "p1", Status: "Healthy"}}); got != nil {
		t.Fatalf("missing partition = %v", got)
	}

	single := guardianHealthFromPartitionSummaries("p1", []guardianPartitionSummary{{
		Name: "p1", Status: "Attention", DisplayStatus: "Attention", Health: "attention",
	}})
	if single == nil {
		t.Fatal("expected single partition health")
	}
	if got := single["partition"]; got != "p1" {
		t.Fatalf("partition = %v", got)
	}

	aggregate := guardianHealthFromPartitionSummaries("", []guardianPartitionSummary{
		{Name: "a", Status: "Healthy", Health: "healthy"},
		{Name: "b", Status: "Healthy", Health: "healthy"},
		{Name: "c", Status: "Attention", Health: "attention"},
	})
	if aggregate == nil {
		t.Fatal("expected aggregate health")
	}
	health := aggregate["overall_health"].(map[string]any)
	if health["level"] != "attention" {
		t.Fatalf("level = %v", health["level"])
	}

	failing := guardianHealthFromPartitionSummaries("", []guardianPartitionSummary{
		{Name: "a", Status: "Failed", Health: "failing"},
	})
	health = failing["overall_health"].(map[string]any)
	if health["level"] != "failing" {
		t.Fatalf("level = %v", health["level"])
	}

	if got := guardianHealthFromPartitionSummaries("", []guardianPartitionSummary{{Name: "a"}}); got != nil {
		t.Fatalf("no status = %v", got)
	}
}

func TestHandleGuardianHealth(t *testing.T) {
	t.Run("no url", func(t *testing.T) {
		svc := &Service{}
		rec := httptest.NewRecorder()
		svc.handleGuardianHealth(rec, httptest.NewRequest(http.MethodGet, "/v1/guardian/health", nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "no guardian url configured") {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
	})

	now := time.Now().UTC()
	history := func(status, detailsStatus string, intent string) map[string]any {
		event := map[string]any{"timestamp": now.Add(-time.Minute), "status": status, "intent": intent}
		if detailsStatus != "" {
			event["details"] = map[string]string{"status": detailsStatus}
		}
		return event
	}
	svc := guardianTestService(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/partitions":
			writeJSON(w, http.StatusOK, []map[string]any{{"name": "p1", "status": "Attention", "displayStatus": "Attention", "health": "attention"}})
		case "/api/partitions/p1/history":
			writeJSON(w, http.StatusOK, map[string]any{"events": []any{
				history("healthy", "", "web"),
				history("failed", "", "web"),
				history("", "Blocked", "db"),
			}})
		default:
			http.NotFound(w, r)
		}
	})

	rec := httptest.NewRecorder()
	svc.handleGuardianHealth(rec, httptest.NewRequest(http.MethodGet, "/v1/guardian/health?partition=p1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	health := payload["overall_health"].(map[string]any)
	if health["level"] != "degraded" {
		t.Fatalf("level = %v, payload = %+v", health["level"], payload)
	}
	if payload["recommendation"] != "hold" {
		t.Fatalf("recommendation = %v", payload["recommendation"])
	}
	if payload["recent_failures"].(float64) != 1 || payload["recent_drifts"].(float64) != 1 {
		t.Fatalf("counts = %v", payload)
	}
}

func TestHandleGuardianHealthNoEvents(t *testing.T) {
	now := time.Now().UTC()
	svc := guardianTestService(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/partitions":
			writeJSON(w, http.StatusOK, []map[string]any{{"name": "p1", "status": "Attention", "displayStatus": "Attention", "health": "attention"}})
		case "/api/partitions/p1/history":
			writeJSON(w, http.StatusOK, map[string]any{"events": []any{
				map[string]any{"timestamp": now.Add(-2 * time.Hour), "status": "healthy"},
			}})
		default:
			http.NotFound(w, r)
		}
	})

	// Live partition summaries provide a fallback when the window is empty.
	rec := httptest.NewRecorder()
	svc.handleGuardianHealth(rec, httptest.NewRequest(http.MethodGet, "/v1/guardian/health?partition=p1", nil))
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	health := payload["overall_health"].(map[string]any)
	if health["level"] != "attention" {
		t.Fatalf("level = %v", health["level"])
	}

	// An intent filter disables the live fallback and reports no events.
	rec = httptest.NewRecorder()
	svc.handleGuardianHealth(rec, httptest.NewRequest(http.MethodGet, "/v1/guardian/health?partition=p1&intent=web", nil))
	payload = map[string]any{}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	health = payload["overall_health"].(map[string]any)
	if health["level"] != "unknown" || health["reason"] != "no events in window" {
		t.Fatalf("health = %v", health)
	}
}

func TestHandleGuardianHealthPartitionListFailure(t *testing.T) {
	svc := guardianTestService(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusInternalServerError)
	})
	rec := httptest.NewRecorder()
	svc.handleGuardianHealth(rec, httptest.NewRequest(http.MethodGet, "/v1/guardian/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "could not list guardian partitions") {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestHandleGuardianHealthOutcomes(t *testing.T) {
	now := time.Now().UTC()
	cases := []struct {
		name     string
		events   []any
		level    string
		recommen string
	}{
		{
			name:     "healthy",
			events:   []any{map[string]any{"timestamp": now, "status": "healthy"}},
			level:    "healthy",
			recommen: "proceed",
		},
		{
			name:     "unhealthy",
			events:   []any{map[string]any{"timestamp": now, "status": "failed"}},
			level:    "unhealthy",
			recommen: "rollback",
		},
		{
			name:     "drift only",
			events:   []any{map[string]any{"timestamp": now, "details": map[string]string{"status": "Blocked"}}},
			level:    "degraded",
			recommen: "hold",
		},
		{
			name: "error details",
			events: []any{
				map[string]any{"timestamp": now, "healthy": true},
				map[string]any{"timestamp": now, "details": map[string]string{"status": "Error"}},
			},
			level:    "unhealthy",
			recommen: "rollback",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := guardianTestService(t, func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "history") {
					writeJSON(w, http.StatusOK, map[string]any{"events": tc.events})
					return
				}
				http.NotFound(w, r)
			})
			rec := httptest.NewRecorder()
			svc.handleGuardianHealth(rec, httptest.NewRequest(http.MethodGet, "/v1/guardian/health?partition=p1", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d", rec.Code)
			}
			var payload map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
				t.Fatal(err)
			}
			health := payload["overall_health"].(map[string]any)
			if health["level"] != tc.level {
				t.Fatalf("level = %v, want %s (payload %+v)", health["level"], tc.level, payload)
			}
			if payload["recommendation"] != tc.recommen {
				t.Fatalf("recommendation = %v, want %s", payload["recommendation"], tc.recommen)
			}
		})
	}
}

type errorTraceBackend struct {
	*fakeLogEngineBackend
}

func (e errorTraceBackend) QueryTraces(context.Context, string, string, string, time.Time, time.Time, int) ([]segment.TraceRecord, error) {
	return nil, errors.New("trace store unavailable")
}

type errorLogsBackend struct {
	*fakeLogEngineBackend
}

func (e errorLogsBackend) QueryLogs(context.Context, string, string, string, time.Time, time.Time, int) ([]segment.LogRecord, error) {
	return nil, errors.New("log store unavailable")
}

func TestHandleTraceByID(t *testing.T) {
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{traces: traceFixture()}}

	rec := httptest.NewRecorder()
	svc.handleTraceByID(rec, httptest.NewRequest(http.MethodGet, "/v1/traces/", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	svc.handleTraceByID(rec, httptest.NewRequest(http.MethodGet, "/v1/traces/missing", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	svc.handleTraceByID(rec, httptest.NewRequest(http.MethodGet, "/v1/traces/t1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		TraceID string                 `json:"trace_id"`
		Spans   []segment.TraceRecord  `json:"spans"`
		Extra   map[string]interface{} `json:"-"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.TraceID != "t1" || len(payload.Spans) != 2 {
		t.Fatalf("payload = %+v", payload)
	}
	if !payload.Spans[0].StartTime.Before(payload.Spans[1].StartTime) && !payload.Spans[0].StartTime.Equal(payload.Spans[1].StartTime) {
		t.Fatalf("spans not sorted: %+v", payload.Spans)
	}

	failing := &Service{defaultTenant: "default", logEngine: errorTraceBackend{&fakeLogEngineBackend{}}}
	rec = httptest.NewRecorder()
	failing.handleTraceByID(rec, httptest.NewRequest(http.MethodGet, "/v1/traces/t1", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestHandleSpanSearch(t *testing.T) {
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{traces: traceFixture()}}
	rec := httptest.NewRecorder()
	svc.handleSpanSearch(rec, httptest.NewRequest(http.MethodGet, "/v1/spans/search?service=checkout&from=2026-05-01T00:00:00Z&to=2026-12-31T00:00:00Z", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Returned int                   `json:"returned"`
		Spans    []segment.TraceRecord `json:"spans"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Returned != 1 || payload.Spans[0].Service != "checkout" {
		t.Fatalf("payload = %+v", payload)
	}

	// Default window and limit.
	rec = httptest.NewRecorder()
	svc.handleSpanSearch(rec, httptest.NewRequest(http.MethodGet, "/v1/spans/search?trace_id=t1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}

	failing := &Service{defaultTenant: "default", logEngine: errorTraceBackend{&fakeLogEngineBackend{}}}
	rec = httptest.NewRecorder()
	failing.handleSpanSearch(rec, httptest.NewRequest(http.MethodGet, "/v1/spans/search", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestHandleLogSearchBranches(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	records := []segment.LogRecord{
		{Tenant: "default", Service: "checkout", Partition: "p1", Body: "hello", Timestamp: base},
		{Tenant: "default", Service: "search", Partition: "p2", Body: "world", Timestamp: base.Add(time.Second)},
	}
	svc := &Service{defaultTenant: "default", logEngine: &fakeLogEngineBackend{logs: records}}

	req := httptest.NewRequest(http.MethodGet, "/v1/logs/search?partition=p1", nil)
	rec := httptest.NewRecorder()
	svc.handleLogSearch(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Returned int                 `json:"returned"`
		Results  []segment.LogRecord `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Returned != 1 || payload.Results[0].Service != "checkout" {
		t.Fatalf("payload = %+v", payload)
	}

	// Service filter is applied on top of identity filtering.
	req = httptest.NewRequest(http.MethodGet, "/v1/logs/search?service=search&q=world", nil)
	rec = httptest.NewRecorder()
	svc.handleLogSearch(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Returned != 1 || payload.Results[0].Service != "search" {
		t.Fatalf("payload = %+v", payload)
	}

	// A log group selector without a router yields no local results.
	req = httptest.NewRequest(http.MethodGet, "/v1/logs/search?log_group=/aws/lambda/foo", nil)
	rec = httptest.NewRecorder()
	svc.handleLogSearch(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Returned != 0 {
		t.Fatalf("log group results = %+v", payload)
	}

	// Store failure surfaces as 500.
	failing := &Service{defaultTenant: "default", logEngine: logsOnlyBackend{LogEngineBackend: errorLogsBackend{&fakeLogEngineBackend{}}}}
	rec = httptest.NewRecorder()
	failing.handleLogSearch(rec, httptest.NewRequest(http.MethodGet, "/v1/logs/search", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestGuardianGETNotFoundFallback(t *testing.T) {
	svc := guardianTestService(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/m2m/partitions" {
			writeJSON(w, http.StatusOK, []map[string]any{{"name": "p1"}})
			return
		}
		http.NotFound(w, r)
	})
	partitions, err := svc.fetchGuardianPartitions(context.Background())
	if err != nil || len(partitions) != 1 || partitions[0] != "p1" {
		t.Fatalf("partitions = %v, %v", partitions, err)
	}
}

func TestFetchGuardianHelpersWhenUnconfigured(t *testing.T) {
	svc := &Service{}
	if hist, err := svc.fetchGuardianHistory(context.Background(), "p1"); err != nil || hist != nil {
		t.Fatalf("history = %v, %v", hist, err)
	}
	if parts, err := svc.fetchGuardianPartitions(context.Background()); err != nil || len(parts) != 0 {
		t.Fatalf("partitions = %v, %v", parts, err)
	}
	if topo, err := svc.fetchGuardianTopology(context.Background(), "p1"); err != nil || topo != nil {
		t.Fatalf("topology = %v, %v", topo, err)
	}
	if summaries, err := svc.fetchGuardianPartitionSummaries(context.Background()); err != nil || summaries != nil {
		t.Fatalf("summaries = %v, %v", summaries, err)
	}
}
