package query

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	monofsstore "github.com/radryc/doctor/internal/store/monofs"
)

type stubDuckDBBackend struct {
	fakeLogEngineBackend
	mu        sync.Mutex
	queries   []string
	responses map[string]monofsstore.DuckDBSQLResponse
}

func (b *stubDuckDBBackend) QueryDuckDBSQL(_ context.Context, _ string, _ string, query string, _, _ time.Time, _ int, _ []string, _ bool) (monofsstore.DuckDBSQLResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.queries = append(b.queries, query)
	for substr, resp := range b.responses {
		if strings.Contains(query, substr) {
			return resp, nil
		}
	}
	return monofsstore.DuckDBSQLResponse{}, nil
}

func TestNewPrefetchStoreFromEnv(t *testing.T) {
	t.Setenv("PREFETCH_STORE", "auto")
	t.Setenv("DOCTOR_AUDIT_CH_URL", "")
	if got := NewPrefetchStoreFromEnv(&fakeLogEngineBackend{}).BackendName(); got != "logengine" {
		t.Fatalf("auto without CH URL = %q, want logengine", got)
	}

	t.Setenv("DOCTOR_AUDIT_CH_URL", "http://ch.local:8123")
	if got := NewPrefetchStoreFromEnv(&fakeLogEngineBackend{}).BackendName(); got != "clickhouse" {
		t.Fatalf("auto with CH URL = %q, want clickhouse", got)
	}

	t.Setenv("PREFETCH_STORE", "logengine")
	if got := NewPrefetchStoreFromEnv(&fakeLogEngineBackend{}).BackendName(); got != "logengine" {
		t.Fatalf("explicit logengine = %q, want logengine", got)
	}

	t.Setenv("PREFETCH_STORE", "clickhouse")
	if got := NewPrefetchStoreFromEnv(&fakeLogEngineBackend{}).BackendName(); got != "clickhouse" {
		t.Fatalf("explicit clickhouse = %q, want clickhouse", got)
	}
}

func TestLogEnginePrefetchStore(t *testing.T) {
	backend := &stubDuckDBBackend{
		responses: map[string]monofsstore.DuckDBSQLResponse{
			"dayofweek(timestamp)": {
				Nodes: []monofsstore.DuckDBSQLNodeResult{
					{
						NodeID: "node-1",
						Result: &monofsstore.DuckDBSQLResult{
							Columns: []string{"template_hash", "query_template", "endpoint", "window_sec", "step_sec", "dow", "hod", "hits", "avg_duration_ms", "last_seen"},
							Rows: [][]any{
								{"h1", "rate(cpu[5m])", "/api/v1/query_range", float64(3600), float64(60), float64(1), float64(9), float64(12), 240.5, "2026-11-29T09:00:00Z"},
							},
						},
					},
					{
						NodeID: "node-err",
						Error:  "ignored partial error",
					},
				},
			},
			"lag(json_extract_string": {
				Nodes: []monofsstore.DuckDBSQLNodeResult{
					{
						NodeID: "node-1",
						Result: &monofsstore.DuckDBSQLResult{
							Columns: []string{"from_template_hash", "to_template_hash", "to_query_template", "to_endpoint", "to_window_sec", "to_step_sec", "cnt"},
							Rows: [][]any{
								{"h1", "h2", "rate(err[5m])", "/api/v1/query_range", float64(3600), float64(60), float64(5)},
							},
						},
					},
				},
			},
			"ORDER BY hits DESC LIMIT": {
				Nodes: []monofsstore.DuckDBSQLNodeResult{
					{
						NodeID: "node-1",
						Result: &monofsstore.DuckDBSQLResult{
							Columns: []string{"template_hash", "query_template", "endpoint", "window_sec", "step_sec", "hits", "avg_duration_ms"},
							Rows: [][]any{
								{"h1", "rate(cpu[5m])", "/api/v1/query_range", float64(3600), float64(60), float64(25), 310.0},
							},
						},
					},
				},
			},
			"record_type = 'prefetch_outcome'": {
				Nodes: []monofsstore.DuckDBSQLNodeResult{
					{
						NodeID: "node-1",
						Result: &monofsstore.DuckDBSQLResult{
							Columns: []string{"brain", "outcome", "cnt", "total_exec_ms", "total_saved_ms"},
							Rows: [][]any{
								{"habit", "hit", float64(8), float64(1600), float64(1600)},
							},
						},
					},
				},
			},
		},
	}

	var emitted []map[string]any
	store := NewLogEnginePrefetchStore(backend)
	store.emitLog = func(ev map[string]any) error {
		emitted = append(emitted, ev)
		return nil
	}

	from := time.Now().UTC().Add(-time.Hour)
	to := time.Now().UTC()

	aggs, err := store.QueryHistoryAggregates(context.Background(), "pay'ops", "scope1", from, to)
	if err != nil || len(aggs) != 1 || aggs[0].TemplateHash != "h1" || aggs[0].Hits != 12 {
		t.Fatalf("unexpected QueryHistoryAggregates: aggs=%+v err=%v", aggs, err)
	}
	if !strings.Contains(backend.queries[0], `tenant = 'pay\'ops'`) {
		t.Fatalf("expected escaped tenant in SQL: %s", backend.queries[0])
	}

	trs, err := store.QuerySessionTransitions(context.Background(), "payments", "scope1", from, to, 60*time.Second)
	if err != nil || len(trs) != 1 || trs[0].ToTemplateHash != "h2" || trs[0].Count != 5 {
		t.Fatalf("unexpected QuerySessionTransitions: trs=%+v err=%v", trs, err)
	}

	top, err := store.ListTopTemplates(context.Background(), "payments", "scope1", from, 10)
	if err != nil || len(top) != 1 || top[0].Hits != 25 {
		t.Fatalf("unexpected ListTopTemplates: top=%+v err=%v", top, err)
	}

	err = store.WritePrefetchOutcome(context.Background(), PrefetchOutcome{
		Tenant:         "payments",
		Brain:          "habit",
		TemplateHash:   "h1",
		Outcome:        "hit",
		ExecDurationMs: 200,
		SavedMs:        200,
	})
	if err != nil || len(emitted) != 1 || emitted[0]["service"] != "doctor-prefetch" || emitted[0]["record_type"] != "prefetch_outcome" {
		t.Fatalf("unexpected WritePrefetchOutcome: err=%v emitted=%+v", err, emitted)
	}

	outcomes, err := store.ReadPrefetchOutcomes(context.Background(), "payments", from, to)
	if err != nil || len(outcomes) != 1 || outcomes[0].TotalSavedMs != 1600 {
		t.Fatalf("unexpected ReadPrefetchOutcomes: outcomes=%+v err=%v", outcomes, err)
	}
}

func TestClickHousePrefetchStore(t *testing.T) {
	var requests []string
	var bodies []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "chuser" || pass != "chpass" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		q := r.URL.Query().Get("query")
		requests = append(requests, q)
		rawBody, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(rawBody))

		switch {
		case strings.Contains(q, "CREATE TABLE IF NOT EXISTS"):
			w.WriteHeader(http.StatusOK)
		case strings.Contains(q, "INSERT INTO audit.prefetch_outcomes"):
			w.WriteHeader(http.StatusOK)
		case strings.Contains(q, "toDayOfWeek"):
			_, _ = w.Write([]byte(`{"template_hash":"ch1","query_template":"up","endpoint":"/api/v1/query","window_sec":0,"step_sec":0,"dow":7,"hod":9,"hits":10,"avg_duration_ms":120.5,"last_seen":"2026-11-29T09:00:00Z"}` + "\n"))
		case strings.Contains(q, "lagInFrame"):
			_, _ = w.Write([]byte(`{"from_template_hash":"ch1","to_template_hash":"ch2","to_query_template":"rate(x[5m])","to_endpoint":"/api/v1/query_range","to_window_sec":3600,"to_step_sec":60,"cnt":4}` + "\n"))
		case strings.Contains(q, "ORDER BY hits DESC LIMIT"):
			_, _ = w.Write([]byte(`{"template_hash":"ch1","query_template":"up","endpoint":"/api/v1/query","window_sec":0,"step_sec":0,"hits":10,"avg_duration_ms":120.5}` + "\n"))
		case strings.Contains(q, "FROM audit.prefetch_outcomes"):
			_, _ = w.Write([]byte(`{"brain":"event_llm","outcome":"hit","cnt":3,"total_exec_ms":900,"total_saved_ms":900}` + "\n"))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	store := NewClickHousePrefetchStore(srv.URL, "audit", "chuser", "chpass")
	ctx := context.Background()
	from := time.Now().UTC().Add(-time.Hour)
	to := time.Now().UTC()

	if err := store.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema error: %v", err)
	}
	if err := store.WritePrefetchOutcome(ctx, PrefetchOutcome{
		Tenant:         "default",
		ScopeHash:      "s1",
		Brain:          "event_llm",
		TemplateHash:   "ch1",
		Endpoint:       "/api/v1/query",
		PredictedScore: 0.9,
		Outcome:        "hit",
		ExecDurationMs: 300,
		SavedMs:        300,
		TriggerReason:  "alert",
	}); err != nil {
		t.Fatalf("WritePrefetchOutcome error: %v", err)
	}
	if len(bodies) < 2 || !strings.Contains(bodies[1], `"template_hash":"ch1"`) {
		t.Fatalf("expected JSONEachRow body for insert, got %+v", bodies)
	}

	aggs, err := store.QueryHistoryAggregates(ctx, "default", "s1", from, to)
	if err != nil || len(aggs) != 1 || aggs[0].TemplateHash != "ch1" {
		t.Fatalf("QueryHistoryAggregates failed: aggs=%+v err=%v", aggs, err)
	}
	trs, err := store.QuerySessionTransitions(ctx, "default", "s1", from, to, 60*time.Second)
	if err != nil || len(trs) != 1 || trs[0].ToTemplateHash != "ch2" {
		t.Fatalf("QuerySessionTransitions failed: trs=%+v err=%v", trs, err)
	}
	top, err := store.ListTopTemplates(ctx, "default", "s1", from, 5)
	if err != nil || len(top) != 1 || top[0].Hits != 10 {
		t.Fatalf("ListTopTemplates failed: top=%+v err=%v", top, err)
	}
	outs, err := store.ReadPrefetchOutcomes(ctx, "default", from, to)
	if err != nil || len(outs) != 1 || outs[0].Brain != "event_llm" {
		t.Fatalf("ReadPrefetchOutcomes failed: outs=%+v err=%v", outs, err)
	}

	// Verify HTTP error propagation
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer badSrv.Close()
	badStore := NewClickHousePrefetchStore(badSrv.URL, "audit", "", "")
	if err := badStore.EnsureSchema(ctx); err == nil {
		t.Fatal("expected error from 500 ClickHouse response")
	}
}
