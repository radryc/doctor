package query

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newAuditCHReader(t *testing.T, handler http.HandlerFunc) (*ClickHouseAuditReader, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	reader := &ClickHouseAuditReader{
		endpoint: srv.URL,
		database: "audit",
		user:     "reader",
		password: "secret",
		client:   srv.Client(),
	}
	return reader, srv
}

func TestNewClickHouseAuditReaderFromEnv(t *testing.T) {
	t.Setenv("DOCTOR_AUDIT_CH_URL", "")
	if reader := NewClickHouseAuditReaderFromEnv(); reader != nil {
		t.Fatalf("reader = %+v, want nil without URL", reader)
	}

	t.Setenv("DOCTOR_AUDIT_CH_URL", "http://clickhouse:8123/")
	t.Setenv("DOCTOR_AUDIT_CH_DATABASE", "")
	t.Setenv("DOCTOR_AUDIT_CH_USER", "auditor")
	t.Setenv("DOCTOR_AUDIT_CH_PASSWORD", "pw")
	reader := NewClickHouseAuditReaderFromEnv()
	if reader == nil {
		t.Fatal("expected reader")
	}
	if reader.endpoint != "http://clickhouse:8123" {
		t.Fatalf("endpoint = %q", reader.endpoint)
	}
	if reader.database != "audit" {
		t.Fatalf("database = %q", reader.database)
	}
	if reader.user != "auditor" || reader.password != "pw" {
		t.Fatalf("credentials = %q/%q", reader.user, reader.password)
	}

	t.Setenv("DOCTOR_AUDIT_CH_DATABASE", "custom")
	if got := NewClickHouseAuditReaderFromEnv().database; got != "custom" {
		t.Fatalf("database = %q, want custom", got)
	}
}

func TestClickHouseAuditStatus(t *testing.T) {
	now := time.Now().UTC()
	var queries []string
	reader, _ := newAuditCHReader(t, func(w http.ResponseWriter, r *http.Request) {
		if user, pass, ok := r.BasicAuth(); !ok || user != "reader" || pass != "secret" {
			t.Errorf("basic auth = %q/%q ok=%v", user, pass, ok)
		}
		q := r.URL.Query().Get("query")
		queries = append(queries, q)
		w.Header().Set("Content-Type", "application/x-ndjson")
		switch {
		case strings.Contains(q, "countIf"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total":  float64(42),
				"recent": float64(3),
				"last":   now.Format(time.RFC3339Nano),
			})
		case strings.Contains(q, "HAVING"):
			_ = json.NewEncoder(w).Encode(map[string]any{"conflicts": float64(0)})
		default:
			t.Errorf("unexpected query: %s", q)
		}
	})

	status, err := reader.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !status.ClickHouse || !status.OK {
		t.Fatalf("status = %+v", status)
	}
	if status.EventsTotal != 42 || status.EventsRecent != 3 {
		t.Fatalf("counts = %d/%d", status.EventsTotal, status.EventsRecent)
	}
	if status.LastEventAt == nil {
		t.Fatal("expected last event timestamp")
	}
	if status.ConflictingSequences != 0 {
		t.Fatalf("conflicts = %d", status.ConflictingSequences)
	}
	if len(queries) != 2 {
		t.Fatalf("queries = %d, want 2", len(queries))
	}
}

func TestClickHouseAuditStatusConflictsAndStale(t *testing.T) {
	stale := time.Now().UTC().Add(-2 * time.Hour)
	reader, _ := newAuditCHReader(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		if strings.Contains(q, "countIf") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total":  float64(7),
				"recent": float64(0),
				"last":   stale.Format(time.RFC3339Nano),
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"conflicts": float64(2)})
	})

	status, err := reader.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.OK {
		t.Fatalf("status should not be OK: %+v", status)
	}
	if status.ConflictingSequences != 2 {
		t.Fatalf("conflicts = %d", status.ConflictingSequences)
	}
}

func TestClickHouseAuditStatusErrors(t *testing.T) {
	t.Run("unconfigured", func(t *testing.T) {
		reader := &ClickHouseAuditReader{}
		if _, err := reader.Status(context.Background()); err == nil {
			t.Fatal("expected error for unconfigured reader")
		}
	})

	t.Run("http status", func(t *testing.T) {
		reader, _ := newAuditCHReader(t, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusBadGateway)
		})
		if _, err := reader.Status(context.Background()); err == nil || !strings.Contains(err.Error(), "502") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("bad json", func(t *testing.T) {
		reader, _ := newAuditCHReader(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("{not json"))
		})
		if _, err := reader.Status(context.Background()); err == nil {
			t.Fatal("expected decode error")
		}
	})

	t.Run("conflict query error", func(t *testing.T) {
		reader, _ := newAuditCHReader(t, func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query().Get("query")
			if strings.Contains(q, "countIf") {
				_ = json.NewEncoder(w).Encode(map[string]any{"total": float64(1), "recent": float64(1), "last": time.Now().UTC().Format(time.RFC3339Nano)})
				return
			}
			http.Error(w, "conflict failure", http.StatusInternalServerError)
		})
		if _, err := reader.Status(context.Background()); err == nil {
			t.Fatal("expected error from conflict query")
		}
	})
}

func TestClickHouseAuditReadAuditEvents(t *testing.T) {
	var lastQuery string
	reader, _ := newAuditCHReader(t, func(w http.ResponseWriter, r *http.Request) {
		lastQuery = r.URL.Query().Get("query")
		w.Header().Set("Content-Type", "application/x-ndjson")
		// Two rows for limit=1 exercises truncation.
		_, _ = w.Write([]byte(`{"event_id":"a","action":"read"}` + "\n" + `{"event_id":"b","action":"read"}` + "\n"))
	})

	from := time.Date(2026, 1, 2, 3, 4, 5, 600000000, time.UTC)
	to := from.Add(time.Hour)
	events, truncated, err := reader.ReadAuditEvents(context.Background(), AuditQuery{
		From:      from,
		To:        to,
		Actor:     "alice'o",
		Action:    "read",
		Partition: "p1",
		Decision:  "allow",
		Limit:     1,
	})
	if err != nil {
		t.Fatalf("ReadAuditEvents: %v", err)
	}
	if !truncated {
		t.Fatal("expected truncated result")
	}
	if len(events) != 1 || events[0]["event_id"] != "a" {
		t.Fatalf("events = %v", events)
	}
	for _, fragment := range []string{
		"FROM audit.events",
		"timestamp >= toDateTime64('2026-01-02 03:04:05.600000', 6, 'UTC')",
		"timestamp <= toDateTime64('2026-01-02 04:04:05.600000', 6, 'UTC')",
		"(actor_subject = 'alice\\'o'",
		"action = 'read'",
		"partition = 'p1'",
		"decision = 'allow'",
		"LIMIT 2 FORMAT JSONEachRow",
	} {
		if !strings.Contains(lastQuery, fragment) {
			t.Fatalf("query missing %q:\n%s", fragment, lastQuery)
		}
	}
}

func TestClickHouseAuditReadAuditEventsDefaultsAndErrors(t *testing.T) {
	t.Run("unconfigured", func(t *testing.T) {
		reader := &ClickHouseAuditReader{}
		events, truncated, err := reader.ReadAuditEvents(context.Background(), AuditQuery{})
		if err != nil || truncated || len(events) != 0 {
			t.Fatalf("events=%v truncated=%v err=%v", events, truncated, err)
		}
	})

	t.Run("defaults and blank lines", func(t *testing.T) {
		var lastQuery string
		reader, _ := newAuditCHReader(t, func(w http.ResponseWriter, r *http.Request) {
			lastQuery = r.URL.Query().Get("query")
			_, _ = w.Write([]byte("\n   \n" + `{"event_id":"one"}` + "\n"))
		})
		events, truncated, err := reader.ReadAuditEvents(context.Background(), AuditQuery{Limit: -5})
		if err != nil || truncated {
			t.Fatalf("events=%v truncated=%v err=%v", events, truncated, err)
		}
		if len(events) != 1 {
			t.Fatalf("events = %v", events)
		}
		if !strings.Contains(lastQuery, "LIMIT 101 FORMAT JSONEachRow") {
			t.Fatalf("default limit not applied: %s", lastQuery)
		}
		if strings.Contains(lastQuery, "WHERE") {
			t.Fatalf("unexpected WHERE clause: %s", lastQuery)
		}
	})

	t.Run("http error", func(t *testing.T) {
		reader, _ := newAuditCHReader(t, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "nope", http.StatusForbidden)
		})
		if _, _, err := reader.ReadAuditEvents(context.Background(), AuditQuery{}); err == nil || !strings.Contains(err.Error(), "403") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("decode error", func(t *testing.T) {
		reader, _ := newAuditCHReader(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("{not json\n"))
		})
		if _, _, err := reader.ReadAuditEvents(context.Background(), AuditQuery{}); err == nil {
			t.Fatal("expected decode error")
		}
	})

	t.Run("invalid endpoint", func(t *testing.T) {
		reader := &ClickHouseAuditReader{endpoint: "://bad", client: http.DefaultClient}
		if _, _, err := reader.ReadAuditEvents(context.Background(), AuditQuery{}); err == nil {
			t.Fatal("expected URL parse error")
		}
	})
}

type staticStatusReader struct {
	status AuditStatus
	err    error
}

func (r staticStatusReader) ReadAuditEvents(context.Context, AuditQuery) ([]map[string]any, bool, error) {
	return nil, false, nil
}

func (r staticStatusReader) Status(context.Context) (AuditStatus, error) {
	return r.status, r.err
}

func TestHandleAuditStatus(t *testing.T) {
	last := time.Now().UTC()
	cases := []struct {
		name   string
		reader any
		code   int
	}{
		{"ok", staticStatusReader{status: AuditStatus{OK: true, ClickHouse: true, LastEventAt: &last}}, http.StatusOK},
		{"degraded", staticStatusReader{status: AuditStatus{OK: false}}, http.StatusServiceUnavailable},
		{"error", staticStatusReader{err: context.DeadlineExceeded}, http.StatusServiceUnavailable},
		{"missing", nil, http.StatusServiceUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &Service{}
			if tc.reader != nil {
				svc.auditReader = tc.reader.(AuditReader)
			}
			req := httptest.NewRequest(http.MethodGet, "/v1/audit/status", nil)
			rec := httptest.NewRecorder()
			svc.handleAuditStatus(rec, req)
			if rec.Code != tc.code {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tc.code, rec.Body.String())
			}
		})
	}

	t.Run("method not allowed", func(t *testing.T) {
		svc := &Service{}
		req := httptest.NewRequest(http.MethodPost, "/v1/audit/status", nil)
		rec := httptest.NewRecorder()
		svc.handleAuditStatus(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d", rec.Code)
		}
	})
}

func TestSQLStringEscaping(t *testing.T) {
	if got := sqlString(`a\'b`); got != `'a\\\'b'` {
		t.Fatalf("sqlString = %q", got)
	}
}
