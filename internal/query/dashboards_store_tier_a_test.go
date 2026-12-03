package query

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/radryc/doctor/internal/dashboards"
	"github.com/radryc/monofs/pkg/authz"
)

type stubDashboardStore struct {
	getDoc      *dashboards.DashboardDocument
	getErr      error
	listDocs    []dashboards.DashboardDocument
	listErr     error
	putErr      error
	deleteErr   error
	versions    []dashboards.DashboardVersion
	versionsErr error
}

func (s *stubDashboardStore) Get(context.Context, string, string) (*dashboards.DashboardDocument, error) {
	return s.getDoc, s.getErr
}

func (s *stubDashboardStore) List(context.Context, string, string, string) ([]dashboards.DashboardDocument, error) {
	return s.listDocs, s.listErr
}

func (s *stubDashboardStore) Put(context.Context, string, string, *dashboards.DashboardDocument, string) error {
	return s.putErr
}

func (s *stubDashboardStore) Delete(context.Context, string, string) error {
	return s.deleteErr
}

func (s *stubDashboardStore) ListVersions(context.Context, string, string) ([]dashboards.DashboardVersion, error) {
	return s.versions, s.versionsErr
}

func TestDashboardStoreErrorBranches(t *testing.T) {
	boom := context.DeadlineExceeded

	t.Run("list error", func(t *testing.T) {
		svc := &Service{dashboardStore: &stubDashboardStore{listErr: boom}}
		rec := httptest.NewRecorder()
		svc.handleListDashboards(rec, httptest.NewRequest(http.MethodGet, "/v1/dashboards", nil))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d", rec.Code)
		}
	})

	t.Run("get error", func(t *testing.T) {
		svc := &Service{dashboardStore: &stubDashboardStore{getErr: boom}}
		rec := httptest.NewRecorder()
		svc.handleGetDashboard(rec, httptest.NewRequest(http.MethodGet, "/v1/dashboards/default/id", nil))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d", rec.Code)
		}
	})

	t.Run("versions error", func(t *testing.T) {
		doc := &dashboards.DashboardDocument{Version: dashboards.Version, ID: "id", Title: "T"}
		svc := &Service{dashboardStore: &stubDashboardStore{getDoc: doc, versionsErr: boom}}
		rec := httptest.NewRecorder()
		svc.handleDashboardVersions(rec, httptest.NewRequest(http.MethodGet, "/v1/dashboards/default/id/versions", nil))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d", rec.Code)
		}
	})

	t.Run("export error", func(t *testing.T) {
		svc := &Service{dashboardStore: &stubDashboardStore{listErr: boom}}
		rec := httptest.NewRecorder()
		svc.handleExportDashboards(rec, httptest.NewRequest(http.MethodGet, "/v1/dashboards/export", nil))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d", rec.Code)
		}
	})

	t.Run("put get error", func(t *testing.T) {
		svc := &Service{dashboardStore: &stubDashboardStore{getErr: boom}}
		rec := httptest.NewRecorder()
		svc.handlePutDashboard(rec, httptest.NewRequest(http.MethodPut, "/v1/dashboards/default/tier-a", bytes.NewBufferString(tierADashboardJSON)))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d", rec.Code)
		}
	})

	t.Run("put conflict", func(t *testing.T) {
		svc := &Service{dashboardStore: &stubDashboardStore{putErr: dashboards.ErrConflict}}
		rec := httptest.NewRecorder()
		svc.handlePutDashboard(rec, httptest.NewRequest(http.MethodPut, "/v1/dashboards/default/tier-a", bytes.NewBufferString(tierADashboardJSON)))
		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d", rec.Code)
		}
	})

	t.Run("put built in", func(t *testing.T) {
		svc := &Service{dashboardStore: &stubDashboardStore{putErr: dashboards.ErrBuiltIn}}
		rec := httptest.NewRecorder()
		svc.handlePutDashboard(rec, httptest.NewRequest(http.MethodPut, "/v1/dashboards/default/tier-a", bytes.NewBufferString(tierADashboardJSON)))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d", rec.Code)
		}
	})

	t.Run("put generic", func(t *testing.T) {
		svc := &Service{dashboardStore: &stubDashboardStore{putErr: boom}}
		rec := httptest.NewRecorder()
		svc.handlePutDashboard(rec, httptest.NewRequest(http.MethodPut, "/v1/dashboards/default/tier-a", bytes.NewBufferString(tierADashboardJSON)))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d", rec.Code)
		}
	})

	t.Run("delete get error", func(t *testing.T) {
		svc := &Service{dashboardStore: &stubDashboardStore{getErr: boom}}
		rec := httptest.NewRecorder()
		svc.handleDeleteDashboard(rec, httptest.NewRequest(http.MethodDelete, "/v1/dashboards/default/id", nil))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d", rec.Code)
		}
	})

	t.Run("delete errors", func(t *testing.T) {
		doc := &dashboards.DashboardDocument{Version: dashboards.Version, ID: "id", Title: "T"}
		cases := map[error]int{
			dashboards.ErrBuiltIn:  http.StatusForbidden,
			dashboards.ErrNotFound: http.StatusNotFound,
			boom:                   http.StatusInternalServerError,
		}
		for deleteErr, want := range cases {
			svc := &Service{dashboardStore: &stubDashboardStore{getDoc: doc, deleteErr: deleteErr}}
			rec := httptest.NewRecorder()
			svc.handleDeleteDashboard(rec, httptest.NewRequest(http.MethodDelete, "/v1/dashboards/default/id", nil))
			if rec.Code != want {
				t.Fatalf("%v status = %d, want %d", deleteErr, rec.Code, want)
			}
		}
	})

	t.Run("import get error", func(t *testing.T) {
		svc := &Service{dashboardStore: &stubDashboardStore{getErr: boom}}
		rec := importDashboard(t, svc, "", tierADashboardJSON)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("import conflict entries", func(t *testing.T) {
		doc := &dashboards.DashboardDocument{Version: dashboards.Version, ID: "tier-a", Title: "T", Meta: &dashboards.DashboardMeta{VersionID: "v1"}}
		svc := &Service{dashboardStore: &stubDashboardStore{getDoc: doc}}
		rec := importDashboard(t, svc, "", tierADashboardJSON)
		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("import put conflict", func(t *testing.T) {
		svc := &Service{dashboardStore: &stubDashboardStore{getErr: dashboards.ErrNotFound, putErr: dashboards.ErrConflict}}
		rec := importDashboard(t, svc, "&mode=overwrite", tierADashboardJSON)
		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("import put built in", func(t *testing.T) {
		svc := &Service{dashboardStore: &stubDashboardStore{getErr: dashboards.ErrNotFound, putErr: dashboards.ErrBuiltIn}}
		rec := importDashboard(t, svc, "", tierADashboardJSON)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("import put generic", func(t *testing.T) {
		svc := &Service{dashboardStore: &stubDashboardStore{getErr: dashboards.ErrNotFound, putErr: boom}}
		rec := importDashboard(t, svc, "", tierADashboardJSON)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
	})
}

func TestDashboardWritableWithGate(t *testing.T) {
	svc := newDashboardRBACService(t)
	viewer := authz.ContextWithIdentity(context.Background(), authz.Identity{Subject: "viewer@example.com", Email: "viewer@example.com"})
	if ok, reason := svc.dashboardWritable(httptest.NewRequest(http.MethodPut, "/", nil).WithContext(viewer), &dashboards.DashboardDocument{}); ok || reason == "" {
		t.Fatalf("empty partitions writable = %v, %q", ok, reason)
	}
}
