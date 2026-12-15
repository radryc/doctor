package query

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/appobs"
)

type fakeProfileStore struct {
	records []appobs.ProfileRecord
	chunks  map[string][]byte
}

func (f *fakeProfileStore) Put(_ context.Context, rec appobs.ProfileRecord, chunk []byte) error {
	if rec.ID == "" {
		rec.ID = "prof-1"
	}
	f.records = append(f.records, rec)
	if f.chunks == nil {
		f.chunks = map[string][]byte{}
	}
	f.chunks[rec.ID] = chunk
	return nil
}

func (f *fakeProfileStore) List(_ context.Context, _, _, service, typ string, _, _ time.Time) ([]appobs.ProfileRecord, error) {
	var out []appobs.ProfileRecord
	for _, rec := range f.records {
		if service != "" && rec.Meta.Service != service {
			continue
		}
		if typ != "" && rec.Meta.Type != typ {
			continue
		}
		out = append(out, rec)
	}
	return out, nil
}

func (f *fakeProfileStore) Services(_ context.Context, _, _ string) ([]string, error) {
	return []string{"api"}, nil
}

func (f *fakeProfileStore) Chunk(_ context.Context, rec appobs.ProfileRecord) ([]byte, error) {
	return f.chunks[rec.ID], nil
}

func (f *fakeProfileStore) Summary(_ context.Context, _, _ string, _, _ time.Time) ([]appobs.ProfileSummary, error) {
	return []appobs.ProfileSummary{{Service: "api", Type: "cpu", Count: len(f.records)}}, nil
}

func TestProfileIngestQueryAndFlamegraph(t *testing.T) {
	store := &fakeProfileStore{}
	svc := &Service{defaultTenant: "default", profileStore: store}
	chunk := []byte("pprof-bytes")
	body, _ := json.Marshal(map[string]any{
		"service": "api", "partition": "payments", "type": "cpu",
		"chunkBase64": base64.StdEncoding.EncodeToString(chunk),
	})
	rec := httptest.NewRecorder()
	svc.handleProfilesRouter(rec, httptest.NewRequest(http.MethodPost, "/v1/profiles/ingest", bytes.NewReader(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("ingest = %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	svc.handleProfilesRouter(rec, httptest.NewRequest(http.MethodGet, "/v1/profiles/query?service=api&type=cpu", nil))
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"service":"api"`)) {
		t.Fatalf("query = %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	svc.handleProfilesRouter(rec, httptest.NewRequest(http.MethodGet, "/v1/profiles/services", nil))
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("api")) {
		t.Fatalf("services = %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	svc.handleProfilesRouter(rec, httptest.NewRequest(http.MethodGet, "/v1/profiles/flamegraph?id=prof-1&service=api", nil))
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), chunk) {
		t.Fatalf("flamegraph = %d %q", rec.Code, rec.Body.Bytes())
	}
	rec = httptest.NewRecorder()
	svc.handleProfilesRouter(rec, httptest.NewRequest(http.MethodGet, "/v1/profiles/flamegraph?id=missing", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing = %d", rec.Code)
	}
	if rec := httptest.NewRecorder(); func() int {
		(&Service{}).handleProfilesRouter(rec, httptest.NewRequest(http.MethodGet, "/v1/profiles/services", nil))
		return rec.Code
	}() != http.StatusServiceUnavailable {
		t.Fatal("missing store should return 503")
	}
}
