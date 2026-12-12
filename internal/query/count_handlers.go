package query

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/radryc/doctor/internal/proxy"
	"github.com/radryc/doctor/internal/segment"
)

// countRequest is the shared body for the log/trace count endpoints. Sentinel
// sends the tenant/partition explicitly; the fields are also accepted as query
// parameters so an operator can use curl.
type countRequest struct {
	Tenant    string `json:"tenant"`
	Partition string `json:"partition"`
	Service   string `json:"service"`
	// Query is free-text for logs and a TraceQL subset for traces.
	Query string `json:"query"`
	// Selector is a raw LogQL selector for logs (takes precedence over Query).
	Selector string    `json:"selector"`
	From     time.Time `json:"from"`
	To       time.Time `json:"to"`
	Limit    int       `json:"limit"`
}

type countResponse struct {
	Count     int64 `json:"count"`
	Truncated bool  `json:"truncated"`
	Scanned   int64 `json:"scanned"`
	// NoData tells Sentinel that the backend has no data for the window, so
	// an absent condition can surface no_data instead of a healthy zero.
	NoData bool `json:"noData,omitempty"`
}

func decodeCountRequest(r *http.Request) (countRequest, error) {
	var req countRequest
	if r.Body != nil {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			return req, err
		}
		if len(strings.TrimSpace(string(body))) > 0 {
			if err := json.Unmarshal(body, &req); err != nil {
				return req, err
			}
		}
	}
	q := r.URL.Query()
	if req.Tenant == "" {
		req.Tenant = strings.TrimSpace(q.Get("tenant"))
	}
	if req.Partition == "" {
		req.Partition = strings.TrimSpace(q.Get("partition"))
	}
	if req.Service == "" {
		req.Service = strings.TrimSpace(q.Get("service"))
	}
	if req.Query == "" {
		req.Query = strings.TrimSpace(q.Get("query"))
	}
	if req.Selector == "" {
		req.Selector = strings.TrimSpace(q.Get("selector"))
	}
	if req.From.IsZero() {
		req.From = parseTime(q.Get("from"))
	}
	if req.To.IsZero() {
		req.To = parseTime(q.Get("to"))
	}
	if req.Limit <= 0 {
		req.Limit, _ = strconv.Atoi(strings.TrimSpace(q.Get("limit")))
	}
	return req, nil
}

func (s *Service) countRequestScope(r *http.Request, req *countRequest) (tenant string, identity signalIdentity, from, to time.Time, limit int) {
	tenant = strings.TrimSpace(req.Tenant)
	if tenant == "" {
		tenant = s.tenantFromRequest(r)
	}
	identity = identityFromRequest(r)
	if req.Partition != "" {
		identity.Partition = req.Partition
	}
	from = req.From
	to = req.To
	if from.IsZero() {
		from = time.Now().UTC().Add(-5 * time.Minute)
	}
	if to.IsZero() {
		to = time.Now().UTC()
	}
	limit = req.Limit
	if limit <= 0 {
		limit = 1000
	}
	if limit > 5000 {
		limit = 5000
	}
	return tenant, identity, from, to, limit
}

// countBackendEmpty reports that no log/trace backend is configured, which is
// different from a rule that legitimately matches zero records.
func (s *Service) countBackendEmpty() bool {
	return s.proxyRouter == nil && s.logEngine == nil
}

// handleLogCount serves POST /v1/logs/count. It scans at most the requested
// limit (capped at 5000) and reports truncated rather than pretending a capped
// scan is an exact total.
func (s *Service) handleLogCount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	req, err := decodeCountRequest(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "decode body: " + err.Error()})
		return
	}
	tenant, identity, from, to, limit := s.countRequestScope(r, &req)
	if to.Before(from) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "to must be after from"})
		return
	}

	records, err := s.queryLogRecords(r.Context(), tenant, identity, req.Service, req.Selector, req.Query, from, to, limit)
	if err != nil {
		if isAccessDenied(err) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		writeInternalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, countResponse{
		Count:     int64(len(records)),
		Truncated: len(records) >= limit,
		Scanned:   int64(len(records)),
		NoData:    s.countBackendEmpty(),
	})
}

func (s *Service) queryLogRecords(ctx context.Context, tenant string, identity signalIdentity, service, selector, query string, from, to time.Time, limit int) ([]segment.LogRecord, error) {
	if s.proxyRouter != nil {
		pushdown := logSearchPushdown(service, query, "", identity)
		if selector != "" {
			pushdown = proxy.LogPushdown{Selector: selector}
			if query != "" {
				pushdown.LineFilters = []proxy.LogLineFilter{{Op: "|=", Value: query}}
			}
		}
		records, _, err := s.proxyRouter.Logs(ctx, tenant, pushdown, from, to, limit)
		return records, err
	}
	if s.logEngine == nil {
		return nil, nil
	}
	if selector != "" {
		if raw, ok := s.logEngine.(rawLogQueryBackend); ok {
			return raw.QueryLogsRaw(ctx, tenant, selector, from, to, limit)
		}
	}
	return s.logEngine.QueryLogs(ctx, tenant, query, service, from, to, limit)
}

// handleTraceCount serves POST /v1/traces/count. With the current storage
// backend the TraceQL subset is limited to the service filter; query is
// accepted and applied as a service/text hint where possible.
func (s *Service) handleTraceCount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	req, err := decodeCountRequest(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "decode body: " + err.Error()})
		return
	}
	tenant, identity, from, to, limit := s.countRequestScope(r, &req)
	if to.Before(from) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "to must be after from"})
		return
	}

	service := req.Service
	if service == "" && req.Query != "" {
		service = traceServiceHint(req.Query)
	}
	if s.logEngine == nil {
		writeJSON(w, http.StatusOK, countResponse{NoData: true})
		return
	}
	records, err := s.logEngine.QueryTraces(r.Context(), tenant, "", service, from, to, limit)
	if err != nil {
		if isAccessDenied(err) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		writeInternalError(w, r, err)
		return
	}
	traces := make(map[string]struct{}, len(records))
	for _, record := range records {
		if identity.Partition != "" && record.Partition != identity.Partition {
			continue
		}
		if record.TraceID != "" {
			traces[record.TraceID] = struct{}{}
		} else {
			traces[segmentKey(record)] = struct{}{}
		}
	}
	writeJSON(w, http.StatusOK, countResponse{
		Count:     int64(len(traces)),
		Truncated: len(records) >= limit,
		Scanned:   int64(len(records)),
	})
}

func segmentKey(record segment.TraceRecord) string {
	return record.Tenant + "\x00" + record.Service + "\x00" + record.StartTime.String() + "\x00" + record.Name
}

// traceServiceHint extracts service.name="..." from a small TraceQL subset.
func traceServiceHint(query string) string {
	q := strings.TrimSpace(query)
	for _, key := range []string{`service.name="`, `service="`, `resource.service.name="`} {
		if idx := strings.Index(q, key); idx >= 0 {
			rest := q[idx+len(key):]
			if end := strings.IndexByte(rest, '"'); end >= 0 {
				return rest[:end]
			}
		}
	}
	return ""
}
