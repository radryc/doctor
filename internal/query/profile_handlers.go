package query

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/radryc/doctor/internal/appobs"
)

// ProfileStore is the profile metadata/chunk surface.
type ProfileStore interface {
	Put(ctx context.Context, rec appobs.ProfileRecord, chunk []byte) error
	List(ctx context.Context, tenant, partition, service, typ string, from, to time.Time) ([]appobs.ProfileRecord, error)
	Services(ctx context.Context, tenant, partition string) ([]string, error)
	Summary(ctx context.Context, tenant, partition string, from, to time.Time) ([]appobs.ProfileSummary, error)
	Chunk(ctx context.Context, rec appobs.ProfileRecord) ([]byte, error)
}

// SetProfileStore wires the profile store.
func (s *Service) SetProfileStore(store ProfileStore) { s.profileStore = store }

type profileIngestRequest struct {
	Tenant      string `json:"tenant,omitempty"`
	Partition   string `json:"partition,omitempty"`
	Service     string `json:"service"`
	Version     string `json:"version,omitempty"`
	Pod         string `json:"pod,omitempty"`
	Type        string `json:"type"`
	Retention   string `json:"retention,omitempty"`
	At          string `json:"at,omitempty"`
	ChunkBase64 string `json:"chunkBase64,omitempty"`
}

func (s *Service) handleProfilesRouter(w http.ResponseWriter, r *http.Request) {
	if s.profileStore == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "profile store is not configured"})
		return
	}
	switch strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/profiles/"), "/") {
	case "ingest":
		s.handleProfileIngest(w, r)
	case "otlp":
		s.handleProfileOTLP(w, r)
	case "services":
		s.handleProfileServices(w, r)
	case "query":
		s.handleProfileQuery(w, r)
	case "summary":
		s.handleProfileSummary(w, r)
	case "flamegraph":
		s.handleProfileFlamegraph(w, r)
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown profile endpoint"})
	}
}

func (s *Service) handleProfileIngest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req profileIngestRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	if strings.TrimSpace(req.Tenant) == "" {
		req.Tenant = s.tenantFromRequest(r)
	}
	at := time.Now().UTC()
	if req.At != "" {
		if parsed, err := time.Parse(time.RFC3339, req.At); err == nil {
			at = parsed.UTC()
		}
	}
	chunk, err := base64.StdEncoding.DecodeString(req.ChunkBase64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "chunkBase64 is not valid base64"})
		return
	}
	rec := appobs.ProfileRecord{
		Tenant: req.Tenant, Partition: req.Partition,
		Meta: appobs.ProfileMeta{
			Service: req.Service, Version: req.Version, Pod: req.Pod,
			Type: req.Type, At: at, Retention: req.Retention,
		},
	}
	if err := s.profileStore.Put(r.Context(), rec, chunk); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "bytes": len(chunk)})
}

func (s *Service) handleProfileServices(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	tenant := s.tenantFromRequest(r)
	services, err := s.profileStore.Services(r.Context(), tenant, strings.TrimSpace(requestParam(r, "partition")))
	if err != nil {
		writeInternalError(w, r, err)
		return
	}
	if services == nil {
		services = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"services": services})
}

func (s *Service) handleProfileSummary(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	from, to := costRange(r)
	rows, err := s.profileStore.Summary(r.Context(), s.tenantFromRequest(r),
		strings.TrimSpace(requestParam(r, "partition")), from, to)
	if err != nil {
		writeInternalError(w, r, err)
		return
	}
	if rows == nil {
		rows = []appobs.ProfileSummary{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"summary": rows})
}

func (s *Service) handleProfileQuery(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	from, to := costRange(r)
	records, err := s.profileStore.List(r.Context(), s.tenantFromRequest(r),
		strings.TrimSpace(requestParam(r, "partition")),
		strings.TrimSpace(requestParam(r, "service")),
		strings.TrimSpace(requestParam(r, "type")), from, to)
	if err != nil {
		writeInternalError(w, r, err)
		return
	}
	if records == nil {
		records = []appobs.ProfileRecord{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"profiles": records})
}

func (s *Service) handleProfileFlamegraph(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := strings.TrimSpace(requestParam(r, "id"))
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id is required"})
		return
	}
	records, err := s.profileStore.List(r.Context(), s.tenantFromRequest(r),
		strings.TrimSpace(requestParam(r, "partition")),
		strings.TrimSpace(requestParam(r, "service")),
		strings.TrimSpace(requestParam(r, "type")), time.Time{}, time.Time{})
	if err != nil {
		writeInternalError(w, r, err)
		return
	}
	byID := map[string]appobs.ProfileRecord{}
	for _, rec := range records {
		byID[rec.ID] = rec
	}
	rec, ok := byID[id]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "profile not found"})
		return
	}
	top := 0
	if raw := strings.TrimSpace(requestParam(r, "top")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			top = parsed
		}
	}
	diffID := strings.TrimSpace(requestParam(r, "diff"))
	if diffID != "" {
		base, ok := byID[diffID]
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "baseline profile not found"})
			return
		}
		currentChunk, err := s.profileStore.Chunk(r.Context(), rec)
		if err != nil {
			writeInternalError(w, r, err)
			return
		}
		baseChunk, err := s.profileStore.Chunk(r.Context(), base)
		if err != nil {
			writeInternalError(w, r, err)
			return
		}
		diff, err := appobs.DiffFlamegraphs(currentChunk, baseChunk, top)
		if err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		diff.CurrentID, diff.BaselineID = rec.ID, base.ID
		writeJSON(w, http.StatusOK, diff)
		return
	}
	if strings.EqualFold(strings.TrimSpace(requestParam(r, "format")), "json") {
		chunk, err := s.profileStore.Chunk(r.Context(), rec)
		if err != nil {
			writeInternalError(w, r, err)
			return
		}
		stacks, total, err := appobs.ParseFlamegraph(chunk, top)
		if err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": rec.ID, "total": total, "stacks": stacks})
		return
	}
	chunk, err := s.profileStore.Chunk(r.Context(), rec)
	if err != nil {
		writeInternalError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment; filename="+id+".pprof")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(chunk)
}
