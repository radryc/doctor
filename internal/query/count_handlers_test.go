package query

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/segment"
)

func countTestService() (*Service, *fakeLogEngineBackend) {
	backend := &fakeLogEngineBackend{}
	now := time.Now().UTC()
	backend.logs = []segment.LogRecord{
		{Timestamp: now.Add(-time.Minute), Service: "api", Body: "one"},
		{Timestamp: now.Add(-2 * time.Minute), Service: "api", Body: "two"},
		{Timestamp: now.Add(-3 * time.Minute), Service: "api", Body: "three"},
	}
	backend.traces = []segment.TraceRecord{
		{TraceID: "t1", Service: "api", StartTime: now.Add(-time.Minute), EndTime: now},
		{TraceID: "t1", Service: "api", StartTime: now.Add(-time.Minute), EndTime: now},
		{TraceID: "t2", Service: "api", StartTime: now.Add(-2 * time.Minute), EndTime: now},
	}
	return &Service{defaultTenant: "default", logEngine: backend}, backend
}

func doCount(t *testing.T, svc *Service, path string, body any) (int, countResponse) {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(data))
	rec := httptest.NewRecorder()
	switch path {
	case "/v1/logs/count":
		svc.handleLogCount(rec, req)
	case "/v1/traces/count":
		svc.handleTraceCount(rec, req)
	default:
		t.Fatalf("unexpected path %s", path)
	}
	var resp countResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	return rec.Code, resp
}

func TestHandleLogCount(t *testing.T) {
	svc, _ := countTestService()
	code, resp := doCount(t, svc, "/v1/logs/count", map[string]any{"tenant": "default", "limit": 10})
	if code != http.StatusOK || resp.Count != 3 || resp.Truncated || resp.Scanned != 3 {
		t.Fatalf("code=%d resp=%+v", code, resp)
	}

	code, resp = doCount(t, svc, "/v1/logs/count", map[string]any{"tenant": "default", "limit": 2})
	if code != http.StatusOK || resp.Count != 2 || !resp.Truncated || resp.Scanned != 2 {
		t.Fatalf("limited code=%d resp=%+v", code, resp)
	}
}

func TestHandleTraceCountCountsDistinctTraces(t *testing.T) {
	svc, _ := countTestService()
	code, resp := doCount(t, svc, "/v1/traces/count", map[string]any{"tenant": "default", "limit": 10})
	if code != http.StatusOK || resp.Count != 2 || resp.Scanned != 3 || resp.Truncated {
		t.Fatalf("code=%d resp=%+v", code, resp)
	}
}

func TestHandleLogCountRejectsGet(t *testing.T) {
	svc, _ := countTestService()
	req := httptest.NewRequest(http.MethodGet, "/v1/logs/count", nil)
	rec := httptest.NewRecorder()
	svc.handleLogCount(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("code=%d", rec.Code)
	}
}

func TestHandleLogCountBadBody(t *testing.T) {
	svc, _ := countTestService()
	req := httptest.NewRequest(http.MethodPost, "/v1/logs/count", bytes.NewReader([]byte("{")))
	rec := httptest.NewRecorder()
	svc.handleLogCount(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("code=%d", rec.Code)
	}
}

func BenchmarkHandleLogCount(b *testing.B) {
	backend := &fakeLogEngineBackend{}
	now := time.Now().UTC()
	for i := 0; i < 100; i++ {
		backend.logs = append(backend.logs, segment.LogRecord{Timestamp: now, Service: "api", Body: "x"})
	}
	svc := &Service{defaultTenant: "default", logEngine: backend}
	body, _ := json.Marshal(map[string]any{"tenant": "default", "limit": 100})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/logs/count", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		svc.handleLogCount(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("code=%d", rec.Code)
		}
	}
}

func TestHandleCountNoBackend(t *testing.T) {
	svc := &Service{defaultTenant: "default"}
	code, resp := doCount(t, svc, "/v1/logs/count", map[string]any{"tenant": "default"})
	if code != http.StatusOK || !resp.NoData {
		t.Fatalf("logs code=%d resp=%+v", code, resp)
	}
	code, resp = doCount(t, svc, "/v1/traces/count", map[string]any{"tenant": "default"})
	if code != http.StatusOK || !resp.NoData {
		t.Fatalf("traces code=%d resp=%+v", code, resp)
	}
}
