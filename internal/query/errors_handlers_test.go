package query

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/appobs"
)

type fakeErrorStore struct {
	issues map[string]appobs.Issue
}

func (f *fakeErrorStore) Get(_ context.Context, tenant, partition, id string) (*appobs.Issue, string, error) {
	issue, ok := f.issues[tenant+"/"+partition+"/"+id]
	if !ok {
		return nil, "absent", nil
	}
	copy := issue
	return &copy, "v1", nil
}

func (f *fakeErrorStore) List(_ context.Context, tenant, partition, service, status string) ([]appobs.Issue, error) {
	var out []appobs.Issue
	for key, issue := range f.issues {
		if len(key) < len(tenant+"/"+partition+"/") || key[:len(tenant+"/"+partition+"/")] != tenant+"/"+partition+"/" {
			continue
		}
		if service != "" && issue.Service != service {
			continue
		}
		if status != "" && string(issue.Status) != status {
			continue
		}
		out = append(out, issue)
	}
	return out, nil
}

func (f *fakeErrorStore) Put(_ context.Context, issue appobs.Issue, _ string) error {
	f.issues[issue.Tenant+"/"+issue.Partition+"/"+issue.ID] = issue
	return nil
}

func errorTestServer() (*Service, *fakeErrorStore) {
	store := &fakeErrorStore{issues: map[string]appobs.Issue{}}
	at := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	issue := appobs.NewIssue("default", "api", "api", "panic: boom", []appobs.Frame{{Function: "main.run", File: "main.go"}}, at)
	store.issues["default/api/"+issue.ID] = issue
	return &Service{defaultTenant: "default", defaultPartition: "api", errorStore: store}, store
}

func TestErrorsListAndDetail(t *testing.T) {
	svc, store := errorTestServer()
	rec := httptest.NewRecorder()
	svc.handleErrorsRouter(rec, httptest.NewRequest(http.MethodGet, "/v1/errors?partition=api", nil))
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"issues"`)) {
		t.Fatalf("list = %d %s", rec.Code, rec.Body.String())
	}
	var id string
	for key := range store.issues {
		id = key[len("default/api/"):]
	}
	rec = httptest.NewRecorder()
	svc.handleErrorsRouter(rec, httptest.NewRequest(http.MethodGet, "/v1/errors/"+id+"?partition=api", nil))
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(id)) {
		t.Fatalf("detail = %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	svc.handleErrorsRouter(rec, httptest.NewRequest(http.MethodGet, "/v1/errors/missing?partition=api", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing = %d", rec.Code)
	}
}

func TestErrorsStatusUpdateAndRegression(t *testing.T) {
	svc, store := errorTestServer()
	var id string
	for key := range store.issues {
		id = key[len("default/api/"):]
	}
	body, _ := json.Marshal(map[string]string{"status": "resolved", "assignee": "alice"})
	rec := httptest.NewRecorder()
	svc.handleErrorsRouter(rec, httptest.NewRequest(http.MethodPost, "/v1/errors/"+id+"/status?partition=api", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	updated := store.issues["default/api/"+id]
	if updated.Status != appobs.StatusResolved || updated.Assignee != "alice" || updated.ResolvedAt == nil {
		t.Fatalf("issue = %+v", updated)
	}

	bad, _ := json.Marshal(map[string]string{"status": "nope"})
	rec = httptest.NewRecorder()
	svc.handleErrorsRouter(rec, httptest.NewRequest(http.MethodPost, "/v1/errors/"+id+"/status?partition=api", bytes.NewReader(bad)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad status = %d", rec.Code)
	}
}

func TestErrorsRequiresStore(t *testing.T) {
	svc := &Service{}
	rec := httptest.NewRecorder()
	svc.handleErrorsRouter(rec, httptest.NewRequest(http.MethodGet, "/v1/errors", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("code = %d", rec.Code)
	}
}
