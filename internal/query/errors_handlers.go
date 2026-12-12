package query

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/radryc/doctor/internal/appobs"
)

// ErrorStore is the error-issue store used by /v1/errors handlers.
type ErrorStore interface {
	Get(ctx context.Context, tenant, partition, id string) (*appobs.Issue, string, error)
	List(ctx context.Context, tenant, partition, service, status string) ([]appobs.Issue, error)
	Put(ctx context.Context, issue appobs.Issue, expected string) error
}

// SetErrorStore wires the error-issue store.
func (s *Service) SetErrorStore(store ErrorStore) { s.errorStore = store }

func (s *Service) handleErrorsRouter(w http.ResponseWriter, r *http.Request) {
	if s.errorStore == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "error store is not configured"})
		return
	}
	if r.URL.Path == "/v1/errors" || r.URL.Path == "/v1/errors/" {
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		s.handleErrorList(w, r)
		return
	}
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/errors/"), "/")
	if id == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "issue not found"})
		return
	}
	if strings.HasSuffix(id, "/status") {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		s.handleErrorStatus(w, r, strings.TrimSuffix(id, "/status"))
		return
	}
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	s.handleErrorDetail(w, r, id)
}

func (s *Service) errorScope(r *http.Request) (tenant, partition string) {
	tenant = s.tenantFromRequest(r)
	partition = strings.TrimSpace(requestParam(r, "partition"))
	if partition == "" {
		partition = s.defaultPartition
	}
	return tenant, partition
}

func (s *Service) handleErrorList(w http.ResponseWriter, r *http.Request) {
	tenant, partition := s.errorScope(r)
	if partition == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "partition is required"})
		return
	}
	if s.policyGate != nil && s.policyGate.Enforced() && !s.policyGate.CanSeePartition(identityFromContext(r.Context()), partition) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "partition access denied"})
		return
	}
	issues, err := s.errorStore.List(r.Context(), tenant, partition, requestParam(r, "service"), requestParam(r, "status"))
	if err != nil {
		writeInternalError(w, r, err)
		return
	}
	if issues == nil {
		issues = []appobs.Issue{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"tenant": tenant, "partition": partition, "issues": issues})
}

func (s *Service) handleErrorDetail(w http.ResponseWriter, r *http.Request, id string) {
	tenant, partition := s.errorScope(r)
	issue, _, err := s.errorStore.Get(r.Context(), tenant, partition, id)
	if err != nil {
		writeInternalError(w, r, err)
		return
	}
	if issue == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "issue not found"})
		return
	}
	writeJSON(w, http.StatusOK, issue)
}

type errorStatusRequest struct {
	Status   string `json:"status"`
	Assignee string `json:"assignee,omitempty"`
	Release  string `json:"release,omitempty"`
}

func (s *Service) handleErrorStatus(w http.ResponseWriter, r *http.Request, id string) {
	tenant, partition := s.errorScope(r)
	var req errorStatusRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "decode body: " + err.Error()})
		return
	}
	status := appobs.Status(strings.ToLower(strings.TrimSpace(req.Status)))
	switch status {
	case appobs.StatusOpen, appobs.StatusResolved, appobs.StatusIgnored:
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "status must be open|resolved|ignored"})
		return
	}
	issue, version, err := s.errorStore.Get(r.Context(), tenant, partition, id)
	if err != nil {
		writeInternalError(w, r, err)
		return
	}
	if issue == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "issue not found"})
		return
	}
	now := time.Now().UTC()
	switch status {
	case appobs.StatusResolved:
		issue.Resolve(now)
	case appobs.StatusIgnored:
		issue.Ignore()
	default:
		issue.Status = appobs.StatusOpen
		issue.ResolvedAt = nil
	}
	if strings.TrimSpace(req.Assignee) != "" {
		issue.Assignee = strings.TrimSpace(req.Assignee)
	}
	if strings.TrimSpace(req.Release) != "" {
		issue.Release = strings.TrimSpace(req.Release)
	}
	if err := s.errorStore.Put(r.Context(), *issue, version); err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, issue)
}
